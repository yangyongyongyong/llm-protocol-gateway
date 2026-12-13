package gateway

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type timingFlag string

const (
	timingFlagOAuthRefresh      timingFlag = "oauth_refresh"
	timingFlagSaveState         timingFlag = "save_state"
	timingFlagCursorBridgeStart timingFlag = "cursor_bridge_start"
	timingFlagDualHopBuffer     timingFlag = "dual_hop_buffer"
	timingFlagFailoverRetry     timingFlag = "failover_retry"
	timingFlagEmptyStreamRetry  timingFlag = "empty_stream_retry"
	timingFlagTouchDB           timingFlag = "touch_db"
	timingFlagThinkingRectify   timingFlag = "thinking_rectify"
	timingFlagThinkingOnlyRetry timingFlag = "thinking_only_retry"
	// timingFlagThinkingOnlyEmptyTurn marks a pass-through turn the upstream
	// finished with a stop_reason but no visible output at all: the client got
	// an empty answer, and nothing else in the pipeline is able to say so.
	timingFlagThinkingOnlyEmptyTurn timingFlag = "thinking_only_empty_turn"
	timingFlagStrictDowngraded      timingFlag = "strict_downgraded"
	// Responses 历史状态不可移植时的两次回退：先去掉 reasoning，再把工具历史
	// 展平。分开记，日志才能回答“第二次到底有没有执行”。
	timingFlagReasoningStripRetry     timingFlag = "reasoning_strip_retry"
	timingFlagToolHistoryFlattenRetry timingFlag = "tool_history_flatten_retry"
	timingFlagContextCompactRetry     timingFlag = "context_compact_retry"
)

type timingContextKey struct{}

// requestTiming collects observational latency marks for one model request.
// It must not change proxy behavior; missing marks simply yield zero fields.
type requestTiming struct {
	started time.Time

	prepReadyAt         atomic.Int64 // unix nano; 0 = unset
	upstreamDoStartAt   atomic.Int64
	upstreamHeaderAt    atomic.Int64
	upstreamFirstByteAt atomic.Int64
	clientFirstWriteAt  atomic.Int64

	// streamedTxBytes is the true byte count forwarded to the client on streaming
	// paths, where the logged response body is capped at passThroughLogBufferMax
	// and would otherwise understate daily traffic.
	streamedTxBytes atomic.Int64
	// txCounter wraps the client ResponseWriter to tally delivered bytes. It is
	// set once at handler entry and read at log time, so it needs no lock.
	txCounter *countingResponseWriter

	flagsMu sync.Mutex
	flags   map[timingFlag]struct{}

	// traceID is the gateway-chain trace id. It is assigned at ingress or
	// before egress and shared by every hop of the same logical request.
	traceID string

	// Scheduling trace (see schedule_trace.go): who was chosen, who was tried,
	// and why the request moved on. Collected during the flow and read once when
	// the request log is assembled.
	scheduleMu sync.Mutex
	schedule   *scheduleTrace

	// peerEgress is the parent gateway this request was forwarded to. The
	// authoritative value comes from the parent's response header; before that
	// header arrives (client cancellation, timeout, transport error) we keep the
	// peer identity known from the provider registration so an interrupted
	// egress attempt cannot turn into an empty "direct" chain in the log.
	//
	// peerEgressKnown distinguishes "no peer attempt" from "egress attempted but
	// identity unavailable": both have an empty Egress string, but only the
	// latter should render as an unknown chain rather than as a direct one.
	peerEgressMu sync.Mutex
	peerEgress   string
	// peerEgressProviderID 是发起这次 egress 尝试的本地 Provider。请求日志记录
	// 的是“最终实际服务的 Provider”，所以只有它与落库的 ProviderID 一致时，
	// Egress 才是有效链路；前面失败候选留下的上游客服网关不能冒充最终出口。
	peerEgressProviderID string
	peerEgressKnown      bool
	// peerEgressFallback is the registered parent identity. It is used only
	// when the response header never arrives (cancellation/timeout), and never
	// overrides an identity learned from the live response.
	peerEgressFallback string
	// peerModelOverriddenProviderID 记录父网关在响应头里声明执行了覆盖的下游 ProviderID。
	peerModelOverriddenProviderID string
}

// beginPeerEgressAttempt 标记一个具体 Provider 即将走对端网关，并清掉上一个
// 候选留下的出口信息。故障转移可能先试上游客服网关、再落到本地 Provider；
// 最终日志必须只描述最后真正服务的那一跳，历史候选由 schedule.attempts 保留。
func (t *requestTiming) beginPeerEgressAttempt(providerID string) {
	if t == nil {
		return
	}
	t.peerEgressMu.Lock()
	t.peerEgressKnown = true
	t.peerEgressProviderID = strings.TrimSpace(providerID)
	t.peerEgress = ""
	t.peerEgressFallback = ""
	t.peerModelOverriddenProviderID = ""
	t.peerEgressMu.Unlock()
}

// notePeerEgress records the parent gateway a forwarded request reached.
func (t *requestTiming) notePeerEgress(providerID, gatewayID string) {
	gatewayID = strings.TrimSpace(gatewayID)
	if t == nil {
		return
	}
	t.peerEgressMu.Lock()
	t.peerEgressKnown = true
	if providerID = strings.TrimSpace(providerID); providerID != "" {
		t.peerEgressProviderID = providerID
	}
	if gatewayID != "" {
		t.peerEgress = gatewayID
	}
	t.peerEgressMu.Unlock()
}

// notePeerEgressFallback records the parent identity from the registration
// snapshot. It is deliberately weaker than the live response header: a
// cancelled or timed-out request can still name the peer it was addressed to,
// while a successful response keeps the authoritative header value.
func (t *requestTiming) notePeerEgressFallback(providerID, gatewayID string) {
	gatewayID = strings.TrimSpace(gatewayID)
	if t == nil || gatewayID == "" {
		return
	}
	t.peerEgressMu.Lock()
	if providerID = strings.TrimSpace(providerID); providerID != "" {
		t.peerEgressProviderID = providerID
	}
	if t.peerEgressFallback == "" {
		t.peerEgressFallback = gatewayID
	}
	t.peerEgressMu.Unlock()
}

// peerEgressSnapshotForProvider 只在最终服务方就是发起过 egress 的那个
// Provider 时返回链路信息。前面的候选即使已经拿到过父网关身份，也不能写进
// 最终请求日志，否则会出现“Provider 列是本地 OpenCode，链路却指向上游网关”。
// notePeerModelOverridden 记录父网关本次响应实际套用了请求覆盖规则。
func (t *requestTiming) notePeerModelOverridden(providerID string) {
	if t == nil {
		return
	}
	providerID = strings.TrimSpace(providerID)
	if providerID == "" {
		return
	}
	t.peerEgressMu.Lock()
	t.peerModelOverriddenProviderID = providerID
	t.peerEgressMu.Unlock()
}

// peerModelOverriddenFor 判断指定对端 Provider 的本次失败是否发生在父网关强制模型覆盖之后。
func (t *requestTiming) peerModelOverriddenFor(providerID string) bool {
	if t == nil {
		return false
	}
	providerID = strings.TrimSpace(providerID)
	if providerID == "" {
		return false
	}
	t.peerEgressMu.Lock()
	defer t.peerEgressMu.Unlock()
	return t.peerModelOverriddenProviderID == providerID
}

func (t *requestTiming) peerEgressSnapshotForProvider(providerID string) (string, bool) {
	if t == nil {
		return "", false
	}
	t.peerEgressMu.Lock()
	defer t.peerEgressMu.Unlock()
	providerID = strings.TrimSpace(providerID)
	if !t.peerEgressKnown || providerID == "" || providerID != t.peerEgressProviderID {
		return "", false
	}
	if gatewayID := strings.TrimSpace(t.peerEgress); gatewayID != "" {
		return gatewayID, true
	}
	return strings.TrimSpace(t.peerEgressFallback), true
}

func newRequestTiming(started time.Time) *requestTiming {
	if started.IsZero() {
		started = time.Now()
	}
	return &requestTiming{started: started, flags: make(map[timingFlag]struct{}, 4)}
}

func withRequestTiming(ctx context.Context, t *requestTiming) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if t == nil {
		return ctx
	}
	return context.WithValue(ctx, timingContextKey{}, t)
}

func requestTimingFrom(ctx context.Context) *requestTiming {
	if ctx == nil {
		return nil
	}
	t, _ := ctx.Value(timingContextKey{}).(*requestTiming)
	return t
}

func attachRequestTiming(r *http.Request, started time.Time) (*http.Request, *requestTiming) {
	t := newRequestTiming(started)
	if r != nil {
		t.setTraceID(gatewayTraceIDFromContext(r.Context()))
	}
	return r.WithContext(withRequestTiming(r.Context(), t)), t
}

func markTimingFlag(ctx context.Context, flag timingFlag) {
	if t := requestTimingFrom(ctx); t != nil {
		t.addFlag(flag)
	}
}

func (t *requestTiming) addFlag(flag timingFlag) {
	if t == nil || flag == "" {
		return
	}
	t.flagsMu.Lock()
	t.flags[flag] = struct{}{}
	t.flagsMu.Unlock()
}

// setTraceID stores the gateway-chain trace id for this request. It is
// intentionally on requestTiming: the id must survive protocol conversions and
// deep egress send closures without threading a new parameter through every
// proxy function.
func (t *requestTiming) setTraceID(id string) {
	if t == nil {
		return
	}
	t.flagsMu.Lock()
	t.traceID = strings.TrimSpace(id)
	t.flagsMu.Unlock()
}

// traceIDValue returns the chain trace id, or "" for local/legacy requests.
func (t *requestTiming) traceIDValue() string {
	if t == nil {
		return ""
	}
	t.flagsMu.Lock()
	defer t.flagsMu.Unlock()
	return strings.TrimSpace(t.traceID)
}

func (t *requestTiming) markPrepReady() {
	if t == nil {
		return
	}
	t.prepReadyAt.CompareAndSwap(0, time.Now().UnixNano())
}

// recordStreamedTxBytes reports the true bytes streamed to the client. Nil-safe
// like the other marks, so non-proxy paths can call it unconditionally.
func (t *requestTiming) recordStreamedTxBytes(n int64) {
	if t == nil || n <= 0 {
		return
	}
	t.streamedTxBytes.Store(n)
}

// attachTxCounter wraps w so bytes delivered to the client are tallied, and
// returns the wrapper to use in place of w. Nil-safe: without timing the
// original writer is returned unchanged.
func (t *requestTiming) attachTxCounter(w http.ResponseWriter) http.ResponseWriter {
	if t == nil || w == nil {
		return w
	}
	counter := newCountingResponseWriter(w)
	t.txCounter = counter
	return counter
}

// recordCommittedStreamError 记录流已提交后的错误，让调用者不再向 SSE 尾部追加 HTTP/JSON。
func (t *requestTiming) recordCommittedStreamError(err error) int {
	if t == nil {
		return 0
	}
	return t.txCounter.noteStreamError(err)
}

// committedResponseStatus returns the status already written to the client.
// The failover loop can return an upstream refusal after the response writer
// has committed it (notably a non-stream 4xx); the handler must record and
// return that answer instead of appending a second gateway_error JSON body.
func (t *requestTiming) committedResponseStatus() int {
	if t == nil {
		return 0
	}
	return t.txCounter.committedStatus()
}

// streamedTx returns the bytes delivered to the client. Prefers the writer tally
// (covers every path); falls back to an explicitly recorded stream count.
func (t *requestTiming) streamedTx() int64 {
	if t == nil {
		return 0
	}
	if n := t.txCounter.BytesWritten(); n > 0 {
		return n
	}
	return t.streamedTxBytes.Load()
}

func (t *requestTiming) markUpstreamDoStart() {
	if t == nil {
		return
	}
	t.upstreamDoStartAt.Store(time.Now().UnixNano())
}

func (t *requestTiming) markUpstreamHeader() {
	if t == nil {
		return
	}
	t.upstreamHeaderAt.CompareAndSwap(0, time.Now().UnixNano())
}

func (t *requestTiming) markUpstreamFirstByte() {
	if t == nil {
		return
	}
	t.upstreamFirstByteAt.CompareAndSwap(0, time.Now().UnixNano())
}

func (t *requestTiming) markClientFirstWrite() {
	if t == nil {
		return
	}
	t.clientFirstWriteAt.CompareAndSwap(0, time.Now().UnixNano())
}

func (t *requestTiming) resetUpstreamMarks() {
	if t == nil {
		return
	}
	t.upstreamDoStartAt.Store(0)
	t.upstreamHeaderAt.Store(0)
	t.upstreamFirstByteAt.Store(0)
}

func msSinceStarted(started time.Time, nano int64) int64 {
	if nano <= 0 || started.IsZero() {
		return 0
	}
	delta := time.Unix(0, nano).Sub(started).Milliseconds()
	if delta < 0 {
		return 0
	}
	return delta
}

func msBetween(startNano, endNano int64) int64 {
	if startNano <= 0 || endNano <= 0 || endNano < startNano {
		return 0
	}
	return (endNano - startNano) / int64(time.Millisecond)
}

// snapshot computes persisted timing fields. ttftMs/latencyMs are authoritative
// values already measured by the handler; zeros in marks fall back gracefully.
func (t *requestTiming) snapshot(ttftMs, latencyMs int64) (
	prepMs, preUpstreamMs, upstreamTtfbMs, gatewayOverheadMs, convertOutMs, postMs int64, flags string,
) {
	if t == nil {
		if ttftMs > 0 && latencyMs > ttftMs {
			postMs = latencyMs - ttftMs
		}
		return 0, 0, 0, 0, 0, postMs, ""
	}

	prepReady := t.prepReadyAt.Load()
	doStart := t.upstreamDoStartAt.Load()
	firstByte := t.upstreamFirstByteAt.Load()
	if firstByte <= 0 {
		firstByte = t.upstreamHeaderAt.Load()
	}
	clientWrite := t.clientFirstWriteAt.Load()

	prepMs = msSinceStarted(t.started, prepReady)
	if doStart > 0 && prepReady > 0 {
		preUpstreamMs = msBetween(prepReady, doStart)
	} else if doStart > 0 {
		preUpstreamMs = msSinceStarted(t.started, doStart) - prepMs
		if preUpstreamMs < 0 {
			preUpstreamMs = 0
		}
	}
	if doStart > 0 && firstByte > 0 {
		upstreamTtfbMs = msBetween(doStart, firstByte)
	}
	if ttftMs > 0 && upstreamTtfbMs > 0 {
		gatewayOverheadMs = ttftMs - upstreamTtfbMs
		if gatewayOverheadMs < 0 {
			gatewayOverheadMs = 0
		}
	}
	if firstByte > 0 && clientWrite > 0 {
		convertOutMs = msBetween(firstByte, clientWrite)
	} else if firstByte > 0 && ttftMs > 0 {
		firstByteMs := msSinceStarted(t.started, firstByte)
		if ttftMs > firstByteMs {
			convertOutMs = ttftMs - firstByteMs
		}
	}
	if latencyMs > 0 && ttftMs > 0 && latencyMs > ttftMs {
		postMs = latencyMs - ttftMs
	}

	t.flagsMu.Lock()
	if len(t.flags) > 0 {
		parts := make([]string, 0, len(t.flags))
		for flag := range t.flags {
			parts = append(parts, string(flag))
		}
		// Stable-ish order for logs/SQL grouping.
		for i := 0; i < len(parts); i++ {
			for j := i + 1; j < len(parts); j++ {
				if parts[j] < parts[i] {
					parts[i], parts[j] = parts[j], parts[i]
				}
			}
		}
		flags = strings.Join(parts, ",")
	}
	t.flagsMu.Unlock()
	return prepMs, preUpstreamMs, upstreamTtfbMs, gatewayOverheadMs, convertOutMs, postMs, flags
}

type timingBody struct {
	io.ReadCloser
	timing *requestTiming
	once   sync.Once
}

func wrapTimingBody(body io.ReadCloser, t *requestTiming) io.ReadCloser {
	if body == nil || t == nil {
		return body
	}
	return &timingBody{ReadCloser: body, timing: t}
}

func (b *timingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.once.Do(func() { b.timing.markUpstreamFirstByte() })
	}
	return n, err
}

func doHTTPWithTiming(ctx context.Context, client *http.Client, request *http.Request) (*http.Response, error) {
	if client == nil {
		client = &http.Client{Timeout: 0}
	}
	t := requestTimingFrom(ctx)
	if t != nil {
		t.markUpstreamDoStart()
	}
	response, err := doUpstreamHTTP(ctx, client, request)
	if err != nil {
		return nil, err
	}
	if t != nil {
		t.markUpstreamHeader()
		response.Body = wrapTimingBody(response.Body, t)
	}
	return response, nil
}
