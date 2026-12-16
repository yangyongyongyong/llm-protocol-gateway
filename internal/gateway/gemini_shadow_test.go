package gateway

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// useIsolatedGeminiShadow 把包级 shadow 替换成独立实例，并在测试结束恢复。
func useIsolatedGeminiShadow(t *testing.T) *geminiShadowStore {
	t.Helper()
	old := geminiShadows
	store := newGeminiShadowStore()
	geminiShadows = store
	t.Cleanup(func() {
		geminiShadows = old
	})
	return store
}

func TestGeminiShadowScopesSignaturesByProviderAndSession(t *testing.T) {
	store := useIsolatedGeminiShadow(t)
	scopeA := geminiShadowScope{ProviderID: "pod", SessionID: "session-a"}
	scopeB := geminiShadowScope{ProviderID: "other", SessionID: "session-a"}
	scopeC := geminiShadowScope{ProviderID: "pod", SessionID: "session-b"}
	store.recordCall(scopeA, geminiShadowCall{
		CallID: "call_1", Name: "exec_command", Arguments: `{"cmd":"pwd"}`, Signature: "sig-a",
	})

	if got := store.lookupSignature(scopeA, "call_1", "exec_command"); got != "sig-a" {
		t.Fatalf("same scope signature = %q, want sig-a", got)
	}
	if got := store.lookupSignature(scopeB, "call_1", "exec_command"); got != "" {
		t.Fatalf("provider leaked signature: %q", got)
	}
	if got := store.lookupSignature(scopeC, "call_1", "exec_command"); got != "" {
		t.Fatalf("session leaked signature: %q", got)
	}
	if got := store.lookupSignature(scopeA, "call_1", "other_tool"); got != "" {
		t.Fatalf("different tool name reused signature: %q", got)
	}
}

func TestGeminiShadowRequiresCompleteProviderSessionScope(t *testing.T) {
	store := useIsolatedGeminiShadow(t)
	incomplete := geminiShadowScope{ProviderID: "pod"}
	store.recordCall(incomplete, geminiShadowCall{
		CallID: "call_1", Name: "exec_command", Arguments: `{"cmd":"pwd"}`, Signature: "sig-incomplete",
	})
	if _, ok := store.lookupCall(incomplete, "call_1"); ok {
		t.Fatal("缺少 session 时不应落入 provider 级共享 shadow")
	}
}

func TestGeminiShadowPreservesRealCallIDAndSignatureAcrossTurn(t *testing.T) {
	store := useIsolatedGeminiShadow(t)
	scope := geminiShadowScope{ProviderID: "pod", SessionID: "turn-session"}
	response := map[string]any{
		"responseId": "resp-real-1",
		"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{
			map[string]any{
				"functionCall": map[string]any{
					"id": "call_real_1", "name": "exec_command", "args": map[string]any{"cmd": "pwd"},
				},
				"thoughtSignature": "sig-real-1",
			},
		}}}},
	}
	chat, _, err := geminiResponseMapToChatWithScope(response, "gemini-4-hydrogen", scope)
	if err != nil {
		t.Fatalf("gemini response: %v", err)
	}
	choices := chat["choices"].([]any)
	message := choices[0].(map[string]any)["message"].(map[string]any)
	call := message["tool_calls"].([]any)[0].(map[string]any)
	if got := call["id"]; got != "call_real_1" {
		t.Fatalf("tool call id = %#v, want real call_real_1", got)
	}
	if got := store.lookupSignature(scope, "call_real_1", "exec_command"); got != "sig-real-1" {
		t.Fatalf("stored signature = %q, want sig-real-1", got)
	}

	chatReq := map[string]any{
		"model": "gemini-4-hydrogen",
		"messages": []any{
			map[string]any{"role": "user", "content": "run pwd"},
			map[string]any{
				"role": "assistant", "content": nil,
				"tool_calls": []any{map[string]any{
					"id": "call_real_1", "type": "function",
					"function": map[string]any{"name": "exec_command", "arguments": `{"cmd":"pwd"}`},
				}},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_real_1", "content": "/tmp"},
		},
	}
	geminiReq, err := openAIChatToGeminiRequestWithScope(chatReq, "gemini-4-hydrogen", scope)
	if err != nil {
		t.Fatalf("chat to gemini: %v", err)
	}
	contents := geminiReq["contents"].([]any)
	callPart := contents[1].(map[string]any)["parts"].([]any)[0].(map[string]any)
	if got := callPart["thoughtSignature"]; got != "sig-real-1" {
		t.Fatalf("replayed signature = %#v, want sig-real-1", got)
	}
	resultPart := contents[2].(map[string]any)["parts"].([]any)[0].(map[string]any)
	responseObj := resultPart["functionResponse"].(map[string]any)
	if got := responseObj["id"]; got != "call_real_1" {
		t.Fatalf("functionResponse id = %#v, want call_real_1", got)
	}
	if got := responseObj["name"]; got != "exec_command" {
		t.Fatalf("functionResponse name = %#v, want exec_command", got)
	}
}

func TestGeminiShadowDoesNotReplayAnotherSessionsSignature(t *testing.T) {
	store := useIsolatedGeminiShadow(t)
	scopeA := geminiShadowScope{ProviderID: "pod", SessionID: "session-a"}
	scopeB := geminiShadowScope{ProviderID: "pod", SessionID: "session-b"}
	store.recordCall(scopeA, geminiShadowCall{
		CallID: "call_shared", Name: "exec_command", Arguments: `{"cmd":"pwd"}`, Signature: "sig-a",
	})
	chatReq := map[string]any{
		"model": "gemini-4-hydrogen",
		"messages": []any{
			map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
				"id": "call_shared", "type": "function",
				"function": map[string]any{"name": "exec_command", "arguments": `{"cmd":"pwd"}`},
			}}},
		},
	}
	geminiReq, err := openAIChatToGeminiRequestWithScope(chatReq, "gemini-4-hydrogen", scopeB)
	if err != nil {
		t.Fatalf("chat to gemini: %v", err)
	}
	part := geminiReq["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)
	if _, exists := part["thoughtSignature"]; exists {
		t.Fatalf("session B replayed session A signature: %#v", part)
	}
}

func TestGeminiShadowEnrichesOrphanFunctionCallOutput(t *testing.T) {
	store := useIsolatedGeminiShadow(t)
	scope := geminiShadowScope{ProviderID: "pod", SessionID: "orphan-session"}
	store.recordCall(scope, geminiShadowCall{
		CallID: "call_orphan", Name: "exec_command", Arguments: `{"cmd":"pwd"}`, Signature: "sig-orphan",
	})
	req := map[string]any{"input": []any{
		map[string]any{"type": "message", "role": "user", "content": "run"},
		map[string]any{"type": "function_call_output", "call_id": "call_orphan", "output": "/tmp"},
	}}
	if inserted := store.enrichResponsesInput(scope, req); inserted != 1 {
		t.Fatalf("inserted = %d, want 1", inserted)
	}
	input := req["input"].([]any)
	if len(input) != 3 {
		t.Fatalf("input len = %d, want 3: %#v", len(input), input)
	}
	call := input[1].(map[string]any)
	want := map[string]any{
		"type": "function_call", "call_id": "call_orphan", "name": "exec_command",
		"arguments": `{"cmd":"pwd"}`, "status": "completed",
	}
	if !reflect.DeepEqual(call, want) {
		t.Fatalf("restored function_call = %#v, want %#v", call, want)
	}
}

func TestGeminiShadowDoesNotDuplicateExistingFunctionCall(t *testing.T) {
	store := useIsolatedGeminiShadow(t)
	scope := geminiShadowScope{ProviderID: "pod", SessionID: "existing-session"}
	store.recordCall(scope, geminiShadowCall{
		CallID: "call_1", Name: "exec_command", Arguments: `{"cmd":"pwd"}`, Signature: "sig",
	})
	req := map[string]any{"input": []any{
		map[string]any{"type": "function_call", "call_id": "call_1", "name": "exec_command", "arguments": `{"cmd":"pwd"}`},
		map[string]any{"type": "function_call_output", "call_id": "call_1", "output": "/tmp"},
	}}
	if inserted := store.enrichResponsesInput(scope, req); inserted != 0 {
		t.Fatalf("inserted = %d, want 0", inserted)
	}
	if got := len(req["input"].([]any)); got != 2 {
		t.Fatalf("input len = %d, want 2", got)
	}
}

func TestGeminiShadowRestoresParallelCallsAsOneGroup(t *testing.T) {
	store := useIsolatedGeminiShadow(t)
	scope := geminiShadowScope{ProviderID: "pod", SessionID: "parallel-session"}
	store.recordCall(scope, geminiShadowCall{
		CallID: "call_a", Name: "exec_command", Arguments: `{"cmd":"pwd"}`, Signature: "sig-a",
	})
	store.recordCall(scope, geminiShadowCall{
		CallID: "call_b", Name: "exec_command", Arguments: `{"cmd":"ls"}`, Signature: "sig-b",
	})
	req := map[string]any{"input": []any{
		map[string]any{"type": "message", "role": "user", "content": "run both"},
		map[string]any{"type": "function_call_output", "call_id": "call_a", "output": "/tmp"},
		map[string]any{"type": "function_call_output", "call_id": "call_b", "output": "README.md"},
	}}
	if inserted := store.enrichResponsesInput(scope, req); inserted != 2 {
		t.Fatalf("inserted = %d, want 2", inserted)
	}
	input := req["input"].([]any)
	wantTypes := []string{"message", "function_call", "function_call", "function_call_output", "function_call_output"}
	if len(input) != len(wantTypes) {
		t.Fatalf("input len = %d, want %d: %#v", len(input), len(wantTypes), input)
	}
	for index, want := range wantTypes {
		if got := stringValue(input[index].(map[string]any)["type"]); got != want {
			t.Fatalf("input[%d].type = %q, want %q: %#v", index, got, want, input)
		}
	}
	if got := stringValue(input[1].(map[string]any)["call_id"]); got != "call_a" {
		t.Fatalf("first restored call = %q, want call_a", got)
	}
	if got := stringValue(input[2].(map[string]any)["call_id"]); got != "call_b" {
		t.Fatalf("second restored call = %q, want call_b", got)
	}
}

func TestGeminiShadowRebaseOnlyRewritesStaleCallIDs(t *testing.T) {
	store := useIsolatedGeminiShadow(t)
	scope := geminiShadowScope{ProviderID: "pod", SessionID: "rebase-session"}
	store.recordRebase(scope, []string{"call_old"})
	req := map[string]any{"contents": []any{
		map[string]any{"role": "model", "parts": []any{map[string]any{
			"functionCall":     map[string]any{"id": "call_old", "name": "exec_command", "args": map[string]any{"cmd": "pwd"}},
			"thoughtSignature": "stale-sig",
		}}},
		map[string]any{"role": "user", "parts": []any{map[string]any{
			"functionResponse": map[string]any{"id": "call_old", "name": "exec_command", "response": map[string]any{"result": "/tmp"}},
		}}},
		map[string]any{"role": "model", "parts": []any{map[string]any{
			"functionCall":     map[string]any{"id": "call_new", "name": "write_stdin", "args": map[string]any{"chars": "ls\n"}},
			"thoughtSignature": "fresh-sig",
		}}},
	}}
	if changed := store.applyRebase(scope, req); changed != 2 {
		t.Fatalf("applyRebase changed = %d, want 2", changed)
	}
	contents := req["contents"].([]any)
	oldCall := contents[0].(map[string]any)["parts"].([]any)[0].(map[string]any)
	if _, exists := oldCall["functionCall"]; exists || !strings.Contains(stringValue(oldCall["text"]), "已执行完成") {
		t.Fatalf("old call was not rebased: %#v", oldCall)
	}
	if _, exists := oldCall["thoughtSignature"]; exists {
		t.Fatalf("old call kept stale signature: %#v", oldCall)
	}
	oldResult := contents[1].(map[string]any)["parts"].([]any)[0].(map[string]any)
	if _, exists := oldResult["functionResponse"]; exists || !strings.Contains(stringValue(oldResult["text"]), "已返回") {
		t.Fatalf("old result was not rebased: %#v", oldResult)
	}
	newCall := contents[2].(map[string]any)["parts"].([]any)[0].(map[string]any)
	call := newCall["functionCall"].(map[string]any)
	if call["id"] != "call_new" || newCall["thoughtSignature"] != "fresh-sig" {
		t.Fatalf("new structured call changed during rebase: %#v", newCall)
	}
}

func TestGeminiShadowRebaseDoesNotCrossSessions(t *testing.T) {
	store := useIsolatedGeminiShadow(t)
	oldScope := geminiShadowScope{ProviderID: "pod", SessionID: "old-session"}
	otherScope := geminiShadowScope{ProviderID: "pod", SessionID: "other-session"}
	store.recordRebase(oldScope, []string{"call_shared"})
	req := map[string]any{"contents": []any{map[string]any{"role": "model", "parts": []any{
		map[string]any{"functionCall": map[string]any{"id": "call_shared", "name": "exec_command", "args": map[string]any{}}, "thoughtSignature": "sig"},
	}}}}
	if changed := store.applyRebase(otherScope, req); changed != 0 {
		t.Fatalf("other session changed = %d, want 0", changed)
	}
}

func TestGeminiShadowReplaysOpaqueRealCallIDExactly(t *testing.T) {
	useIsolatedGeminiShadow(t)
	scope := geminiShadowScope{ProviderID: "pod", SessionID: "opaque-id-session"}
	const callID = "call:real/one.2"
	response := map[string]any{
		"responseId": "resp-opaque",
		"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{
			map[string]any{
				"functionCall": map[string]any{
					"id": callID, "name": "exec_command", "args": map[string]any{"cmd": "pwd"},
				},
				"thoughtSignature": "sig-opaque",
			},
		}}}},
	}
	chat, _, err := geminiResponseMapToChatWithScope(response, "gemini-4-hydrogen", scope)
	if err != nil {
		t.Fatalf("gemini response: %v", err)
	}
	message := chat["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if got := stringValue(message["tool_calls"].([]any)[0].(map[string]any)["id"]); got != callID {
		t.Fatalf("tool call id = %q, want exact %q", got, callID)
	}

	chatReq := map[string]any{
		"messages": []any{
			map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
				"id": callID, "type": "function",
				"function": map[string]any{"name": "exec_command", "arguments": `{"cmd":"pwd"}`},
			}}},
			map[string]any{"role": "tool", "tool_call_id": callID, "content": "/tmp"},
		},
	}
	geminiReq, err := openAIChatToGeminiRequestWithScope(chatReq, "gemini-4-hydrogen", scope)
	if err != nil {
		t.Fatalf("chat to gemini: %v", err)
	}
	contents := geminiReq["contents"].([]any)
	call := contents[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionCall"].(map[string]any)
	if got := stringValue(call["id"]); got != callID {
		t.Fatalf("replayed functionCall.id = %q, want exact %q", got, callID)
	}
	responsePart := contents[1].(map[string]any)["parts"].([]any)[0].(map[string]any)
	functionResponse := responsePart["functionResponse"].(map[string]any)
	if got := stringValue(functionResponse["id"]); got != callID {
		t.Fatalf("functionResponse.id = %q, want exact %q", got, callID)
	}
}

func TestGeminiShadowPreservesCallIDWhenStreamSnapshotRepeats(t *testing.T) {
	store := useIsolatedGeminiShadow(t)
	scope := geminiShadowScope{ProviderID: "pod", SessionID: "stream-session"}
	store.recordCall(scope, geminiShadowCall{
		CallID: "call_stream_1", Name: "exec_command", Arguments: `{"cmd":"pwd"}`, Signature: "sig-stream",
	})
	store.recordCall(scope, geminiShadowCall{
		CallID: "call_stream_1", Name: "exec_command", Arguments: `{"cmd":"pwd","extra":true}`, Signature: "sig-stream",
	})
	call, ok := store.lookupCall(scope, "call_stream_1")
	if !ok {
		t.Fatal("stream call missing")
	}
	if call.Arguments != `{"cmd":"pwd","extra":true}` {
		t.Fatalf("latest stream args = %q", call.Arguments)
	}
	store.Mu.Lock()
	count := len(store.Sessions[scope].Order)
	store.Mu.Unlock()
	if count != 1 {
		t.Fatalf("duplicate snapshots created %d cache entries", count)
	}
}

func TestGeminiShadowResponseKeepsRealIDInJSON(t *testing.T) {
	body := []byte(`{"responseId":"resp-1","candidates":[{"content":{"parts":[{"functionCall":{"name":"exec_command","args":{"cmd":"pwd"},"id":"call_1"},"thoughtSignature":"sig-1"}]}}]}`)
	scope := geminiShadowScope{ProviderID: "pod", SessionID: "id-session"}
	out, _, err := geminiToOpenAIChatResponseWithScope(body, "gemini-4-hydrogen", scope)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	var chat map[string]any
	if err := json.Unmarshal(out, &chat); err != nil {
		t.Fatalf("json: %v", err)
	}
	call := chat["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	if call["id"] != "call_1" {
		t.Fatalf("id = %#v, want call_1", call["id"])
	}
}
