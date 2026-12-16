package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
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

// The Responses passthrough must leave the client's tool schema alone unless
// the provider explicitly opts into the repair capability.
func TestResponsesToolSchemaPatchIsOptIn(t *testing.T) {
	t.Parallel()
	for _, enabled := range []bool{false, true} {
		enabled := enabled
		var received map[string]any
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &received)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)
		}))
		provider := domain.Provider{ID: "p1", Name: "p1", Protocol: domain.ProtocolOpenAIResponses, BaseURL: upstream.URL + "/v1", APIKeySource: "sk-test", AuthType: domain.AuthTypeAPIKey, ResponsesToolSchemaPatch: enabled}
		server := NewServer(NewRouter(domain.GatewayState{}), monitor.NewStore())
		body := []byte(`{"model":"m","stream":false,"input":[{"type":"message","role":"user","content":"hi"}],"tools":[{"type":"function","name":"shell","parameters":{"type":"object","properties":{"opts":{"type":"object","properties":{"cwd":{"type":"string"}}}}}}]}`)
		request := httptest.NewRequest(http.MethodPost, "http://gateway.local/openai/v1/responses", bytes.NewReader(body))
		recorder := httptest.NewRecorder()
		if _, _, _, err := server.proxyOpenAIResponses(recorder, request, provider, "m", body, true); err != nil {
			upstream.Close()
			t.Fatalf("enabled=%v: %v", enabled, err)
		}
		tools, _ := received["tools"].([]any)
		schema, _ := tools[0].(map[string]any)["parameters"].(map[string]any)
		_, patched := schema["additionalProperties"]
		if patched != enabled {
			upstream.Close()
			t.Fatalf("enabled=%v: additionalProperties present=%v", enabled, patched)
		}
		upstream.Close()
	}
}
