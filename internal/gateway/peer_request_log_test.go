package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

// TestPeerFailureLogKeepsFullRequestBody 验证父网关在失败时保留下游完整请求体，
// 成功和客户端主动取消仍不保存对话正文。
func TestPeerFailureLogKeepsFullRequestBody(t *testing.T) {
	server := NewServer(NewRouter(domain.GatewayState{}), monitor.NewStore())
	account := peerAccount{
		User: domain.User{ID: "peer-user", GatewayID: "gw_peer_test"},
		Key:  domain.APIKey{ID: "peer-key", Name: "下游网关"},
	}
	provider := domain.Provider{ID: "pod", Protocol: domain.ProtocolOpenAIResponses}
	// 超过普通错误日志 256 KiB 的上限，只有对端失败专用额度才能完整保留。
	bigBody := `{"model":"gemini-4-carbon","input":"` + strings.Repeat("x", 300*1024) + `"}`
	req := httptest.NewRequest(http.MethodPost, peerEndpointPrefix+"chat/completions", nil)

	server.recordPeerRequestLog(req, time.Now(), account, provider, "gemini-4-carbon", http.StatusBadRequest,
		TokenUsage{}, []byte(bigBody), []byte(`{"error":{"message":"invalid thought signature"}}`))
	server.recordPeerRequestLog(req, time.Now(), account, provider, "gemini-4-carbon", http.StatusOK,
		TokenUsage{}, []byte(`{"input":"ok"}`), nil)
	server.recordPeerRequestLog(req, time.Now(), account, provider, "gemini-4-carbon", statusClientClosedRequest,
		TokenUsage{}, []byte(bigBody), []byte("context canceled"))

	items := server.logs.List(10)
	if len(items) != 3 {
		t.Fatalf("logs = %d, want 3", len(items))
	}
	for _, item := range items {
		switch item.Status {
		case http.StatusBadRequest:
			if item.RequestBody != bigBody {
				t.Fatalf("failed peer request body truncated: got %d bytes, want %d", len(item.RequestBody), len(bigBody))
			}
		case http.StatusOK:
			if item.RequestBody != "" {
				t.Fatalf("successful peer request must keep only usage, got %d body bytes", len(item.RequestBody))
			}
		case statusClientClosedRequest:
			if strings.Contains(item.RequestBody, strings.Repeat("x", 1024)) {
				t.Fatalf("client-canceled peer request must not retain the conversation body")
			}
		}
	}
}
