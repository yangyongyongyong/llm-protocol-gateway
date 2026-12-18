package gateway

import (
	"bytes"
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

// TestPeerZeroUsageNeverEstimatesFromSummaryAndCapturesSSEError 验证：
//  1. 走真实 /__peer/chat/completions 透传时，若上游返回 HTTP 200 SSE 错误流（无 usage），
//     父网关绝不能拿 100 字节左右的 peer 摘要估算成 29 token 并计费，且必须提取错误摘要；
//  2. 正常无 error 的 2xx 零 usage 对端日志同样不得从摘要估算 token。
func TestPeerZeroUsageNeverEstimatesFromSummaryAndCapturesSSEError(t *testing.T) {
	sseFailedUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\"}}\n\n")
		_, _ = io.WriteString(w, "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"context_length_exceeded\",\"message\":\"too long\"}}}\n\n")
	}))
	defer sseFailedUpstream.Close()

	server := newPeerTestServer(t,
		domain.Provider{
			ID: "p-resp", Name: "Resp", Protocol: domain.ProtocolOpenAIResponses,
			AuthType: domain.AuthTypeAPIKey, APIKeySource: "literal:sk-resp",
			BaseURL: sseFailedUpstream.URL,
			Models:  []domain.Model{{ID: "gemini-4-hydrogen", ProviderID: "p-resp", Protocol: domain.ProtocolOpenAIResponses, InMenu: true}},
		},
	)
	server.router.SetPeerRegistrationAllowCIDRs("127.0.0.1/32")
	_, reg := peerRegister(t, server, peerRegisterPayload(map[string]any{
		"requestedProviderIds": []string{"p-resp"},
	}))

	rec := peerForwardWithProtocol(t, server, reg.Token, "p-resp", domain.ProtocolOpenAIResponses, map[string]any{
		"model":  "gemini-4-hydrogen",
		"stream": true,
		"input":  "big context payload",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 SSE passthrough, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 再测一条无 error 的 2xx 零 usage 对端日志，同样不得拿 summary 估成 29 token
	user, err := server.userStore.UserByID(reg.UserID)
	if err != nil {
		t.Fatal(err)
	}
	apiKey, ok := server.router.APIKeyByToken(reg.Token)
	if !ok {
		t.Fatal("peer api key missing")
	}
	req := httptest.NewRequest(http.MethodPost, peerEndpointPrefix+"chat/completions", nil)
	server.recordPeerRequestLog(req, time.Now(), peerAccount{User: user, Key: apiKey},
		domain.Provider{ID: "p-resp", Protocol: domain.ProtocolOpenAIResponses},
		"gemini-4-hydrogen", http.StatusOK, TokenUsage{}, []byte(`{"input":"big"}`), nil)

	items := server.logs.List(10)
	if len(items) != 2 {
		t.Fatalf("expected 2 log items, got %d", len(items))
	}
	foundErr := false
	for _, item := range items {
		if item.InputTokens != 0 || item.OutputTokens != 0 || item.CostMicros != 0 {
			t.Fatalf("peer log must not estimate tokens/cost from summary, got in=%d out=%d cost=%d (err=%q)",
				item.InputTokens, item.OutputTokens, item.CostMicros, item.ErrorDescription)
		}
		if strings.Contains(item.ErrorDescription, "context_length_exceeded") {
			foundErr = true
		}
	}
	if !foundErr {
		t.Fatalf("expected SSE error description in peer logs, got %+v", items)
	}
}

func TestParseModelsResponseReadsOpenCodeLimitContext(t *testing.T) {
	body := []byte(`{"object":"list","data":[{"id":"deepseek-v4.1-flash","limit":{"context":1000000,"output":384000}},{"id":"gpt-5.6-luna","limit":{"context":1050000,"input":922000,"output":128000}}]}`)
	models, err := parseModelsResponse(body, domain.Provider{ID: "opencode-go", Protocol: domain.ProtocolOpenAIChat})
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 {
		t.Fatalf("got %d models", len(models))
	}
	if models[0].ContextLength != 1000000 {
		t.Fatalf("deepseek-v4.1-flash ContextLength = %d, want 1000000", models[0].ContextLength)
	}
	if models[1].ContextLength != 1050000 {
		t.Fatalf("gpt-5.6-luna ContextLength = %d, want 1050000", models[1].ContextLength)
	}
	if models[0].MaxOutputTokens != 384000 || models[1].MaxOutputTokens != 128000 {
		t.Fatalf("parsed MaxOutputTokens = (%d, %d), want (384000, 128000)", models[0].MaxOutputTokens, models[1].MaxOutputTokens)
	}
}

// TestPeerOverrideFailureDoesNotPoisonDownstreamGateway 验证：
//  1. 413 / 502(HTTP 413) 属于单次请求体积拒绝，不累计软失败也不冷却 Provider；
//  2. 父网关配置了请求覆盖且返回 X-Gateway-Model-Overridden 时，下游收到 403/502 仍可
//     向上兼容/失败转移，但绝不会把下游本地的对端 Provider 或原始模型标为不可用。
func TestPeerOverrideFailureDoesNotPoisonDownstreamGateway(t *testing.T) {
	parent := newPeerTestServer(t,
		domain.Provider{
			ID: "up-ok", Name: "OK", Protocol: domain.ProtocolOpenAIResponses,
			AuthType: domain.AuthTypeAPIKey, APIKeySource: "literal:sk-ok",
			BaseURL: "https://example.invalid/v1",
			Models:  []domain.Model{{ID: "gemini-4-hydrogen", ProviderID: "up-ok", Protocol: domain.ProtocolOpenAIResponses, InMenu: true}},
		},
		domain.Provider{
			ID: "up-bad", Name: "Bad", Protocol: domain.ProtocolOpenAIResponses,
			AuthType: domain.AuthTypeAPIKey, APIKeySource: "literal:sk-bad",
			BaseURL: "https://127.0.0.1:1/bad",
			Models:  []domain.Model{{ID: "gemini-4-neon", ProviderID: "up-bad", Protocol: domain.ProtocolOpenAIResponses, InMenu: true}},
		},
	)
	badUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"message":"gemini-4-neon 该模型未授权","type":"permission_error"}}`)
	}))
	defer badUpstream.Close()
	_, _ = parent.router.UpdateProvider("up-bad", domain.Provider{BaseURL: badUpstream.URL})

	parent.SetGatewayID(otherID)
	parent.router.SetPeerRegistrationAllowCIDRs("127.0.0.1/32")
	_, reg := peerRegister(t, parent, peerRegisterPayload(map[string]any{
		"requestedProviderIds": []string{"up-ok", "up-bad"},
	}))
	if rec := adminCall(t, parent.handleSetPeerOverride, http.MethodPatch, "/__peers/"+reg.UserID+"/override",
		map[string]any{"providerId": "up-bad", "model": "gemini-4-neon"},
		map[string]string{"id": reg.UserID}); rec.Code != http.StatusOK {
		t.Fatalf("set override failed: %d %s", rec.Code, rec.Body.String())
	}
	parentHTTP := httptest.NewServer(parent.Handler())
	defer parentHTTP.Close()

	child := newPeerTestServer(t, domain.Provider{
		ID: "peer-parent", Name: "parent-door", Protocol: domain.ProtocolOpenAIResponses,
		AuthType: domain.AuthTypePeer, BaseURL: parentHTTP.URL,
		APIKeySource: "literal:" + reg.Token,
		PeerGrants:   &domain.PeerUpstreamGrants{ParentGatewayID: otherID, GrantedProviderIDs: []string{"up-ok"}},
		Models:       []domain.Model{{ID: "gemini-4-hydrogen", ProviderID: "peer-parent", Protocol: domain.ProtocolOpenAIResponses, InMenu: true}},
	})
	child.SetGatewayID(gwID)

	peerProv, err := child.router.ProviderByID("peer-parent")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", nil)
	timing := newRequestTiming(time.Now())
	req = req.WithContext(withRequestTiming(req.Context(), timing))

	resp, err := child.sendPeerDoor(req.Context(), req, peerProv, "gemini-4-hydrogen", []byte(`{"model":"gemini-4-hydrogen","input":"hi"}`), "application/json")
	if err != nil {
		t.Fatalf("sendPeerDoor error: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 from overridden upstream, got %d body=%s", resp.StatusCode, body)
	}
	if resp.Header.Get(peerModelOverriddenHeader) != "" {
		t.Fatalf("internal header %s must be stripped on child", peerModelOverriddenHeader)
	}

	_ = child.applyProviderFailoverOutcomeForModelCtx(req.Context(), "peer-parent", "gemini-4-hydrogen", resp.StatusCode, body, "", nil)
	if _, down := child.providerUnavailableSnapshot("peer-parent"); down {
		t.Fatal("overridden peer refusal must not mark downstream peer provider unavailable")
	}
	if _, modelDown := child.modelUnavailableSnapshot("peer-parent", "gemini-4-hydrogen"); modelDown {
		t.Fatal("overridden peer refusal must not mark downstream requested model unavailable")
	}

	// 验证 413 与包装后的 502(HTTP 413) 不累计软失败、不标记冷却
	for i := 0; i < 5; i++ {
		_ = child.applyProviderFailoverOutcomeForModelCtx(context.Background(), "peer-parent", "gemini-4-hydrogen", http.StatusBadGateway, []byte(`{"error":{"message":"aiProxy returned HTTP 413"}}`), "", nil)
		_ = child.applyProviderFailoverOutcomeForModelCtx(context.Background(), "peer-parent", "gemini-4-hydrogen", http.StatusRequestEntityTooLarge, []byte(`{"error":{"message":"payload too large"}}`), "", nil)
	}
	if _, down := child.providerUnavailableSnapshot("peer-parent"); down {
		t.Fatal("413 payload-too-large must never mark provider unavailable")
	}
}
