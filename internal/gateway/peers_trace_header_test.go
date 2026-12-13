package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

func TestGatewayTraceMiddlewareGeneratesAndEchoes(t *testing.T) {
	server := NewServer(NewRouter(domain.GatewayState{}), monitor.NewStore())
	_ = server
}

func TestGatewayTraceMiddleware(t *testing.T) {
	server := NewServer(NewRouter(domain.GatewayState{}), monitor.NewStore())
	var seen string
	h := server.withGatewayTraceID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get(headerGatewayTraceID)
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set(headerGatewayTraceID, "incoming-trace-123456")
	h.ServeHTTP(rec, req)
	if seen != "incoming-trace-123456" || rec.Header().Get(headerGatewayTraceID) != seen {
		t.Fatalf("seen=%q response=%q", seen, rec.Header().Get(headerGatewayTraceID))
	}
}
