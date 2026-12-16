package gateway

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

// commandCodeUsageFixture 返回与 cc-switch 解析器对齐的最小控制面响应。
func commandCodeUsageFixture() (map[string]any, map[string]any, map[string]any) {
	credits := map[string]any{
		"credits": map[string]any{
			"monthlyCredits":   30.0,
			"purchasedCredits": 10.0,
			"freeCredits":      5.0,
			"planId":           "pro",
		},
		"windowLimits": map[string]any{
			"limited": true,
			"fiveHour": map[string]any{
				"used":    20.0,
				"cap":     100.0,
				"resetAt": "2026-12-16T12:00:00Z",
			},
			"weekly": map[string]any{
				"used":    "50",
				"cap":     "200",
				"resetAt": float64(1797393600000),
			},
		},
	}
	subscription := map[string]any{
		"data": map[string]any{
			"planId":             "pro-monthly",
			"currentPeriodStart": "2026-12-01T00:00:00Z",
			"currentPeriodEnd":   "2027-01-01T00:00:00Z",
		},
	}
	summary := map[string]any{"totalCost": 55.0}
	return credits, subscription, summary
}

// TestCommandCodeUsageFromResponses 验证三档窗口、账期重置时间和月度口径。
func TestCommandCodeUsageFromResponses(t *testing.T) {
	credits, subscription, summary := commandCodeUsageFixture()
	report := commandCodeUsageFromResponses(credits, subscription, summary)
	if !report.Available || report.Error != "" || report.FetchedAt == "" {
		t.Fatalf("unexpected report: %+v", report)
	}
	if report.Plan != "pro-monthly" {
		t.Fatalf("plan = %q, want pro-monthly", report.Plan)
	}
	if report.FiveHour == nil || report.FiveHour.Utilization != 20 {
		t.Fatalf("five hour = %+v", report.FiveHour)
	}
	if report.Weekly == nil || report.Weekly.Utilization != 25 {
		t.Fatalf("weekly = %+v", report.Weekly)
	}
	// remaining=45, spent=55 -> monthly utilization=55%.
	if report.Monthly == nil || math.Abs(report.Monthly.Utilization-55) > 1e-9 {
		t.Fatalf("monthly = %+v", report.Monthly)
	}
	if report.Monthly.ResetsAt != "2027-01-01T00:00:00Z" {
		t.Fatalf("monthly reset = %q", report.Monthly.ResetsAt)
	}
}

// TestCommandCodeUsageZeroBalance 验证没有余额且没有消费时显示 100% 已用，
// 不能误画成「剩余 100%」。
func TestCommandCodeUsageZeroBalance(t *testing.T) {
	credits := map[string]any{
		"credits":      map[string]any{"monthlyCredits": 0.0, "purchasedCredits": 0.0, "freeCredits": 0.0},
		"windowLimits": map[string]any{"limited": false},
	}
	report := commandCodeUsageFromResponses(credits, map[string]any{"data": map[string]any{}}, map[string]any{"totalCost": 0.0})
	if !report.Available || report.Monthly == nil || report.Monthly.Utilization != 100 {
		t.Fatalf("unexpected zero-balance report: %+v", report)
	}
}

// TestCommandCodeUsageMissingCredits 验证异常响应不会被当成可用额度。
func TestCommandCodeUsageMissingCredits(t *testing.T) {
	report := commandCodeUsageFromResponses(map[string]any{}, map[string]any{}, map[string]any{"totalCost": 1.0})
	if report.Available || !strings.Contains(report.Error, "credits") {
		t.Fatalf("unexpected malformed report: %+v", report)
	}
}

// TestFetchCommandCodeUsageUsesAlphaEndpoints 验证固定域名、四个控制面请求、
// orgId/since 参数和 Bearer 鉴权。
func TestFetchCommandCodeUsageUsesAlphaEndpoints(t *testing.T) {
	credits, subscription, summary := commandCodeUsageFixture()
	var paths []string
	probe := useProbeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if got := r.Header.Get("Authorization"); got != "Bearer cc-key" {
			t.Fatalf("Authorization = %q", got)
		}
		query, _ := url.ParseQuery(r.URL.RawQuery)
		switch r.URL.Path {
		case "/alpha/whoami":
			if query.Get("limits") != "1" {
				t.Fatalf("whoami limits = %q", query.Get("limits"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"org": map[string]any{"id": "org-1"}})
		case "/alpha/billing/credits":
			if query.Get("orgId") != "org-1" {
				t.Fatalf("credits orgId = %q", query.Get("orgId"))
			}
			_ = json.NewEncoder(w).Encode(credits)
		case "/alpha/billing/subscriptions":
			if query.Get("orgId") != "org-1" {
				t.Fatalf("subscriptions orgId = %q", query.Get("orgId"))
			}
			_ = json.NewEncoder(w).Encode(subscription)
		case "/alpha/usage/summary":
			if query.Get("orgId") != "org-1" || query.Get("since") != "2026-12-01T00:00:00Z" {
				t.Fatalf("summary query = %q", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(summary)
		default:
			http.NotFound(w, r)
		}
	}))
	report, err := fetchCommandCodeUsage(context.Background(), "cc-key")
	if err != nil {
		t.Fatal(err)
	}
	if probe.lastHost != "api.commandcode.ai" {
		t.Fatalf("queried host = %q, want api.commandcode.ai", probe.lastHost)
	}
	if len(paths) != 4 || paths[0] != "/alpha/whoami" || paths[3] != "/alpha/usage/summary" {
		t.Fatalf("paths = %#v", paths)
	}
	if !report.Available || report.Plan != "pro-monthly" || report.FiveHour == nil || report.Weekly == nil {
		t.Fatalf("unexpected fetched report: %+v", report)
	}
}

// TestFetchCommandCodeUsageAuthFailureAndEmptyKey 验证鉴权失败和空 Key 只返回面板错误。
func TestFetchCommandCodeUsageAuthFailureAndEmptyKey(t *testing.T) {
	useProbeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	report, err := fetchCommandCodeUsage(context.Background(), "cc-bad")
	if err != nil {
		t.Fatal(err)
	}
	if report.Available || !strings.Contains(report.Error, "401") {
		t.Fatalf("unexpected auth report: %+v", report)
	}
	missing, err := fetchCommandCodeUsage(context.Background(), " ")
	if err != nil || missing.Available || missing.Error == "" {
		t.Fatalf("unexpected empty-key report: %+v / %v", missing, err)
	}
}

// TestCommandCodeQuotaSnapshotUsesWorstWindow 验证监控快照使用最紧的窗口。
func TestCommandCodeQuotaSnapshotUsesWorstWindow(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	report := CommandCodeUsageReport{Available: true,
		FiveHour: &CommandCodeUsageBucket{Utilization: 10, ResetsAt: "2026-12-16T13:00:00Z"},
		Weekly:   &CommandCodeUsageBucket{Utilization: 20, ResetsAt: "2026-12-20T00:00:00Z"},
		Monthly:  &CommandCodeUsageBucket{Utilization: 60, ResetsAt: "2027-01-01T00:00:00Z"},
	}
	snapshot := commandCodeQuotaSnapshot(report, now)
	if snapshot == nil || snapshot.Source != "command-code" {
		t.Fatalf("unexpected snapshot: %+v", snapshot)
	}
	if snapshot.Ratio < 0.3999 || snapshot.Ratio > 0.4001 {
		t.Fatalf("ratio = %f, want 0.4", snapshot.Ratio)
	}
	if len(snapshot.Windows) != 3 || snapshot.Windows[2].Key != "monthly" {
		t.Fatalf("windows = %+v", snapshot.Windows)
	}
}

// TestCommandCodeUsagePathAllowedForUsers 验证卡片额度接口对 Provider 所有者开放。
func TestCommandCodeUsagePathAllowedForUsers(t *testing.T) {
	if !isUserProviderUsagePath("/__providers/p1/command-code/usage") {
		t.Fatal("expected the Command Code usage path to be readable by owners")
	}
	if isUserProviderUsagePath("/__providers/p1/command-code/other") {
		t.Fatal("only the usage sub-path should be allowed")
	}
}

// TestProviderHasQuotaHandlerCommandCodeNeedsKey 验证没有 Key 时不声称支持额度。
func TestProviderHasQuotaHandlerCommandCodeNeedsKey(t *testing.T) {
	provider := domain.Provider{AuthType: domain.AuthTypeAPIKey, BaseURL: "https://api.commandcode.ai/provider/v1"}
	if providerHasQuotaHandler(provider) {
		t.Fatal("a Command Code provider without a key must not claim quota support")
	}
	provider.APIKeySource = "literal:cc-test"
	if !providerHasQuotaHandler(provider) {
		t.Fatal("a configured Command Code provider should expose quota support")
	}
}
