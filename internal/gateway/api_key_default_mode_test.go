package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

func TestCreateAPIKeyDefaultsToProviderIndex(t *testing.T) {
	server := NewServer(NewRouter(domain.GatewayState{
		Providers: []domain.Provider{{ID: "p1", Name: "P1", Protocol: domain.ProtocolOpenAIChat, BaseURL: "https://example.com/v1"}},
		Routes:    []domain.Route{{ID: "r1", Name: "R1", ProviderID: "p1", OutputProtocol: domain.ProtocolOpenAIChat, Enabled: true}},
	}), monitor.NewStore())
	request := httptest.NewRequest(http.MethodPost, "/__apikeys", strings.NewReader(`{"name":"new key","routeId":"r1"}`))
	request = request.WithContext(context.WithValue(request.Context(), authContextKey{}, adminIdentity()))
	recorder := httptest.NewRecorder()
	server.handleCreateAPIKey(recorder, request)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var created domain.APIKey
	if err := json.Unmarshal(recorder.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.ScheduleMode != scheduleModeProviderIndex {
		t.Fatalf("new key schedule mode = %q, want %q", created.ScheduleMode, scheduleModeProviderIndex)
	}
}

func TestCreateAPIKeyHonorsExplicitOrderMode(t *testing.T) {
	server := NewServer(NewRouter(domain.GatewayState{
		Providers: []domain.Provider{{ID: "p1", Name: "P1", Protocol: domain.ProtocolOpenAIChat, BaseURL: "https://example.com/v1"}},
		Routes:    []domain.Route{{ID: "r1", Name: "R1", ProviderID: "p1", OutputProtocol: domain.ProtocolOpenAIChat, Enabled: true}},
	}), monitor.NewStore())
	request := httptest.NewRequest(http.MethodPost, "/__apikeys", strings.NewReader(`{"name":"ordered key","routeId":"r1","scheduleMode":"order"}`))
	request = request.WithContext(context.WithValue(request.Context(), authContextKey{}, adminIdentity()))
	recorder := httptest.NewRecorder()
	server.handleCreateAPIKey(recorder, request)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var created domain.APIKey
	if err := json.Unmarshal(recorder.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.ScheduleMode != scheduleModeOrder {
		t.Fatalf("explicit order schedule mode = %q, want %q", created.ScheduleMode, scheduleModeOrder)
	}
}
