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
	// Codex 的组合类型与递归展开叠加后仍可能超过上游十层限制。
	// 按实际 JSON 容器层数保守收敛，仅放宽触及边界的子 schema。
	museToolSchemaDepthLimit       = 10
	museRecursiveSchemaNodeLimit   = 100000
	museRecursiveSchemaOutputLimit = 4 << 20
)

func sanitizeMuseRecursiveToolSchemas(body []byte) ([]byte, bool, error) {
	return sanitizeOpenAIResponsesToolSchemas(body, openAIResponsesToolSchemaOptions{expandMuseRecursiveRefs: true})
}

func expandMuseRecursiveToolSchema(raw []byte) ([]byte, bool, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var root any
	if err := decoder.Decode(&root); err != nil {
		return nil, false, err
	}
	limiter := museSchemaDepthLimiter{}
	out, depthChanged, err := limiter.schema(root, 1)
	if err != nil {
		return nil, false, err
	}
	changed := depthChanged
	if bytes.Contains(raw, []byte("$ref")) || bytes.Contains(raw, []byte(`\u`)) {
		e := museSchemaExpander{root: root, active: make(map[string]int)}
		expanded, err := e.schema(root, 0)
		if err != nil {
			return nil, false, err
		}
		limiter = museSchemaDepthLimiter{}
		limited, expandedDepthChanged, err := limiter.schema(expanded, 1)
		if err != nil {
			return nil, false, err
		}
		if e.truncated || depthChanged || expandedDepthChanged {
			// 必须先展开引用再限制深度，避免删掉定义中的属性后留下悬空 JSON Pointer。
			out = limited
			changed = true
		}
	}
	// 浅层且无循环的 schema 保持原始字节与引用方式。
	if !changed {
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

type museSchemaDepthLimiter struct{ nodes int }

func relaxMuseSchema(obj map[string]any) map[string]any {
	// 保留已声明的简单类型，尤其是函数参数根的 object；只移除更深的结构约束。
	if typ, ok := obj["type"].(string); ok {
		return map[string]any{"type": typ}
	}
	return map[string]any{}
}

func (l *museSchemaDepthLimiter) schema(value any, depth int) (any, bool, error) {
	l.nodes++
	if l.nodes > museRecursiveSchemaNodeLimit {
		return nil, false, fmt.Errorf("schema depth traversal limit exceeded")
	}
	obj, ok := value.(map[string]any)
	if !ok {
		return value, false, nil
	}
	out := make(map[string]any, len(obj))
	changed := false
	for key, child := range obj {
		next := depth + 1
		switch key {
		case "$defs", "definitions", "properties", "patternProperties", "dependentSchemas", "dependencies":
			children, ok := child.(map[string]any)
			if !ok {
				out[key] = child
				continue
			}
			if len(children) > 0 && depth+2 > museToolSchemaDepthLimit {
				return relaxMuseSchema(obj), true, nil
			}
			result := make(map[string]any, len(children))
			for name, entry := range children {
				if _, isData := entry.([]any); isData {
					result[name] = entry
					continue
				}
				v, edited, err := l.schema(entry, depth+2)
				if err != nil {
					return nil, false, err
				}
				result[name] = v
				changed = changed || edited
			}
			out[key] = result
			continue
		case "allOf", "anyOf", "oneOf", "prefixItems", "items":
			if children, ok := child.([]any); ok {
				if len(children) > 0 && depth+2 > museToolSchemaDepthLimit {
					return relaxMuseSchema(obj), true, nil
				}
				result := make([]any, len(children))
				for i, entry := range children {
					v, edited, err := l.schema(entry, depth+2)
					if err != nil {
						return nil, false, err
					}
					result[i] = v
					changed = changed || edited
				}
				out[key] = result
				continue
			}
			if key != "items" {
				out[key] = child
				continue
			}
		case "additionalProperties", "additionalItems", "contains", "not", "if", "then", "else",
			"propertyNames", "unevaluatedProperties", "unevaluatedItems", "contentSchema":
		default:
			// default、examples、const、enum 等是实例数据，不能按 schema 结构遍历。
			out[key] = child
			continue
		}
		if _, nested := child.(map[string]any); nested && next > museToolSchemaDepthLimit {
			return relaxMuseSchema(obj), true, nil
		}
		v, edited, err := l.schema(child, next)
		if err != nil {
			return nil, false, err
		}
		out[key] = v
		changed = changed || edited
	}
	if changed {
		// 截断 not/oneOf/条件谓词可能反而收紧有效入参；unevaluated* 也依赖被删去的
		// 求值注解。这些情况下放宽整个当前 schema，不能把合法参数变成非法参数。
		for _, key := range []string{"not", "oneOf", "if", "then", "else", "maxContains", "unevaluatedProperties", "unevaluatedItems"} {
			if _, exists := obj[key]; exists {
				return relaxMuseSchema(obj), true, nil
			}
		}
	}
	return out, changed, nil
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
