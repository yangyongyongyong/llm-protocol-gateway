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

// A one-field PATCH (a rename from a script, say) must not silently turn
// session affinity back on for a key that opted out: the bool's zero value is
// indistinguishable from an absent field unless the handler carries it over.
func TestUpdateAPIKeyPreservesSessionAffinityOptOut(t *testing.T) {
	server := NewServer(NewRouter(domain.GatewayState{
		Providers: []domain.Provider{{ID: "p1", Name: "P1", Protocol: domain.ProtocolOpenAIChat, BaseURL: "https://example.com/v1"}},
		Routes:    []domain.Route{{ID: "r1", Name: "R1", ProviderID: "p1", OutputProtocol: domain.ProtocolOpenAIChat, Enabled: true}},
	}), monitor.NewStore())
	create := httptest.NewRequest(http.MethodPost, "/__apikeys", strings.NewReader(`{"name":"switch key","routeId":"r1","scheduleMode":"order","sessionAffinityDisabled":true}`))
	create = create.WithContext(context.WithValue(create.Context(), authContextKey{}, adminIdentity()))
	createRecorder := httptest.NewRecorder()
	server.handleCreateAPIKey(createRecorder, create)
	if createRecorder.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", createRecorder.Code, createRecorder.Body.String())
	}
	var created domain.APIKey
	if err := json.Unmarshal(createRecorder.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if !created.SessionAffinityDisabled {
		t.Fatal("create lost the session-affinity opt-out")
	}

	patch := httptest.NewRequest(http.MethodPatch, "/__apikeys/"+created.ID, strings.NewReader(`{"name":"renamed"}`))
	patch.SetPathValue("id", created.ID)
	patch = patch.WithContext(context.WithValue(patch.Context(), authContextKey{}, adminIdentity()))
	patchRecorder := httptest.NewRecorder()
	server.handleUpdateAPIKey(patchRecorder, patch)
	if patchRecorder.Code != http.StatusOK {
		t.Fatalf("patch status=%d body=%s", patchRecorder.Code, patchRecorder.Body.String())
	}
	var updated domain.APIKey
	if err := json.Unmarshal(patchRecorder.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if !updated.SessionAffinityDisabled {
		t.Fatal("a rename re-enabled session affinity")
	}
}
