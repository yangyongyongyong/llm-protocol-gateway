package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

func TestPeerClientCancelRecords499(t *testing.T) {
	server := NewServer(NewRouter(domain.GatewayState{}), monitor.NewStore())
	account := peerAccount{User: domain.User{ID: "peer-user", GatewayID: "gw_peer_test"}, Key: domain.APIKey{ID: "peer-key", Name: "下游网关"}}
	provider := domain.Provider{ID: "pod", Protocol: domain.ProtocolOpenAIResponses}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, peerEndpointPrefix+"chat/completions", nil).WithContext(ctx)
	server.recordPeerRequestLog(req, time.Now(), account, provider, "gemini-4-carbon", statusClientClosedRequest, TokenUsage{}, []byte(`{"model":"gemini-4-carbon"}`), []byte("context canceled"))
	items := server.logs.List(10)
	if len(items) != 1 {
		t.Fatalf("logs=%d", len(items))
	}
	if items[0].Status != statusClientClosedRequest {
		t.Fatalf("status=%d", items[0].Status)
	}
}
