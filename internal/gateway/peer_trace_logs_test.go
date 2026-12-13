package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

func TestPeerTraceLogsRequiresExactTraceID(t *testing.T) {
	server := newPeerTestServer(t)
	request := httptest.NewRequest(http.MethodGet, "/__peer/logs", nil)
	request.Header.Set("Authorization", "Bearer "+peerTokenPrefix+"invalid")
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("invalid peer credential status=%d body=%s", recorder.Code, recorder.Body.String())
	}
}

func TestPeerTraceLogsAggregatesLocalAndUpstream(t *testing.T) {
	const traceID = "4f8b2c9d1e0a7f3b6c5d4e3f2a1b0c9d"
	const parentID = "gw_aaaaaaaaaaaaaaaa"

	parentRows := []monitor.RequestLog{
		{ID: 11, Time: time.Now(), TraceID: traceID, PeerDirection: "ingress", PeerGatewayID: "gw_child", ProviderID: "parent-provider", Model: "m", Status: 502, ErrorDescription: "upstream failed"},
	}
	parent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/__peer/logs" || r.URL.Query().Get("traceId") != traceID {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"traceId": traceID,
			"gateway": map[string]any{"gatewayId": parentID, "gatewayName": "parent", "logs": traceLogViews(monitor.RequestLogPage{Items: parentRows}, parentID, "parent")},
			"peers":   []any{},
		})
	}))
	defer parent.Close()

	peerProvider := domain.Provider{
		ID: "via-parent", Name: "via-parent", Protocol: domain.ProtocolOpenAIChat,
		AuthType: domain.AuthTypePeer, APIKeySource: "literal:" + peerTokenPrefix + "test-token",
		BaseURL: parent.URL,
		PeerGrants: &domain.PeerUpstreamGrants{
			ParentGatewayID: parentID, UpstreamName: "parent", UpstreamKey: "up-parent",
		},
	}
	server := newPeerTestServer(t)
	server.SetGatewayID("gw_bbbbbbbbbbbbbbbb")
	server.SetGatewayName("child")
	if _, err := server.router.AddProvider(peerProvider); err != nil {
		t.Fatal(err)
	}
	server.logs.Add(monitor.RequestLog{ID: 1, Time: time.Now(), TraceID: traceID, ProviderID: "local-provider", Model: "m", Status: 200, Path: "/v1/chat/completions", Action: "peer", ProtocolFlow: "openai_chat"})

	request := httptest.NewRequest(http.MethodGet, "/__peer-traces?traceId="+traceID, nil)
	request = withPrincipal(request, adminIdentity(), server.localAdminPrincipal())
	recorder := httptest.NewRecorder()
	server.handleLocalTraceLogs(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var payload peerTraceLogsResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Gateway.GatewayID != "gw_bbbbbbbbbbbbbbbb" || len(payload.Gateway.Logs) != 1 {
		t.Fatalf("local hop = %+v", payload.Gateway)
	}
	if len(payload.Peers) != 1 || !payload.Peers[0].Reachable || payload.Peers[0].GatewayID != parentID {
		t.Fatalf("peer hop = %+v", payload.Peers)
	}
	if len(payload.Peers[0].Logs) != 1 || payload.Peers[0].Logs[0].ProviderID != "parent-provider" {
		t.Fatalf("peer logs = %+v", payload.Peers[0].Logs)
	}
}

// The local trace endpoint must not leak request bodies even when the caller
// holds logs.view: it is a correlation view, not a body browser.
func TestTraceLogViewsOmitBodies(t *testing.T) {
	rows := []monitor.RequestLog{{ID: 1, TraceID: "trace-1234567890", RequestBody: "SECRET", ResponseBody: "SECRET2", ErrorDescription: "boom"}}
	view := traceLogViews(monitor.RequestLogPage{Items: rows}, "gw", "gw")
	encoded, _ := json.Marshal(view)
	if strings.Contains(string(encoded), "SECRET") {
		t.Fatalf("trace view leaked a body: %s", encoded)
	}
}
