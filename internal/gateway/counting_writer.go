package gateway

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
)

// countingResponseWriter tallies bytes written to the client so daily traffic
// accounting works on every path — pass-through and all six protocol
// conversions alike. Counting here rather than at the log body is deliberate:
// successful responses log an empty body, and streamed bodies are capped at
// passThroughLogBufferMax, so neither reflects real bytes.
//
// It forwards Flush/Hijack/ReadFrom because the streaming writers in this
// package type-assert them on the writer they are handed; dropping them would
// turn SSE into a buffered response.
type countingResponseWriter struct {
	http.ResponseWriter
	mu      sync.Mutex // 只保护日志元数据，绝不持锁访问底层网络 writer。
	written int64
	status  int
	stream  *streamFailureLog
}

func newCountingResponseWriter(w http.ResponseWriter) *countingResponseWriter {
	return &countingResponseWriter{ResponseWriter: w}
}

// WriteHeader 记录实际提交的状态和流类型；重复提交不覆盖第一次响应。
func (c *countingResponseWriter) WriteHeader(status int) {
	if status >= 200 {
		c.markResponse(status)
	}
	c.ResponseWriter.WriteHeader(status)
}

// markResponse 标记出站 SSE；失败转移在这个 writer 外面，丢弃的候选不会污染这里。
func (c *countingResponseWriter) markResponse(status int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.status != 0 {
		return
	}
	c.status = status
	if mediaType, _, _ := strings.Cut(c.Header().Get("Content-Type"), ";"); strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream") {
		c.stream = &streamFailureLog{}
	}
}

// Write 只旁观底层 writer 已接收的字节，不修改或缓冲客户端响应。
func (c *countingResponseWriter) Write(p []byte) (int, error) {
	c.markResponse(http.StatusOK)
	n, err := c.ResponseWriter.Write(p)
	if n > 0 {
		c.mu.Lock()
		c.written += int64(n)
		if c.stream != nil {
			c.stream.observe(p[:n])
		}
		c.mu.Unlock()
	}
	return n, err
}

func (c *countingResponseWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		c.markResponse(http.StatusOK)
		f.Flush()
	}
}

func (c *countingResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := c.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, errors.New("response writer does not support hijacking")
}

// committedStatus reports the HTTP status already sent to the client, or 0
// when nothing has been committed. A body write without an explicit
// WriteHeader counts as the implicit 200.
func (c *countingResponseWriter) committedStatus() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.written > 0 && c.status == 0 {
		return 200
	}
	return c.status
}

// BytesWritten is the total payload delivered to the client.
func (c *countingResponseWriter) BytesWritten() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.written
}

// streamFailure 返回实际交付的协议错误；不会读取被丢弃的候选或截断日志体。
func (c *countingResponseWriter) streamFailure() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stream == nil {
		return ""
	}
	return c.stream.failure()
}

// noteStreamError 在流已经开始时保留线上的 HTTP 状态；无明确错误帧才用传输错误兜底。
func (c *countingResponseWriter) noteStreamError(err error) int {
	if c == nil || err == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stream == nil || c.status < 200 || c.status >= 300 {
		return 0
	}
	if c.stream.failure() == "" {
		c.stream.setFailure(err.Error())
	}
	return c.status
}
