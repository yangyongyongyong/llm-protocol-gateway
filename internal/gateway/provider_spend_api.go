package gateway

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

// providerSpendItem 描述单个 Provider 在指定日期的消费与用量摘要。
type providerSpendItem struct {
	ProviderID       string  `json:"providerId"`
	ProviderName     string  `json:"providerName"`
	Protocol         string  `json:"protocol,omitempty"`
	AuthType         string  `json:"authType,omitempty"`
	Disabled         bool    `json:"disabled"`
	Deleted          bool    `json:"deleted,omitempty"`
	RequestCount     int64   `json:"requestCount"`
	PricedCount      int64   `json:"pricedCount"`
	UnpricedCount    int64   `json:"unpricedCount"`
	CostMicros       int64   `json:"costMicros"`
	CostUSD          float64 `json:"costUsd"`
	InputTokens      int64   `json:"inputTokens"`
	OutputTokens     int64   `json:"outputTokens"`
	CacheTokens      int64   `json:"cacheTokens"`
	CacheWriteTokens int64   `json:"cacheWriteTokens"`
}

// providerSpendResponse 是 Provider 花费查询接口的统一返回结构。
type providerSpendResponse struct {
	Date               string              `json:"date"`
	Timezone           string              `json:"timezone"`
	Currency           string              `json:"currency"`
	Scope              string              `json:"scope"`
	TotalCostMicros    int64               `json:"totalCostMicros"`
	TotalCostUSD       float64             `json:"totalCostUsd"`
	TotalRequestCount  int64               `json:"totalRequestCount"`
	TotalPricedCount   int64               `json:"totalPricedCount"`
	TotalUnpricedCount int64               `json:"totalUnpricedCount"`
	Providers          []providerSpendItem `json:"providers"`
	UpdatedAt          string              `json:"updatedAt"`
}

// apiKeyBindingRow 描述一条 API Key 调度链（p1..pN）的序号绑定、模型解析与今日花费。
type apiKeyBindingRow struct {
	Index                int      `json:"index"`
	Alias                string   `json:"alias"`
	Aliases              []string `json:"aliases"`
	ProviderID           string   `json:"providerId"`
	ProviderName         string   `json:"providerName,omitempty"`
	Protocol             string   `json:"protocol,omitempty"`
	Disabled             bool     `json:"disabled"`
	Deleted              bool     `json:"deleted,omitempty"`
	Missing              bool     `json:"missing,omitempty"`
	Allowed              bool     `json:"allowed"`
	ModelOverride        string   `json:"modelOverride,omitempty"`
	ProviderDefaultModel string   `json:"providerDefaultModel,omitempty"`
	EffectiveModel       string   `json:"effectiveModel,omitempty"`
	MappedModel          string   `json:"mappedModel,omitempty"`
	ModelReady           bool     `json:"modelReady"`
	TodayCostMicros      int64    `json:"todayCostMicros"`
	TodayCostUSD         float64  `json:"todayCostUsd"`
	TodayRequestCount    int64    `json:"todayRequestCount"`
	TodayPricedCount     int64    `json:"todayPricedCount"`
	TodayUnpricedCount   int64    `json:"todayUnpricedCount"`
}

// apiKeyBindingsView 描述单把 API Key 的调度配置与完整序号绑定清单（绝不含明文密钥）。
type apiKeyBindingsView struct {
	ID                    string             `json:"id"`
	Name                  string             `json:"name"`
	Enabled               bool               `json:"enabled"`
	ScheduleMode          string             `json:"scheduleMode"`
	ProviderIndexActive   bool               `json:"providerIndexActive"`
	RouteID               string             `json:"routeId"`
	RouteName             string             `json:"routeName,omitempty"`
	ActiveProviderID      string             `json:"activeProviderId,omitempty"`
	ThinkingDepthOverride string             `json:"thinkingDepthOverride,omitempty"`
	MaxOutputTokens       int                `json:"maxOutputTokens,omitempty"`
	Bindings              []apiKeyBindingRow `json:"bindings"`
}

// microsToUSD 将整型微美元（1e-6 USD）精确换算为最多 6 位小数的美元浮点数。
func microsToUSD(micros int64) float64 {
	return math.Round(float64(micros)) / 1_000_000
}

// parseSpendDateWindow 解析查询日期（默认服务器本地时区今天），返回日期字符串、当日零点及次日零点。
func parseSpendDateWindow(rawDate string, now time.Time) (string, time.Time, time.Time, bool, error) {
	localNow := now.Local()
	loc := localNow.Location()
	todayStart := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc)
	trimmed := strings.TrimSpace(rawDate)
	if trimmed == "" {
		return todayStart.Format("2006-01-02"), todayStart, todayStart.AddDate(0, 0, 1), true, nil
	}
	parsed, err := time.ParseInLocation("2006-01-02", trimmed, loc)
	if err != nil {
		return "", time.Time{}, time.Time{}, false, fmt.Errorf("invalid date %q (expected YYYY-MM-DD)", trimmed)
	}
	dayStart := time.Date(parsed.Year(), parsed.Month(), parsed.Day(), 0, 0, 0, 0, loc)
	isToday := dayStart.Equal(todayStart)
	return dayStart.Format("2006-01-02"), dayStart, dayStart.AddDate(0, 0, 1), isToday, nil
}

// spendQueryBool 判断 HTTP 查询参数是否为真值（1 / true / yes）。
func spendQueryBool(raw string) bool {
	trimmed := strings.TrimSpace(strings.ToLower(raw))
	return trimmed == "1" || trimmed == "true" || trimmed == "yes"
}

// flushUsageBestEffort 在读取实时花费前尽力冲刷队列中刚结束的用量事件，避免预算判断滞后。
func (s *Server) flushUsageBestEffort(ctx context.Context) {
	if s == nil || s.logs == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	flushCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = s.logs.FlushUsage(flushCtx)
}

// providerStatsForDateWindow 读取指定日期窗口内各 Provider 的用量统计（全站或按指定 Key 集合隔离）。
func (s *Server) providerStatsForDateWindow(now, dayStart, dayEnd time.Time, isToday bool, keyIDs []string, scopeToKeys bool) map[string]monitor.ProviderDayStats {
	out := map[string]monitor.ProviderDayStats{}
	if s == nil || s.logs == nil {
		return out
	}
	var rows []monitor.ProviderDayStats
	if scopeToKeys {
		if len(keyIDs) > 0 {
			if isToday {
				rows = s.logs.TodayProviderStatsForKeys(now, keyIDs)
			} else {
				snap := s.logs.UsageStatsRangeForKeys(now, dayStart, dayEnd, keyIDs)
				if snap.Range != nil {
					rows = snap.Range.ByProvider
				}
			}
		}
	} else {
		if isToday {
			rows = s.logs.TodayStats(now).ByProvider
		} else {
			snap := s.logs.UsageStatsRange(now, dayStart, dayEnd)
			if snap.Range != nil {
				rows = snap.Range.ByProvider
			}
		}
	}
	if len(rows) == 0 && s.requestLogStore != nil && (!scopeToKeys || len(keyIDs) > 0) {
		var dbLogs []monitor.RequestLog
		if scopeToKeys {
			dbLogs = s.loadRequestLogsForStatsForKeys(dayStart, dayEnd, keyIDs, requestStatsLogLimit)
		} else {
			dbLogs = s.loadRequestLogsForStats(dayStart, dayEnd, requestStatsLogLimit)
		}
		if len(dbLogs) > 0 {
			rStats := monitor.AggregateLogsInRange(dbLogs, dayStart, dayEnd, dayStart.Format("2006-01-02"))
			rows = rStats.ByProvider
		}
	}
	for _, row := range rows {
		if id := strings.TrimSpace(row.ProviderID); id != "" {
			out[id] = row
		}
	}
	return out
}

// buildProviderSpendResponse 按可见 Provider 集合与日期统计组装各 Provider 花费清单及汇总。
func (s *Server) buildProviderSpendResponse(
	dateStr string,
	now time.Time,
	scopeLabel string,
	state domain.GatewayState,
	statsByProvider map[string]monitor.ProviderDayStats,
	includeProvider func(domain.Provider) bool,
	includeOrphanStats bool,
	filterProviderID string,
	activeOnly bool,
) providerSpendResponse {
	filterProviderID = strings.TrimSpace(filterProviderID)
	providerByID := make(map[string]domain.Provider, len(state.Providers))
	for _, p := range state.Providers {
		providerByID[p.ID] = p
	}

	items := make([]providerSpendItem, 0, len(state.Providers))
	seen := make(map[string]bool, len(state.Providers))

	appendItem := func(p domain.Provider, hasProvider bool, stats monitor.ProviderDayStats) {
		id := strings.TrimSpace(p.ID)
		if id == "" {
			id = strings.TrimSpace(stats.ProviderID)
		}
		if id == "" || seen[id] {
			return
		}
		if filterProviderID != "" && id != filterProviderID {
			return
		}
		if activeOnly && stats.RequestCount == 0 && stats.CostMicros == 0 {
			return
		}
		seen[id] = true
		unpriced := stats.RequestCount - stats.PricedCount
		if unpriced < 0 {
			unpriced = 0
		}
		name := strings.TrimSpace(p.Name)
		if name == "" {
			name = id
		}
		item := providerSpendItem{
			ProviderID:       id,
			ProviderName:     name,
			Protocol:         string(p.Protocol),
			AuthType:         strings.TrimSpace(p.AuthType),
			Disabled:         p.Disabled,
			Deleted:          !hasProvider || p.Deleted,
			RequestCount:     stats.RequestCount,
			PricedCount:      stats.PricedCount,
			UnpricedCount:    unpriced,
			CostMicros:       stats.CostMicros,
			CostUSD:          microsToUSD(stats.CostMicros),
			InputTokens:      stats.InputTokens,
			OutputTokens:     stats.OutputTokens,
			CacheTokens:      stats.CacheTokens,
			CacheWriteTokens: stats.CacheWriteTokens,
		}
		items = append(items, item)
	}

	for _, p := range state.Providers {
		if !includeProvider(p) {
			continue
		}
		appendItem(p, true, statsByProvider[p.ID])
	}
	if includeOrphanStats {
		for id, stats := range statsByProvider {
			if seen[id] {
				continue
			}
			p, ok := providerByID[id]
			appendItem(p, ok, stats)
		}
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].CostMicros != items[j].CostMicros {
			return items[i].CostMicros > items[j].CostMicros
		}
		if items[i].RequestCount != items[j].RequestCount {
			return items[i].RequestCount > items[j].RequestCount
		}
		return items[i].ProviderID < items[j].ProviderID
	})

	var totalCost int64
	var totalReqs, totalPriced, totalUnpriced int64
	for _, item := range items {
		totalCost += item.CostMicros
		totalReqs += item.RequestCount
		totalPriced += item.PricedCount
		totalUnpriced += item.UnpricedCount
	}

	locName, _ := now.Local().Zone()
	if tz := now.Local().Location().String(); tz != "" && tz != "Local" {
		locName = tz
	}
	return providerSpendResponse{
		Date:               dateStr,
		Timezone:           locName,
		Currency:           "USD",
		Scope:              scopeLabel,
		TotalCostMicros:    totalCost,
		TotalCostUSD:       microsToUSD(totalCost),
		TotalRequestCount:  totalReqs,
		TotalPricedCount:   totalPriced,
		TotalUnpricedCount: totalUnpriced,
		Providers:          items,
		UpdatedAt:          now.Local().Format(time.RFC3339),
	}
}

// handleProviderSpend 返回每个 Provider 今日（或指定日期）的实时消费金额与用量。
// 本机回环请求与控制台管理员可看全站消费；受限账号仅看有权限的 Provider 与自有 Key 流量。
func (s *Server) handleProviderSpend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	now := time.Now()
	dateStr, dayStart, dayEnd, isToday, err := parseSpendDateWindow(r.URL.Query().Get("date"), now)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.flushUsageBestEffort(r.Context())

	state := s.router.State()
	principal := s.requestPrincipal(r)
	identity := s.requestIdentity(r)
	filterProviderID := strings.TrimSpace(r.URL.Query().Get("providerId"))
	activeOnly := spendQueryBool(r.URL.Query().Get("activeOnly"))

	if principal.scopeOf() != domain.ScopeAll {
		allowed := s.allowedProviderIDsForPrincipal(principal)
		keyIDs := s.ownedKeyIDsForUsage(identity.UserID)
		statsByProvider := s.providerStatsForDateWindow(now, dayStart, dayEnd, isToday, keyIDs, true)
		resp := s.buildProviderSpendResponse(
			dateStr,
			now,
			"own",
			state,
			statsByProvider,
			func(p domain.Provider) bool {
				return !p.Deleted && allowed[p.ID]
			},
			false,
			filterProviderID,
			activeOnly,
		)
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, resp)
		return
	}

	statsByProvider := s.providerStatsForDateWindow(now, dayStart, dayEnd, isToday, nil, false)
	resp := s.buildProviderSpendResponse(
		dateStr,
		now,
		"all",
		state,
		statsByProvider,
		func(p domain.Provider) bool {
			return !p.Deleted
		},
		true,
		filterProviderID,
		activeOnly,
	)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, resp)
}

// handlePeerProviderSpend 供已注册的下游网关（Authorization: Bearer gwpeer-...）读取
// 其被授权 Provider 在父网关上的今日（或指定日期）全量消费，方便下游按消费额调度或限流。
func (s *Server) handlePeerProviderSpend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	account, ok := s.requirePeer(w, r)
	if !ok {
		return
	}
	s.touchPeerSeen(account)

	now := time.Now()
	dateStr, dayStart, dayEnd, isToday, err := parseSpendDateWindow(r.URL.Query().Get("date"), now)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.flushUsageBestEffort(r.Context())

	p := s.principalForUserID(account.User.ID)
	allowed := s.allowedProviderIDsForPrincipal(p)
	state := s.router.State()
	statsByProvider := s.providerStatsForDateWindow(now, dayStart, dayEnd, isToday, nil, false)
	filterProviderID := strings.TrimSpace(r.URL.Query().Get("providerId"))
	activeOnly := spendQueryBool(r.URL.Query().Get("activeOnly"))

	resp := s.buildProviderSpendResponse(
		dateStr,
		now,
		"peer_granted",
		state,
		statsByProvider,
		func(provider domain.Provider) bool {
			return !provider.Disabled && !provider.Deleted && allowed[provider.ID]
		},
		false,
		filterProviderID,
		activeOnly,
	)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, resp)
}

// providerIndexAliasesForRow 返回指定 1-based 行号对应的所有模型别名（pN 与 default 别名）。
func providerIndexAliasesForRow(rowIndex int) []string {
	aliases := []string{
		fmt.Sprintf("p%d", rowIndex),
		fmt.Sprintf("p%d[1m]", rowIndex),
		fmt.Sprintf("p%d[4m]", rowIndex),
	}
	if rowIndex == 1 {
		aliases = append([]string{"default", "default[1m]", "default[4m]"}, aliases...)
	}
	return aliases
}

// buildAPIKeyBindingsView 解析单把 API Key 的全部链路行（p1..pN）、绑定模型及当日消费金额。
func (s *Server) buildAPIKeyBindingsView(
	key domain.APIKey,
	routesByID map[string]domain.Route,
	providersByID map[string]domain.Provider,
	statsByProvider map[string]monitor.ProviderDayStats,
) apiKeyBindingsView {
	route := routesByID[strings.TrimSpace(key.RouteID)]
	entries := apiKeyProviderEntries(route.ProviderID, key)
	rows := make([]apiKeyBindingRow, 0, len(entries))
	for i, entry := range entries {
		rowNum := i + 1
		p, exists := providersByID[entry.ProviderID]
		stats := statsByProvider[entry.ProviderID]
		unpriced := stats.RequestCount - stats.PricedCount
		if unpriced < 0 {
			unpriced = 0
		}
		modelOverride := strings.TrimSpace(entry.ModelOverride)
		defaultModel := strings.TrimSpace(p.DefaultModel)
		effectiveModel := firstNonEmpty(modelOverride, defaultModel)
		mappedModel := ""
		if exists && effectiveModel != "" {
			mappedModel = applyProviderModelMapping(p, effectiveModel)
		}
		allowed := false
		if exists && !p.Disabled && !p.Deleted {
			allowed = s.providerAllowedForKeyOwner(key, entry.ProviderID)
		}
		rows = append(rows, apiKeyBindingRow{
			Index:                rowNum,
			Alias:                fmt.Sprintf("p%d", rowNum),
			Aliases:              providerIndexAliasesForRow(rowNum),
			ProviderID:           entry.ProviderID,
			ProviderName:         strings.TrimSpace(p.Name),
			Protocol:             string(p.Protocol),
			Disabled:             p.Disabled,
			Deleted:              p.Deleted,
			Missing:              !exists,
			Allowed:              allowed,
			ModelOverride:        modelOverride,
			ProviderDefaultModel: defaultModel,
			EffectiveModel:       effectiveModel,
			MappedModel:          mappedModel,
			ModelReady:           exists && !p.Deleted && effectiveModel != "",
			TodayCostMicros:      stats.CostMicros,
			TodayCostUSD:         microsToUSD(stats.CostMicros),
			TodayRequestCount:    stats.RequestCount,
			TodayPricedCount:     stats.PricedCount,
			TodayUnpricedCount:   unpriced,
		})
	}
	return apiKeyBindingsView{
		ID:                    key.ID,
		Name:                  key.Name,
		Enabled:               key.Enabled,
		ScheduleMode:          strings.TrimSpace(key.ScheduleMode),
		ProviderIndexActive:   isScheduleModeProviderIndex(key.ScheduleMode),
		RouteID:               key.RouteID,
		RouteName:             route.Name,
		ActiveProviderID:      key.ActiveProviderID,
		ThinkingDepthOverride: key.ThinkingDepthOverride,
		MaxOutputTokens:       key.MaxOutputTokens,
		Bindings:              rows,
	}
}

// handleAPIKeyBindings 查询可见 API Key 的 provider_index 序号绑定（p1..pN 对应的 Provider 与模型），
// 同时附带各绑定的 Provider 今日消费金额，供控制台与 gatewayctl 脚本按序号决策调用。
func (s *Server) handleAPIKeyBindings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	now := time.Now()
	dateStr, dayStart, dayEnd, isToday, err := parseSpendDateWindow(r.URL.Query().Get("date"), now)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.flushUsageBestEffort(r.Context())

	principal := s.requestPrincipal(r)
	identity := s.requestIdentity(r)
	state := s.router.State()

	var statsByProvider map[string]monitor.ProviderDayStats
	if principal.scopeOf() != domain.ScopeAll {
		keyIDs := s.ownedKeyIDsForUsage(identity.UserID)
		statsByProvider = s.providerStatsForDateWindow(now, dayStart, dayEnd, isToday, keyIDs, true)
	} else {
		statsByProvider = s.providerStatsForDateWindow(now, dayStart, dayEnd, isToday, nil, false)
	}

	routesByID := make(map[string]domain.Route, len(state.Routes))
	for _, route := range state.Routes {
		routesByID[route.ID] = route
	}
	providersByID := make(map[string]domain.Provider, len(state.Providers))
	for _, p := range state.Providers {
		providersByID[p.ID] = p
	}

	filterID := strings.TrimSpace(r.URL.Query().Get("id"))
	filterName := strings.TrimSpace(r.URL.Query().Get("name"))
	visibleKeys := keysVisibleTo(principal, state.APIKeys)
	out := make([]apiKeyBindingsView, 0, len(visibleKeys))
	for _, key := range visibleKeys {
		if filterID != "" && key.ID != filterID {
			continue
		}
		if filterName != "" && !strings.EqualFold(strings.TrimSpace(key.Name), filterName) {
			continue
		}
		out = append(out, s.buildAPIKeyBindingsView(key, routesByID, providersByID, statsByProvider))
	}
	if (filterID != "" || filterName != "") && len(out) == 0 {
		writeOpenAIError(w, http.StatusNotFound, "api key not found")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"date":      dateStr,
		"currency":  "USD",
		"keys":      out,
		"count":     len(out),
		"updatedAt": now.Local().Format(time.RFC3339),
	})
}

// handleAPIKeyProviderSpend 供持有模型 API Key（sk-gw-...）的下游程序在公网/内网 API 入口直接查询：
// 仅返回该 Key 自身链路绑定到的 Provider 序号（p1..pN）、绑定模型及当日消费金额，绝不暴露其它账号与密钥。
func (s *Server) handleAPIKeyProviderSpend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	token := extractConsumerAPIKey(r)
	if token == "" {
		writeOpenAIError(w, http.StatusUnauthorized, "missing api key")
		return
	}
	key, ok := s.router.APIKeyByToken(token)
	if !ok {
		writeOpenAIError(w, http.StatusUnauthorized, "invalid api key")
		return
	}

	now := time.Now()
	dateStr, dayStart, dayEnd, isToday, err := parseSpendDateWindow(r.URL.Query().Get("date"), now)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.flushUsageBestEffort(r.Context())

	state := s.router.State()
	ownerID := strings.TrimSpace(key.OwnerUserID)
	ownerIsScopeAll := ownerID == "" || ownerID == legacyAdminUserID || ownerID == s.adminOwnerID()
	if !ownerIsScopeAll && s.userStore != nil {
		p := s.principalForUserID(ownerID)
		ownerIsScopeAll = p.scopeOf() == domain.ScopeAll
	}

	var statsByProvider map[string]monitor.ProviderDayStats
	scopeLabel := "all"
	if ownerIsScopeAll {
		statsByProvider = s.providerStatsForDateWindow(now, dayStart, dayEnd, isToday, nil, false)
	} else {
		scopeLabel = "own"
		keyIDs := s.ownedKeyIDsForUsage(ownerID)
		statsByProvider = s.providerStatsForDateWindow(now, dayStart, dayEnd, isToday, keyIDs, true)
	}

	routesByID := make(map[string]domain.Route, len(state.Routes))
	for _, route := range state.Routes {
		routesByID[route.ID] = route
	}
	providersByID := make(map[string]domain.Provider, len(state.Providers))
	for _, p := range state.Providers {
		providersByID[p.ID] = p
	}

	bindingView := s.buildAPIKeyBindingsView(key, routesByID, providersByID, statsByProvider)
	boundSet := make(map[string]bool, len(bindingView.Bindings))
	for _, row := range bindingView.Bindings {
		if row.ProviderID != "" {
			boundSet[row.ProviderID] = true
		}
	}

	filterProviderID := strings.TrimSpace(r.URL.Query().Get("providerId"))
	activeOnly := spendQueryBool(r.URL.Query().Get("activeOnly"))
	spendResp := s.buildProviderSpendResponse(
		dateStr,
		now,
		scopeLabel,
		state,
		statsByProvider,
		func(p domain.Provider) bool {
			return !p.Deleted && boundSet[p.ID]
		},
		false,
		filterProviderID,
		activeOnly,
	)

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"date":               spendResp.Date,
		"timezone":           spendResp.Timezone,
		"currency":           spendResp.Currency,
		"scope":              spendResp.Scope,
		"key":                bindingView,
		"totalCostMicros":    spendResp.TotalCostMicros,
		"totalCostUsd":       spendResp.TotalCostUSD,
		"totalRequestCount":  spendResp.TotalRequestCount,
		"totalPricedCount":   spendResp.TotalPricedCount,
		"totalUnpricedCount": spendResp.TotalUnpricedCount,
		"providers":          spendResp.Providers,
		"updatedAt":          spendResp.UpdatedAt,
	})
}
