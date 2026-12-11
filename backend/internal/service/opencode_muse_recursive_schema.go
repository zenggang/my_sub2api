package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

const (
	// 上游不支持循环引用。保留三层递归结构，之后放宽子节点约束，避免拒绝整次请求。
	museRecursiveRefExpansionLimit = 3
	museRecursiveSchemaNodeLimit   = 100000
	museRecursiveSchemaOutputLimit = 4 << 20
)

func sanitizeMuseRecursiveToolSchemas(body []byte) ([]byte, bool, error) {
	if !bytes.Contains(body, []byte("$ref")) && !bytes.Contains(body, []byte(`\u`)) {
		return body, false, nil
	}
	return sanitizeOpenAIResponsesToolSchemas(body, openAIResponsesToolSchemaOptions{expandMuseRecursiveRefs: true})
}

func expandMuseRecursiveToolSchema(raw []byte) ([]byte, bool, error) {
	if !bytes.Contains(raw, []byte("$ref")) && !bytes.Contains(raw, []byte(`\u`)) {
		return raw, false, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var root any
	if err := decoder.Decode(&root); err != nil {
		return nil, false, err
	}
	e := museSchemaExpander{root: root, active: make(map[string]int)}
	out, err := e.schema(root, 0)
	if err != nil {
		return nil, false, err
	}
	// 对不含循环引用的定义保持原始字节与引用方式。
	if !e.truncated {
		return raw, false, nil
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, false, err
	}
	if len(encoded) > museRecursiveSchemaOutputLimit {
		return nil, false, fmt.Errorf("expanded schema exceeds size limit")
	}
	return encoded, true, nil
}

type museSchemaExpander struct {
	root      any
	active    map[string]int
	refDepth  int
	nodes     int
	truncated bool
}

func (e *museSchemaExpander) schema(value any, depth int) (any, error) {
	e.nodes++
	if depth > openAIResponsesToolSchemaMaxDepth || e.nodes > museRecursiveSchemaNodeLimit {
		return nil, fmt.Errorf("schema expansion limit exceeded")
	}
	obj, ok := value.(map[string]any)
	if !ok {
		return value, nil
	}
	// 改写本地引用时无法安全推断嵌套资源和动态锚点的作用域。
	for _, key := range []string{"$id", "$anchor", "$dynamicAnchor", "$dynamicRef", "$recursiveRef"} {
		if _, exists := obj[key]; exists {
			return nil, fmt.Errorf("unsupported schema keyword %s", key)
		}
	}
	out := make(map[string]any, len(obj))
	for key, child := range obj {
		switch key {
		case "$defs", "definitions":
			// 上游也会检查未引用定义中的循环；首次遍历时检查这些定义，
			// 引用展开期间不重复检查，避免根引用反复扫描整份定义。
			if definitions, ok := child.(map[string]any); ok && e.refDepth == 0 {
				for _, definition := range definitions {
					if _, err := e.schema(definition, depth+1); err != nil {
						return nil, err
					}
				}
			}
			// 引用会在下面展开，因此不会留下指向已删定义的引用。
			continue
		case "$ref":
			continue
		case "properties", "patternProperties", "dependentSchemas", "dependencies":
			m, isMap := child.(map[string]any)
			if !isMap {
				out[key] = child
				continue
			}
			copyMap := make(map[string]any, len(m))
			for name, entry := range m {
				// dependencies 的字符串数组是数据，不是 schema。
				if _, isArray := entry.([]any); isArray {
					copyMap[name] = entry
					continue
				}
				v, err := e.schema(entry, depth+1)
				if err != nil {
					return nil, err
				}
				copyMap[name] = v
			}
			out[key] = copyMap
		case "allOf", "anyOf", "oneOf", "prefixItems":
			v, err := e.schemaArray(child, depth+1)
			if err != nil {
				return nil, err
			}
			out[key] = v
		case "items":
			if _, isArray := child.([]any); isArray {
				v, err := e.schemaArray(child, depth+1)
				if err != nil {
					return nil, err
				}
				out[key] = v
			} else {
				v, err := e.schema(child, depth+1)
				if err != nil {
					return nil, err
				}
				out[key] = v
			}
		case "additionalProperties", "additionalItems", "contains", "not", "if", "then", "else", "propertyNames", "unevaluatedProperties", "unevaluatedItems", "contentSchema":
			v, err := e.schema(child, depth+1)
			if err != nil {
				return nil, err
			}
			out[key] = v
		default:
			// examples、default、const 和 enum 是实例数据，不能当作 schema 改写。
			out[key] = child
		}
	}
	refValue, exists := obj["$ref"]
	if !exists {
		return out, nil
	}
	ref, ok := refValue.(string)
	if !ok {
		return nil, fmt.Errorf("non-string $ref")
	}
	target, err := e.resolve(ref)
	if err != nil {
		return nil, err
	}
	var expanded any
	if e.active[ref] >= museRecursiveRefExpansionLimit {
		// 保留此层 $ref 的同级约束，只有递归目标本身被放宽。
		e.truncated = true
		expanded = map[string]any{}
	} else {
		e.active[ref]++
		e.refDepth++
		expanded, err = e.schema(target, depth+1)
		e.refDepth--
		e.active[ref]--
		if err != nil {
			return nil, err
		}
	}
	if len(out) == 0 {
		return expanded, nil
	}
	return map[string]any{"allOf": []any{expanded, out}}, nil
}

func (e *museSchemaExpander) schemaArray(value any, depth int) (any, error) {
	items, ok := value.([]any)
	if !ok {
		return value, nil
	}
	result := make([]any, len(items))
	for i, item := range items {
		v, err := e.schema(item, depth+1)
		if err != nil {
			return nil, err
		}
		result[i] = v
	}
	return result, nil
}

func (e *museSchemaExpander) resolve(ref string) (any, error) {
	if ref == "#" {
		return e.root, nil
	}
	if !strings.HasPrefix(ref, "#/") {
		return nil, fmt.Errorf("unsupported non-local $ref")
	}
	pointer, err := url.PathUnescape(ref[2:])
	if err != nil {
		return nil, fmt.Errorf("invalid $ref fragment")
	}
	var node any = e.root
	for _, token := range strings.Split(pointer, "/") {
		if strings.Contains(strings.ReplaceAll(strings.ReplaceAll(token, "~0", ""), "~1", ""), "~") {
			return nil, fmt.Errorf("invalid JSON pointer")
		}
		token = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
		switch v := node.(type) {
		case map[string]any:
			var ok bool
			node, ok = v[token]
			if !ok {
				return nil, fmt.Errorf("unresolved local $ref")
			}
		case []any:
			i, err := strconv.Atoi(token)
			if err != nil || i < 0 || i >= len(v) {
				return nil, fmt.Errorf("unresolved local $ref")
			}
			node = v[i]
		default:
			return nil, fmt.Errorf("unresolved local $ref")
		}
	}
	return node, nil
}
