//go:build unit

package service

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// ① 无 tools（甚至非法结构）时原样返回，字节不变。
func TestStripDevinUnsupportedToolSchemaKeywords_NoToolsUnchanged(t *testing.T) {
	bodies := [][]byte{
		[]byte(`{"model":"x","messages":[{"role":"user","content":"hi"}]}`),
		[]byte(`{"tools":null}`),
		[]byte(`{"tools":"not-an-array"}`),
		[]byte(`not-json-at-all`),
	}
	for _, body := range bodies {
		got := stripDevinUnsupportedToolSchemaKeywords(body)
		require.Equal(t, body, got, "body without a valid tools array must be byte-identical")
	}
}

// ② 含 propertyNames → 输出不含该键（含嵌套任意层级），其余字段保留。
func TestStripDevinUnsupportedToolSchemaKeywords_RemovesPropertyNames(t *testing.T) {
	body := []byte(`{"tools":[{"type":"function","function":{"name":"f","parameters":{
		"type":"object",
		"propertyNames":{"pattern":"^root"},
		"properties":{"a":{"type":"string","propertyNames":{"pattern":"^a"}}}
	}}}]}`)

	got := stripDevinUnsupportedToolSchemaKeywords(body)
	require.True(t, gjson.ValidBytes(got))
	require.NotContains(t, string(got), "propertyNames")
	require.True(t, gjson.GetBytes(got, "tools.0.function.parameters.properties.a.type").Exists())
	require.Equal(t, "string", gjson.GetBytes(got, "tools.0.function.parameters.properties.a.type").String())
}

// ③ 含 prefixItems 且无 items → items 取最佳元素（object 优先、type 保持小写），且无 prefixItems。
func TestStripDevinUnsupportedToolSchemaKeywords_PrefixItemsBestElement(t *testing.T) {
	for _, tc := range []struct {
		name      string
		itemsJSON string
	}{
		{name: "missing items", itemsJSON: ""},
		{name: "null items", itemsJSON: `"items":null,`},
		{name: "boolean items", itemsJSON: `"items":false,`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"tools":[{"function":{"parameters":{"type":"array",` + tc.itemsJSON + `
				"prefixItems":[
					{"type":"string"},
					{"type":"array","items":{"type":"integer"}},
					{"type":"object","properties":{"id":{"type":"integer"}},"propertyNames":{"pattern":"^id$"}}
				]
			}}}]}`)

			got := stripDevinUnsupportedToolSchemaKeywords(body)
			require.True(t, gjson.ValidBytes(got))
			s := string(got)
			require.NotContains(t, s, "prefixItems")
			require.NotContains(t, s, "propertyNames", "selected best element must be cleaned too")
			require.NotContains(t, s, "OBJECT", "type must stay lowercase")
			require.Equal(t, "object", gjson.GetBytes(got, "tools.0.function.parameters.items.type").String())
			require.True(t, gjson.GetBytes(got, "tools.0.function.parameters.items.properties.id").Exists())
		})
	}
}

// ③ 续：prefixItems 全 0 分回退到小写 type:"string"；已有合法 items 时保留。
func TestStripDevinUnsupportedToolSchemaKeywords_PrefixItemsFallbackAndKeepItems(t *testing.T) {
	fallback := []byte(`{"tools":[{"function":{"parameters":{"prefixItems":[
		{"type":"null"},{"unknown":true}
	]}}}]}`)
	got := stripDevinUnsupportedToolSchemaKeywords(fallback)
	require.NotContains(t, string(got), "prefixItems")
	require.Equal(t, "string", gjson.GetBytes(got, "tools.0.function.parameters.items.type").String())

	keep := []byte(`{"tools":[{"function":{"parameters":{
		"items":{"type":"number"},
		"prefixItems":[{"type":"object","properties":{"id":{"type":"string"}}}]
	}}}]}`)
	got = stripDevinUnsupportedToolSchemaKeywords(keep)
	require.NotContains(t, string(got), "prefixItems")
	require.Equal(t, "number", gjson.GetBytes(got, "tools.0.function.parameters.items.type").String(),
		"existing usable items must not be replaced")
}

// ④ 嵌套（items.properties 内、anyOf/oneOf/allOf 分支内）同样清理。
func TestStripDevinUnsupportedToolSchemaKeywords_NestedCleanup(t *testing.T) {
	body := []byte(`{"tools":[{"function":{"parameters":{"type":"object","properties":{
		"arr":{"type":"array","items":{"type":"object",
			"propertyNames":{"pattern":"^n"},
			"properties":{"x":{"type":"string"}}}}
	},"anyOf":[
		{"type":"string","propertyNames":{"pattern":"^a"}},
		{"prefixItems":[{"type":"string"}]}
	],"oneOf":[{"propertyNames":{"pattern":"^b"}}],
	"allOf":[{"prefixItems":[{"type":"integer"}]}]
	}}}]}`)

	got := stripDevinUnsupportedToolSchemaKeywords(body)
	require.True(t, gjson.ValidBytes(got))
	s := string(got)
	require.NotContains(t, s, "propertyNames")
	require.NotContains(t, s, "prefixItems")
	require.True(t, gjson.GetBytes(got, "tools.0.function.parameters.properties.arr.items.properties.x").Exists())
	require.True(t, gjson.GetBytes(got, "tools.0.function.parameters.anyOf.1.items.type").Exists())
	require.Equal(t, "integer", gjson.GetBytes(got, "tools.0.function.parameters.allOf.0.items.type").String())
}

// ⑤ 简单合法 schema（无不支持关键字）→ 字节不变。
func TestStripDevinUnsupportedToolSchemaKeywords_SimpleSchemaUnchanged(t *testing.T) {
	body := []byte(`{"model":"gpt","tools":[{"type":"function","function":{"name":"get_weather","description":"d","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}],"messages":[]}`)
	got := stripDevinUnsupportedToolSchemaKeywords(body)
	require.Equal(t, body, got)
}

// ⑥ 大整数保真：触发清洗的同时，无关字段中的大整数不得因 float64 重序列化被改写。
func TestStripDevinUnsupportedToolSchemaKeywords_LargeIntegerPreserved(t *testing.T) {
	body := []byte(`{"model":"gpt","tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","propertyNames":{"pattern":"^x"},"properties":{"a":{"type":"string"}}}}}],"tool_result":{"value":9007199254740993},"messages":[]}`)

	got := stripDevinUnsupportedToolSchemaKeywords(body)
	require.True(t, gjson.ValidBytes(got))
	require.NotContains(t, string(got), "propertyNames", "cleanup must still happen")
	require.Contains(t, string(got), "9007199254740993", "large integer must survive re-serialization unchanged")
}

// ⑦ 深层遍历：GF-11 遗漏的 schema 承载位置也应继续下钻。
func TestStripDevinUnsupportedToolSchemaKeywords_DeepTraversal(t *testing.T) {
	t.Run("additionalProperties nested propertyNames removed", func(t *testing.T) {
		body := []byte(`{"tools":[{"function":{"parameters":{"type":"object","additionalProperties":{"type":"object","propertyNames":{"pattern":"^k"},"properties":{"v":{"type":"string"}}}}}}]}`)
		got := stripDevinUnsupportedToolSchemaKeywords(body)
		require.NotEqual(t, body, got, "changed must be true when a nested propertyNames is removed")
		require.NotContains(t, string(got), "propertyNames")
		require.Equal(t, "object", gjson.GetBytes(got, "tools.0.function.parameters.additionalProperties.type").String())
	})

	t.Run("$defs nested prefixItems folded", func(t *testing.T) {
		body := []byte(`{"tools":[{"function":{"parameters":{"$defs":{"row":{"prefixItems":[{"type":"object","properties":{"id":{"type":"integer"}}}]}}}}}]}`)
		got := stripDevinUnsupportedToolSchemaKeywords(body)
		require.NotEqual(t, body, got, "changed must be true when prefixItems is folded")
		require.NotContains(t, string(got), "prefixItems")
		require.Equal(t, "object", gjson.GetBytes(got, "tools.0.function.parameters.$defs.row.items.type").String())
	})
}

// ⑧ 数据字段不被误改：enum 中的字符串/对象即使长得像关键字也不得被当成 schema 下钻清理。
func TestStripDevinUnsupportedToolSchemaKeywords_DataFieldsUntouched(t *testing.T) {
	t.Run("enum string", func(t *testing.T) {
		body := []byte(`{"tools":[{"function":{"parameters":{"type":"object","properties":{"a":{"type":"string","enum":["propertyNames","prefixItems"]}}}}}]}`)
		got := stripDevinUnsupportedToolSchemaKeywords(body)
		require.Equal(t, body, got, "no real dirty keys -> byte-identical")
		require.Equal(t, "propertyNames", gjson.GetBytes(got, "tools.0.function.parameters.properties.a.enum.0").String())
	})

	t.Run("enum object", func(t *testing.T) {
		body := []byte(`{"tools":[{"function":{"parameters":{"type":"object","properties":{"a":{"enum":[{"propertyNames":{"pattern":"^data"}}]}}}}}]}`)
		got := stripDevinUnsupportedToolSchemaKeywords(body)
		require.Equal(t, body, got, "enum data objects must not be treated as schema nodes")
	})
}

// requireDevinLegalToolName 校验工具名符合 Devin 可接受的形状。
func requireDevinLegalToolName(t *testing.T, name string) {
	t.Helper()
	require.NotEmpty(t, strings.TrimSpace(name), "tool name must be non-empty")
	for _, r := range name {
		legal := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' || r == '-'
		require.True(t, legal, "illegal rune %q in tool name %q", r, name)
	}
}

// ① x_search（无 function 字段）转成合法 function，而不是被丢弃。
func TestNormalizeDevinTools_XSearchConverted(t *testing.T) {
	body := []byte(`{"model":"gpt","tools":[{"type":"x_search"}],"messages":[]}`)
	got, err := normalizeDevinTools(body)
	require.NoError(t, err)
	require.True(t, gjson.ValidBytes(got))
	require.Equal(t, "function", gjson.GetBytes(got, "tools.0.type").String())
	require.Equal(t, "x_search", gjson.GetBytes(got, "tools.0.function.name").String())
	require.Equal(t, "object", gjson.GetBytes(got, "tools.0.function.parameters.type").String())
	for _, tool := range gjson.GetBytes(got, "tools").Array() {
		requireDevinLegalToolName(t, tool.Get("function.name").String())
	}
}

// ② 空名 / 全空白名 function 工具：补合法占位名，schema 与 description 保留。
func TestNormalizeDevinTools_EmptyAndWhitespaceName(t *testing.T) {
	body := []byte(`{"tools":[
		{"type":"function","function":{"name":"","description":"d1","parameters":{"type":"object","properties":{"a":{"type":"integer"}}}}},
		{"type":"function","function":{"name":"  \t ","description":"d2","parameters":{"type":"object","propertyNames":{"pattern":"^x"}}}}
	]}`)
	got, err := normalizeDevinTools(body)
	require.NoError(t, err)
	require.True(t, gjson.ValidBytes(got))

	require.Equal(t, "function", gjson.GetBytes(got, "tools.0.function.name").String())
	require.Equal(t, "d1", gjson.GetBytes(got, "tools.0.function.description").String())
	require.Equal(t, "integer", gjson.GetBytes(got, "tools.0.function.parameters.properties.a.type").String())

	name1 := gjson.GetBytes(got, "tools.1.function.name").String()
	requireDevinLegalToolName(t, name1)
	require.NotEqual(t, "function", name1, "generated names must be unique")
	require.Equal(t, "d2", gjson.GetBytes(got, "tools.1.function.description").String())
	require.NotContains(t, string(got), "propertyNames", "kept schema must still be cleaned")
}

// ③ 非对象工具项（字符串 / 数字 / null）转成合法 function 占位。
func TestNormalizeDevinTools_NonObjectToolItems(t *testing.T) {
	body := []byte(`{"tools":["do_thing",42,null,{"type":"function","function":{"name":"ok"}}]}`)
	got, err := normalizeDevinTools(body)
	require.NoError(t, err)
	require.True(t, gjson.ValidBytes(got))

	tools := gjson.GetBytes(got, "tools").Array()
	require.Len(t, tools, 4)
	require.Equal(t, "unnamed_tool_0", tools[0].Get("function.name").String())
	require.Equal(t, "unnamed_tool_1", tools[1].Get("function.name").String())
	require.Equal(t, "unnamed_tool_2", tools[2].Get("function.name").String())
	require.Equal(t, "ok", tools[3].Get("function.name").String(), "already-valid tool name must survive")
	for _, tool := range tools {
		require.Equal(t, "function", tool.Get("type").String())
		requireDevinLegalToolName(t, tool.Get("function.name").String())
	}
}

// ④ 混合批次：合法工具字节形态不变、字段完整；非法工具被转换且无重名。
func TestNormalizeDevinTools_MixedKeepsValidToolBytes(t *testing.T) {
	body := []byte(`{"model":"gpt","tools":[
		{"type":"function","function":{"name":"get_weather","description":"look up weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}},
		{"type":"x_search"},
		{"type":"function","function":{"name":"","description":"legacy","parameters":{"type":"object","propertyNames":{"pattern":"^x"}}}}
	],"messages":[]}`)
	got, err := normalizeDevinTools(body)
	require.NoError(t, err)
	require.True(t, gjson.ValidBytes(got))

	require.Equal(t, gjson.GetBytes(body, "tools.0").Raw, gjson.GetBytes(got, "tools.0").Raw,
		"valid tool must stay byte-identical even when siblings are converted")
	require.Equal(t, "string", gjson.GetBytes(got, "tools.0.function.parameters.properties.city.type").String())
	require.Equal(t, "city", gjson.GetBytes(got, "tools.0.function.parameters.required.0").String())
	require.NotContains(t, string(got), "propertyNames")

	tools := gjson.GetBytes(got, "tools").Array()
	seen := make(map[string]bool, len(tools))
	for _, tool := range tools {
		require.Equal(t, "function", tool.Get("type").String())
		name := tool.Get("function.name").String()
		requireDevinLegalToolName(t, name)
		require.False(t, seen[name], "duplicate tool name %q", name)
		seen[name] = true
	}
}

// ⑤ Codex 形态大包：几十个合法工具 + 若干非法工具 + 嵌套 $defs/propertyNames。
func TestNormalizeDevinTools_CodexLargeBody(t *testing.T) {
	const validCount = 60
	var b strings.Builder
	b.WriteString(`{"model":"gpt","tools":[`)
	for i := 0; i < validCount; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"type":"function","function":{"name":"tool_%d","description":"%s",`+
			`"parameters":{"type":"object","$defs":{"node":{"type":"object",`+
			`"properties":{"id":{"type":"integer"},"child":{"$ref":"#/$defs/node"}},`+
			`"propertyNames":{"pattern":"^[a-z]+$"}}},`+
			`"properties":{"items":{"type":"array","items":{"$ref":"#/$defs/node"}},`+
			`"limit":{"type":"integer"}}}}}`, i, strings.Repeat("d", 1800))
	}
	b.WriteString(`,{"type":"x_search"},{"type":"function","function":{"name":"   ","description":"blank","parameters":{"type":"object"}}}`)
	b.WriteString(`],"tool_result":{"value":9007199254740993},"messages":[]}`)
	body := []byte(b.String())
	require.Greater(t, len(body), 120*1024, "fixture should be a realistic large Codex body")

	got, err := normalizeDevinTools(body)
	require.NoError(t, err)
	require.True(t, gjson.ValidBytes(got))
	require.Greater(t, len(got), 100*1024, "output must not collapse in size")
	require.Contains(t, string(got), "9007199254740993", "large integer must survive")
	require.NotContains(t, string(got), "propertyNames")
	require.NotContains(t, string(got), "prefixItems")

	tools := gjson.GetBytes(got, "tools").Array()
	require.Len(t, tools, validCount+2)
	seen := make(map[string]bool, len(tools))
	for _, tool := range tools {
		name := tool.Get("function.name").String()
		requireDevinLegalToolName(t, name)
		require.False(t, seen[name], "duplicate tool name %q", name)
		seen[name] = true
	}
}

// ⑥ key 402 回归：只有干净 function 工具时整份 body 字节不变。
func TestNormalizeDevinTools_CleanBodyByteIdentical(t *testing.T) {
	body := []byte(`{"model":"gpt","tools":[{"type":"function","function":{"name":"get_weather","description":"d","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}},{"type":"function","function":{"name":"search","parameters":{"type":"object"}}}],"messages":[]}`)
	got, err := normalizeDevinTools(body)
	require.NoError(t, err)
	require.Equal(t, body, got)
}
