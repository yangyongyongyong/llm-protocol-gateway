package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
	"github.com/luca/llm-protocol-gateway/internal/monitoring"
)

const (
	// lightProbeTimeout 是一发轻探测的上限。慢到 30 秒以上的账号交给 TTFT 规则
	// 去盯，探测只回答「还能不能用」。
	lightProbeTimeout = 30 * time.Second
	// monitorProbeMaxTokens 刻意给到最小：探测不该消耗订阅额度。tools case 同样
	// 16：判定只看「200 且可解析」，模型是否真调工具不影响结论，额度理由优先。
	monitorProbeMaxTokens = 16
	probeKindLight        = "light"
	probeCaseChat         = "chat"
	// probeCaseTools 在 chat 之外再发一发带工具声明的请求，覆盖工具 schema 被
	// 上游拒收这一类回归（见计划 §7 第 4 条）。
	probeCaseTools  = "tools"
	probeChatPrompt = "reply with the single word ok"
	probeToolPrompt = "call the get_time tool"
)

// probeCaseResult 是一发探测的结论。Status 为 0 表示传输层失败（连不上/超时）——
// 它同样算失败，只是没法按状态码归类。
type probeCaseResult struct {
	Case     string
	OK       bool
	Status   int
	Duration int64
	Model    string
	Error    string
	// Skipped 非空表示这一发没跑（账号停用 / 没有模型等）。
	// 没跑不等于失败：失败计数与告警只认真正打出去的结果。
	Skipped string
}

// probeRun 是一个账号一轮探测的结果。Skipped 非空表示这一轮根本没跑成
// （账号没了/没配模型/已有一发在飞），它不算失败——把「没跑成」记成失败会让
// 探测自己的调度问题变成账号告警。
type probeRun struct {
	ProviderID   string
	ProviderName string
	Kind         string
	At           time.Time
	Cases        []probeCaseResult
	Skipped      string
}

func (r probeRun) Failed() bool {
	if r.Skipped != "" || len(r.Cases) == 0 {
		return false
	}
	for _, item := range r.Cases {
		if !item.OK {
			return true
		}
	}
	return false
}

// AuthFailure 区分「凭证废了」和「上游抖了一下」：401/403 正是 probe_failed
// 要抬到 P0 的那一类。
func (r probeRun) AuthFailure() bool {
	for _, item := range r.Cases {
		if item.Status == http.StatusUnauthorized || item.Status == http.StatusForbidden {
			return true
		}
	}
	return false
}

// LastStatus 取第一个非零状态码，供规则与界面显示「上游到底回了什么」。
func (r probeRun) LastStatus() int {
	for _, item := range r.Cases {
		if item.Status != 0 {
			return item.Status
		}
	}
	return 0
}

// FailedCase 返回第一个失败 case 的名字，供事件 detail 标出是哪一发坏了。
func (r probeRun) FailedCase() string {
	for _, item := range r.Cases {
		if !item.OK {
			return item.Case
		}
	}
	return ""
}

func lightProbeModel(provider domain.Provider) string {
	if model := strings.TrimSpace(provider.DefaultModel); model != "" {
		return model
	}
	for _, model := range provider.Models {
		if model.InMenu && strings.TrimSpace(model.ID) != "" {
			return strings.TrimSpace(model.ID)
		}
	}
	return ""
}

// runLightProbe 对一个账号发一轮轻探测：chat 与 tools 两个 case。
//
// 它刻意走 chat-test 而不是 /v1 数据面：chat-test 不写 request_logs，所以既不进
// 账号成功率也不进成本账本。与额度保活共用同一把单飞锁，避免「保活一发 + 监控一发」
// 同时打在同一账号上——那既多花额度又像滥用。
//
// 一轮 = 一次配额：两个 case 各写一行 monitor_probe_runs，但当日计数按「轮」去重
// （见 store.MonitorProbeOutcome），所以 maxPerDayPerAccount 按次而不是按上游请求数算。
func (s *Server) runLightProbe(ctx context.Context, providerID string) probeRun {
	run := probeRun{ProviderID: providerID, Kind: probeKindLight, At: time.Now().UTC()}
	provider, err := s.router.ProviderByID(providerID)
	if err != nil {
		run.Skipped = "provider_missing"
		return run
	}
	run.ProviderName = provider.Name
	if provider.Disabled {
		run.Skipped = "provider_disabled"
		return run
	}
	model := lightProbeModel(provider)
	if model == "" {
		run.Skipped = "no_model"
		return run
	}
	// 当日配额是刹车，手动入口也必须受它约束：计划 §4 要求「连点 5 次只放行
	// maxPerDayPerAccount 次」。自动调度在 probeGate 里判，手动路径没有经过那里，
	// 漏判就等于给排障按钮开了一个绕过刹车的口子。
	// 没有监控库时（监控未接线）无从判断当日次数，按「不限」放行——此时也根本
	// 不会有自动探测在消耗配额。
	if s.monitoringStore != nil {
		if maxPerDay := monitoring.NewConfig(s.monitoringStore).Probe().EventDriven.MaxPerDayPerAccount; maxPerDay > 0 {
			if _, used, err := s.monitoringStore.MonitorProbeOutcome(providerID, monitorProbeDay(s, run.At)); err == nil && used >= maxPerDay {
				run.Skipped = "quota_spent"
				return run
			}
		}
	}
	if !s.claimQuotaProbe(providerID) {
		run.Skipped = "in_flight"
		return run
	}
	defer s.releaseQuotaProbe(providerID)

	run.Cases = append(run.Cases,
		s.probeChatCase(ctx, providerID, model, probeCaseChat, probeChatPrompt, false),
		s.probeChatCase(ctx, providerID, model, probeCaseTools, probeToolPrompt, true))
	s.recordProbeRun(run)
	return run
}

// probeChatCase 发一个 case：chat-test 路径与普通对话测试完全一致，只是这里带固定
// 的 max_tokens，tools case 再多带一份工具声明。判定只看 HTTP 2xx 且响应体可解析
// 成 JSON——模型是否真的调用工具是模型行为，不是链路问题。
func (s *Server) probeChatCase(ctx context.Context, providerID, model, caseKey, prompt string, includeTools bool) probeCaseResult {
	started := time.Now().UTC()
	req := providerChatTestRequest{
		Model:        model,
		Message:      prompt,
		UserPrompt:   prompt,
		MaxTokens:    monitorProbeMaxTokens,
		IncludeTools: includeTools,
	}
	callCtx, cancel := context.WithTimeout(ctx, lightProbeTimeout)
	defer cancel()
	request, err := quotaProbeHTTPRequest(callCtx, providerID, req)
	if err != nil {
		return probeCaseResult{Case: caseKey, Status: 0, Duration: time.Since(started).Milliseconds(), Error: err.Error()}
	}
	result, _ := s.testProviderChat(request, providerID, req, started)
	status := mapIntValue(result, "status")
	ok, _ := result["success"].(bool)
	caseResult := probeCaseResult{
		Case:     caseKey,
		OK:       ok,
		Status:   status,
		Duration: mapInt64Value(result, "latencyMs"),
		Model:    mapStringValue(result, "model"),
	}
	switch {
	case !ok:
		caseResult.Error = truncateRunReason(mapStringValue(result, "error"))
	case !probeResponseParseable(mapStringValue(result, "responseBody")):
		// 2xx 但不是 JSON：多半是 HTML 错误页或网关伪装的成功应答，链路不可信。
		// 状态码原样保留，结论按失败算。
		caseResult.OK = false
		caseResult.Error = "unparseable response body"
	}
	if !caseResult.OK && caseResult.Error == "" {
		// success=false 却也没带 error（例如上游直接回了非 2xx 却没经过错误分支），
		// 留一句状态说明，否则 detail 里只看得到一个没有原因的失败。
		caseResult.Error = fmt.Sprintf("upstream status %d", status)
	}
	return caseResult
}

// probeResponseParseable 判响应体是不是一个 JSON 对象。不做字段级校验：不同上游
// 的错误信封、usage 形状差异很大，验字段会把「能用」误判成「坏了」。
func probeResponseParseable(body string) bool {
	var payload map[string]any
	trimmed := strings.TrimSpace(body)
	if trimmed == "" || json.Unmarshal([]byte(trimmed), &payload) != nil {
		return false
	}
	return payload != nil
}

// monitorProbeDay 按投递时区给出探测所属的自然日。当日次数上限与每日窗口都以它
// 为准——按 UTC 算的话，+08:00 的部署要到早上 8 点才"新的一天"，配额会白白少给一天。
func monitorProbeLocation(s *Server) *time.Location {
	if s != nil && s.monitoringStore != nil {
		if configured := monitoring.NewConfig(s.monitoringStore).Dispatch().Location(); configured != nil {
			return configured
		}
	}
	return time.UTC
}

func monitorProbeDay(s *Server, now time.Time) string {
	return now.In(monitorProbeLocation(s)).Format("2006-01-02")
}

// persistProbeRun 把每一发探测落库。库里存的是「跑成了什么」，规则与调度都只读库，
// 所以重启不会把连续失败计数和当日配额清零。
//
// 一轮是一个时间戳，写入走单事务：按轮计的连续失败与当日配额都靠这个时间戳
// 把同一轮的多行认成一件事，半轮可见会让重启后的调度误判。
func (s *Server) persistProbeRun(run probeRun) error {
	if s.monitoringStore == nil || len(run.Cases) == 0 {
		return nil
	}
	day := monitorProbeDay(s, run.At)
	records := make([]monitoring.ProbeRunRecord, 0, len(run.Cases))
	for _, item := range run.Cases {
		records = append(records, probeRunRecordOf(run, item, day))
	}
	if err := s.monitoringStore.InsertMonitorProbeRuns(records); err != nil {
		slog.Warn("monitoring probe run persist failed", "provider", run.ProviderID, "kind", run.Kind, "error", err)
		return err
	}
	return nil
}

// probeRunRecordOf 构造一行探测记录。run.Skipped 在这里读取并写进行：和循环
// 放在同一函数里时，这一列在落库前会被读成零值（Go 1.26 Windows，见 memory
// go126-windows-slice-compare-miscompile）。
func probeRunRecordOf(run probeRun, item probeCaseResult, day string) monitoring.ProbeRunRecord {
	// 逐字段赋值而不是一次大结构化字面量：run / item 两组字段写在同一个字面量里
	// 时，Go 1.26 Windows 会把 run 的字段对错位（Kind 拿到 Skipped 的值），
	// 落库的 kind 变成跳过原因、skipped 变成空。见 memory
	// go126-windows-slice-compare-miscompile。
	var record monitoring.ProbeRunRecord
	record.ProviderID = run.ProviderID
	record.Kind = run.Kind
	record.Case = item.Case
	record.OK = item.OK
	record.Status = item.Status
	record.Skipped = run.Skipped
	record.DurationMs = item.Duration
	record.Model = item.Model
	record.ErrorCode = capProbeError(item.Error)
	record.Day = day
	record.Time = run.At
	return record
}

// capProbeError 截断错误码：库里只留前 200 字节。
func capProbeError(text string) string {
	if len(text) > 200 {
		return text[:200]
	}
	return text
}

// recordProbeRun 把一轮探测写进事件流。成功与失败都只写 info 事件：成级由
// probe_failed 规则按连续次数决定，探测自己不该报警。
func (s *Server) recordProbeRun(run probeRun) {
	if s.monitoringStore == nil {
		return
	}
	_ = s.persistProbeRun(run)
	s.recordProbeEvent(run)
}

// recordProbeEvent 只写事件流（落库由调用方负责）。
func (s *Server) recordProbeEvent(run probeRun) {
	if s.monitoringStore == nil {
		return
	}
	name := run.ProviderName
	if name == "" {
		name = run.ProviderID
	}
	if _, err := s.monitoringStore.InsertMonitorEvent(probeEventOf(run, name, probeEventTitle(run, name))); err != nil {
		// 探测记录失败不影响探测本身，也不能把账号判成不可用。
		slog.Warn("monitoring probe event failed", "provider", run.ProviderID, "error", err)
	}
}

// probeEventTitle 给探测事件一个标题。探测事件永远是 info：成级由 probe_failed
// 规则按连续次数决定，探测自己不该报警。
func probeEventTitle(run probeRun, name string) string {
	if run.Failed() {
		return name + " 轻探测失败"
	}
	return name + " 轻探测通过"
}

// probeEventOf 构造探测器的那一条 info 事件。
func probeEventOf(run probeRun, name, title string) monitoring.Event {
	event := monitoring.Event{
		Time: run.At, Kind: monitoring.EventKindProbe, Severity: monitoring.SeverityInfo,
		TargetType: monitoring.TargetProvider, TargetID: run.ProviderID, TargetName: name,
		Title: title, Status: monitoring.StatusInfo,
		Detail: map[string]any{
			"kind":    run.Kind,
			"ok":      !run.Failed(),
			"skipped": run.Skipped,
			// case 标出第一个失败的 case（chat / tools），界面和告警一眼能看出
			// 是「对话不通」还是「工具声明被拒」。
			"case":  run.FailedCase(),
			"cases": probeCaseDetails(run.Cases),
		},
	}
	return event
}

// probeCaseDetails 是事件 detail 里的逐用例列表。
func probeCaseDetails(cases []probeCaseResult) []map[string]any {
	out := make([]map[string]any, 0, len(cases))
	for _, item := range cases {
		entry := map[string]any{"case": item.Case, "ok": item.OK, "durationMs": item.Duration}
		if item.Status != 0 {
			entry["status"] = item.Status
		}
		if item.Model != "" {
			entry["model"] = item.Model
		}
		if item.Error != "" {
			entry["error"] = item.Error
		}
		out = append(out, entry)
	}
	return out
}

const (
	// probeTickInterval 每分钟看一次探测决策；真正发出去的节奏由下面的间隔与
	// 当日配额封顶，tick 密不等于探测密。
	probeTickInterval = time.Minute
	// probeFailureRetryWindow 是「账号被判不可用后补一发」的最小间隔。可用性标记
	// 会被重探循环反复命中，不限流就会对同一个坏账号连环打。
	probeFailureRetryWindow = 10 * time.Minute
	// probeDailyBatchPerTick 限制每日窗口内一个 tick 最多补几发：20 个账号一次串完
	// 会把这个 tick 拖好几分钟。分批就自然顺延到窗口结束，也不会跨日堆积。
	probeDailyBatchPerTick = 2
	// probeDailyLookback 是「这个账号到底有没有人在用」的观察窗。
	probeDailyLookback = 24 * time.Hour
)

// probeGate 是「这一发该不该打」的输入。做成纯函数好测：调度竞态与策略分开，
// 竞态（同账号已有探测在飞）由 claimQuotaProbe 在真正发之前守住。
type probeGate struct {
	Enabled           bool
	Now               time.Time
	Day               string
	UsedToday         int
	MaxPerDay         int
	LastProbeAt       time.Time
	MinInterval       time.Duration
	LastRealSuccess   time.Time
	Idle              time.Duration
	MarkedUnavailable bool
}

func (g probeGate) budgetSpent() bool {
	return g.MaxPerDay > 0 && g.UsedToday >= g.MaxPerDay
}

// allowEventDriven 判规格 §9.2 的六个条件。没人在用的账号不催：探测的目的是
// 「他明天要用时别是坏的」，不是替一个闲置账号刷存在感。
func (g probeGate) allowEventDriven() bool {
	if !g.Enabled || g.budgetSpent() {
		return false
	}
	if g.MarkedUnavailable {
		// 连续失败要立刻补一发：它必须排在常规最小间隔之前，否则 6 小时的
		// 节流会把「失败后马上确认一下」这条永远挡死。当日配额照旧生效。
		return g.LastProbeAt.IsZero() || g.Now.Sub(g.LastProbeAt) >= probeFailureRetryWindow
	}
	if !g.LastProbeAt.IsZero() && g.Now.Sub(g.LastProbeAt) < g.MinInterval {
		return false
	}
	if g.LastRealSuccess.IsZero() {
		return false
	}
	return g.Now.Sub(g.LastRealSuccess) >= g.Idle
}

// allowDaily 判每日轮：今天还没跑成才补。它和事件驱动共用同一个当日计数，
// 所以一个账号早上被事件驱动催过，晚上那一轮就不会再花一次额度。
func (g probeGate) allowDaily() bool {
	return g.Enabled && !g.budgetSpent() && g.UsedToday == 0
}

// withinClockWindow 判 now 是否落在 [start, end) 的时钟窗口里；start > end 视为
// 跨零点。解析失败一律判不在窗口内——配置写错时宁可少跑，不要全天候发探测。
func withinClockWindow(start, end string, now time.Time) bool {
	from, errFrom := clockMinutes(start)
	to, errTo := clockMinutes(end)
	if errFrom != nil || errTo != nil {
		return false
	}
	minutes := now.Hour()*60 + now.Minute()
	if from <= to {
		return minutes >= from && minutes < to
	}
	return minutes >= from || minutes < to
}

// clockMinutes 把 "HH:MM" 换成当天第几分钟。parseHourMinute 不校验范围，
// 而 "25:00" 这种坏值一旦放过就会把窗口撑成全天——配置写错时宁可一次都不跑。
func clockMinutes(value string) (int, error) {
	hour, minute, err := parseHourMinute(value)
	if err != nil {
		return 0, err
	}
	if hour < 0 || hour > 23 || minute < 0 || minute > 59 {
		return 0, fmt.Errorf("clock out of range: %q", value)
	}
	return hour*60 + minute, nil
}

func (s *Server) liveProbeTargets() []domain.Provider {
	state := s.router.State()
	out := make([]domain.Provider, 0, len(state.Providers))
	for _, provider := range state.Providers {
		if provider.Deleted || provider.Disabled || provider.AuthType == domain.AuthTypePeer {
			// 对端互联成员由上游网关自行监控，不在下游自动探测，避免空闲时持续打上游。
			continue
		}
		if lightProbeModel(provider) == "" {
			continue
		}
		out = append(out, provider)
	}
	return out
}

// lastRealSuccessAt 返回该账号最近一次真实成功请求的时间。轻探测走 chat-test
// 不写请求日志，所以查到的天然是真实流量。
func (s *Server) lastRealSuccessAt(providerID string) time.Time {
	if s.requestLogStore == nil {
		return time.Time{}
	}
	page, err := s.requestLogStore.QueryRequestLogs(monitor.RequestLogQuery{
		ProviderID: providerID,
		From:       time.Now().Add(-probeDailyLookback),
		Status:     "2xx",
		Page:       1,
		PageSize:   1,
	})
	if err != nil || len(page.Items) == 0 {
		return time.Time{}
	}
	return page.Items[0].Time
}

// startMonitorProber 是探测的调度心跳。它刻意独立于监控引擎的 tick：引擎只读快照，
// 而这里是会对外发请求的一方，出问题时要把两者分开看。
func (s *Server) startMonitorProber(ctx context.Context) {
	ticker := time.NewTicker(probeTickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runProbeTick(ctx, s.probeClock().UTC())
		}
	}
}

// runProbeTick 是探测调度的外形：只跑轻探测那半边，判定都在 runLightProbeTick 里。
//
// 保持极短并保留 noinline：tick 内联进调度循环后，接收者上的判定会被相邻调用串掉
// （Go 1.26.1 Windows，见 memory go126-windows-slice-compare-miscompile）。
//
//go:noinline
func (s *Server) runProbeTick(ctx context.Context, now time.Time) {
	s.runLightProbeTick(ctx, now)
}

func (s *Server) probeClock() time.Time {
	if s.probeNow != nil {
		return s.probeNow()
	}
	return time.Now()
}

// runLightProbeTick 是 tick 里轻探测那半边。配置在这里重新读，只传 now。
func (s *Server) runLightProbeTick(ctx context.Context, now time.Time) {
	if s.monitoringStore == nil {
		return
	}
	cfg := monitoring.NewConfig(s.monitoringStore).Probe()
	if !cfg.EventDriven.Enabled && !cfg.Daily.Enabled {
		return
	}
	s.runLightProbeSweep(ctx, now, cfg)
}

// runLightProbeSweep 扫一遍账号，按事件驱动与每日窗口两套条件决定要不要发轻探测。
// 已有探测在飞的账号本 tick 直接跳过：同一账号不并发双发。
func (s *Server) runLightProbeSweep(ctx context.Context, now time.Time, cfg monitoring.ProbeConfig) {
	targets := s.liveProbeTargets()
	if len(targets) == 0 {
		return
	}
	day := monitorProbeDay(s, now)
	idle := time.Duration(cfg.EventDriven.IdleMinutes) * time.Minute
	minInterval := time.Duration(cfg.EventDriven.MinIntervalMinutes) * time.Minute
	unavailable := map[string]bool{}
	for _, id := range s.providerUnavailableIDs() {
		unavailable[id] = true
	}
	dailyOpen := cfg.Daily.Enabled && withinClockWindow(cfg.Daily.WindowStart, cfg.Daily.WindowEnd, now.In(monitorProbeLocation(s)))
	dailyBudget := probeDailyBatchPerTick
	// probedNow：这一轮已经探测过的账号。探测的记录与事件都在 runLightProbe 里当场写；
	// 无论写没写成功，这个账号这一轮都不能再被选中 —— 一次探测已经花掉了账号的一次
	// 额度，在同一轮里重试它没有任何意义。
	probedNow := map[string]bool{}

	for _, provider := range targets {
		if s.probeInFlight(provider.ID) || probedNow[provider.ID] {
			continue
		}
		outcome, used, err := s.monitoringStore.MonitorProbeOutcome(provider.ID, day)
		if err != nil {
			continue
		}
		gate := probeGate{
			Now: now, Day: day, UsedToday: used, MaxPerDay: cfg.EventDriven.MaxPerDayPerAccount,
			LastProbeAt: outcome.LastAt, MinInterval: minInterval, Idle: idle,
			LastRealSuccess:   s.lastRealSuccessAt(provider.ID),
			MarkedUnavailable: unavailable[provider.ID],
		}
		// 上次探测发生在这一个 tick 里、但记录没写进去：从事件流补回「最近一次」，
		// 否则同一个账号每 30 秒都会被重测一次，探测反而替它多花了额度。
		if !gate.LastProbeAt.IsZero() && now.Sub(gate.LastProbeAt) < probeTickInterval {
			gate.LastProbeAt = s.lastProbeEventAt(provider.ID, gate.LastProbeAt)
		}
		gate.Enabled = cfg.EventDriven.Enabled
		if gate.allowEventDriven() {
			probedNow[provider.ID] = true
			s.runLightProbe(ctx, provider.ID)
			continue
		}
		if dailyOpen && dailyBudget > 0 {
			dailyGate := gate
			dailyGate.Enabled = true
			dailyGate.MaxPerDay = cfg.EventDriven.MaxPerDayPerAccount
			if dailyGate.allowDaily() {
				probedNow[provider.ID] = true
				s.runLightProbe(ctx, provider.ID)
				dailyBudget--
			}
		}
	}
}

// lastProbeEventAt 是该账号最近一次探测事件的时刻（不比 fallback 更早时返回它）。
// 探测记录写失败时事件通常仍写进去了，它是「这个账号刚探测过」的第二份证据。
func (s *Server) lastProbeEventAt(providerID string, fallback time.Time) time.Time {
	if s.monitoringStore == nil {
		return fallback
	}
	page, err := s.monitoringStore.QueryMonitorEvents(monitoring.EventQuery{TargetType: "provider", TargetID: providerID, Page: 1, PageSize: 1})
	if err != nil || len(page.Items) == 0 {
		return fallback
	}
	if at := page.Items[0].Time; at.After(fallback) {
		return at
	}
	return fallback
}
