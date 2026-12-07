package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

// 长 Responses 流以实际终态为准：截断的日志前缀不能生成用量或掩盖尾部错误。
func TestRequestLogObservesLongResponsesStreamEnd(t *testing.T) {
	const secret = "sk-testabcdefghijklmnopqrstuvwxyz1234567890"
	opening := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\",\"model\":\"m\",\"usage\":{\"input_tokens\":93605,\"output_tokens\":0}}}\n\n"
	chunk := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"quoted response.failed: " + strings.Repeat("x", 8192) + "\"}\n\n"
	prefix := opening + strings.Repeat(chunk, 1+passThroughLogBufferMax/len(chunk))
	const complete = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"status\":\"completed\"}}\n\n"
	for _, tc := range []struct {
		name, terminal, errContains string
		input, output               int64
		known, disconnect           bool
	}{
		{name: "failure after log byte cap", terminal: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"temporarily_unavailable\",\"message\":\"backend unavailable " + secret + "\"}}}\n\n", errContains: "temporarily_unavailable"},
		{name: "error event without second terminal", terminal: "event: error\ndata: {\"error\":{\"code\":\"rate_limit\",\"message\":\"try later\"}}\n\n", errContains: "rate_limit"},
		{name: "complete with usage", terminal: "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":93605,\"output_tokens\":70213}}}\n\n", input: 93605, output: 70213, known: true},
		{name: "complete without usage", terminal: complete},
		{name: "output limit is not a stream error", terminal: "event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"},\"usage\":{\"input_tokens\":93605,\"output_tokens\":64000}}}\n\n", input: 93605, output: 64000, known: true},
		{name: "disconnect after completed", terminal: complete, disconnect: true},
		{name: "unexpected EOF", errContains: streamCutMessage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sse := prefix + tc.terminal
			var primaryHits, backupHits atomic.Int32
			first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				primaryHits.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, sse)
			}))
			defer first.Close()
			backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				backupHits.Add(1)
				w.WriteHeader(http.StatusBadGateway)
			}))
			defer backup.Close()
			state := domain.GatewayState{
				Providers: []domain.Provider{
					{ID: "p1", Name: "primary", Protocol: domain.ProtocolOpenAIResponses, BaseURL: first.URL + "/v1", AuthType: domain.AuthTypeAPIKey, APIKeySource: "literal:test-upstream", Models: []domain.Model{{ID: "m"}}},
					{ID: "p2", Name: "backup", Protocol: domain.ProtocolOpenAIResponses, BaseURL: backup.URL + "/v1", AuthType: domain.AuthTypeAPIKey, APIKeySource: "literal:test-upstream", Models: []domain.Model{{ID: "m"}}},
				},
				Routes:  []domain.Route{{ID: "r1", Name: "responses", ProviderID: "p1", OutputProtocol: domain.ProtocolOpenAIResponses, Enabled: true}},
				APIKeys: []domain.APIKey{{ID: "k1", Name: "key1", Key: "test-gateway-key", RouteID: "r1", Enabled: true, StreamEnabled: true, FallbackProviderIDs: []string{"p2"}, FallbackModels: []string{"m"}}},
			}
			server := NewServer(NewRouter(state), monitor.NewStore())
			putPriceOn(t, server, domain.ModelPrice{ProviderID: "p1", ModelID: "m", InputUSDPerMTok: 5, OutputUSDPerMTok: 25})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(`{"model":"m","stream":true,"input":"hi"}`)).WithContext(ctx)
			req.Header.Set("Authorization", "Bearer test-gateway-key")
			rec := httptest.NewRecorder()
			var writer http.ResponseWriter = rec
			if tc.disconnect {
				writer = &cancelOnCompletedWriter{ResponseRecorder: rec, cancel: cancel}
			}
			server.handleOpenAIResponses(writer, req)
			body := rec.Body.String()
			if rec.Code != http.StatusOK || primaryHits.Load() != 1 || backupHits.Load() != 0 {
				t.Fatalf("status=%d primary=%d backup=%d, want 200 with one upstream attempt; body=%.300s", rec.Code, primaryHits.Load(), backupHits.Load(), body)
			}
			if tc.terminal != "" && body != sse {
				t.Fatalf("gateway modified SSE: got %d bytes, want %d", len(body), len(sse))
			}
			if tc.terminal == "" && (!strings.HasPrefix(body, prefix+"event: response.failed\n") || strings.Contains(body, "gateway_error")) {
				t.Fatalf("expected a native SSE failure only, appended %q", strings.TrimPrefix(body, prefix))
			}
			rows := server.logs.List(2)
			if len(rows) != 1 {
				t.Fatalf("got %d request logs, want 1", len(rows))
			}
			row := rows[0]
			failed := tc.errContains != ""
			if row.Status != http.StatusOK || row.Analysis.StreamFailed != failed || (failed && !strings.Contains(row.ErrorDescription, tc.errContains)) || (!failed && row.ErrorDescription != "") || strings.Contains(row.ErrorDescription, secret) {
				t.Fatalf("HTTP=%d, streamFailed=%v, error=%q", row.Status, row.Analysis.StreamFailed, row.ErrorDescription)
			}
			if row.Analysis.UsageUnknown == tc.known || row.InputTokens != tc.input || row.OutputTokens != tc.output || row.Priced != tc.known {
				t.Fatalf("usage: unknown=%v in=%d out=%d priced=%v", row.Analysis.UsageUnknown, row.InputTokens, row.OutputTokens, row.Priced)
			}
			if err := server.logs.FlushUsage(context.Background()); err != nil {
				t.Fatal(err)
			}
			today := server.logs.UsageStats(time.Now()).Today.Total
			if today.RequestCount != 1 || today.OutputTokens != tc.output || (today.PricedCount == 1) != tc.known {
				t.Fatalf("daily usage does not match the reported counts: %+v", today)
			}
		})
	}
}

// 超长正文与失败帧可以被任意拆片，忽略前者并保留脱敏且有界的错误摘要。
func TestStreamFailureLogSkipsOversizedAnswerLine(t *testing.T) {
	var log streamFailureLog
	log.observe([]byte(`data: {"type":"response.output_text.delta","delta":"`))
	log.observe([]byte(strings.Repeat("x", streamFailureLineLimit)))
	log.observe([]byte("\"}\r\n\r\nevent: error\r\nda"))
	log.observe([]byte(`ta: {"message":"error token sk-testabcdefghijklmnopqrstuvwxyz1234567890 ` + strings.Repeat("羽", 500) + `"}`))
	message := log.failure()
	if !strings.Contains(message, "error token") || strings.Contains(message, "sk-test") || len(message) > streamFailureSummaryLimit+32 {
		t.Fatalf("unexpected summary (%d bytes): %.120s", len(message), message)
	}
}
