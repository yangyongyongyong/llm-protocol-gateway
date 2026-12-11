package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

func TestStripResponsesInputReasoningDropsReasoningItems(t *testing.T) {
	body := []byte(`{
		"model": "gpt-5.5",
		"input": [
			{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},
			{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"foreign-ciphertext"},
			{"type":"function_call","name":"shell","arguments":"{}","call_id":"c1"},
			{"type":"function_call_output","call_id":"c1","output":"ok"}
		]
	}`)
	out, changed := stripResponsesInputReasoning(body)
	if !changed {
		t.Fatal("expected changed=true (reasoning item present)")
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	input := parsed["input"].([]any)
	if len(input) != 3 {
		t.Fatalf("input len=%d want 3 (reasoning dropped): %#v", len(input), input)
	}
	for _, raw := range input {
		item := raw.(map[string]any)
		if stringValue(item["type"]) == "reasoning" {
			t.Fatalf("reasoning item survived: %#v", item)
		}
		if _, has := item["encrypted_content"]; has {
			t.Fatalf("encrypted_content survived: %#v", item)
		}
	}
	// model preserved
	if parsed["model"] != "gpt-5.5" {
		t.Fatalf("model=%v want gpt-5.5", parsed["model"])
	}
}

func TestStripResponsesInputReasoningKeepsAgentMessageEncryptedContent(t *testing.T) {
	body := []byte(`{
		"model":"gpt-5.5",
		"input":[
			{"type":"agent_message","author":"/root","recipient":"/root/a","encrypted_content":"task-ciphertext","content":[]},
			{"type":"reasoning","id":"rs_1","encrypted_content":"reason-cipher"},
			{"type":"message","role":"user","content":"hi","encrypted_content":"stray"}
		]
	}`)
	out, changed := stripResponsesInputReasoning(body)
	if !changed {
		t.Fatal("expected changed=true")
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	input := parsed["input"].([]any)
	if len(input) != 2 {
		t.Fatalf("input len=%d want 2 (reasoning dropped)", len(input))
	}
	am := input[0].(map[string]any)
	if stringValue(am["type"]) != "agent_message" {
		t.Fatalf("first item=%#v", am)
	}
	if stringValue(am["encrypted_content"]) != "task-ciphertext" {
		t.Fatalf("agent_message encrypted_content must be preserved, got %#v", am)
	}
	msg := input[1].(map[string]any)
	if _, has := msg["encrypted_content"]; has {
		t.Fatalf("stray encrypted_content on message should be stripped: %#v", msg)
	}
}

func TestStripResponsesInputReasoningStringInputIsNoop(t *testing.T) {
	body := []byte(`{"model":"gpt-5.5","input":"just a string prompt"}`)
	if _, changed := stripResponsesInputReasoning(body); changed {
		t.Fatal("string input should be a no-op")
	}
}

func TestResponsesErrorLooksLikeUnportableReasoning(t *testing.T) {
	yes := [][]byte{
		[]byte(`{"error":{"message":"Referenced reasoning item 'rs_01a2632c510e7e28852814caa321dd33' was not found or has expired."}}`),
		[]byte(`{"error":{"message":"unknown reasoning item rs_123"}}`),
		[]byte(`{"error":{"message":"reasoning item has expired"}}`),
		[]byte(`{"error":{"message":"invalid_encrypted_content"}}`),
		[]byte(`{"error":{"message":"invalid thought signature for this project; start a new conversation"}}`),
	}
	for _, body := range yes {
		if !responsesErrorLooksLikeUnportableReasoning(body) {
			t.Fatalf("expected unportable reasoning match: %s", body)
		}
	}
	no := [][]byte{
		[]byte(`{"error":{"message":"rate limit exceeded"}}`),
		[]byte(`{"error":{"message":"model not found"}}`),
		[]byte(`{"error":{"message":"additionalProperties is required"}}`),
	}
	for _, body := range no {
		if responsesErrorLooksLikeUnportableReasoning(body) {
			t.Fatalf("unexpected unportable reasoning match: %s", body)
		}
	}
}

func TestResponsesErrorLooksLikeEncryptedContent(t *testing.T) {
	yes := [][]byte{
		[]byte(`{"error":{"message":"Invalid value","code":"invalid_encrypted_content"}}`),
		[]byte(`{"error":{"message":"reasoning.encrypted_content could not be verified"}}`),
		[]byte(`{"error":{"type":"invalid_request_error","message":"ENCRYPTED_CONTENT bad"}}`),
	}
	for _, b := range yes {
		if !responsesErrorLooksLikeEncryptedContent(b) {
			t.Fatalf("expected match: %s", b)
		}
	}
	no := [][]byte{
		[]byte(`{"error":{"message":"rate limit"}}`),
		[]byte(`{"error":{"message":"model not found"}}`),
	}
	for _, b := range no {
		if responsesErrorLooksLikeEncryptedContent(b) {
			t.Fatalf("expected no match: %s", b)
		}
	}
}

// 上游以“历史 reasoning 已过期”拒绝时，网关必须去掉 reasoning 后
// 自动重试一次；重试请求不能再携带 reasoning，也不能丢用户消息。
func TestRetryResponsesWithoutReasoningOnExpiredReasoningItem(t *testing.T) {
	var calls int
	var retryBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		raw, _ := io.ReadAll(r.Body)
		retryBody = string(raw)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\"}\n\n")
	}))
	defer upstream.Close()

	server := NewServer(NewRouter(domain.GatewayState{}), monitor.NewStore())
	provider := domain.Provider{
		ID: "muse-test", Name: "muse", Protocol: domain.ProtocolOpenAIResponses,
		AuthType: domain.AuthTypeAPIKey, BaseURL: upstream.URL, APIKeySource: "literal:test-key",
	}
	body := []byte(`{"model":"muse-ember-1.1-free","input":[{"type":"reasoning","id":"rs_1","summary":[]},{"type":"message","role":"user","content":"hi"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(string(body)))
	errBody := `{"error":{"message":"Referenced reasoning item 'rs_1' was not found or has expired."}}`
	first := &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(errBody)), Header: make(http.Header)}
	got := server.retryResponsesWithoutReasoningIfNeeded(context.Background(), req, provider, upstream.URL+"/responses", body, "application/json", false, first)
	if got == nil || got.StatusCode != http.StatusOK {
		raw := ""
		if got != nil && got.Body != nil {
			b, _ := io.ReadAll(got.Body)
			raw = string(b)
		}
		t.Fatalf("retry did not succeed: status=%v calls=%d body=%s", func() any {
			if got == nil {
				return nil
			}
			return got.StatusCode
		}(), calls, raw)
	}
	defer got.Body.Close()
	if calls != 1 {
		t.Fatalf("upstream retry calls = %d, want 1", calls)
	}
	if strings.Contains(retryBody, `"reasoning"`) {
		t.Fatalf("reasoning survived the retry: %s", retryBody)
	}
	if !strings.Contains(retryBody, "hi") {
		t.Fatalf("user message lost: %s", retryBody)
	}
}

// Gemini 的 thought signature 不只在顶层 reasoning 项里，也可能嵌在内容块、
// 工具调用或 agent 消息中；整流必须递归清理，同时保留 agent 的任务正文。
func TestStripResponsesInputReasoningRemovesNestedSignatures(t *testing.T) {
	body := []byte(`{
		"input":[
			{"type":"message","role":"assistant","content":[
				{"type":"output_text","text":"answer"},
				{"type":"thought_signature","thought_signature":"sig-1"},
				{"type":"thinking","thinking":"hidden","signature":"sig-2"},
				{"type":"thought","signature":"sig-7"}
			]},
			{"type":"function_call","name":"shell","call_id":"c1","arguments":"{}","thought_signature":"sig-3","signature":"sig-8","extra":{"thoughtSignature":"sig-4"}},
			{"type":"agent_message","author":"/root","recipient":"/root/a","content":[{"type":"thought_signature","thought_signature":"sig-5"}],"encrypted_content":"task-body","thought_signature":"sig-6"}
		]
	}`)
	out, changed := stripResponsesInputReasoning(body)
	if !changed {
		t.Fatal("expected nested signatures to change the body")
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	input := parsed["input"].([]any)
	msg := input[0].(map[string]any)
	if blocks := msg["content"].([]any); len(blocks) != 1 || stringValue(blocks[0].(map[string]any)["text"]) != "answer" {
		t.Fatalf("reasoning content blocks survived: %#v", blocks)
	}
	call := input[1].(map[string]any)
	if _, has := call["thought_signature"]; has {
		t.Fatalf("call thought_signature survived: %#v", call)
	}
	if extra := call["extra"].(map[string]any); extra["thoughtSignature"] != nil {
		t.Fatalf("nested thoughtSignature survived: %#v", extra)
	}
	if _, has := call["signature"]; has {
		t.Fatalf("generic signature survived: %#v", call)
	}
	agent := input[2].(map[string]any)
	if stringValue(agent["encrypted_content"]) != "task-body" {
		t.Fatalf("agent task body must be preserved: %#v", agent)
	}
	if _, has := agent["thought_signature"]; has {
		t.Fatalf("agent thought_signature survived: %#v", agent)
	}
	if blocks := agent["content"].([]any); len(blocks) != 0 {
		t.Fatalf("agent reasoning blocks survived: %#v", blocks)
	}
}

func TestFlattenToolHistoryTurnsCallsAndOutputsIntoText(t *testing.T) {
	body := []byte(`{"model":"gemini","input":[
		{"type":"message","role":"user","content":"keep me"},
		{"type":"function_call","name":"shell","call_id":"c1","arguments":"{\"cmd\":\"pwd\"}"},
		{"type":"function_call_output","call_id":"c1","output":[{"type":"input_text","text":"/tmp"},{"type":"input_image","image_url":"data:image/png;base64,AAA"}]}
	]}`)
	out, changed := flattenResponsesToolHistory(body)
	if !changed {
		t.Fatal("expected tool history to change")
	}
	if strings.Contains(string(out), `"function_call"`) || strings.Contains(string(out), `"function_call_output"`) {
		t.Fatalf("structured tool items survived: %s", out)
	}
	text := string(out)
	for _, want := range []string{"keep me", "[tool call] shell", "call_id=c1", "cmd", "pwd", "[tool result]", "/tmp", "image output(s) omitted"} {
		if !strings.Contains(text, want) {
			t.Fatalf("flattened history missing %q: %s", want, text)
		}
	}
}

// 第一次去掉 reasoning 后如果签名仍被拒，第二次必须展平工具历史再试。
func TestRetryResponsesFlattensToolHistoryAfterSignatureRefusal(t *testing.T) {
	var calls int
	var finalBody string
	signatureErr := `{"error":{"message":"invalid thought signature for this project; start a new conversation"}}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		raw, _ := io.ReadAll(r.Body)
		if calls == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, signatureErr)
			return
		}
		finalBody = string(raw)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\"}\n\n")
	}))
	defer upstream.Close()

	server := NewServer(NewRouter(domain.GatewayState{}), monitor.NewStore())
	provider := domain.Provider{
		ID: "gemini-test", Name: "gemini", Protocol: domain.ProtocolOpenAIResponses,
		AuthType: domain.AuthTypeAPIKey, BaseURL: upstream.URL, APIKeySource: "literal:test-key",
	}
	body := []byte(`{"model":"gemini","input":[
		{"type":"reasoning","id":"rs_1","summary":[]},
		{"type":"function_call","name":"shell","call_id":"c1","arguments":"{}"},
		{"type":"function_call_output","call_id":"c1","output":"ok"},
		{"type":"message","role":"user","content":"next"}
	]}`)
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(string(body)))
	req, timing := attachRequestTiming(req, time.Now())
	first := &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(signatureErr)), Header: make(http.Header)}
	got := server.retryResponsesWithoutReasoningIfNeeded(req.Context(), req, provider, upstream.URL+"/responses", body, "application/json", false, first)
	if got == nil || got.StatusCode != http.StatusOK {
		t.Fatalf("second-stage retry did not succeed: %#v", got)
	}
	defer got.Body.Close()
	if calls != 2 {
		t.Fatalf("upstream calls = %d, want 2", calls)
	}
	if strings.Contains(finalBody, `"function_call"`) || strings.Contains(finalBody, `"function_call_output"`) {
		t.Fatalf("tool history was not flattened on the final retry: %s", finalBody)
	}
	if !strings.Contains(finalBody, "[tool call] shell") || !strings.Contains(finalBody, "[tool result]") {
		t.Fatalf("flattened tool text missing: %s", finalBody)
	}
	_, _, _, _, _, _, flags := timing.snapshot(0, 0)
	if !strings.Contains(flags, string(timingFlagReasoningStripRetry)) || !strings.Contains(flags, string(timingFlagToolHistoryFlattenRetry)) {
		t.Fatalf("retry flags missing: %q", flags)
	}
}
