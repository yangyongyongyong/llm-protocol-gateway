package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

// Claude 的 stop_sequences 走到 Responses 上游时不能丢：上游看不见停止序列，
// 网关要在回包时按客户端序列本地匹配、报 stop_sequence，并且只有 turn 正常
// 结束时才改写状态 —— 被截断（incomplete）的响应不能被说成 completed。
func TestClaudeStopSequencesMatchOnResponsesUpstream(t *testing.T) {
	cutOff := []byte(`{"id":"msg_1","model":"gpt-5","stop_reason":"max_tokens",` +
		`"content":[{"type":"text","text":"partial END"}],` +
		`"usage":{"input_tokens":5,"output_tokens":7}}`)
	body, _, err := claudeToResponsesResponseDirect(cutOff, "gpt-5", nil, "END")
	if err != nil {
		t.Fatalf("claudeToResponsesResponseDirect: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if payload["status"] != "incomplete" {
		t.Fatalf("truncated turn reported status %#v, want incomplete", payload["status"])
	}
	if details, _ := payload["incomplete_details"].(map[string]any); details["reason"] != "max_output_tokens" {
		t.Fatalf("incomplete_details = %#v, want max_output_tokens", payload["incomplete_details"])
	}

	ended := []byte(`{"id":"msg_2","model":"gpt-5","stop_reason":"end_turn",` +
		`"content":[{"type":"text","text":"answer END"}],` +
		`"usage":{"input_tokens":5,"output_tokens":7}}`)
	body, _, err = claudeToResponsesResponseDirect(ended, "gpt-5", nil, "END")
	if err != nil {
		t.Fatalf("claudeToResponsesResponseDirect: %v", err)
	}
	payload = map[string]any{}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if payload["status"] != "completed" || payload["stop_sequence"] != "END" {
		t.Fatalf("completed turn = status %#v / stop_sequence %#v, want completed / END",
			payload["status"], payload["stop_sequence"])
	}

	// 没有停在任何序列上的正常结束：不该凭空报 stop_sequence。
	if body, _, err = claudeToResponsesResponseDirect(ended, "gpt-5", nil, "STOP"); err != nil {
		t.Fatalf("claudeToResponsesResponseDirect: %v", err)
	}
	payload = map[string]any{}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, exists := payload["stop_sequence"]; exists {
		t.Fatalf("unmatched sequence still reported: %#v", payload["stop_sequence"])
	}
}

// Claude 客户端 + Responses 上游的非流式链路：上游返回 Responses 正文，
// 客户端必须拿到 Claude 正文；客户的 stop_sequences 由网关本地回填。
func TestResponsesToClaudeProxyHonoursClientStopSequences(t *testing.T) {
	var sent []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","status":"completed",` +
			`"model":"gpt-5","output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed",` +
			`"content":[{"type":"output_text","text":"answer END"}]}],` +
			`"usage":{"input_tokens":5,"output_tokens":7,"total_tokens":12}}`))
	}))
	defer upstream.Close()

	provider := domain.Provider{
		ID: "p_resp", Name: "resp", Protocol: domain.ProtocolOpenAIResponses,
		BaseURL: upstream.URL, APIKeySource: "literal:test-secret",
	}
	server := NewServer(NewRouter(domain.GatewayState{Providers: []domain.Provider{provider}}), monitor.NewStore())

	claudeReq := map[string]any{
		"model":          "claude-sonnet-4-5",
		"max_tokens":     64,
		"stop_sequences": []any{"END"},
		"messages":       []any{map[string]any{"role": "user", "content": "hi"}},
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	status, _, body, err := server.proxyResponsesToClaudeMessages(rec, req, provider, "gpt-5", claudeReq, false)
	if err != nil {
		t.Fatalf("proxyResponsesToClaudeMessages: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("status %d, want 200 (%s)", status, body)
	}
	var upstreamReq map[string]any
	if err := json.Unmarshal(sent, &upstreamReq); err != nil {
		t.Fatalf("upstream body: %v (%s)", err, sent)
	}
	if stop, exists := upstreamReq["stop"]; exists {
		t.Fatalf("upstream Responses body carried stop: %#v", stop)
	}
	var answer map[string]any
	if err := json.Unmarshal(body, &answer); err != nil {
		t.Fatalf("answer body: %v (%s)", err, body)
	}
	if answer["type"] != "message" {
		t.Fatalf("client must receive a Claude-shaped body, got %s", body)
	}
	content, _ := answer["content"].([]any)
	if !strings.Contains(claudeBlocksVisibleText(content), "answer") {
		t.Fatalf("answer content lost: %s", body)
	}
	if answer["stop_reason"] != "stop_sequence" || answer["stop_sequence"] != "END" {
		t.Fatalf("answer stop_reason/stop_sequence = %#v / %#v, want stop_sequence / END",
			answer["stop_reason"], answer["stop_sequence"])
	}
}

// SubQ 的内容过滤返回 200 + status:"failed" + error:null：Claude 客户端必须
// 收到 Claude 形状的错误体，并带上 incomplete_details.reason，而不是一个
// Responses 形状的 "upstream request failed" 占位符。
func TestResponsesFailedBodyReachesClaudeClientAsClaudeError(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","status":"failed","error":null,` +
			`"incomplete_details":{"reason":"content_filter"},"output":[]}`))
	}))
	defer upstream.Close()

	provider := domain.Provider{
		ID: "p_resp", Name: "resp", Protocol: domain.ProtocolOpenAIResponses,
		BaseURL: upstream.URL, APIKeySource: "literal:test-secret",
	}
	server := NewServer(NewRouter(domain.GatewayState{Providers: []domain.Provider{provider}}), monitor.NewStore())
	claudeReq := map[string]any{
		"model":      "claude-sonnet-4-5",
		"max_tokens": 64,
		"messages":   []any{map[string]any{"role": "user", "content": "hi"}},
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	_, _, body, _ := server.proxyResponsesToClaudeMessages(rec, req, provider, "gpt-5", claudeReq, false)

	var answer map[string]any
	if err := json.Unmarshal(body, &answer); err != nil {
		t.Fatalf("answer body: %v (%s)", err, body)
	}
	if answer["type"] != "error" {
		t.Fatalf("client must receive a Claude error body, got %s", body)
	}
	errObj, _ := answer["error"].(map[string]any)
	msg := stringValue(errObj["message"])
	if !strings.Contains(msg, "content_filter") {
		t.Fatalf("error message = %q, want content_filter", msg)
	}
}
