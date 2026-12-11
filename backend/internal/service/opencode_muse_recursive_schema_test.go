package service

import (
	"encoding/json"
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
		require.Equal(t, "object", schema.Get("properties.node.properties.children.items.properties.children.items.type").String())
		require.Equal(t, "{}", schema.Get("properties.node.properties.children.items.properties.children.items.properties.children.items").Raw)
	}
	require.Equal(t, `{"type":"object","properties":{}}`, gjson.GetBytes(got, "tools.1.parameters").Raw)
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
