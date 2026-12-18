package gateway

import (
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

const (
	// logStreamMaxSubscribers 限制同时打开「API 日志实时流」的标签页上限，避免异常连接占满 goroutine。
	logStreamMaxSubscribers = 64
)

type logStreamSubscriber struct {
	scopeAll bool
	userID   string
	wake     chan struct{}
}

// logStreamHub 管理 GET /__logs/stream 的在线订阅者，在请求落账后发出轻量唤醒信号，
// 不缓存整表数据也不触碰 SQLite，零空闲写盘开销。
type logStreamHub struct {
	mu   sync.Mutex
	subs map[*logStreamSubscriber]struct{}
}

// newLogStreamHub 创建请求日志实时唤醒中心。
func newLogStreamHub() *logStreamHub {
	return &logStreamHub{subs: map[*logStreamSubscriber]struct{}{}}
}

// subscribe 按当前访问者作用域注册一个订阅通道。
func (h *logStreamHub) subscribe(scopeAll bool, userID string) (*logStreamSubscriber, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.subs) >= logStreamMaxSubscribers {
		return nil, false
	}
	sub := &logStreamSubscriber{
		scopeAll: scopeAll,
		userID:   userID,
		wake:     make(chan struct{}, 1),
	}
	h.subs[sub] = struct{}{}
	return sub, true
}

// unsubscribe 注销订阅者并释放引用。
func (h *logStreamHub) unsubscribe(sub *logStreamSubscriber) {
	if h == nil || sub == nil {
		return
	}
	h.mu.Lock()
	delete(h.subs, sub)
	h.mu.Unlock()
}

// subscribers 返回当前在线订阅数（用于诊断与测试）。
func (h *logStreamHub) subscribers() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// publish 向有权看到该次请求的在线订阅者投递唤醒信号；使用大小为 1 的非阻塞通道自动合并突发。
func (h *logStreamHub) publish(gatewayKeyMatched bool, ownerUserID string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	if len(h.subs) == 0 {
		h.mu.Unlock()
		return
	}
	targets := make([]*logStreamSubscriber, 0, len(h.subs))
	for sub := range h.subs {
		if sub.scopeAll || (gatewayKeyMatched && sub.userID != "" && ownerUserID == sub.userID) {
			targets = append(targets, sub)
		}
	}
	h.mu.Unlock()

	for _, sub := range targets {
		select {
		case sub.wake <- struct{}{}:
		default:
		}
	}
}

// logStreamHub 惰性初始化日志实时唤醒中心，兼容测试中直接构造的零值 Server。
func (s *Server) logStreamHub() *logStreamHub {
	s.logHubOnce.Do(func() {
		s.logHub = newLogStreamHub()
	})
	return s.logHub
}

// publishRequestLogWake 在单条请求日志写入后广播轻量唤醒，让停留在第 1 页实时模式的控制台立刻增量拉取。
func (s *Server) publishRequestLogWake(gatewayKeyMatched bool, ownerUserID string) {
	if s == nil {
		return
	}
	s.logStreamHub().publish(gatewayKeyMatched, ownerUserID)
}

// handleLogsStream 提供 GET /__logs/stream SSE 唤醒流：仅推送「有新日志」信号，
// 具体列表与筛选仍走 GET /__logs，从而严格复用权限过滤且在无新请求时不产生任何 SQLite I/O。
func (s *Server) handleLogsStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if _, ok := w.(http.Flusher); !ok {
		writeOpenAIError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	identity := s.requestIdentity(r)
	principal := s.requestPrincipal(r)
	scopeAll := principal.scopeOf() == domain.ScopeAll

	hub := s.logStreamHub()
	sub, ok := hub.subscribe(scopeAll, identity.UserID)
	if !ok {
		writeOpenAIError(w, http.StatusServiceUnavailable, "日志实时流连接数已达上限")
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
	if _, err := stream.Write([]byte(": connected\n\n")); err != nil {
		return
	}
	stream.Flush()

	stopHeartbeat := startSSEHeartbeat(stream, sseHeartbeatInterval)
	defer stopHeartbeat()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-sub.wake:
			frame := fmt.Sprintf("event: log\ndata: {\"ts\":%d}\n\n", time.Now().UnixMilli())
			if _, err := stream.Write([]byte(frame)); err != nil {
				return
			}
			stream.Flush()
		}
	}
}
