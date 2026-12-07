package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

// TestOpenCodeGoSubQSavantResponses 验证旧 Go 地址无须重配：同一 Provider 的第六行
// 通过两个窗口都发真实 SubQ 模型，Responses 流和控制台对话测试走同一个专用端点。
func TestOpenCodeGoSubQSavantResponses(t *testing.T) {
	const prompt = "保留原生 Responses 正文"
	const toolOutput = "命令正常退出。\nSTDOUT: LPG-SUBQ-OK"
	hits := make(chan string, 8)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Host != "opencode.ai" || r.URL.Path != "/inference/go/openai/v1/responses" {
			t.Errorf("上游地址不正确：%s %s%s", r.Method, r.Host, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer oc_sk_test" {
			t.Error("上游没有收到 Provider 自己的 Go 凭据")
		}
		session := r.Header.Get("x-opencode-session")
		if !openCodeZenRealSession(session) || r.Header.Get("User-Agent") != "LLMProtocolGateway/1.0" {
			t.Error("没有发出有效会话头及网关自身标识")
		}
		var body struct {
			Model    string          `json:"model"`
			Input    json.RawMessage `json:"input"`
			Messages json.RawMessage `json:"messages"`
			Stream   bool            `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("读取上游请求：%v", err)
		}
		if body.Model != openCodeGoSubQSavantID || !strings.Contains(string(body.Input), prompt) || len(body.Messages) != 0 {
			t.Errorf("没有使用原生 Responses：%+v", body)
		}
		if strings.Contains(string(body.Input), "function_call_output") {
			// 旧网关在工具回传这轮走 Chat 兼容层，导致 input/5/output 校验失败。
			var input []struct {
				Type   string `json:"type"`
				CallID string `json:"call_id"`
				Output string `json:"output"`
			}
			if err := json.Unmarshal(body.Input, &input); err != nil || len(input) != 6 ||
				input[4].Type != "function_call" || input[5].Type != "function_call_output" ||
				input[4].CallID != "call_subq" || input[5].CallID != input[4].CallID || input[5].Output != toolOutput {
				t.Errorf("原生工具回传没有保留位置、call_id 或字符串 output：%s (%v)", body.Input, err)
			}
		}
		hits <- session
		response := `{"id":"resp_subq","object":"response","model":"subq-savant-1.4-free","status":"completed","output":[{"type":"message","id":"msg_subq","role":"assistant","status":"completed","content":[{"type":"output_text","text":"OK"}]}],"usage":{"input_tokens":100,"output_tokens":2,"total_tokens":102}}`
		if body.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n")
			fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":%s}\n\n", response)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, response)
	}))
	t.Cleanup(upstream.Close)

	// 保持生产 URL 和 TLS 验证，在测试里只把网络连接替换成受控的本机 TLS 服务。
	transport := upstream.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.ServerName = "127.0.0.1"
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "opencode.ai:443" {
			return nil, fmt.Errorf("测试中不允许连接 %s", address)
		}
		return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
	}
	previousTransport, previousDefault := upstreamTransport, http.DefaultTransport
	upstreamTransport, http.DefaultTransport = transport, transport
	t.Cleanup(func() {
		upstreamTransport, http.DefaultTransport = previousTransport, previousDefault
		transport.CloseIdleConnections()
	})

	provider := domain.Provider{ID: "go", Name: "OpenCode Go", AuthType: domain.AuthTypeAPIKey,
		Protocol: domain.ProtocolOpenAIChat, BaseURL: "https://opencode.ai/zen/go/v1", APIKeySource: "literal:oc_sk_test",
		Models: []domain.Model{{ID: openCodeGoSubQSavantID, InMenu: true}}}
	route := domain.Route{ID: "r-go", Name: "Go", ProviderID: "go", OutputProtocol: domain.ProtocolOpenAIResponses, Enabled: true}
	key := domain.APIKey{ID: "k-go", Name: "Go", Key: "sk-gw-test-go", RouteID: route.ID, Enabled: true, StreamEnabled: true,
		ScheduleMode: scheduleModeProviderIndex, ModelOverride: "other-model",
		FallbackProviderIDs: []string{"go", "go", "go", "go", "go"}, FallbackModels: []string{"m2", "m3", "m4", "m5", openCodeGoSubQSavantID}}
	server := NewServer(NewRouter(domain.GatewayState{Providers: []domain.Provider{provider}, Routes: []domain.Route{route}, APIKeys: []domain.APIKey{key}}), monitor.NewStore())
	for _, alias := range []string{"p6[1m]", "p6[4m]"} {
		input := fmt.Sprintf(`{"type":"message","role":"developer","content":"系统设置"},{"type":"message","role":"developer","content":"工具设置"},{"type":"message","role":"user","content":%q},{"type":"message","role":"user","content":"运行工具"}`, prompt)
		if alias == "p6[4m]" {
			input += fmt.Sprintf(`,{"type":"function_call","name":"shell_probe","call_id":"call_subq","arguments":"{}"},{"type":"function_call_output","call_id":"call_subq","output":%q}`, toolOutput)
		}
		body := fmt.Sprintf(`{"model":%q,"input":[%s],"stream":true}`, alias, input)
		req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key.Key)
		req.Header.Set("Session_id", "thread-4m")
		req.Header.Set("Accept", "text/event-stream")
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "response.completed") {
			t.Fatalf("%s: status=%d body=%s", alias, rec.Code, rec.Body.String())
		}
	}
	if first, second := <-hits, <-hits; first != second {
		t.Error("同一会话切换窗口不应改变上游会话标识")
	}
	probe, _ := server.testProviderChat(httptest.NewRequest(http.MethodPost, "/__probe", nil), provider.ID, providerChatTestRequest{
		Model: openCodeGoSubQSavantID, UserPrompt: prompt, MaxTokens: 32,
	}, time.Now())
	if probe["success"] != true || probe["targetUrl"] != openCodeGoResponsesURL || len(hits) != 1 {
		t.Fatalf("对话测试未使用同一个原生接口：%v", probe)
	}

	if got := resolveProviderResponsesURL(provider, "gpt-6-luna"); got == openCodeGoResponsesURL {
		t.Error("其它 Go 模型不应强制走 SubQ 专用路径")
	}
	provider.BaseURL = "https://other.example/v1"
	if got := resolveProviderResponsesURL(provider, openCodeGoSubQSavantID); got == openCodeGoResponsesURL {
		t.Error("非 Go Provider 的同名模型不应重定向到官方端点")
	}
}

// TestOpenCodeGoSubQSavantContext 验证真实模型窗口与别名窗口分别计算。
func TestOpenCodeGoSubQSavantContext(t *testing.T) {
	t.Parallel()
	for model, want := range map[string]int{
		openCodeGoSubQSavantID: 4_194_304,
		"p6[4m]":               4_000_000,
		"p6[1m]":               1_000_000,
		"p6":                   272_000,
		"unknown[4m]":          contextLengthDefault,
	} {
		if got := resolveModelContextLength(model, 0); got != want {
			t.Errorf("%s 的窗口 = %d, want %d", model, got, want)
		}
	}
	models, err := parseModelsResponse([]byte(`{"data":[{"id":"subq-savant-1.4-free","recommended_api":"responses","limit":{"context":4194304}}]}`), domain.Provider{})
	if err != nil || len(models) != 1 || modelWindow(models[0]) != 4_194_304 {
		t.Fatalf("Go 目录没有保留完整的窗口：%+v %v", models, err)
	}
	models[0].ContextOverride = 250_000
	if got := modelWindow(models[0]); got != 250_000 {
		t.Fatalf("手动覆盖没有优先：%d", got)
	}
}
