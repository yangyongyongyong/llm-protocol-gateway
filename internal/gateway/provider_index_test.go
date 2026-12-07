package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

func TestProviderIndexKeepsDuplicateRowsAndRowModels(t *testing.T) {
	t.Parallel()
	router := NewRouter(domain.GatewayState{
		Providers: []domain.Provider{{ID: "shared", Name: "shared", Protocol: domain.ProtocolOpenAIChat}},
		Routes:    []domain.Route{{ID: "r1", Name: "r1", ProviderID: "shared", OutputProtocol: domain.ProtocolOpenAIChat, Enabled: true}},
	})
	key, err := router.AddAPIKey(domain.APIKey{
		Name:                   "rows",
		RouteID:                "r1",
		ModelOverride:          "primary-model",
		FallbackProviderIDs:    []string{"shared", "shared"},
		FallbackModels:         []string{"second-model", "third-model"},
		FallbackModelOverrides: map[string]string{"shared": "stale-map-model"},
		ScheduleMode:           scheduleModeProviderIndex,
	})
	if err != nil {
		t.Fatalf("add key: %v", err)
	}
	if got := strings.Join(key.FallbackProviderIDs, ","); got != "shared,shared" {
		t.Fatalf("duplicate rows were collapsed: %v", key.FallbackProviderIDs)
	}
	if got := strings.Join(key.FallbackModels, ","); got != "second-model,third-model" {
		t.Fatalf("row models = %v", key.FallbackModels)
	}
	entries := apiKeyProviderEntries("shared", key)
	if len(entries) != 3 {
		t.Fatalf("entries = %#v, want 3", entries)
	}
	if entries[0].ModelOverride != "primary-model" || entries[1].ModelOverride != "second-model" || entries[2].ModelOverride != "third-model" {
		t.Fatalf("entry models = %#v", entries)
	}
}

// TestProviderIndexRoutesWindowVariantsToExactRow 验证两个窗口选中同一行，且旧入口可用。
func TestProviderIndexRoutesWindowVariantsToExactRow(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var models []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		model, _ := payload["model"].(string)
		mu.Lock()
		models = append(models, model)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "chatcmpl-row", "object": "chat.completion",
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": model}}},
			"usage":   map[string]any{"prompt_tokens": 2, "completion_tokens": 1, "total_tokens": 3},
		})
	}))
	defer upstream.Close()

	provider := domain.Provider{
		ID: "shared", Name: "shared", Protocol: domain.ProtocolOpenAIChat,
		AuthType: domain.AuthTypeAPIKey, BaseURL: upstream.URL + "/v1", APIKeySource: "literal:sk-test",
		DefaultModel: "third-model",
		Models: []domain.Model{
			{ID: "primary-model", ProviderID: "shared", Protocol: domain.ProtocolOpenAIChat},
			{ID: "second-model", ProviderID: "shared", Protocol: domain.ProtocolOpenAIChat},
			{ID: "third-model", ProviderID: "shared", Protocol: domain.ProtocolOpenAIChat},
		},
	}
	route := domain.Route{ID: "r1", Name: "r1", ProviderID: "shared", OutputProtocol: domain.ProtocolOpenAIChat, Enabled: true}
	router := NewRouter(domain.GatewayState{
		Providers: []domain.Provider{provider},
		Routes:    []domain.Route{route},
		APIKeys: []domain.APIKey{{
			ID: "k-rows", Name: "K rows", Key: "sk-gw-rows", RouteID: route.ID,
			ModelOverride:       "primary-model",
			FallbackProviderIDs: []string{"shared", "shared", "shared", "shared", "shared"},
			FallbackModels:      []string{"second-model", "third-model", "fourth-model", "fifth-model", openCodeGoSubQSavantID},
			ScheduleMode:        scheduleModeProviderIndex,
			Enabled:             true, StreamEnabled: true,
		}},
	})
	server := NewServer(router, monitor.NewStore())

	call := func(model string) *httptest.ResponseRecorder {
		body := `{"model":"` + model + `","stream":false,"messages":[{"role":"user","content":"hi"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer sk-gw-rows")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		return rec
	}

	for _, model := range []string{"p1", "p2", "p3[1m]", "p3[4m]", "p6[1m]", "p6[4m]", "default", "default[1m]"} {
		if rec := call(model); rec.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", model, rec.Code, rec.Body.String())
		}
	}
	mu.Lock()
	gotModels := append([]string(nil), models...)
	mu.Unlock()
	wantModels := []string{"primary-model", "second-model", "third-model", "third-model", openCodeGoSubQSavantID, openCodeGoSubQSavantID, "primary-model", "primary-model"}
	if !slices.Equal(gotModels, wantModels) {
		t.Fatalf("upstream models = %v, want %v", gotModels, wantModels)
	}

	if rec := call("p7[4m]"); rec.Code != http.StatusBadRequest {
		t.Fatalf("p7[4m] status=%d body=%s, want 400", rec.Code, rec.Body.String())
	}
}

func TestProviderIndexDefaultAliasesBindToFirstRow(t *testing.T) {
	t.Parallel()
	for _, model := range []string{"default", "default[1m]"} {
		if index, ok := providerIndexAliasIndex(model); !ok || index != 1 {
			t.Fatalf("%s index=%d ok=%v, want row 1", model, index, ok)
		}
	}
	for _, model := range []string{"p3[1m]", " p3[4M] ", "p3[2m]"} {
		if index, ok := providerIndexAliasIndex(model); !ok || index != 3 {
			t.Fatalf("%s index=%d ok=%v, want row 3", model, index, ok)
		}
	}
	for _, model := range []string{"p0[4m]", "p1[3m]", "default[4m]", "vendor[4m]"} {
		if index, ok := providerIndexAliasIndex(model); ok {
			t.Fatalf("非保留名 %s 被解析成第 %d 行", model, index)
		}
	}
}

// TestProviderIndexModelAliasesAreGeneratedForSixRows 校验分组顺序，不受已配置行数影响。
func TestProviderIndexModelAliasesAreGeneratedForSixRows(t *testing.T) {
	t.Parallel()
	key := domain.APIKey{
		ScheduleMode:        scheduleModeProviderIndex,
		FallbackProviderIDs: []string{"a", "b", "c", "d", "e", "f"},
	}
	got := providerIndexModelAliases(key, providerIndexCatalogLimit)
	want := []string{
		"p1[1m]", "p2[1m]", "p3[1m]", "p4[1m]", "p5[1m]", "p6[1m]",
		"p1[4m]", "p2[4m]", "p3[4m]", "p4[4m]", "p5[4m]", "p6[4m]",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("aliases=%v want=%v", got, want)
	}
	// 链路不足 6 行时也必须固定发布 p1..p6，不截断成 p1/p2。
	twoRows := domain.APIKey{
		ScheduleMode:        scheduleModeProviderIndex,
		FallbackProviderIDs: []string{"a"},
	}
	if gotTwo := providerIndexModelAliases(twoRows, providerIndexCatalogLimit); strings.Join(gotTwo, ",") != strings.Join(want, ",") {
		t.Fatalf("two-row aliases=%v want=%v", gotTwo, want)
	}
	key.ScheduleMode = scheduleModeOrder
	if got := providerIndexModelAliases(key, providerIndexCatalogLimit); len(got) != 0 {
		t.Fatalf("non-provider-index mode should not publish p aliases: %v", got)
	}
}

func TestProviderIndexDesktopHashAliasResolvesToPN(t *testing.T) {
	t.Parallel()
	provider := domain.Provider{ID: "shared", Protocol: domain.ProtocolClaude, DefaultModel: "m1"}
	route := domain.Route{ID: "r1", ProviderID: "shared", OutputProtocol: domain.ProtocolClaude, Enabled: true}
	router := NewRouter(domain.GatewayState{
		Providers: []domain.Provider{provider},
		Routes:    []domain.Route{route},
	})
	key := domain.APIKey{ScheduleMode: scheduleModeProviderIndex, FallbackProviderIDs: []string{"shared", "shared"}}
	hashed := desktopModelAlias("p3") + claudeContextTag1M
	model, logModel := resolveConsumerModel(router, route, key, true, hashed)
	if model != "p3" || logModel != "p3" {
		t.Fatalf("desktop hash alias resolved to %q/%q, want p3", model, logModel)
	}
}

// TestProviderIndexExplicitModelsBypassSessionPinAndRow1Override 验证在 provider_index 模式下：
// 1) 同一会话内切换 pN 或直接请求具体模型时，绝不优先沿用会话之前的 Provider 或模型（也不写入 sessionPin）；
// 2) 客户端直接请求第 2/3 行锁定的模型或某行目录模型时，精确映射到对应行与模型，不被第 1 行的 ModelOverride 覆盖；
// 3) Key 级 ModelAliases（例如 fast -> m2）同样按目标模型准确映射到匹配行。
func TestProviderIndexExplicitModelsBypassSessionPinAndRow1Override(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	type hit struct {
		provider string
		model    string
	}
	var hits []hit

	makeUpstream := func(providerName string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			model, _ := payload["model"].(string)
			mu.Lock()
			hits = append(hits, hit{provider: providerName, model: model})
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "chatcmpl-explicit", "object": "chat.completion",
				"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": providerName + ":" + model}}},
				"usage":   map[string]any{"prompt_tokens": 2, "completion_tokens": 1, "total_tokens": 3},
			})
		}))
	}

	up1 := makeUpstream("prov1")
	defer up1.Close()
	up2 := makeUpstream("prov2")
	defer up2.Close()

	providers := []domain.Provider{
		{
			ID: "prov1", Name: "prov1", Protocol: domain.ProtocolOpenAIChat,
			AuthType: domain.AuthTypeAPIKey, BaseURL: up1.URL + "/v1", APIKeySource: "literal:sk-1",
			DefaultModel: "m1",
			Models: []domain.Model{
				{ID: "m1", ProviderID: "prov1", Protocol: domain.ProtocolOpenAIChat},
				{ID: "m3", ProviderID: "prov1", Protocol: domain.ProtocolOpenAIChat},
			},
		},
		{
			ID: "prov2", Name: "prov2", Protocol: domain.ProtocolOpenAIChat,
			AuthType: domain.AuthTypeAPIKey, BaseURL: up2.URL + "/v1", APIKeySource: "literal:sk-2",
			DefaultModel: "m2",
			Models: []domain.Model{
				{ID: "m2", ProviderID: "prov2", Protocol: domain.ProtocolOpenAIChat},
				{ID: "m-catalog", ProviderID: "prov2", Protocol: domain.ProtocolOpenAIChat},
			},
		},
	}
	route := domain.Route{ID: "r1", Name: "r1", ProviderID: "prov1", OutputProtocol: domain.ProtocolOpenAIChat, Enabled: true}
	key := domain.APIKey{
		ID:                  "k-explicit",
		Name:                "explicit",
		Key:                 "sk-gw-explicit",
		RouteID:             route.ID,
		ModelOverride:       "m1",
		ModelAliases:        map[string]string{"fast": "m2"},
		FallbackProviderIDs: []string{"prov2", "prov1"},
		FallbackModels:      []string{"m2", "m3"},
		ScheduleMode:        scheduleModeProviderIndex,
		Enabled:             true,
		StreamEnabled:       true,
	}
	router := NewRouter(domain.GatewayState{
		Providers: providers,
		Routes:    []domain.Route{route},
		APIKeys:   []domain.APIKey{key},
	})
	server := NewServer(router, monitor.NewStore())

	call := func(model string) {
		t.Helper()
		body := `{"model":"` + model + `","stream":false,"messages":[{"role":"user","content":"hi"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer sk-gw-explicit")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Session_id", "same-session-id")
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("model=%q status=%d body=%s", model, rec.Code, rec.Body.String())
		}
	}

	// 同一个 session_id 下连续切换模型：每次必须精确按请求模型映射，绝不沿用前一次模型或写 sessionPin。
	call("p1")
	call("p2")
	call("m3")
	call("m-catalog")
	call("fast")
	call("m1")

	want := []hit{
		{provider: "prov1", model: "m1"},
		{provider: "prov2", model: "m2"},
		{provider: "prov1", model: "m3"},
		{provider: "prov2", model: "m-catalog"},
		{provider: "prov2", model: "m2"},
		{provider: "prov1", model: "m1"},
	}
	mu.Lock()
	got := append([]hit(nil), hits...)
	mu.Unlock()
	if len(got) != len(want) {
		t.Fatalf("hits len=%d want=%d (%#v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("turn %d hit=%+v, want %+v", i, got[i], want[i])
		}
	}
	sessionKey := sessionAffinityKey(
		httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil),
		map[string]any{"session_id": "same-session-id"},
		key.ID, route.ProviderID, key.ScheduleMode, key.FallbackProviderIDs...,
	)
	if pinned := server.sessionPins.sessionPin(sessionKey); pinned != "" {
		t.Fatalf("provider_index must never write sessionPin, got %q", pinned)
	}

	// Desktop 哈希别名指向第 2 行目录模型时也要正确反查，不被第 1 行 ModelOverride 盖掉。
	hashed := desktopModelAlias("m-catalog")
	resolved, _ := resolveConsumerModel(router, route, key, true, hashed)
	if resolved != "m-catalog" {
		t.Fatalf("desktop hash for row2 catalog model = %q, want m-catalog", resolved)
	}
}

// TestProviderIndexUnavailableModelFallsBackInConfiguredOrder 验证当请求的模型不可用时：
// 1) 依次按当前 Key 配置的第 1 行 Provider+Model、第 2 行 Provider+Model、第 3 行……辅助转换兜底；
// 2) 请求日志完整记录 "原请求模型 -> 实际转换模型"（例如 gpt-5.6-terra -> m1 / m2 / m3）。
func TestProviderIndexUnavailableModelFallsBackInConfiguredOrder(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var hits []string
	failSet := map[string]bool{}

	makeUpstream := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			model, _ := payload["model"].(string)
			key := name + ":" + model
			mu.Lock()
			hits = append(hits, key)
			shouldFail := failSet[key]
			mu.Unlock()
			if shouldFail {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"error":{"message":"upstream down"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "chatcmpl-fb", "object": "chat.completion",
				"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": key}}},
				"usage":   map[string]any{"prompt_tokens": 2, "completion_tokens": 1, "total_tokens": 3},
			})
		}))
	}

	up1 := makeUpstream("prov1")
	defer up1.Close()
	up2 := makeUpstream("prov2")
	defer up2.Close()

	providers := []domain.Provider{
		{
			ID: "prov1", Name: "prov1", Protocol: domain.ProtocolOpenAIChat,
			AuthType: domain.AuthTypeAPIKey, BaseURL: up1.URL + "/v1", APIKeySource: "literal:sk-1",
			DefaultModel: "stale-default",
			Models: []domain.Model{
				{ID: "m1", ProviderID: "prov1", Protocol: domain.ProtocolOpenAIChat},
				{ID: "m3", ProviderID: "prov1", Protocol: domain.ProtocolOpenAIChat},
			},
		},
		{
			ID: "prov2", Name: "prov2", Protocol: domain.ProtocolOpenAIChat,
			AuthType: domain.AuthTypeAPIKey, BaseURL: up2.URL + "/v1", APIKeySource: "literal:sk-2",
			DefaultModel: "m2",
			Models: []domain.Model{
				{ID: "m2", ProviderID: "prov2", Protocol: domain.ProtocolOpenAIChat},
			},
		},
	}
	route := domain.Route{ID: "r1", Name: "r1", ProviderID: "prov1", OutputProtocol: domain.ProtocolOpenAIChat, Enabled: true}
	key := domain.APIKey{
		ID:                  "k-fb",
		Name:                "fb",
		Key:                 "sk-gw-fb",
		RouteID:             route.ID,
		ModelOverride:       "m1",
		FallbackProviderIDs: []string{"prov2", "prov1"},
		FallbackModels:      []string{"m2", "m3"},
		ScheduleMode:        scheduleModeProviderIndex,
		Enabled:             true,
		StreamEnabled:       true,
	}
	router := NewRouter(domain.GatewayState{
		Providers: providers,
		Routes:    []domain.Route{route},
		APIKeys:   []domain.APIKey{key},
	})
	logs := monitor.NewStore()
	server := NewServer(router, logs)

	call := func(model string) *httptest.ResponseRecorder {
		body := `{"model":"` + model + `","stream":false,"messages":[{"role":"user","content":"hi"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer sk-gw-fb")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 1) 请求不存在的 gpt-5.6-terra -> 转成第 1 行 prov1 / m1，日志显示 gpt-5.6-terra -> m1
	if rec := call("gpt-5.6-terra"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "prov1:m1") {
		t.Fatalf("step 1 got status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2) 第 1 行 prov1:m1 不可用 -> 顺延到第 2 行 prov2:m2，日志显示 gpt-5.6-terra -> m2
	mu.Lock()
	failSet["prov1:m1"] = true
	mu.Unlock()
	if rec := call("gpt-5.6-terra"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "prov2:m2") {
		t.Fatalf("step 2 got status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3) 第 2 行 prov2:m2 也不可用 -> 顺延到第 3 行 prov1:m3，日志显示 gpt-5.6-terra -> m3
	mu.Lock()
	failSet["prov2:m2"] = true
	mu.Unlock()
	if rec := call("gpt-5.6-terra"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "prov1:m3") {
		t.Fatalf("step 3 got status=%d body=%s", rec.Code, rec.Body.String())
	}

	items := logs.Query(monitor.RequestLogQuery{Page: 1, PageSize: 10, Status: "all"}).Items
	if len(items) < 3 {
		t.Fatalf("expected >= 3 request logs, got %d", len(items))
	}
	wantLogs := []string{"gpt-5.6-terra -> m3", "gpt-5.6-terra -> m2", "gpt-5.6-terra -> m1"}
	for i, want := range wantLogs {
		if items[i].Model != want {
			t.Fatalf("log[%d].Model = %q, want %q", i, items[i].Model, want)
		}
	}
}
