package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

func newPeerOverrideTestServer(t *testing.T, chatUpstream, respUpstream *httptest.Server) (*Server, string, string) {
	t.Helper()
	server := newPeerTestServer(t,
		domain.Provider{
			ID: "p-chat", Name: "Chat Provider", Protocol: domain.ProtocolOpenAIChat,
			AuthType: domain.AuthTypeAPIKey, APIKeySource: "literal:sk-chat",
			BaseURL: chatUpstream.URL,
			Models: []domain.Model{
				{ID: "chat-default", ProviderID: "p-chat", Protocol: domain.ProtocolOpenAIChat, InMenu: true},
				{ID: "deepseek-v4.1-flash", ProviderID: "p-chat", Protocol: domain.ProtocolOpenAIChat, InMenu: true},
			},
		},
		domain.Provider{
			ID: "p-resp", Name: "Responses Provider", Protocol: domain.ProtocolOpenAIResponses,
			AuthType: domain.AuthTypeAPIKey, APIKeySource: "literal:sk-resp",
			BaseURL: respUpstream.URL,
			Models: []domain.Model{
				{ID: "gemini-4-hydrogen", ProviderID: "p-resp", Protocol: domain.ProtocolOpenAIResponses, InMenu: true},
			},
		},
		domain.Provider{
			ID: "p-ungranted", Name: "Ungranted", Protocol: domain.ProtocolOpenAIChat,
			AuthType: domain.AuthTypeAPIKey, APIKeySource: "literal:sk-ungranted",
			BaseURL: chatUpstream.URL,
			Models:  []domain.Model{{ID: "m-x", ProviderID: "p-ungranted", Protocol: domain.ProtocolOpenAIChat, InMenu: true}},
		},
	)
	server.router.SetPeerRegistrationAllowCIDRs("127.0.0.1/32")
	_, reg := peerRegister(t, server, peerRegisterPayload(map[string]any{
		"requestedProviderIds": []string{"p-chat", "p-resp"},
	}))
	return server, reg.UserID, reg.Token
}

func peerForwardWithProtocol(t *testing.T, server *Server, token, providerID string, protocol domain.Protocol, payload map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"providerId": providerID,
		"protocol":   string(protocol),
		"payload":    payload,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, peerEndpointPrefix+"chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "127.0.0.1:41000"
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	return rec
}

// TestPeerOverrideValidation 验证下游请求覆盖校验规则：
//  1. Provider 与 Model 必须组合选择（单选其一必须 400）；
//  2. 未授权或不存在的 Provider 必须 400；
//  3. 思考深度可选（空=透传），支持仅覆盖思考深度或与 Provider+Model 一起覆盖；
//  4. 保存结果正确落库并在 GET /__peers 返回。
func TestPeerOverrideValidation(t *testing.T) {
	noop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer noop.Close()
	server, peerUserID, _ := newPeerOverrideTestServer(t, noop, noop)

	callOverride := func(body any) *httptest.ResponseRecorder {
		return adminCall(t, server.handleSetPeerOverride, http.MethodPatch, "/__peers/"+peerUserID+"/override", body, map[string]string{"id": peerUserID})
	}

	// 只传 providerId 不传 model -> 400
	if rec := callOverride(map[string]any{"providerId": "p-chat", "model": ""}); rec.Code != http.StatusBadRequest {
		t.Fatalf("provider without model status=%d body=%s", rec.Code, rec.Body.String())
	}
	// 只传 model 不传 providerId -> 400
	if rec := callOverride(map[string]any{"providerId": "", "model": "deepseek-v4.1-flash"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("model without provider status=%d body=%s", rec.Code, rec.Body.String())
	}
	// 非法思考深度 -> 400
	if rec := callOverride(map[string]any{"providerId": "p-chat", "model": "deepseek-v4.1-flash", "thinkingDepth": "ultra"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid thinkingDepth status=%d body=%s", rec.Code, rec.Body.String())
	}
	// 未授权给该下游的 provider -> 400
	if rec := callOverride(map[string]any{"providerId": "p-ungranted", "model": "m-x"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("ungranted provider status=%d body=%s", rec.Code, rec.Body.String())
	}
	// 仅覆盖思考深度（Provider+Model 为空透传）-> 200
	if rec := callOverride(map[string]any{"providerId": "", "model": "", "thinkingDepth": "high"}); rec.Code != http.StatusOK {
		t.Fatalf("thinking-only override status=%d body=%s", rec.Code, rec.Body.String())
	}
	// 组合覆盖 Provider + Model，思考深度留空透传 -> 200
	if rec := callOverride(map[string]any{"providerId": "p-resp", "model": "gemini-4-hydrogen", "thinkingDepth": ""}); rec.Code != http.StatusOK {
		t.Fatalf("paired override status=%d body=%s", rec.Code, rec.Body.String())
	}

	listRec := adminCall(t, server.handleListPeers, http.MethodGet, "/__peers", nil, nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list peers status=%d", listRec.Code)
	}
	var listResp struct {
		Peers []peerSummary `json:"peers"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Peers) != 1 || listResp.Peers[0].OverrideProviderID != "p-resp" || listResp.Peers[0].OverrideModel != "gemini-4-hydrogen" || listResp.Peers[0].OverrideThinkingDepth != "" {
		t.Fatalf("unexpected peer summary after override: %+v", listResp.Peers)
	}
}

// TestPeerOverrideExecution 验证下游请求覆盖在同协议、跨协议与仅覆盖思考深度下的运行时行为。
func TestPeerOverrideExecution(t *testing.T) {
	var chatSeen []map[string]any
	chatUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		chatSeen = append(chatSeen, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"deepseek-v4.1-flash","choices":[{"index":0,"message":{"role":"assistant","content":"ok-from-chat"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`)
	}))
	defer chatUpstream.Close()

	var respSeen []map[string]any
	respUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		respSeen = append(respSeen, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","status":"completed","model":"gemini-4-hydrogen","output":[{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok-from-resp"}]}],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}`)
	}))
	defer respUpstream.Close()

	server, peerUserID, token := newPeerOverrideTestServer(t, chatUpstream, respUpstream)
	setOverride := func(providerID, model, depth string) {
		rec := adminCall(t, server.handleSetPeerOverride, http.MethodPatch, "/__peers/"+peerUserID+"/override",
			map[string]any{"providerId": providerID, "model": model, "thinkingDepth": depth},
			map[string]string{"id": peerUserID})
		if rec.Code != http.StatusOK {
			t.Fatalf("setOverride(%q,%q,%q) status=%d body=%s", providerID, model, depth, rec.Code, rec.Body.String())
		}
	}

	// 1) 同协议覆盖（Provider + Model 覆盖，thinkingDepth 留空 = 透传）
	setOverride("p-resp", "gemini-4-hydrogen", "")
	rec1 := peerForwardWithProtocol(t, server, token, "p-chat", domain.ProtocolOpenAIResponses, map[string]any{
		"model":     "gpt-5",
		"stream":    false,
		"input":     "hello",
		"reasoning": map[string]any{"effort": "low"},
	})
	if rec1.Code != http.StatusOK || len(respSeen) != 1 {
		t.Fatalf("same-protocol override failed: code=%d respSeen=%d body=%s", rec1.Code, len(respSeen), rec1.Body.String())
	}
	if respSeen[0]["model"] != "gemini-4-hydrogen" {
		t.Fatalf("model not overridden: %v", respSeen[0]["model"])
	}
	if eff, _ := respSeen[0]["reasoning"].(map[string]any); eff["effort"] != "low" {
		t.Fatalf("empty thinkingDepth should passthrough effort=low, got %v", respSeen[0]["reasoning"])
	}

	// 2) 跨协议覆盖：下游发 Responses 请求，上游强行切到仅支持 openai_chat 的 p-chat + deepseek-v4.1-flash + high
	setOverride("p-chat", "deepseek-v4.1-flash", "high")
	rec2 := peerForwardWithProtocol(t, server, token, "p-resp", domain.ProtocolOpenAIResponses, map[string]any{
		"model":     "gemini-4-hydrogen",
		"stream":    false,
		"input":     "hello convert",
		"reasoning": map[string]any{"effort": "low"},
	})
	if rec2.Code != http.StatusOK || len(chatSeen) != 1 {
		t.Fatalf("cross-protocol override failed: code=%d chatSeen=%d body=%s", rec2.Code, len(chatSeen), rec2.Body.String())
	}
	if chatSeen[0]["model"] != "deepseek-v4.1-flash" || chatSeen[0]["reasoning_effort"] != "high" {
		t.Fatalf("cross-protocol upstream body mismatch: %+v", chatSeen[0])
	}
	if !strings.Contains(rec2.Body.String(), "ok-from-chat") {
		t.Fatalf("converted responses body missing text: %s", rec2.Body.String())
	}

	// 3) 仅覆盖思考深度（Provider + Model 恢复空透传，thinkingDepth=xhigh）
	setOverride("", "", "xhigh")
	rec3 := peerForwardWithProtocol(t, server, token, "p-chat", domain.ProtocolOpenAIChat, map[string]any{
		"model":            "chat-default",
		"stream":           false,
		"messages":         []any{map[string]any{"role": "user", "content": "hi"}},
		"reasoning_effort": "low",
	})
	if rec3.Code != http.StatusOK || len(chatSeen) != 2 {
		t.Fatalf("thinking-only override failed: code=%d chatSeen=%d body=%s", rec3.Code, len(chatSeen), rec3.Body.String())
	}
	if chatSeen[1]["model"] != "chat-default" || chatSeen[1]["reasoning_effort"] != "xhigh" {
		t.Fatalf("thinking-only upstream body mismatch: %+v", chatSeen[1])
	}

	// 日志应记录模型改写链路（gpt-5 -> gemini-4-hydrogen 等）
	logs := server.logs.Query(monitor.RequestLogQuery{Page: 1, PageSize: 20, Status: "all"})
	if len(logs.Items) < 3 {
		t.Fatalf("expected >= 3 logs, got %d", len(logs.Items))
	}

	// 4) 收回对应 Provider 授权后，即使设过覆盖也绝不越权放行
	setOverride("p-resp", "gemini-4-hydrogen", "")
	revokeRec := adminCall(t, server.handleSetPeerGrants, http.MethodPatch, "/__peers/"+peerUserID+"/grants",
		map[string]any{"grantMode": "selected", "providerIds": []string{"p-chat"}},
		map[string]string{"id": peerUserID})
	if revokeRec.Code != http.StatusOK {
		t.Fatalf("revoke failed: %d", revokeRec.Code)
	}
	rec4 := peerForwardWithProtocol(t, server, token, "p-chat", domain.ProtocolOpenAIResponses, map[string]any{
		"model": "gpt-5", "stream": false, "input": "should fail",
	})
	if rec4.Code != http.StatusForbidden {
		t.Fatalf("revoked override provider must be rejected with 403, got %d (%s)", rec4.Code, rec4.Body.String())
	}
}
