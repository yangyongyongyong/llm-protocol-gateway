package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

// preStreamHeartbeatDelay is how long a streaming request may wait for any
// upstream response before the gateway commits SSE headers and starts sending
// comment frames. Cloudflare cuts an origin that has not answered in about
// 100 seconds; a model that thinks for a long time before its first token is
// invisible to the edge otherwise. The delay keeps fast requests on the normal
// failover path (nothing is committed, so an error can still be a real HTTP
// status) while slow ones get a live SSE stream.
var preStreamHeartbeatDelay = 10 * time.Second

// preStreamHeartbeat wraps the response writer of a streaming request. After
// preStreamHeartbeatDelay it commits 200 + text/event-stream and writes
// ": ping" frames until the first real upstream byte arrives. It deliberately
// does not count as a real write for TTFT (the existing TTFT writer ignores SSE
// comments), but it does commit the response: a later failure has to be told to
// the client as an SSE error event instead of an HTTP status.
type preStreamHeartbeat struct {
	mu     sync.Mutex
	base   http.ResponseWriter
	header http.Header
	proto  domain.Protocol
	done   chan struct{}
	exited chan struct{}

	heartbeatCommitted bool
	headersApplied     bool
	realStarted        bool
	realStatus         int
	wroteRealBody      bool
	errorFrameWritten  bool
	stopped            bool
	stopOnce           sync.Once
}

func newPreStreamHeartbeat(base http.ResponseWriter, proto domain.Protocol) *preStreamHeartbeat {
	// 草稿响应头与底层 map 分开保存：请求协程只改草稿，后台心跳只碰底层。
	// 两条路径直到真正提交响应时才在 mu 下合并，避免并发读写 http.Header。
	header := make(http.Header, len(base.Header()))
	for key, values := range base.Header() {
		header[key] = append([]string(nil), values...)
	}
	w := &preStreamHeartbeat{
		base:   base,
		header: header,
		proto:  proto,
		done:   make(chan struct{}),
		exited: make(chan struct{}),
	}
	go w.run()
	return w
}

func (w *preStreamHeartbeat) run() {
	defer close(w.exited)
	timer := time.NewTimer(preStreamHeartbeatDelay)
	defer timer.Stop()
	select {
	case <-w.done:
		return
	case <-timer.C:
	}

	w.mu.Lock()
	if w.stopped || w.realStarted {
		w.mu.Unlock()
		return
	}
	w.commitHeartbeatLocked()
	w.mu.Unlock()

	ticker := time.NewTicker(sseHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-w.done:
			return
		case <-ticker.C:
			w.mu.Lock()
			if w.stopped || w.realStarted {
				w.mu.Unlock()
				return
			}
			w.writeHeartbeatLocked()
			w.mu.Unlock()
		}
	}
}

// commitHeartbeatLocked opens the stream with SSE headers and the first
// keep-alive. Caller holds w.mu.
func (w *preStreamHeartbeat) commitHeartbeatLocked() {
	header := w.base.Header()
	header.Set("Content-Type", "text/event-stream; charset=utf-8")
	header.Set("Cache-Control", "no-cache")
	header.Set("Connection", "keep-alive")
	w.base.WriteHeader(http.StatusOK)
	w.heartbeatCommitted = true
	w.headersApplied = true
	w.writeHeartbeatLocked()
}

// applyHeadersLocked 把请求协程维护的草稿响应头一次性覆盖到底层 writer。
// 调用方必须持有 w.mu；覆盖而不是逐项 Add，才能同时保留 Del 与多值头的语义。
func (w *preStreamHeartbeat) applyHeadersLocked() {
	if w.headersApplied {
		return
	}
	dst := w.base.Header()
	for key := range dst {
		delete(dst, key)
	}
	for key, values := range w.header {
		dst[key] = append([]string(nil), values...)
	}
	w.headersApplied = true
}

func (w *preStreamHeartbeat) writeHeartbeatLocked() {
	if _, err := w.base.Write(sseHeartbeatComment); err != nil {
		w.stopped = true
		return
	}
	w.flushLocked()
}

func (w *preStreamHeartbeat) flushLocked() {
	if f, ok := w.base.(http.Flusher); ok {
		f.Flush()
	}
}

// Header 返回只给当前请求协程使用的草稿响应头，不直接暴露底层 map。
func (w *preStreamHeartbeat) Header() http.Header { return w.header }

func (w *preStreamHeartbeat) WriteHeader(statusCode int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.realStarted {
		return
	}
	w.realStarted = true
	w.realStatus = statusCode
	if w.heartbeatCommitted {
		// The SSE headers are already on the wire; a later status cannot
		// replace them. Keep the status for error-body shaping below.
		return
	}
	w.applyHeadersLocked()
	w.base.WriteHeader(statusCode)
}

func (w *preStreamHeartbeat) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(p) == 0 {
		return 0, nil
	}
	if w.heartbeatCommitted {
		if w.realStatus >= http.StatusBadRequest {
			// The attempt failed after the early commit. Turn its error body
			// into one SSE error frame instead of appending raw JSON after
			// keep-alive comments.
			if !w.errorFrameWritten {
				w.errorFrameWritten = true
				message := summarizeUpstreamHTTPError(w.realStatus, p)
				frame := sseErrorFrame(w.proto, errors.New(message))
				_, _ = w.base.Write(frame)
				w.flushLocked()
			}
			return len(p), nil
		}
	}
	// 没有显式 WriteHeader 时，Write 会隐式提交 200；先落草稿头并把这次
	// 响应标记为真正开始，防止心跳定时器在真实正文后继续追加 SSE 注释帧。
	if !w.realStarted {
		w.realStarted = true
		w.realStatus = http.StatusOK
	}
	w.applyHeadersLocked()
	w.wroteRealBody = true
	return w.base.Write(p)
}

func (w *preStreamHeartbeat) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	// Flush 在未显式写状态时会隐式提交 200；同样先合并草稿头并阻止心跳续写。
	if !w.heartbeatCommitted {
		if !w.realStarted {
			w.realStarted = true
			w.realStatus = http.StatusOK
		}
		w.applyHeadersLocked()
	}
	w.flushLocked()
}

// WriteError closes an early-committed stream when the failover loop ran out
// of candidates. It is a no-op once real content (or another error frame) has
// gone out.
func (w *preStreamHeartbeat) WriteError(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.heartbeatCommitted || w.wroteRealBody || w.errorFrameWritten {
		return
	}
	w.errorFrameWritten = true
	frame := sseErrorFrame(w.proto, err)
	_, _ = w.base.Write(frame)
	w.flushLocked()
}

// HeartbeatStarted reports that the SSE headers were committed by the
// keep-alive, i.e. the handler must not try to write an HTTP error afterwards.
func (w *preStreamHeartbeat) HeartbeatStarted() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.heartbeatCommitted
}

func (w *preStreamHeartbeat) Stop() {
	if w == nil {
		return
	}
	w.stopOnce.Do(func() { close(w.done) })
	select {
	case <-w.exited:
	case <-time.After(sseHeartbeatJoinTimeout):
	}
}

// requestBodyIsStreaming 在只有原始请求体时判断是否流式：优先读 JSON 的
// stream 字段，解析失败再退回 Accept 头。对端入口拿到的是 payload 字节，
// 没有预先解析好的 map。
func requestBodyIsStreaming(r *http.Request, body []byte) bool {
	var req map[string]any
	if json.Unmarshal(body, &req) == nil {
		return requestIsStreaming(r, req)
	}
	return r != nil && strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream")
}

func requestIsStreaming(r *http.Request, req map[string]any) bool {
	if stream, _ := req["stream"].(bool); stream {
		return true
	}
	return r != nil && strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream")
}

// sseErrorFrame renders a terminal error in the client's own SSE dialect.
func sseErrorFrame(protocol domain.Protocol, err error) []byte {
	message := "upstream request failed"
	if err != nil && strings.TrimSpace(err.Error()) != "" {
		message = err.Error()
	}
	encode := func(value any) string {
		raw, marshalErr := json.Marshal(value)
		if marshalErr != nil {
			return `{"error":{"message":"upstream request failed"}}`
		}
		return string(raw)
	}
	switch protocol {
	case domain.ProtocolClaude:
		return []byte("event: error\ndata: " + encode(map[string]any{
			"type":  "error",
			"error": map[string]any{"type": "api_error", "message": message},
		}) + "\n\n")
	case domain.ProtocolOpenAIResponses:
		return []byte("event: error\ndata: " + encode(map[string]any{
			"type": "error", "code": "upstream_error", "message": message, "param": nil,
		}) + "\n\n")
	case domain.ProtocolGemini:
		return []byte("data: " + encode(map[string]any{
			"error": map[string]any{"code": http.StatusBadGateway, "message": message, "status": "UNAVAILABLE"},
		}) + "\n\n")
	default:
		return []byte("data: " + encode(map[string]any{
			"error": map[string]any{"message": message, "type": "upstream_error"},
		}) + "\n\ndata: [DONE]\n\n")
	}
}
