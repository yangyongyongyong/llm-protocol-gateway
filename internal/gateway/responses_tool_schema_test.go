package gateway

import (
	"encoding/json"
	"testing"
)

// 验证 Responses 直通前的工具 schema 递归补齐，覆盖 flat 与 Chat nested 两种形状。
func TestNormalizeResponsesToolSchemasForUpstream(t *testing.T) {
	body := []byte(`{
		"model":"muse-ember-1.1-free",
		"input":[{"type":"message","role":"user","content":"hi"}],
		"tools":[
			{"type":"function","name":"shell","parameters":{"type":"object","properties":{"opts":{"type":"object","properties":{"cwd":{"type":"string"}}}}}},
			{"type":"function","function":{"name":"read","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}
		]
	}`)
	out := normalizeResponsesToolSchemasForUpstream(body)
	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("normalized body is not JSON: %v", err)
	}
	tools := payload["tools"].([]any)
	flat := tools[0].(map[string]any)["parameters"].(map[string]any)
	if flat["additionalProperties"] != false {
		t.Fatalf("flat tool root not closed: %#v", flat)
	}
	opts := flat["properties"].(map[string]any)["opts"].(map[string]any)
	if opts["additionalProperties"] != false {
		t.Fatalf("flat tool nested object not closed: %#v", opts)
	}
	if _, hasRequired := flat["required"]; hasRequired {
		t.Fatalf("non-strict schema must not gain required: %#v", flat)
	}
	if _, hasRequired := opts["required"]; hasRequired {
		t.Fatalf("nested non-strict schema must not gain required: %#v", opts)
	}
	nested := tools[1].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)
	if nested["additionalProperties"] != false {
		t.Fatalf("nested tool not closed: %#v", nested)
	}
	// 已是字符串的 input 和普通字段不应被改动。
	if payload["input"] == nil || payload["model"] != "muse-ember-1.1-free" {
		t.Fatalf("unrelated fields changed: %#v", payload)
	}
}

// 非 function/custom 工具不能误加 schema 字段，否则可能破坏 provider 内置工具。
func TestNormalizeResponsesToolSchemasLeavesBuiltinsAlone(t *testing.T) {
	body := []byte(`{"tools":[{"type":"web_search"}],"input":"hi"}`)
	out := normalizeResponsesToolSchemasForUpstream(body)
	if string(out) != string(body) {
		t.Fatalf("builtin tool body changed: %s", out)
	}
}
