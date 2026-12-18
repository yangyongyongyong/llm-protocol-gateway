package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

// TestLogsStreamPushesWakeOnRecordRequestLog 验证实时流在请求日志写入后立即推送唤醒帧，并在连接断开后注销订阅者。
func TestLogsStreamPushesWakeOnRecordRequestLog(t *testing.T) {
	server, _ := monitorTestServer(t, monitorClaudeProvider(), monitorAPIKeyProvider())
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/__logs/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: monitorStreamTransport{identity: monitorAdminID()}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /__logs/stream status = %d, want 200", resp.StatusCode)
	}

	// 等待订阅者完成注册，再触发一条请求日志写入。
	deadline := time.Now().Add(2 * time.Second)
	for server.logStreamHub().subscribers() < 1 {
		if time.Now().After(deadline) {
			t.Fatal("log stream subscriber never registered")
		}
		time.Sleep(10 * time.Millisecond)
	}

	server.RecordRequestLogForTest(nil, time.Now(), domain.APIKey{ID: "k1", Name: "k1"}, "r1", "p1", "gpt-5", "/v1/responses", http.StatusOK, TokenUsage{})

	scanner := bufio.NewScanner(resp.Body)
	frame, ok := readMonitorStreamFrameWithin(t, scanner, 2*time.Second)
	if !ok {
		t.Fatal("expected log SSE frame, stream closed")
	}
	if frame.Event != "log" {
		t.Fatalf("frame event = %q, want log", frame.Event)
	}

	cancel()
	deadline = time.Now().Add(2 * time.Second)
	for server.logStreamHub().subscribers() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("subscriber leak: remaining=%d", server.logStreamHub().subscribers())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestLogsStreamRespectsUserIsolation 验证普通用户作用域只会收到名下 API Key 请求的唤醒，不会感知其他用户的流量。
func TestLogsStreamRespectsUserIsolation(t *testing.T) {
	server, _ := monitorTestServer(t, monitorClaudeProvider(), monitorAPIKeyProvider())
	userIdent := sessionIdentity{UserID: "user-1", Username: "u1", Role: domain.UserRoleUser}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.handleLogsStream(w, withPrincipal(r, userIdent, server.principalFor(userIdent)))
	}))
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/__logs/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /__logs/stream user status = %d, want 200", resp.StatusCode)
	}

	deadline := time.Now().Add(2 * time.Second)
	for server.logStreamHub().subscribers() < 1 {
		if time.Now().After(deadline) {
			t.Fatal("user subscriber never registered")
		}
		time.Sleep(10 * time.Millisecond)
	}

	scanner := bufio.NewScanner(resp.Body)
	gotEvent := make(chan string, 2)
	go func() {
		for {
			frame, ok := readMonitorStreamFrame(t, scanner)
			if !ok {
				return
			}
			gotEvent <- frame.Event
		}
	}()

	// 其他用户和无归属 Key 的请求不能唤醒 user-1。
	server.RecordRequestLogForTest(nil, time.Now(), domain.APIKey{ID: "k-other", Name: "other", OwnerUserID: "user-2"}, "r1", "p1", "gpt-5", "/v1/responses", http.StatusOK, TokenUsage{})
	server.RecordRequestLogForTest(nil, time.Now(), domain.APIKey{ID: "k-admin", Name: "admin", OwnerUserID: ""}, "r1", "p1", "gpt-5", "/v1/responses", http.StatusOK, TokenUsage{})
	select {
	case ev := <-gotEvent:
		t.Fatalf("user-1 received unexpected wake event %q for other user's key", ev)
	case <-time.After(150 * time.Millisecond):
	}

	// user-1 自己的 Key 请求应立即唤醒。
	server.RecordRequestLogForTest(nil, time.Now(), domain.APIKey{ID: "k-u1", Name: "u1", OwnerUserID: "user-1"}, "r1", "p1", "gpt-5", "/v1/responses", http.StatusOK, TokenUsage{})
	select {
	case ev := <-gotEvent:
		if ev != "log" {
			t.Fatalf("event = %q, want log", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected wake event for user-1's own key")
	}
}

// TestHandleLogsNoFlushSkipsBatchFlush 验证护盘节流模式传 noFlush=1 时不强制刷盘，默认请求仍立刻落盘可见。
func TestHandleLogsNoFlushSkipsBatchFlush(t *testing.T) {
	store := &fakeMemoryQueryLogStore{}
	server := NewServer(NewRouter(domain.GatewayState{}), monitor.NewStore(), store)
	server.requestLogBatcher = newRequestLogBatcher(store, func() int { return 7 }, nil, time.Hour, 1000)
	t.Cleanup(server.CloseRequestLogBatcher)

	server.RecordRequestLogForTest(nil, time.Now(), domain.APIKey{ID: "k1", Name: "k1"}, "r1", "p1", "gpt-5", "/v1/responses", http.StatusOK, TokenUsage{})

	// noFlush=1：批次留在内存中，不触发落盘。
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/__logs?page=1&pageSize=10&status=all&noFlush=1", nil)
	server.handleLogs(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /__logs?noFlush=1 status = %d", rec.Code)
	}
	var page monitor.RequestLogPage
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 0 {
		t.Fatalf("expected 0 flushed rows with noFlush=1, got %d", len(page.Items))
	}

	// 默认模式（不带 noFlush=1）：先刷盘再查，立刻返回刚才的成功日志。
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/__logs?page=1&pageSize=10&status=all", nil)
	server.handleLogs(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET /__logs status = %d", rec2.Code)
	}
	var page2 monitor.RequestLogPage
	if err := json.Unmarshal(rec2.Body.Bytes(), &page2); err != nil {
		t.Fatal(err)
	}
	if len(page2.Items) != 1 {
		t.Fatalf("expected 1 flushed row without noFlush, got %d", len(page2.Items))
	}
}

// fakeMemoryQueryLogStore 在内存中模拟已落库的请求日志存储，用于验证 noFlush 与立即刷盘行为。
type fakeMemoryQueryLogStore struct {
	fakeRequestLogStore
	rows []monitor.RequestLog
}

func (f *fakeMemoryQueryLogStore) Save(domain.GatewayState) error { return nil }

func (f *fakeMemoryQueryLogStore) AppendRequestLogs(logs []monitor.RequestLog) error {
	if err := f.fakeRequestLogStore.AppendRequestLogs(logs); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, item := range logs {
		item.ID = int64(len(f.rows) + 1)
		f.rows = append([]monitor.RequestLog{item}, f.rows...)
	}
	return nil
}

func (f *fakeMemoryQueryLogStore) QueryRequestLogs(query monitor.RequestLogQuery) (monitor.RequestLogPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	items := append([]monitor.RequestLog(nil), f.rows...)
	return monitor.RequestLogPage{Items: items, Total: len(items), Page: 1}, nil
}
