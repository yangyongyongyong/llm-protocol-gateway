package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/store"
)

// modelProtocolHealthTestProvider 构造一个同时声明 Responses/Gemini/Chat 的
// 多协议 Provider，覆盖模型原生优先和同 Provider 协议回退。
func modelProtocolHealthTestProvider() domain.Provider {
	return domain.Provider{
		ID:              "multi",
		Name:            "multi",
		AuthType:        domain.AuthTypeAPIKey,
		Protocol:        domain.ProtocolOpenAIResponses,
		ProtocolSupport: []string{"openai_responses", "gemini", "openai_chat"},
		BaseURL:         "https://relay.example/v1",
		APIKeySource:    "test",
		Models: []domain.Model{{
			ID:       "gemini-4-hydrogen",
			Protocol: domain.ProtocolGemini,
		}},
	}
}

// TestProtocolPlanPrefersModelNative 验证 Gemini/GPT 模型族的第一候选
// 是模型原生协议，而不是客户端当前使用的 Responses。
func TestProtocolPlanPrefersModelNative(t *testing.T) {
	t.Parallel()
	provider := modelProtocolHealthTestProvider()
	registry := newModelProtocolRegistry()
	capability := modelProtocolCapabilityForRequest(map[string]any{"stream": true, "tools": []any{map[string]any{"type": "function"}}})

	geminiPlan, cooling := registry.protocolPlanForAttempt(provider, "gemini-4-hydrogen", domain.ProtocolOpenAIResponses, capability, "")
	if cooling || len(geminiPlan) < 2 {
		t.Fatalf("Gemini plan = %#v cooling=%v", geminiPlan, cooling)
	}
	if geminiPlan[0].protocol != domain.ProtocolGemini || geminiPlan[0].source != "model_native" {
		t.Fatalf("Gemini primary = %#v, want model_native Gemini", geminiPlan[0])
	}
	if geminiPlan[1].protocol != domain.ProtocolOpenAIResponses {
		t.Fatalf("Gemini fallback = %#v, want Responses", geminiPlan[1])
	}

	gptPlan, cooling := registry.protocolPlanForAttempt(provider, "gpt-6-astra", domain.ProtocolOpenAIChat, capability, "")
	if cooling || len(gptPlan) < 2 {
		t.Fatalf("GPT plan = %#v cooling=%v", gptPlan, cooling)
	}
	if gptPlan[0].protocol != domain.ProtocolOpenAIResponses || gptPlan[0].source != "model_native" {
		t.Fatalf("GPT primary = %#v, want model_native Responses", gptPlan[0])
	}
}

// TestProtocolPlanUsesLearnedPreference 验证一次成功的回退会成为后续请求的
// 首选，而不是每轮重新从模型原生协议开始试错。
func TestProtocolPlanUsesLearnedPreference(t *testing.T) {
	t.Parallel()
	provider := modelProtocolHealthTestProvider()
	registry := newModelProtocolRegistry()
	capability := modelProtocolCapabilityForRequest(map[string]any{"stream": false})
	registry.recordProtocolSuccess(provider, "gemini-4-hydrogen", domain.ProtocolOpenAIResponses, domain.ProtocolOpenAIResponses, capability, "")
	plan, cooling := registry.protocolPlanForAttempt(provider, "gemini-4-hydrogen", domain.ProtocolOpenAIResponses, capability, "")
	if cooling || len(plan) == 0 {
		t.Fatalf("plan = %#v cooling=%v", plan, cooling)
	}
	if plan[0].protocol != domain.ProtocolOpenAIResponses || plan[0].source != "preference" {
		t.Fatalf("primary = %#v, want learned Responses preference", plan[0])
	}
}

// TestProtocolPlanCoversOrdinaryModels 验证非 Gemini/GPT 模型也使用同一份
// 协议健康记忆：客户端协议先直通，返回 tools 契约 400 后学习 Chat，下一轮
// 不再先撞 Responses。
func TestProtocolPlanCoversOrdinaryModels(t *testing.T) {
	t.Parallel()
	provider := domain.Provider{
		ID:              "command",
		Name:            "command",
		AuthType:        domain.AuthTypeAPIKey,
		Protocol:        domain.ProtocolOpenAIChat,
		ProtocolSupport: []string{"openai_chat", "openai_responses", "claude"},
		BaseURL:         "https://relay.example/v1",
		APIKeySource:    "test",
	}
	registry := newModelProtocolRegistry()
	capability := modelProtocolCapabilityForRequest(map[string]any{
		"stream": true,
		"tools":  []any{map[string]any{"type": "function"}},
	})
	const model = "deepseek/deepseek-v4.1-flash"

	plan, cooling := registry.protocolPlanForAttempt(provider, model, domain.ProtocolOpenAIResponses, capability, "")
	if cooling || len(plan) != 2 {
		t.Fatalf("ordinary plan = %#v cooling=%v, want two candidates", plan, cooling)
	}
	if plan[0].protocol != domain.ProtocolOpenAIResponses || plan[0].source != "client" {
		t.Fatalf("ordinary primary = %#v, want client Responses direct attempt", plan[0])
	}
	if plan[1].protocol != domain.ProtocolOpenAIChat || plan[1].source != "provider_default" {
		t.Fatalf("ordinary fallback = %#v, want provider default Chat", plan[1])
	}

	registry.recordProtocolFailure(provider, model, domain.ProtocolOpenAIResponses, domain.ProtocolOpenAIResponses, capability, protocolFailureSchema)
	plan, cooling = registry.protocolPlanForAttempt(provider, model, domain.ProtocolOpenAIResponses, capability, "")
	if cooling || len(plan) == 0 || plan[0].protocol != domain.ProtocolOpenAIChat {
		t.Fatalf("plan after Responses failure = %#v cooling=%v, want Chat first", plan, cooling)
	}
	for _, candidate := range plan {
		if candidate.protocol == domain.ProtocolOpenAIResponses {
			t.Fatalf("cooling Responses was selected again: %#v", plan)
		}
	}

	registry.recordProtocolSuccess(provider, model, domain.ProtocolOpenAIResponses, domain.ProtocolOpenAIChat, capability, "")
	plan, cooling = registry.protocolPlanForAttempt(provider, model, domain.ProtocolOpenAIResponses, capability, "")
	if cooling || len(plan) == 0 || plan[0].protocol != domain.ProtocolOpenAIChat || plan[0].source != "preference" {
		t.Fatalf("plan after learned Chat success = %#v cooling=%v, want Chat preference", plan, cooling)
	}
}

// TestProtocolPlanHonorsRequiredModelProtocol 验证 Command Code Claude 这类
// 由 Provider 规则强制限定协议的模型，不会被通用“客户端协议优先”改走 Responses。
func TestProtocolPlanHonorsRequiredModelProtocol(t *testing.T) {
	t.Parallel()
	provider := domain.Provider{
		ID:              "command",
		Name:            "command",
		AuthType:        domain.AuthTypeAPIKey,
		Protocol:        domain.ProtocolOpenAIChat,
		ProtocolSupport: []string{"openai_chat", "openai_responses", "claude"},
		BaseURL:         "https://api.commandcode.ai/provider/v1",
		APIKeySource:    "test",
	}
	registry := newModelProtocolRegistry()
	capability := modelProtocolCapabilityForRequest(map[string]any{"stream": true})
	plan, cooling := registry.protocolPlanForAttempt(provider, "claude-sonnet-5-5", domain.ProtocolOpenAIResponses, capability, "")
	if cooling || len(plan) != 1 {
		t.Fatalf("required-protocol plan = %#v cooling=%v, want one hard candidate", plan, cooling)
	}
	if plan[0].protocol != domain.ProtocolClaude || plan[0].source != "model_required" {
		t.Fatalf("required-protocol candidate = %#v, want Claude model_required", plan[0])
	}
}

// TestProtocolPlanSkipsCoolingProtocol 验证协议失败后的短期冷却会跳过该协议，
// 并在冷却到期后重新允许它作为自然探针。
func TestProtocolPlanSkipsCoolingProtocol(t *testing.T) {
	t.Parallel()
	provider := modelProtocolHealthTestProvider()
	registry := newModelProtocolRegistry()
	capability := modelProtocolCapabilityForRequest(map[string]any{"stream": false})
	nextRetry, streak := registry.recordProtocolFailure(provider, "gemini-4-hydrogen", domain.ProtocolOpenAIResponses, domain.ProtocolGemini, capability, protocolFailureModel)
	if nextRetry.Before(time.Now()) || streak != 1 {
		t.Fatalf("failure state = %v streak=%d", nextRetry, streak)
	}
	plan, cooling := registry.protocolPlanForAttempt(provider, "gemini-4-hydrogen", domain.ProtocolOpenAIResponses, capability, "")
	if cooling || len(plan) == 0 {
		t.Fatalf("plan while cooling = %#v cooling=%v", plan, cooling)
	}
	if plan[0].protocol == domain.ProtocolGemini {
		t.Fatalf("cooling Gemini was selected: %#v", plan)
	}

	// 直接改写注册表的冷却时间，模拟到期后的自然探针。
	key := modelProtocolHealthKey{
		providerID: provider.ID, model: "gemini-4-hydrogen",
		client: domain.ProtocolOpenAIResponses, upstream: domain.ProtocolGemini, capability: capability,
	}
	registry.mu.Lock()
	state := registry.health[key]
	state.nextRetry = time.Now().Add(-time.Second)
	registry.health[key] = state
	registry.mu.Unlock()
	plan, _ = registry.protocolPlanForAttempt(provider, "gemini-4-hydrogen", domain.ProtocolOpenAIResponses, capability, "")
	if len(plan) == 0 || plan[0].protocol != domain.ProtocolGemini {
		t.Fatalf("expired cooldown plan = %#v, want Gemini probe", plan)
	}
}

// TestProtocolSessionPinKeepsInterfaceStable 验证同一会话优先使用上一次成功
// 的接口，避免同一对话在 Gemini/Responses 之间来回切换。
func TestProtocolSessionPinKeepsInterfaceStable(t *testing.T) {
	t.Parallel()
	provider := modelProtocolHealthTestProvider()
	registry := newModelProtocolRegistry()
	capability := modelProtocolCapabilityForRequest(map[string]any{"stream": true})
	registry.recordProtocolSuccess(provider, "gemini-4-hydrogen", domain.ProtocolOpenAIResponses, domain.ProtocolOpenAIResponses, capability, "session-a")
	plan, _ := registry.protocolPlanForAttempt(provider, "gemini-4-hydrogen", domain.ProtocolOpenAIResponses, capability, "session-a")
	if len(plan) == 0 || plan[0].protocol != domain.ProtocolOpenAIResponses || plan[0].source != "session_pin" {
		t.Fatalf("session plan = %#v, want session Responses pin", plan)
	}
	other, _ := registry.protocolPlanForAttempt(provider, "gemini-4-hydrogen", domain.ProtocolOpenAIResponses, capability, "session-b")
	if len(other) == 0 || other[0].protocol != domain.ProtocolOpenAIResponses || other[0].source != "preference" {
		t.Fatalf("other session plan = %#v, want global learned Responses preference", other)
	}
}

// TestProtocolFailureClassification 固定哪些失败能触发换协议，避免鉴权、
// 限流、超时或客户端参数错误被误当成协议合同问题。
func TestProtocolFailureClassification(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		status int
		body   string
		err    error
		want   protocolFailureClass
	}{
		{"endpoint missing", http.StatusNotFound, `{"error":"not found"}`, nil, protocolFailureEndpoint},
		{"model not on endpoint", http.StatusBadRequest, `{"error":"model gpt-x is not supported on this endpoint"}`, nil, protocolFailureModel},
		{"protocol route hint", http.StatusBadRequest, `{"error":"must use the native generateContent endpoint"}`, nil, protocolFailureModel},
		{"schema mismatch", http.StatusUnprocessableEntity, `{"error":"functionDeclarations schema is invalid"}`, nil, protocolFailureSchema},
		{"tools param mismatch", http.StatusBadRequest, `{"error":{"message":"The provider rejected this request (type: invalid_request_error, param: tools).","type":"invalid_request_error"}}`, nil, protocolFailureSchema},
		{"compact tools param mismatch", http.StatusBadRequest, `{"error":{"message":"invalid parameter","param":"tools"}}`, nil, protocolFailureSchema},
		{"text.format param mismatch", http.StatusBadRequest, `{"error":{"message":"unsupported value","param": "text.format"}}`, nil, protocolFailureSchema},
		{"auth", http.StatusUnauthorized, `{"error":"bad key"}`, nil, protocolFailureAuth},
		{"rate limit", http.StatusTooManyRequests, `{"error":"rate limit"}`, nil, protocolFailureRateLimit},
		{"transient", http.StatusBadGateway, `bad gateway`, nil, protocolFailureTransient},
		{"canceled", 0, ``, context.Canceled, protocolFailureNone},
		{"user parameter", http.StatusBadRequest, `{"error":"max_tokens must be positive"}`, nil, protocolFailureNone},
		{"malformed stream", http.StatusOK, ``, errors.New("Gemini response cannot be parsed"), protocolFailureMalformed},
	}
	for _, tc := range cases {
		if got := classifyProtocolAttemptResult(tc.status, []byte(tc.body), tc.err); got != tc.want {
			t.Fatalf("%s: class = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestProtocolConfigRevisionTracksAuthType 验证 authType 修复后旧协议冷却
// 自动失效，不会继续把已经恢复成 peer 的 Provider 当成坏记录跳过。
func TestProtocolConfigRevisionTracksAuthType(t *testing.T) {
	t.Parallel()
	provider := modelProtocolHealthTestProvider()
	before := providerProtocolConfigRevision(provider)
	provider.AuthType = domain.AuthTypePeer
	after := providerProtocolConfigRevision(provider)
	if before == after {
		t.Fatalf("config revision did not change with authType: %q", before)
	}
}

// memoryProtocolStore 是持久化单元测试用的最小 settings 存储。
type memoryProtocolStore struct {
	values map[string]string
}

func (s *memoryProtocolStore) Setting(key string) string { return s.values[key] }

func (s *memoryProtocolStore) SetSetting(key, value string) error {
	s.values[key] = value
	return nil
}

// TestProtocolPreferencePersistsAcrossRegistryReload 验证稳定接口不会因为
// 网关进程重启而丢失；配置版本相同的 Provider 会读取上一次成功结果。
func TestProtocolPreferencePersistsAcrossRegistryReload(t *testing.T) {
	t.Parallel()
	provider := modelProtocolHealthTestProvider()
	capability := modelProtocolCapabilityForRequest(map[string]any{"stream": false, "tools": []any{map[string]any{"type": "function"}}})
	store := &memoryProtocolStore{values: map[string]string{}}
	first := newModelProtocolRegistry()
	first.attachStore(store)
	first.recordProtocolSuccess(provider, "gemini-4-hydrogen", domain.ProtocolOpenAIResponses, domain.ProtocolOpenAIResponses, capability, "")
	if store.values[modelProtocolStateSettingKey] == "" {
		t.Fatal("protocol preference was not persisted")
	}

	second := newModelProtocolRegistry()
	second.attachStore(store)
	plan, cooling := second.protocolPlanForAttempt(provider, "gemini-4-hydrogen", domain.ProtocolOpenAIResponses, capability, "")
	if cooling || len(plan) == 0 || plan[0].protocol != domain.ProtocolOpenAIResponses {
		t.Fatalf("reloaded plan = %#v cooling=%v, want persisted Responses", plan, cooling)
	}
}

// TestProtocolStatePersistsValidJSON 防止 settings 中的协议状态被写成不可读
// 的格式；这里也固定配置版本字段的存在。
func TestProtocolStatePersistsValidJSON(t *testing.T) {
	t.Parallel()
	provider := modelProtocolHealthTestProvider()
	capability := modelProtocolCapabilityForRequest(map[string]any{"stream": true})
	store := &memoryProtocolStore{values: map[string]string{}}
	registry := newModelProtocolRegistry()
	registry.attachStore(store)
	registry.recordProtocolFailure(provider, "gemini-4-hydrogen", domain.ProtocolOpenAIResponses, domain.ProtocolGemini, capability, protocolFailureModel)
	var persisted persistedModelProtocolState
	if err := json.Unmarshal([]byte(store.values[modelProtocolStateSettingKey]), &persisted); err != nil {
		t.Fatalf("persisted JSON invalid: %v", err)
	}
	if persisted.Version != modelProtocolStateVersion || len(persisted.Health) != 1 {
		t.Fatalf("persisted state = %#v", persisted)
	}
	if persisted.Health[0].ConfigRevision == "" {
		t.Fatal("persisted health should carry config revision")
	}
}

// TestProtocolPreferencePersistsInSQLite 用真实 settings 表验证协议偏好跨进程
// 重启可加载，避免只在内存 store 上通过。
func TestProtocolPreferencePersistsInSQLite(t *testing.T) {
	t.Parallel()
	provider := modelProtocolHealthTestProvider()
	capability := modelProtocolCapabilityForRequest(map[string]any{"stream": true, "tools": []any{map[string]any{"type": "function"}}})
	dbPath := filepath.Join(t.TempDir(), "gateway.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	first := newModelProtocolRegistry()
	first.attachStore(db)
	first.recordProtocolSuccess(provider, "gemini-4-hydrogen", domain.ProtocolOpenAIResponses, domain.ProtocolOpenAIResponses, capability, "session")
	if raw := db.Setting(modelProtocolStateSettingKey); raw == "" {
		_ = db.Close()
		t.Fatal("协议偏好没有写入 SQLite settings")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	second := newModelProtocolRegistry()
	second.attachStore(reopened)
	plan, cooling := second.protocolPlanForAttempt(provider, "gemini-4-hydrogen", domain.ProtocolOpenAIResponses, capability, "session")
	if cooling || len(plan) == 0 || plan[0].protocol != domain.ProtocolOpenAIResponses || plan[0].source != "preference" {
		t.Fatalf("SQLite reload plan = %#v cooling=%v, want learned Responses preference", plan, cooling)
	}
}
