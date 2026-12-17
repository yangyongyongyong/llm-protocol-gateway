package gateway

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

func quotaFloatPtr(value float64) *float64 {
	return &value
}

func quotaTestPort(t *testing.T, rawURL string) int {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatalf("invalid test server port %q: %v", parsed.Port(), err)
	}
	return port
}

func quotaTestProvider(port int, quotaPath string) domain.Provider {
	return domain.Provider{
		ID:           "quota-test",
		Name:         "Quota Test",
		Protocol:     domain.ProtocolOpenAIResponses,
		BaseURL:      "http://127.0.0.1:" + strconv.Itoa(port) + "/v1",
		APIKeySource: "literal:sk-quota-secret",
		ProviderScript: &domain.ProviderScript{
			Language:   "python",
			Entrypoint: "adapter.py",
			Source:     "print('/v1/quota')",
			QuotaPath:  quotaPath,
			ListenPort: port,
		},
	}
}

func quotaTestRequest(providerID, suffix string) *http.Request {
	request := httptest.NewRequest(http.MethodGet, "/__providers/"+providerID+"/script/quota"+suffix, nil)
	request.SetPathValue("id", providerID)
	return request.WithContext(context.WithValue(request.Context(), authContextKey{}, adminIdentity()))
}

func TestProviderScriptQuotaEndpointAndCache(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/v1/quota" {
			t.Errorf("quota request = %s %s, want GET /v1/quota", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"available": true,
			"title":     "公司月度 API 额度",
			"plan":      "月度套餐",
			"currency":  "USD",
			"total":     100.0,
			"used":      89.849036,
			"remaining": 10.150964,
			"resetsAt":  "2026-12-31T00:00:00Z",
			"message":   "额度正常",
			"windows":   []any{map[string]any{"id": "monthly", "label": "月度额度", "total": 100.0, "remaining": 10.150964}},
		})
	}))
	defer upstream.Close()
	port := quotaTestPort(t, upstream.URL)
	provider := quotaTestProvider(port, "/v1/quota")
	server := NewServer(NewRouter(domain.GatewayState{Providers: []domain.Provider{provider}}), monitor.NewStore())

	call := func(suffix string) domain.ProviderScriptQuotaReport {
		t.Helper()
		recorder := httptest.NewRecorder()
		server.handleProviderScriptQuota(recorder, quotaTestRequest(provider.ID, suffix))
		if recorder.Code != http.StatusOK {
			t.Fatalf("quota response status = %d, body = %s", recorder.Code, recorder.Body.String())
		}
		var report domain.ProviderScriptQuotaReport
		if err := json.Unmarshal(recorder.Body.Bytes(), &report); err != nil {
			t.Fatalf("decode quota report: %v (body=%s)", err, recorder.Body.String())
		}
		return report
	}

	report := call("")
	if !report.Available || report.Title != "公司月度 API 额度" || report.Plan != "月度套餐" || report.Currency != "USD" {
		t.Fatalf("unexpected quota report: %+v", report)
	}
	if report.Total == nil || math.Abs(*report.Total-100) > 1e-9 || report.Used == nil || math.Abs(*report.Used-89.849036) > 1e-9 {
		t.Fatalf("quota amounts not preserved: %+v", report)
	}
	if report.UsedPercent == nil || report.RemainingPercent == nil || math.Abs(*report.UsedPercent-89.849036) > 1e-6 {
		t.Fatalf("quota percentages were not derived: %+v", report)
	}
	if report.FetchedAt == "" || len(report.Windows) != 1 || report.Windows[0].UsedPercent == nil {
		t.Fatalf("quota metadata/windows missing: %+v", report)
	}

	_ = call("")
	if got := calls.Load(); got != 1 {
		t.Fatalf("cached request called upstream %d times, want 1", got)
	}
	_ = call("?refresh=1")
	if got := calls.Load(); got != 2 {
		t.Fatalf("refresh request called upstream %d times, want 2", got)
	}
}

func TestProviderScriptQuotaMissingCapabilityAndErrors(t *testing.T) {
	provider := domain.Provider{
		ID:             "no-quota",
		Name:           "No Quota",
		Protocol:       domain.ProtocolOpenAIResponses,
		ProviderScript: &domain.ProviderScript{Language: "python", Entrypoint: "adapter.py", Source: "print('ok')"},
	}
	server := NewServer(NewRouter(domain.GatewayState{Providers: []domain.Provider{provider}}), monitor.NewStore())
	recorder := httptest.NewRecorder()
	server.handleProviderScriptQuota(recorder, quotaTestRequest(provider.ID, ""))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("provider without quotaPath status = %d, want 404", recorder.Code)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"quota rejected sk-quota-secret"}}`))
	}))
	defer upstream.Close()
	port := quotaTestPort(t, upstream.URL)
	failing := quotaTestProvider(port, "/v1/quota")
	server = NewServer(NewRouter(domain.GatewayState{Providers: []domain.Provider{failing}}), monitor.NewStore())
	recorder = httptest.NewRecorder()
	server.handleProviderScriptQuota(recorder, quotaTestRequest(failing.ID, ""))
	if recorder.Code != http.StatusOK {
		t.Fatalf("quota failure envelope status = %d, want 200", recorder.Code)
	}
	var report domain.ProviderScriptQuotaReport
	if err := json.Unmarshal(recorder.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Available || !strings.Contains(report.Error, "quota endpoint returned HTTP 401") {
		t.Fatalf("unexpected failure report: %+v", report)
	}
	if strings.Contains(report.Error, "sk-quota-secret") || !strings.Contains(report.Error, "<redacted>") {
		t.Fatalf("quota error leaked secret: %q", report.Error)
	}
}

func TestProviderScriptQuotaCapabilityAndMonitoringSnapshot(t *testing.T) {
	provider := quotaTestProvider(19001, "/v1/quota")
	if !providerHasQuotaHandler(provider) {
		t.Fatal("provider with quotaPath should expose quota capability")
	}
	without := provider
	without.ProviderScript = &domain.ProviderScript{Source: "print('ok')"}
	if providerHasQuotaHandler(without) {
		t.Fatal("provider without quotaPath must not claim quota support")
	}

	now := time.Date(2026, 12, 17, 4, 0, 0, 0, time.UTC)
	report := domain.ProviderScriptQuotaReport{
		Available: true,
		Total:     quotaFloatPtr(100),
		Used:      quotaFloatPtr(85),
		Remaining: quotaFloatPtr(15),
		Windows: []domain.ProviderScriptQuotaWindow{
			{ID: "monthly", Total: quotaFloatPtr(100), UsedPercent: quotaFloatPtr(90), ResetsAt: "2027-01-01T00:00:00Z"},
			{ID: "weekly", Total: quotaFloatPtr(50), UsedPercent: quotaFloatPtr(20)},
		},
	}
	snapshot := providerScriptQuotaSnapshot(report, "company-monthly-api", now)
	if snapshot.Source != "company-monthly-api" || snapshot.Ratio < 0.0999 || snapshot.Ratio > 0.1001 {
		t.Fatalf("unexpected quota snapshot: %+v", snapshot)
	}
	if snapshot.Limit != 100 || snapshot.Remaining < 9.99 || snapshot.Remaining > 10.01 {
		t.Fatalf("snapshot amount mapping = %+v", snapshot)
	}
	if len(snapshot.Windows) != 2 || snapshot.ExpiresAt.IsZero() {
		t.Fatalf("snapshot windows/reset missing: %+v", snapshot)
	}

	unavailable := providerScriptQuotaSnapshot(domain.ProviderScriptQuotaReport{Available: false}, "x", now)
	if unavailable.Ratio != -1 || unavailable.Available() {
		t.Fatalf("unavailable quota must keep Ratio=-1: %+v", unavailable)
	}
}

func TestProviderScriptQuotaPathRBAC(t *testing.T) {
	if !isUserProviderUsagePath("/__providers/p1/script/quota") {
		t.Fatal("script quota path should be readable by provider viewers")
	}
	if isUserProviderUsagePath("/__providers/p1/script/status") {
		t.Fatal("script status must not be exposed as a usage path")
	}
	if !isUserAllowedPath(http.MethodGet, "/__providers/p1/script/quota") {
		t.Fatal("script quota path should be in the normal user whitelist")
	}
	perm := providerRoutePermission(http.MethodGet, "/__providers/p1/script/quota")
	if perm == nil || *perm != domain.PermProvidersView {
		t.Fatalf("script quota permission = %v, want providers.view", perm)
	}
}
