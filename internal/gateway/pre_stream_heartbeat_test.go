package gateway

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

func withShortPreStreamHeartbeat(t *testing.T) {
	t.Helper()
	oldDelay, oldInterval := preStreamHeartbeatDelay, sseHeartbeatInterval
	preStreamHeartbeatDelay = 10 * time.Millisecond
	sseHeartbeatInterval = 10 * time.Millisecond
	t.Cleanup(func() {
		preStreamHeartbeatDelay = oldDelay
		sseHeartbeatInterval = oldInterval
	})
}

func waitForHeartbeat(t *testing.T, hb *preStreamHeartbeat) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !hb.HeartbeatStarted() {
		if time.Now().After(deadline) {
			t.Fatal("heartbeat did not start")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// A fast request must keep the normal failover path: no SSE commit before the
// grace period, so an upstream error can still be a real HTTP status.
func TestPreStreamHeartbeatWaitsForGrace(t *testing.T) {
	withShortPreStreamHeartbeat(t)
	rec := httptest.NewRecorder()
	hb := newPreStreamHeartbeat(rec, domain.ProtocolOpenAIResponses)
	if hb.HeartbeatStarted() {
		t.Fatal("committed before the grace period")
	}
	time.Sleep(3 * time.Millisecond)
	if hb.HeartbeatStarted() {
		t.Fatal("committed too early")
	}
	hb.Stop()
	if rec.Body.Len() != 0 {
		t.Fatalf("wrote before the grace period: %q", rec.Body.String())
	}
}

// Once the grace period passes, the edge sees SSE headers and keep-alives
// instead of an idle origin.
func TestPreStreamHeartbeatCommitsSSEAndKeepsAlive(t *testing.T) {
	withShortPreStreamHeartbeat(t)
	rec := httptest.NewRecorder()
	hb := newPreStreamHeartbeat(rec, domain.ProtocolOpenAIResponses)
	waitForHeartbeat(t, hb)
	time.Sleep(15 * time.Millisecond)
	hb.Stop()
	if got := rec.Header().Get("Content-Type"); !strings.Contains(got, "text/event-stream") {
		t.Fatalf("content type = %q", got)
	}
	if body := rec.Body.String(); !strings.HasPrefix(body, ": ping\n\n") || strings.Count(body, ": ping\n\n") < 2 {
		t.Fatalf("expected repeated heartbeats, got %q", body)
	}
}

// Real upstream bytes take over: the heartbeat stops and a later error is not
// appended as a second frame.
func TestPreStreamHeartbeatStopsOnRealBody(t *testing.T) {
	withShortPreStreamHeartbeat(t)
	rec := httptest.NewRecorder()
	hb := newPreStreamHeartbeat(rec, domain.ProtocolOpenAIResponses)
	waitForHeartbeat(t, hb)
	hb.WriteHeader(http.StatusOK)
	if _, err := hb.Write([]byte("event: response.output_text.delta\ndata: {\"delta\":\"hi\"}\n\n")); err != nil {
		t.Fatal(err)
	}
	hb.WriteError(errors.New("late failure"))
	hb.Stop()
	body := rec.Body.String()
	if !strings.Contains(body, "response.output_text.delta") {
		t.Fatalf("real body missing: %q", body)
	}
	if strings.Contains(body, "late failure") {
		t.Fatalf("an error was appended after real output: %q", body)
	}
}

// A failed attempt after the early commit is rendered once as an SSE error in
// the client's dialect, not as raw JSON after ping comments.
func TestPreStreamHeartbeatTurnsLateErrorIntoSSEFrame(t *testing.T) {
	withShortPreStreamHeartbeat(t)
	rec := httptest.NewRecorder()
	hb := newPreStreamHeartbeat(rec, domain.ProtocolOpenAIResponses)
	waitForHeartbeat(t, hb)
	hb.WriteHeader(http.StatusBadGateway)
	if _, err := hb.Write([]byte(`{"error":{"message":"upstream down"}}`)); err != nil {
		t.Fatal(err)
	}
	hb.WriteError(errors.New("second failure"))
	hb.Stop()
	body := rec.Body.String()
	if !strings.Contains(body, "event: error") || !strings.Contains(body, "upstream down") {
		t.Fatalf("expected one SSE error frame, got %q", body)
	}
	if strings.Contains(body, "second failure") {
		t.Fatalf("duplicate error frame: %q", body)
	}
}

// 正常响应会先把草稿响应头一次性写到底层，再提交状态码；底层原有头也要保留。
func TestPreStreamHeartbeatBuffersHeadersUntilRealResponse(t *testing.T) {
	withShortPreStreamHeartbeat(t)
	rec := httptest.NewRecorder()
	rec.Header().Set("X-Base", "keep")
	hb := newPreStreamHeartbeat(rec, domain.ProtocolOpenAIResponses)
	hb.Header().Set("X-Upstream", "value")
	hb.WriteHeader(http.StatusCreated)
	if _, err := hb.Write([]byte("real-body")); err != nil {
		t.Fatal(err)
	}
	// 写响应之后等待超过心跳宽限：真实响应已开始，不能再被追加 SSE 心跳。
	time.Sleep(20 * time.Millisecond)
	hb.Stop()
	if rec.Code != http.StatusCreated {
		t.Fatalf("status=%d, want %d", rec.Code, http.StatusCreated)
	}
	if got := rec.Header().Get("X-Upstream"); got != "value" {
		t.Fatalf("X-Upstream=%q, want value", got)
	}
	if got := rec.Header().Get("X-Base"); got != "keep" {
		t.Fatalf("X-Base=%q, want keep", got)
	}
	if got := rec.Body.String(); got != "real-body" {
		t.Fatalf("body=%q, want real-body", got)
	}
}

// 未显式 WriteHeader 时，第一次 Write 也要提交草稿头并停止心跳续写。
func TestPreStreamHeartbeatImplicitWriteStopsHeartbeat(t *testing.T) {
	withShortPreStreamHeartbeat(t)
	rec := httptest.NewRecorder()
	hb := newPreStreamHeartbeat(rec, domain.ProtocolOpenAIResponses)
	hb.Header().Set("Content-Type", "application/json")
	if _, err := hb.Write([]byte("{\"ok\":true}")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	hb.Stop()
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type=%q, want application/json", got)
	}
	if got := rec.Body.String(); got != "{\"ok\":true}" {
		t.Fatalf("body=%q contains heartbeat or lost real bytes", got)
	}
}

// 上游响应头复制与超时心跳不能并发修改同一个底层 http.Header。
func TestPreStreamHeartbeatHeaderWritesDoNotRaceWithCommit(t *testing.T) {
	withShortPreStreamHeartbeat(t)
	rec := httptest.NewRecorder()
	hb := newPreStreamHeartbeat(rec, domain.ProtocolOpenAIResponses)
	deadline := time.Now().Add(time.Second)
	for !hb.HeartbeatStarted() {
		if time.Now().After(deadline) {
			t.Fatal("heartbeat did not start")
		}
		hb.Header().Set("X-Upstream", "copying")
	}
	hb.Stop()
	if got := rec.Header().Get("Content-Type"); !strings.Contains(got, "text/event-stream") {
		t.Fatalf("heartbeat Content-Type=%q, want text/event-stream", got)
	}
	if !strings.HasPrefix(rec.Body.String(), ": ping\n\n") {
		t.Fatalf("heartbeat body=%q, want leading : ping", rec.Body.String())
	}
}

func TestRequestIsStreaming(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	if requestIsStreaming(req, map[string]any{"stream": true}) != true {
		t.Fatal("stream:true must count")
	}
	if requestIsStreaming(req, map[string]any{}) {
		t.Fatal("a plain request is not streaming")
	}
	req.Header.Set("Accept", "text/event-stream")
	if !requestIsStreaming(req, map[string]any{}) {
		t.Fatal("Accept: text/event-stream must count")
	}
}

func TestRequestBodyIsStreaming(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	if !requestBodyIsStreaming(req, []byte(`{"stream":true}`)) {
		t.Fatal("stream:true body must count")
	}
	if requestBodyIsStreaming(req, []byte(`{"stream":false}`)) {
		t.Fatal("stream:false body must not count")
	}
	req.Header.Set("Accept", "text/event-stream")
	if !requestBodyIsStreaming(req, []byte(`not-json`)) {
		t.Fatal("Accept header must count when the body is unparsable")
	}
}
