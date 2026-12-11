package service

import (
	"encoding/json"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const museRecursiveParams = `{"type":"object","properties":{"node":{"$ref":"#/$defs/node"}},"$defs":{"node":{"type":"object","properties":{"name":{"type":"string"},"children":{"type":"array","items":{"$ref":"#/$defs/node"}}},"required":["name"]}}}`

func TestMuseRecursiveToolSchemaExpand(t *testing.T) {
	body := []byte(`{"model":"muse-ember-1.1-free","input":[{"type":"message","role":"user","content":"preserve $ref"},{"type":"additional_tools","tools":[{"type":"namespace","name":"example","tools":[{"type":"function","name":"tree","parameters":` + museRecursiveParams + `}]}]}],"tools":[{"type":"function","name":"tree","parameters":` + museRecursiveParams + `},{"type":"function","name":"other","parameters":{"type":"object","properties":{}}}]}`)
	original := append([]byte(nil), body...)
	got, changed, err := sanitizeMuseRecursiveToolSchemas(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, original, body)
	require.Equal(t, "preserve $ref", gjson.GetBytes(got, "input.0.content").String())
	for _, path := range []string{"tools.0.parameters", "input.1.tools.0.tools.0.parameters"} {
		schema := gjson.GetBytes(got, path)
		require.NotContains(t, schema.Raw, `"$ref"`)
		require.NotContains(t, schema.Raw, `"$defs"`)
		require.Equal(t, "string", schema.Get("properties.node.properties.name.type").String())
		require.Equal(t, "string", schema.Get("properties.node.properties.children.items.properties.name.type").String())
		require.JSONEq(t, `{"type":"object"}`, schema.Get("properties.node.properties.children.items.properties.children.items").Raw)
	}
	require.Equal(t, `{"type":"object","properties":{}}`, gjson.GetBytes(got, "tools.1.parameters").Raw)
}

func museNestedObjectSchema(levels int, leaf any) any {
	for i := 0; i < levels; i++ {
		leaf = map[string]any{"type": "object", "properties": map[string]any{"child": leaf}}
	}
	return leaf
}

func museJSONContainerDepth(value any) int {
	max := 0
	switch value := value.(type) {
	case map[string]any:
		for _, child := range value {
			if depth := museJSONContainerDepth(child); depth > max {
				max = depth
			}
		}
		return max + 1
	case []any:
		for _, child := range value {
			if depth := museJSONContainerDepth(child); depth > max {
				max = depth
			}
		}
		return max + 1
	default:
		return 0
	}
}

func TestMuseToolSchemaDepthLimit(t *testing.T) {
	for _, levels := range []int{3, 4, 5, 12} {
		t.Run(strconv.Itoa(levels), func(t *testing.T) {
			schema := museNestedObjectSchema(levels, map[string]any{"type": "string"})
			raw, err := json.Marshal(schema)
			require.NoError(t, err)
			got, changed, err := expandMuseRecursiveToolSchema(raw)
			require.NoError(t, err)
			require.Equal(t, museJSONContainerDepth(schema) > museToolSchemaDepthLimit, changed)
			var result any
			require.NoError(t, json.Unmarshal(got, &result))
			require.LessOrEqual(t, museJSONContainerDepth(result), museToolSchemaDepthLimit)
			args := any("value")
			for i := 0; i < levels; i++ {
				args = map[string]any{"child": args}
			}
			encodedArgs, err := json.Marshal(args)
			require.NoError(t, err)
			requireJSONSchemaAdmits(t, string(raw), string(encodedArgs))
			requireJSONSchemaAdmits(t, string(got), string(encodedArgs))
		})
	}
}

func TestMuseToolSchemaDepthCodexJSONValueUnion(t *testing.T) {
	// Codex 工具的任意 JSON 参数常用组合类型自引用；固定展开次数无法限制组合后的实际深度。
	schema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"payload": museNestedObjectSchema(3, map[string]any{"$ref": "#/$defs/value"})},
		"$defs": map[string]any{"value": map[string]any{"anyOf": []any{
			map[string]any{"type": "string"},
			map[string]any{"type": "array", "items": map[string]any{"$ref": "#/$defs/value"}},
			map[string]any{"type": "object", "additionalProperties": map[string]any{"$ref": "#/$defs/value"}},
		}}},
	}
	raw, err := json.Marshal(schema)
	require.NoError(t, err)
	got, changed, err := expandMuseRecursiveToolSchema(raw)
	require.NoError(t, err)
	require.True(t, changed)
	require.NotContains(t, string(got), `"$ref"`)
	var result any
	require.NoError(t, json.Unmarshal(got, &result))
	require.LessOrEqual(t, museJSONContainerDepth(result), museToolSchemaDepthLimit)
	args := `{"payload":{"child":{"child":{"child":{"nested":["one",{"more":["two"]}]}}}}}`
	requireJSONSchemaAdmits(t, string(raw), args)
	requireJSONSchemaAdmits(t, string(got), args)
}

func TestMuseToolSchemaDepthAcyclicRefChain(t *testing.T) {
	schema := map[string]any{
		"type": "object", "properties": map[string]any{"v": map[string]any{"$ref": "#/$defs/deep"}},
		"$defs": map[string]any{"deep": museNestedObjectSchema(8, map[string]any{"type": "string"})},
	}
	raw, err := json.Marshal(schema)
	require.NoError(t, err)
	got, changed, err := expandMuseRecursiveToolSchema(raw)
	require.NoError(t, err)
	require.True(t, changed)
	require.NotContains(t, string(got), `"$ref"`)
	require.NotContains(t, string(got), `"$defs"`)
	var result any
	require.NoError(t, json.Unmarshal(got, &result))
	require.LessOrEqual(t, museJSONContainerDepth(result), museToolSchemaDepthLimit)
}

func TestMuseToolSchemaDepthNonMonotoneKeywords(t *testing.T) {
	deep := museNestedObjectSchema(8, map[string]any{"type": "string"})
	for _, keyword := range []string{"not", "oneOf", "if", "unevaluatedProperties"} {
		t.Run(keyword, func(t *testing.T) {
			schema := map[string]any{"type": "object", keyword: deep}
			if keyword == "oneOf" {
				schema[keyword] = []any{deep, map[string]any{"type": "string"}}
			}
			raw, err := json.Marshal(schema)
			require.NoError(t, err)
			got, changed, err := expandMuseRecursiveToolSchema(raw)
			require.NoError(t, err)
			require.True(t, changed)
			require.JSONEq(t, `{"type":"object"}`, string(got))
		})
	}
}

func TestMuseToolSchemaDepthPreservesInstanceData(t *testing.T) {
	deep := museNestedObjectSchema(8, map[string]any{"type": "string"})
	for _, keyword := range []string{"default", "examples", "const", "enum"} {
		t.Run(keyword, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{"type": "object", keyword: []any{deep}})
			require.NoError(t, err)
			got, changed, err := expandMuseRecursiveToolSchema(raw)
			require.NoError(t, err)
			require.False(t, changed)
			require.Equal(t, raw, got)
		})
	}
}

func TestMuseToolSchemaDepthRuntimeCarriers(t *testing.T) {
	deep, err := json.Marshal(museNestedObjectSchema(12, map[string]any{"type": "string"}))
	require.NoError(t, err)
	tool := `{"type":"function","name":"deep","parameters":` + string(deep) + `}`
	for _, carrier := range []struct{ body, path string }{
		{`{"tools":[` + tool + `]}`, "tools.0.parameters"},
		{`{"tools":[{"type":"function","function":{"name":"deep","parameters":` + string(deep) + `}}]}`, "tools.0.function.parameters"},
		{`{"input":[{"type":"additional_tools","tools":[{"type":"namespace","name":"n","tools":[` + tool + `]}]}]}`, "input.0.tools.0.tools.0.parameters"},
		{`{"input":[{"type":"tool_search_output","status":"completed","tools":[{"type":"namespace","name":"n","children":[` + tool + `]}]}]}`, "input.0.tools.0.children.0.parameters"},
	} {
		t.Run(carrier.path, func(t *testing.T) {
			got, changed, err := sanitizeMuseRecursiveToolSchemas([]byte(carrier.body))
			require.NoError(t, err)
			require.True(t, changed)
			var parsed any
			require.NoError(t, json.Unmarshal([]byte(gjson.GetBytes(got, carrier.path).Raw), &parsed))
			require.LessOrEqual(t, museJSONContainerDepth(parsed), museToolSchemaDepthLimit)
		})
	}
}

func TestMuseRecursiveToolSchemaUnchangedAndBoundaries(t *testing.T) {
	for name, body := range map[string]string{
		"normal":        `{"tools":[{"type":"function","parameters":{"type":"object"}}]}`,
		"acyclic":       `{"tools":[{"type":"function","parameters":{"type":"object","properties":{"node":{"$ref":"#/$defs/node"}},"$defs":{"node":{"type":"string"}}}}]}`,
		"instance data": `{"input":[{"type":"message","content":{"$ref":"#"}}],"tools":[{"type":"function","parameters":{"type":"object","examples":[{"$ref":"#"}]}}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			got, changed, err := sanitizeMuseRecursiveToolSchemas([]byte(body))
			require.NoError(t, err)
			require.False(t, changed)
			require.Equal(t, body, string(got))
		})
	}
	body := []byte(`{"tools":[{"type":"function","parameters":{"type":"object","properties":{"v":{"$ref":"#/$defs/a~1b","description":"keep"}},"examples":[{"$ref":"data"}],"$defs":{"a/b":{"type":"object","properties":{"next":{"$ref":"#/$defs/a~1b"}}}}}}]}`)
	got, changed, err := sanitizeMuseRecursiveToolSchemas(body)
	require.NoError(t, err)
	require.True(t, changed)
	schema := gjson.GetBytes(got, "tools.0.parameters")
	require.Equal(t, "keep", schema.Get("properties.v.allOf.1.description").String())
	require.Equal(t, "data", schema.Get("examples.0.$ref").String())
	var parsed any
	require.NoError(t, json.Unmarshal(got, &parsed))
}

func TestMuseRecursiveToolSchemaUnsupportedPreservesInput(t *testing.T) {
	for _, schema := range []string{`{"$ref":"https://example.test/schema"}`, `{"$id":"https://example.test/","$ref":"#"}`, `{"$ref":"#/$defs/missing"}`} {
		body := []byte(`{"tools":[{"type":"function","parameters":` + schema + `}]}`)
		original := append([]byte(nil), body...)
		_, changed, err := sanitizeMuseRecursiveToolSchemas(body)
		require.Error(t, err)
		require.False(t, changed)
		require.Equal(t, original, body)
	}
}

func TestMuseRecursiveToolSchemaRootReference(t *testing.T) {
	body := []byte(`{"tools":[{"type":"function","parameters":{"type":"object","properties":{"child":{"$ref":"#"}}}}]}`)
	got, changed, err := sanitizeMuseRecursiveToolSchemas(body)
	require.NoError(t, err)
	require.True(t, changed)
	schema := gjson.GetBytes(got, "tools.0.parameters")
	require.NotContains(t, schema.Raw, `"$ref"`)
	require.Equal(t, "object", schema.Get("properties.child.type").String())
	require.Equal(t, "{}", schema.Get("properties.child.properties.child.properties.child.properties.child").Raw)
}

func TestMuseRecursiveToolSchemaDiscoveredNamespace(t *testing.T) {
	body := []byte(`{"input":[{"type":"tool_search_output","status":"completed","tools":[{"type":"namespace","name":"n","children":[{"type":"function","name":"tree","parameters":` + museRecursiveParams + `}]}]}]}`)
	got, changed, err := sanitizeMuseRecursiveToolSchemas(body)
	require.NoError(t, err)
	require.True(t, changed)
	schema := gjson.GetBytes(got, "input.0.tools.0.children.0.parameters")
	require.NotContains(t, schema.Raw, `"$ref"`)
	require.Equal(t, "string", schema.Get("properties.node.properties.name.type").String())
}

func TestMuseRecursiveToolSchemaUnusedDefinition(t *testing.T) {
	// OpenCode 也会检查未被参数引用的定义，不能只展开从 properties 可达的循环。
	body := []byte(`{"tools":[{"type":"function","parameters":{"type":"object","properties":{"x":{"type":"string"}},"$defs":{"unused":{"$ref":"#/$defs/unused"}}}}]}`)
	got, changed, err := sanitizeMuseRecursiveToolSchemas(body)
	require.NoError(t, err)
	require.True(t, changed)
	schema := gjson.GetBytes(got, "tools.0.parameters")
	require.NotContains(t, schema.Raw, `"$ref"`)
	require.Equal(t, "string", schema.Get("properties.x.type").String())
}

func TestMuseRecursiveToolSchemaMutualReferences(t *testing.T) {
	body := []byte(`{"tools":[{"type":"function","parameters":{"type":"object","properties":{"a":{"$ref":"#/definitions/a"}},"definitions":{"a":{"type":"object","properties":{"b":{"$ref":"#/definitions/b"}}},"b":{"type":"object","properties":{"a":{"$ref":"#/definitions/a"}}}}}}]}`)
	got, changed, err := sanitizeMuseRecursiveToolSchemas(body)
	require.NoError(t, err)
	require.True(t, changed)
	schema := gjson.GetBytes(got, "tools.0.parameters")
	require.NotContains(t, schema.Raw, `"$ref"`)
	require.NotContains(t, schema.Raw, `"definitions"`)
	require.Equal(t, "object", schema.Get("properties.a.properties.b.type").String())
	requireJSONSchemaAdmits(t, schema.Raw, `{"a":{"b":{"a":{"b":{}}}}}`)
}

func TestMuseRecursiveToolSchemaAdmitsNestedValidArguments(t *testing.T) {
	body := []byte(`{"tools":[{"type":"function","parameters":` + museRecursiveParams + `}]}`)
	got, changed, err := sanitizeMuseRecursiveToolSchemas(body)
	require.NoError(t, err)
	require.True(t, changed)
	schema := gjson.GetBytes(got, "tools.0.parameters").Raw
	// 展开前后的合法深层入参都应允许；限制之外的子节点有意放宽。
	for _, args := range []string{
		`{"node":{"name":"root"}}`,
		`{"node":{"name":"root","children":[{"name":"child","children":[{"name":"leaf"}]}]}}`,
		`{"node":{"name":"root","children":[{"name":"a","children":[{"name":"b","children":[{"name":"c","children":[{"name":"d"}]}]}]}]}}`,
	} {
		requireJSONSchemaAdmits(t, museRecursiveParams, args)
		requireJSONSchemaAdmits(t, schema, args)
	}
}
