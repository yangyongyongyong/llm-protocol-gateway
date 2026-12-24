package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

// TestProviderSpendEndpointReturnsLiveTodayAndFilteredCosts 验证 GET /__providers/spend 返回今日微美元/美元花费、
// 未计价数量、零花费 Provider 补齐、过滤参数以及按用户作用域的数据隔离。
func TestProviderSpendEndpointReturnsLiveTodayAndFilteredCosts(t *testing.T) {
	state := domain.GatewayState{
		Providers: []domain.Provider{
			{ID: "pod", Name: "Pod 主力", Protocol: domain.ProtocolOpenAIResponses, BaseURL: "https://pod.example/v1", OwnerUserID: "admin"},
			{ID: "ml", Name: "公司月度api -ML", Protocol: domain.ProtocolOpenAIResponses, BaseURL: "https://ml.example/v1", OwnerUserID: "admin"},
			{ID: "alice-p", Name: "Alice 专属", Protocol: domain.ProtocolOpenAIChat, BaseURL: "https://alice.example/v1", OwnerUserID: "alice"},
		},
		Routes: []domain.Route{
			{ID: "r-admin", Name: "admin", ProviderID: "pod"},
			{ID: "r-alice", Name: "alice", ProviderID: "alice-p"},
		},
		APIKeys: []domain.APIKey{
			{ID: "k-admin", Name: "key1", Key: "sk-gw-admin", Enabled: true, OwnerUserID: "admin", RouteID: "r-admin"},
			{ID: "k-alice", Name: "alice-key", Key: "sk-gw-alice", Enabled: true, OwnerUserID: "alice", RouteID: "r-alice"},
		},
	}
	logs := monitor.NewStore()
	server := NewServer(NewRouter(state), logs)
	auth := newMemoryAdminAuthStore()
	_ = auth.SetSetting(settingAdminPassword, "x")
	_ = auth.SetSetting(settingAdminSession, rbacTestSecret)
	server.SetAdminAuthStore(auth)
	users := newMemoryUserStore(
		domain.User{ID: "admin", Username: "admin", Role: domain.UserRoleAdmin, RoleID: domain.RoleIDAdmin, Enabled: true},
		domain.User{ID: "alice", Username: "alice", Role: domain.UserRoleUser, RoleID: domain.RoleIDUser, Enabled: true},
	)
	roles := newMemoryRoleStore()
	users.grants = roles.grants
	server.userStore = users
	server.roles = roles

	now := time.Now()
	logs.EnqueueUsage(monitor.UsageEvent{
		Time: now, APIKeyID: "k-admin", APIKeyName: "key1", UserID: "admin",
		ProviderID: "pod", Model: "gemini-4-hydrogen", Status: 200,
		InputTokens: 1000, OutputTokens: 200, CostMicros: 1_500_000, Priced: true,
	})
	logs.EnqueueUsage(monitor.UsageEvent{
		Time: now, APIKeyID: "k-admin", APIKeyName: "key1", UserID: "admin",
		ProviderID: "pod", Model: "unknown-model", Status: 200,
		InputTokens: 500, OutputTokens: 100, CostMicros: 0, Priced: false,
	})
	logs.EnqueueUsage(monitor.UsageEvent{
		Time: now, APIKeyID: "k-alice", APIKeyName: "alice-key", UserID: "alice",
		ProviderID: "alice-p", Model: "gpt-5", Status: 200,
		InputTokens: 200, OutputTokens: 50, CostMicros: 250_000, Priced: true,
	})

	// 1) 本机回环管理员查询全站：包含 ml=0，合计 $1.75。
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, asLocalAdmin(httptest.NewRequest(http.MethodGet, "/__providers/spend", nil)))
	if rec.Code != http.StatusOK {
		t.Fatalf("admin spend status=%d body=%s", rec.Code, rec.Body.String())
	}
	var allResp providerSpendResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &allResp); err != nil {
		t.Fatal(err)
	}
	if allResp.TotalCostMicros != 1_750_000 || allResp.TotalCostUSD != 1.75 || len(allResp.Providers) != 3 {
		t.Fatalf("unexpected all spend response: %+v", allResp)
	}
	if allResp.Providers[0].ProviderID != "pod" || allResp.Providers[0].PricedCount != 1 || allResp.Providers[0].UnpricedCount != 1 {
		t.Fatalf("unexpected pod spend row: %+v", allResp.Providers[0])
	}
	if allResp.Providers[2].ProviderID != "ml" || allResp.Providers[2].CostMicros != 0 {
		t.Fatalf("expected zero-spend provider ml at tail, got %+v", allResp.Providers[2])
	}

	// 2) activeOnly=1 + providerId=pod 过滤。
	recActive := httptest.NewRecorder()
	server.Handler().ServeHTTP(recActive, asLocalAdmin(httptest.NewRequest(http.MethodGet, "/__providers/spend?activeOnly=1&providerId=pod", nil)))
	if recActive.Code != http.StatusOK {
		t.Fatalf("filtered spend status=%d body=%s", recActive.Code, recActive.Body.String())
	}
	var filteredResp providerSpendResponse
	if err := json.Unmarshal(recActive.Body.Bytes(), &filteredResp); err != nil {
		t.Fatal(err)
	}
	if len(filteredResp.Providers) != 1 || filteredResp.Providers[0].ProviderID != "pod" || filteredResp.TotalCostMicros != 1_500_000 {
		t.Fatalf("unexpected filtered spend: %+v", filteredResp)
	}

	// 3) 非法 date 参数返回 400。
	recBad := httptest.NewRecorder()
	server.Handler().ServeHTTP(recBad, asLocalAdmin(httptest.NewRequest(http.MethodGet, "/__providers/spend?date=20261224", nil)))
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("invalid date status=%d, want 400", recBad.Code)
	}

	// 4) 普通用户 Alice 只能看到自己的 provider 与自己的花费，看不到管理员的 pod。
	token, err := mintSessionToken(rbacTestSecret, "alice", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	aliceReq := httptest.NewRequest(http.MethodGet, "https://console.example/__providers/spend", nil)
	aliceReq.RemoteAddr = "203.0.113.10:443"
	aliceReq.AddCookie(&http.Cookie{Name: adminSessionCookieName, Value: token})
	recAlice := httptest.NewRecorder()
	server.Handler().ServeHTTP(recAlice, aliceReq)
	if recAlice.Code != http.StatusOK {
		t.Fatalf("alice spend status=%d body=%s", recAlice.Code, recAlice.Body.String())
	}
	var aliceResp providerSpendResponse
	if err := json.Unmarshal(recAlice.Body.Bytes(), &aliceResp); err != nil {
		t.Fatal(err)
	}
	if aliceResp.Scope != "own" || len(aliceResp.Providers) != 1 || aliceResp.Providers[0].ProviderID != "alice-p" || aliceResp.TotalCostMicros != 250_000 {
		t.Fatalf("alice scope leaked or wrong: %+v", aliceResp)
	}
}

// TestAPIKeyBindingsAndDownstreamSpendAPIs 验证 Key 的 provider_index 序号绑定查询、
// Peer 对端花费接口与 sk-gw-* 下游消费接口的隔离与精度。
func TestAPIKeyBindingsAndDownstreamSpendAPIs(t *testing.T) {
	state := domain.GatewayState{
		PublicAccess: domain.PublicAccessSettings{
			CustomDomain: "api.test.local",
			UIDomain:     "ui.test.local",
			ExposeAPI:    true,
			ExposeUI:     true,
		},
		Providers: []domain.Provider{
			{
				ID: "ml", Name: "公司月度api -ML", Protocol: domain.ProtocolOpenAIResponses,
				BaseURL: "https://ml.example/v1", DefaultModel: "deepseek-v4.1-flash", OwnerUserID: "admin",
			},
			{
				ID: "pod", Name: "pod", Protocol: domain.ProtocolOpenAIResponses,
				BaseURL: "https://pod.example/v1", DefaultModel: "gpt-4o-mini", OwnerUserID: "admin",
				RequestAdapter: &domain.RequestAdapter{
					ModelMapping: map[string]string{"gemini-4-hydrogen": "gemini-4-hydrogen-mapped"},
				},
			},
			{
				ID: "secret-other", Name: "未授权 Provider", Protocol: domain.ProtocolOpenAIChat,
				BaseURL: "https://other.example/v1", DefaultModel: "gpt-4o", OwnerUserID: "admin",
			},
		},
		Routes: []domain.Route{
			{ID: "route-main", Name: "主路由", ProviderID: "ml", OutputProtocol: domain.ProtocolOpenAIResponses, Enabled: true},
		},
		APIKeys: []domain.APIKey{
			{
				ID:                  "key1",
				Name:                "key1",
				Key:                 "sk-gw-secret-key1-value",
				Enabled:             true,
				OwnerUserID:         "admin",
				RouteID:             "route-main",
				ScheduleMode:        scheduleModeProviderIndex,
				ModelOverride:       "deepseek-v4.1-flash",
				FallbackProviderIDs: []string{"pod", "pod"},
				FallbackModels:      []string{"gemini-4-hydrogen", ""},
			},
			{
				ID: "peerkey-1", Name: "peer-child", Key: "gwpeer-secret-token-1",
				Enabled: true, OwnerUserID: "peer-1",
			},
		},
	}
	logs := monitor.NewStore()
	server := NewServer(NewRouter(state), logs)
	users := newMemoryUserStore(
		domain.User{ID: "admin", Username: "admin", Role: domain.UserRoleAdmin, RoleID: domain.RoleIDAdmin, Enabled: true},
		domain.User{ID: "peer-1", Username: "peer-child", Kind: domain.UserKindPeer, GatewayID: "gw-child-1", Role: domain.UserRoleUser, RoleID: domain.RoleIDUser, Enabled: true},
	)
	roles := newMemoryRoleStore()
	roles.grants["peer-1"] = []string{"pod"}
	users.grants = roles.grants
	server.userStore = users
	server.roles = roles

	now := time.Now()
	logs.ApplyUsageEventSync(monitor.UsageEvent{
		Time: now, APIKeyID: "key1", ProviderID: "pod", Model: "gemini-4-hydrogen",
		Status: 200, InputTokens: 2000, OutputTokens: 400, CostMicros: 3_200_000, Priced: true,
	})
	logs.ApplyUsageEventSync(monitor.UsageEvent{
		Time: now, APIKeyID: "key1", ProviderID: "secret-other", Model: "gpt-4o",
		Status: 200, InputTokens: 500, OutputTokens: 100, CostMicros: 900_000, Priced: true,
	})

	// 1) GET /__apikeys/bindings?id=key1：检查 p1..p3 序号、重复 Provider 保留、默认模型回落、映射模型与绝不泄漏密钥。
	recBind := httptest.NewRecorder()
	server.Handler().ServeHTTP(recBind, asLocalAdmin(httptest.NewRequest(http.MethodGet, "/__apikeys/bindings?id=key1", nil)))
	if recBind.Code != http.StatusOK {
		t.Fatalf("bindings status=%d body=%s", recBind.Code, recBind.Body.String())
	}
	if strings.Contains(recBind.Body.String(), "sk-gw-secret-key1-value") {
		t.Fatal("bindings response leaked raw API key")
	}
	var bindResp struct {
		Keys []apiKeyBindingsView `json:"keys"`
	}
	if err := json.Unmarshal(recBind.Body.Bytes(), &bindResp); err != nil {
		t.Fatal(err)
	}
	if len(bindResp.Keys) != 1 || len(bindResp.Keys[0].Bindings) != 3 {
		t.Fatalf("unexpected bindings: %+v", bindResp)
	}
	b := bindResp.Keys[0].Bindings
	if b[0].Alias != "p1" || b[0].ProviderID != "ml" || b[0].EffectiveModel != "deepseek-v4.1-flash" || b[0].Aliases[0] != "default" {
		t.Fatalf("unexpected p1 binding: %+v", b[0])
	}
	if b[1].Alias != "p2" || b[1].ProviderID != "pod" || b[1].EffectiveModel != "gemini-4-hydrogen" || b[1].MappedModel != "gemini-4-hydrogen-mapped" || b[1].TodayCostMicros != 3_200_000 {
		t.Fatalf("unexpected p2 binding: %+v", b[1])
	}
	if b[2].Alias != "p3" || b[2].ProviderID != "pod" || b[2].EffectiveModel != "gpt-4o-mini" {
		t.Fatalf("unexpected p3 fallback-to-default binding: %+v", b[2])
	}

	// 2) GET /__peer/providers/spend（API 域名可达，且仅返回授权给 peer-1 的 pod，绝不返回 ml / secret-other）。
	peerReq := httptest.NewRequest(http.MethodGet, "http://api.test.local/__peer/providers/spend", nil)
	peerReq.Header.Set("Authorization", "Bearer gwpeer-secret-token-1")
	recPeer := httptest.NewRecorder()
	server.Handler().ServeHTTP(recPeer, peerReq)
	if recPeer.Code != http.StatusOK {
		t.Fatalf("peer spend status=%d body=%s", recPeer.Code, recPeer.Body.String())
	}
	var peerResp providerSpendResponse
	if err := json.Unmarshal(recPeer.Body.Bytes(), &peerResp); err != nil {
		t.Fatal(err)
	}
	if len(peerResp.Providers) != 1 || peerResp.Providers[0].ProviderID != "pod" || peerResp.TotalCostMicros != 3_200_000 {
		t.Fatalf("peer spend leaked or mismatched: %+v", peerResp)
	}

	// 3) GET /v1/gateway/provider-spend（API 域名携带 sk-gw-... 可达，UI 域名 404）。
	uiReq := httptest.NewRequest(http.MethodGet, "http://ui.test.local/v1/gateway/provider-spend", nil)
	uiReq.Header.Set("Authorization", "Bearer sk-gw-secret-key1-value")
	recUI := httptest.NewRecorder()
	server.Handler().ServeHTTP(recUI, uiReq)
	if recUI.Code != http.StatusNotFound {
		t.Fatalf("UI host /v1/gateway/provider-spend = %d, want 404", recUI.Code)
	}

	apiReq := httptest.NewRequest(http.MethodGet, "http://api.test.local/v1/gateway/provider-spend", nil)
	apiReq.Header.Set("Authorization", "Bearer sk-gw-secret-key1-value")
	recAPI := httptest.NewRecorder()
	server.Handler().ServeHTTP(recAPI, apiReq)
	if recAPI.Code != http.StatusOK {
		t.Fatalf("API host /v1/gateway/provider-spend = %d body=%s", recAPI.Code, recAPI.Body.String())
	}
	var apiResp struct {
		TotalCostMicros int64               `json:"totalCostMicros"`
		Key             apiKeyBindingsView  `json:"key"`
		Providers       []providerSpendItem `json:"providers"`
	}
	if err := json.Unmarshal(recAPI.Body.Bytes(), &apiResp); err != nil {
		t.Fatal(err)
	}
	if len(apiResp.Key.Bindings) != 3 || len(apiResp.Providers) != 2 || apiResp.TotalCostMicros != 3_200_000 {
		t.Fatalf("unexpected api-key spend payload (must exclude secret-other): %+v", apiResp)
	}
	if strings.Contains(recAPI.Body.String(), "secret-other") || strings.Contains(recAPI.Body.String(), "sk-gw-secret-key1-value") {
		t.Fatal("api-key spend leaked unrelated provider or raw key")
	}
}
