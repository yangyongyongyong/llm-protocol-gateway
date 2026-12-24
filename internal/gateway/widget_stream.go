package gateway

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

const (
	// widgetStreamMaxSubscribers 限制同时连接桌面 Mini 悬浮条实时流的客户端数量。
	widgetStreamMaxSubscribers = 16
	// widgetStreamQueue 是单个悬浮条订阅者的缓冲深度，满时丢弃最旧帧保证零阻塞。
	widgetStreamQueue = 64
)

// WidgetCallSummary 描述最近一笔模型调用的脱敏摘要，供桌面 Mini 悬浮条展示。
// 只保留时间、模型、Provider、状态、耗时、Token 数与生成速率，绝不包含密钥与正文。
type WidgetCallSummary struct {
	Seq              uint64  `json:"seq"`
	Time             string  `json:"time"`
	ProviderID       string  `json:"providerId"`
	ProviderName     string  `json:"providerName,omitempty"`
	Model            string  `json:"model"`
	ProtocolFlow     string  `json:"protocolFlow,omitempty"`
	Status           int     `json:"status"`
	InputTokens      int64   `json:"inputTokens"`
	OutputTokens     int64   `json:"outputTokens"`
	CacheTokens      int64   `json:"cacheTokens"`
	CacheWriteTokens int64   `json:"cacheWriteTokens"`
	LatencyMs        int64   `json:"latencyMs"`
	TTFTMs           int64   `json:"ttftMs"`
	OutputTokPerSec  float64 `json:"outputTokPerSec"`
	SpeedExact       bool    `json:"speedExact"`
	CostMicros       int64   `json:"costMicros,omitempty"`
	Priced           bool    `json:"priced,omitempty"`
	Background       bool    `json:"background,omitempty"`
}

// WidgetSnapshot 是 GET /__widget/snapshot 与 GET /__widget/stream 推送的完整轻量状态。
type WidgetSnapshot struct {
	Settings         domain.DesktopWidgetSettings `json:"settings"`
	DesktopAvailable bool                         `json:"desktopAvailable"`
	InFlight         int64                        `json:"inFlight"`
	LastCall         *WidgetCallSummary           `json:"lastCall,omitempty"`
	LastPrimaryCall  *WidgetCallSummary           `json:"lastPrimaryCall,omitempty"`
	UpdatedAt        string                       `json:"updatedAt"`
}

type widgetStreamEnvelope struct {
	Event string
	Data  json.RawMessage
}

type widgetStreamSubscriber struct {
	ch chan widgetStreamEnvelope
}

// widgetStreamHub 管理桌面 Mini 悬浮条的内存态实时推送，不写 SQLite 也不对高并发完成帧节流。
type widgetStreamHub struct {
	mu              sync.Mutex
	subs            map[*widgetStreamSubscriber]struct{}
	inFlightAll     atomic.Int64
	inFlightPrimary atomic.Int64
	seq             uint64
	lastAny         *WidgetCallSummary
	lastPrimary     *WidgetCallSummary
}

// newWidgetStreamHub 创建一个桌面 Mini 悬浮条状态中心。
func newWidgetStreamHub() *widgetStreamHub {
	return &widgetStreamHub{subs: map[*widgetStreamSubscriber]struct{}{}}
}

// widgetStreamHub 惰性初始化悬浮条推送中心，兼容测试中直接构造的零值 Server。
func (s *Server) widgetStreamHub() *widgetStreamHub {
	s.widgetHubOnce.Do(func() {
		if s.widgetHub == nil {
			s.widgetHub = newWidgetStreamHub()
		}
	})
	return s.widgetHub
}

func (h *widgetStreamHub) subscribe() (*widgetStreamSubscriber, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.subs) >= widgetStreamMaxSubscribers {
		return nil, false
	}
	sub := &widgetStreamSubscriber{ch: make(chan widgetStreamEnvelope, widgetStreamQueue)}
	h.subs[sub] = struct{}{}
	return sub, true
}

func (h *widgetStreamHub) unsubscribe(sub *widgetStreamSubscriber) {
	if h == nil || sub == nil {
		return
	}
	h.mu.Lock()
	delete(h.subs, sub)
	h.mu.Unlock()
}

func (h *widgetStreamHub) hasSubscribers() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs) > 0
}

func (h *widgetStreamHub) publish(env widgetStreamEnvelope) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for sub := range h.subs {
		if len(sub.ch) >= widgetStreamQueue {
			<-sub.ch
		}
		sub.ch <- env
	}
}

// DesktopWidgetSettings 返回网关当前保存的桌面 Mini 悬浮条配置。
func (s *Server) DesktopWidgetSettings() domain.DesktopWidgetSettings {
	if s == nil || s.router == nil {
		return domain.DefaultDesktopWidgetSettings()
	}
	return s.router.DesktopWidget()
}

// SetDesktopWidgetChangeHandler 注册配置热变更回调，供 macOS 桌面壳即时开关/更新浮窗。
func (s *Server) SetDesktopWidgetChangeHandler(fn func(domain.DesktopWidgetSettings)) {
	if s == nil {
		return
	}
	s.desktopWidgetMu.Lock()
	s.desktopWidgetAvailable = fn != nil
	s.desktopWidgetChangeHandler = fn
	s.desktopWidgetMu.Unlock()
}

// SetDesktopConsoleOpener 注册「从悬浮条唤起主控制台窗口」的回调，仅桌面端使用。
func (s *Server) SetDesktopConsoleOpener(fn func()) {
	if s == nil {
		return
	}
	s.desktopWidgetMu.Lock()
	s.desktopConsoleOpener = fn
	s.desktopWidgetMu.Unlock()
}

// SetDesktopWidgetEnabled 切换并持久化桌面 Mini 悬浮条开关，供桌面原生菜单或悬浮条关闭按钮调用。
func (s *Server) SetDesktopWidgetEnabled(enabled bool) (domain.DesktopWidgetSettings, error) {
	if s == nil || s.router == nil {
		return domain.DefaultDesktopWidgetSettings(), nil
	}
	s.desktopWidgetSaveMu.Lock()
	prev := s.router.DesktopWidget()
	next := prev
	next.Enabled = enabled
	next = domain.NormalizeDesktopWidgetSettings(next)
	s.router.SetDesktopWidget(next)
	if s.stateSaver != nil {
		if err := s.stateSaver.Save(s.router.State()); err != nil {
			s.router.SetDesktopWidget(prev)
			s.desktopWidgetSaveMu.Unlock()
			return prev, err
		}
	}
	s.desktopWidgetSaveMu.Unlock()

	s.desktopWidgetMu.RLock()
	handler := s.desktopWidgetChangeHandler
	s.desktopWidgetMu.RUnlock()
	if handler != nil {
		handler(next)
	}
	s.broadcastWidgetState("state")
	return next, nil
}

// SetDesktopWidgetDockMode 切换并持久化停靠模式（自由悬浮 / 顶部菜单栏右侧），并热通知桌面壳。
func (s *Server) SetDesktopWidgetDockMode(mode string) (domain.DesktopWidgetSettings, error) {
	if s == nil || s.router == nil {
		return domain.DefaultDesktopWidgetSettings(), nil
	}
	s.desktopWidgetSaveMu.Lock()
	prev := s.router.DesktopWidget()
	next := prev
	next.DockMode = strings.TrimSpace(mode)
	next = domain.NormalizeDesktopWidgetSettings(next)
	s.router.SetDesktopWidget(next)
	if s.stateSaver != nil {
		if err := s.stateSaver.Save(s.router.State()); err != nil {
			s.router.SetDesktopWidget(prev)
			s.desktopWidgetSaveMu.Unlock()
			return prev, err
		}
	}
	s.desktopWidgetSaveMu.Unlock()

	s.desktopWidgetMu.RLock()
	handler := s.desktopWidgetChangeHandler
	s.desktopWidgetMu.RUnlock()
	if handler != nil {
		handler(next)
	}
	s.broadcastWidgetState("state")
	return next, nil
}

// UpdateDesktopWidgetPosition 持久化桌面端用户拖动悬浮条后的位置坐标（仅更新 PosX/PosY）。
func (s *Server) UpdateDesktopWidgetPosition(posX, posY float64) error {
	if s == nil || s.router == nil {
		return nil
	}
	if math.IsNaN(posX) || math.IsInf(posX, 0) || math.IsNaN(posY) || math.IsInf(posY, 0) {
		return fmt.Errorf("invalid widget position")
	}
	s.desktopWidgetSaveMu.Lock()
	defer s.desktopWidgetSaveMu.Unlock()

	prev := s.router.DesktopWidget()
	next := prev
	x := math.Round(posX*10) / 10
	y := math.Round(posY*10) / 10
	next.PosX = &x
	next.PosY = &y
	s.router.SetDesktopWidget(next)
	if s.stateSaver != nil {
		if err := s.stateSaver.Save(s.router.State()); err != nil {
			s.router.SetDesktopWidget(prev)
			return err
		}
	}
	return nil
}

// isWidgetBackgroundRequest 判定本次请求是否属于记忆整理、自检探活、路由测试等后台/辅助流量。
func isWidgetBackgroundRequest(r *http.Request, entry monitor.RequestLog) bool {
	if entry.AccessSource == monitor.AccessSourceMonitorProbe {
		return true
	}
	if entry.Action == "count_tokens_stub" || strings.HasPrefix(entry.Action, "test_") || entry.Action == "test" {
		return true
	}
	if r != nil {
		subagent := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Openai-Subagent")))
		if subagent == "memory_consolidation" || strings.HasPrefix(subagent, "memory_") {
			return true
		}
		threadSource := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Codex-Thread-Source")))
		if threadSource == "memory_consolidation" {
			return true
		}
	}
	return false
}

// computeWidgetOutputSpeed 按首字后生成时间优先计算输出 Token 速度（tok/s）；
// 非流式或缺少 TTFT 时退回整次请求平均速度，并通过 exact 标记区分精确度。
func computeWidgetOutputSpeed(entry monitor.RequestLog) (float64, bool) {
	if entry.OutputTokens <= 0 || entry.LatencyMillis <= 0 {
		return 0, false
	}
	latency := entry.LatencyMillis
	ttft := entry.TTFTMillis
	streamSample := ttft > 0 && latency > ttft && (!entry.Analysis.Captured || entry.Analysis.Stream)
	if streamSample {
		genMs := latency - ttft
		// 若首字耗时几乎等于总耗时（如部分转换/缓冲路径仅在末尾一次性写出，差值仅几毫秒），
		// 按 latency-ttft 会算出几十万 tok/s 的失真数值；此时退回整次请求的平均估算速度。
		if genMs >= 50 {
			speed := float64(entry.OutputTokens) * 1000.0 / float64(genMs)
			if speed <= 5000 {
				return math.Round(speed*10) / 10, true
			}
		}
	}
	return math.Round((float64(entry.OutputTokens)*1000.0/float64(latency))*10) / 10, false
}

func (s *Server) widgetSnapshotLocked() WidgetSnapshot {
	cfg := s.DesktopWidgetSettings()
	hub := s.widgetStreamHub()
	s.desktopWidgetMu.RLock()
	desktopAvailable := s.desktopWidgetAvailable
	s.desktopWidgetMu.RUnlock()

	inFlight := hub.inFlightAll.Load()
	if cfg.IgnoreBackground {
		inFlight = hub.inFlightPrimary.Load()
	}
	if inFlight < 0 {
		inFlight = 0
	}

	var lastCall *WidgetCallSummary
	if cfg.IgnoreBackground {
		if hub.lastPrimary != nil {
			cp := *hub.lastPrimary
			lastCall = &cp
		}
	} else if hub.lastAny != nil {
		cp := *hub.lastAny
		lastCall = &cp
	}
	var lastPrimary *WidgetCallSummary
	if hub.lastPrimary != nil {
		cp := *hub.lastPrimary
		lastPrimary = &cp
	}
	return WidgetSnapshot{
		Settings:         cfg,
		DesktopAvailable: desktopAvailable,
		InFlight:         inFlight,
		LastCall:         lastCall,
		LastPrimaryCall:  lastPrimary,
		UpdatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
	}
}

// widgetSnapshot 返回当前悬浮条完整状态快照（并发安全）。
func (s *Server) widgetSnapshot() WidgetSnapshot {
	hub := s.widgetStreamHub()
	hub.mu.Lock()
	defer hub.mu.Unlock()
	return s.widgetSnapshotLocked()
}

// broadcastWidgetState 在有在线订阅者时推送最新快照帧，无订阅者直接返回。
func (s *Server) broadcastWidgetState(eventName string) {
	hub := s.widgetStreamHub()
	if !hub.hasSubscribers() {
		return
	}
	snap := s.widgetSnapshot()
	hub.publish(widgetStreamEnvelope{
		Event: eventName,
		Data:  mustStreamJSON(snap),
	})
}

// beginWidgetRequest 在顶层模型请求进入调度前登记在飞数，并返回请求收尾回调。
func (s *Server) beginWidgetRequest(r *http.Request) func() {
	if s == nil {
		return func() {}
	}
	hub := s.widgetStreamHub()
	bg := isWidgetBackgroundRequest(r, monitor.RequestLog{})
	hub.inFlightAll.Add(1)
	if !bg {
		hub.inFlightPrimary.Add(1)
	}
	if hub.hasSubscribers() {
		s.broadcastWidgetState("state")
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			hub.inFlightAll.Add(-1)
			if !bg {
				hub.inFlightPrimary.Add(-1)
			}
			if hub.hasSubscribers() {
				s.broadcastWidgetState("state")
			}
		})
	}
}

// publishWidgetCall 在每次模型请求结束落账后更新最近调用摘要并向悬浮条广播。
func (s *Server) publishWidgetCall(r *http.Request, entry monitor.RequestLog) {
	if s == nil {
		return
	}
	hub := s.widgetStreamHub()
	providerName := strings.TrimSpace(entry.ProviderID)
	if s.router != nil && providerName != "" {
		if provider, err := s.router.ProviderByID(providerName); err == nil && strings.TrimSpace(provider.Name) != "" {
			providerName = provider.Name
		}
	}
	speed, exact := computeWidgetOutputSpeed(entry)
	bg := isWidgetBackgroundRequest(r, entry)

	hub.mu.Lock()
	hub.seq++
	summary := &WidgetCallSummary{
		Seq:              hub.seq,
		Time:             entry.Time.UTC().Format(time.RFC3339Nano),
		ProviderID:       entry.ProviderID,
		ProviderName:     providerName,
		Model:            entry.Model,
		ProtocolFlow:     entry.ProtocolFlow,
		Status:           entry.Status,
		InputTokens:      entry.InputTokens,
		OutputTokens:     entry.OutputTokens,
		CacheTokens:      entry.CacheTokens,
		CacheWriteTokens: entry.CacheWriteTokens,
		LatencyMs:        entry.LatencyMillis,
		TTFTMs:           entry.TTFTMillis,
		OutputTokPerSec:  speed,
		SpeedExact:       exact,
		CostMicros:       entry.CostMicros,
		Priced:           entry.Priced,
		Background:       bg,
	}
	hub.lastAny = summary
	if !bg {
		cp := *summary
		hub.lastPrimary = &cp
	}
	hub.mu.Unlock()

	s.broadcastWidgetState("state")
}

// handleWidgetSnapshot 返回桌面 Mini 悬浮条当前快照（供首屏渲染与浏览器预览使用）。
func (s *Server) handleWidgetSnapshot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, s.widgetSnapshot())
}

// handleWidgetStream 提供 GET /__widget/stream SSE 实时推送流：零落盘、低延迟、带心跳保活。
func (s *Server) handleWidgetStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if _, ok := w.(http.Flusher); !ok {
		writeOpenAIError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	hub := s.widgetStreamHub()
	sub, ok := hub.subscribe()
	if !ok {
		writeOpenAIError(w, http.StatusServiceUnavailable, "桌面悬浮条实时流连接数已达上限")
		return
	}
	defer hub.unsubscribe(sub)

	stream := newSSEHeartbeatResponseWriter(w)
	header := stream.Header()
	header.Set("Content-Type", "text/event-stream; charset=utf-8")
	header.Set("Cache-Control", "no-cache, no-transform")
	header.Set("Connection", "keep-alive")
	header.Set("X-Accel-Buffering", "no")
	stream.WriteHeader(http.StatusOK)

	initial := s.widgetSnapshot()
	initRaw := mustStreamJSON(initial)
	if _, err := fmt.Fprintf(stream, "event: snapshot\ndata: %s\n\n", initRaw); err != nil {
		return
	}
	stream.Flush()

	stopHeartbeat := startSSEHeartbeat(stream, sseHeartbeatInterval)
	defer stopHeartbeat()

	for {
		select {
		case <-r.Context().Done():
			return
		case env := <-sub.ch:
			if _, err := fmt.Fprintf(stream, "event: %s\ndata: %s\n\n", env.Event, env.Data); err != nil {
				return
			}
			stream.Flush()
		}
	}
}

// handleGetDesktopWidget 返回桌面 Mini 悬浮条设置及当前是否在桌面端运行。
func (s *Server) handleGetDesktopWidget(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.desktopWidgetMu.RLock()
	desktopAvailable := s.desktopWidgetAvailable
	s.desktopWidgetMu.RUnlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"settings":         s.DesktopWidgetSettings(),
		"desktopAvailable": desktopAvailable,
	})
}

// handleSetDesktopWidget 局部更新并持久化桌面 Mini 悬浮条配置，同时热通知 macOS 桌面壳。
func (s *Server) handleSetDesktopWidget(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPatch {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var payload struct {
		Enabled          *bool    `json:"enabled"`
		DockMode         *string  `json:"dockMode"`
		Metrics          []string `json:"metrics"`
		IgnoreBackground *bool    `json:"ignoreBackground"`
		IdleBehavior     *string  `json:"idleBehavior"`
		HoldSeconds      *int     `json:"holdSeconds"`
		Opacity          *int     `json:"opacity"`
		ResetPosition    *bool    `json:"resetPosition"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid desktop widget payload")
		return
	}

	s.desktopWidgetSaveMu.Lock()
	prev := s.router.DesktopWidget()
	next := prev
	if payload.Enabled != nil {
		next.Enabled = *payload.Enabled
	}
	if payload.DockMode != nil {
		next.DockMode = *payload.DockMode
	}
	if payload.Metrics != nil {
		next.Metrics = append([]string(nil), payload.Metrics...)
	}
	if payload.IgnoreBackground != nil {
		next.IgnoreBackground = *payload.IgnoreBackground
	}
	if payload.IdleBehavior != nil {
		next.IdleBehavior = *payload.IdleBehavior
	}
	if payload.HoldSeconds != nil {
		next.HoldSeconds = *payload.HoldSeconds
	}
	if payload.Opacity != nil {
		next.Opacity = *payload.Opacity
	}
	if payload.ResetPosition != nil && *payload.ResetPosition {
		next.PosX = nil
		next.PosY = nil
	}
	next = domain.NormalizeDesktopWidgetSettings(next)
	s.router.SetDesktopWidget(next)
	if s.stateSaver != nil {
		if err := s.stateSaver.Save(s.router.State()); err != nil {
			s.router.SetDesktopWidget(prev)
			s.desktopWidgetSaveMu.Unlock()
			writeOpenAIError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	s.desktopWidgetSaveMu.Unlock()

	s.desktopWidgetMu.RLock()
	handler := s.desktopWidgetChangeHandler
	desktopAvailable := s.desktopWidgetAvailable
	s.desktopWidgetMu.RUnlock()
	if handler != nil {
		handler(next)
	}
	s.broadcastWidgetState("state")

	if s.logs != nil {
		s.logs.AddApp("info", "desktop widget settings updated", fmt.Sprintf("enabled=%v dock=%s metrics=%v idle=%s", next.Enabled, next.DockMode, next.Metrics, next.IdleBehavior))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"settings":         next,
		"desktopAvailable": desktopAvailable,
	})
}

// handleWidgetOpenConsole 响应悬浮条「打开控制台」请求，由 macOS 桌面壳唤起主窗口。
func (s *Server) handleWidgetOpenConsole(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !isLocalAdminBypass(r) {
		writeOpenAIError(w, http.StatusForbidden, "local desktop only")
		return
	}
	s.desktopWidgetMu.RLock()
	opener := s.desktopConsoleOpener
	s.desktopWidgetMu.RUnlock()
	if opener != nil {
		opener()
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
