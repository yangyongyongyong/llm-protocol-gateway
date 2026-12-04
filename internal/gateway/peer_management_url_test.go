package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

func TestPeerManagementPublicURLFromSettings(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		settings domain.PublicAccessSettings
		want     string
	}{
		{
			name: "disabled",
			settings: domain.PublicAccessSettings{
				Enabled: false, Mode: domain.PublicAccessModeCustomDomain, ExposeUI: true,
				UIPublicBaseURL: "https://console.example.com",
			},
			want: "",
		},
		{
			name: "ui not exposed",
			settings: domain.PublicAccessSettings{
				Enabled: true, Mode: domain.PublicAccessModeCustomDomain, ExposeUI: false,
				UIPublicBaseURL: "https://console.example.com",
			},
			want: "",
		},
		{
			name: "management URL wins over API URL",
			settings: domain.PublicAccessSettings{
				Enabled: true, Mode: domain.PublicAccessModeCustomDomain, ExposeAPI: true, ExposeUI: true,
				PublicBaseURL: "https://api.example.com", UIPublicBaseURL: "https://console.example.com/",
			},
			want: "https://console.example.com",
		},
		{
			name: "custom domain never falls back to API URL",
			settings: domain.PublicAccessSettings{
				Enabled: true, Mode: domain.PublicAccessModeCustomDomain, ExposeAPI: true, ExposeUI: true,
				PublicBaseURL: "https://api.example.com",
			},
			want: "",
		},
		{
			name: "quick tunnel falls back to its only public URL",
			settings: domain.PublicAccessSettings{
				Enabled: true, Mode: domain.PublicAccessModeRandomTunnel, ExposeUI: true,
				PublicBaseURL: "https://random.trycloudflare.com/",
			},
			want: "https://random.trycloudflare.com",
		},
		{
			name: "invalid URL is hidden",
			settings: domain.PublicAccessSettings{
				Enabled: true, Mode: domain.PublicAccessModeCustomDomain, ExposeUI: true,
				UIPublicBaseURL: "javascript:alert(1)",
			},
			want: "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := peerManagementPublicURLFromSettings(tc.settings); got != tc.want {
				t.Fatalf("peerManagementPublicURLFromSettings() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPeerManagementURLRoundTrip(t *testing.T) {
	const (
		parentManagementURL = "https://console.parent.example"
		childManagementURL  = "https://console.child.example"
	)
	parent := newPeerTestServer(t, domain.Provider{
		ID: "parent-model", Name: "parent-model", Protocol: domain.ProtocolOpenAIChat,
		BaseURL: "https://upstream.example.com",
		Models:  []domain.Model{{ID: "m1", ProviderID: "parent-model", Protocol: domain.ProtocolOpenAIChat, InMenu: true}},
	})
	parent.SetGatewayID(otherID)
	parent.router.UpdatePublicAccess(domain.PublicAccessSettings{
		Enabled: true, Mode: domain.PublicAccessModeCustomDomain, ExposeAPI: true, ExposeUI: true,
		CustomDomain: "api.parent.example", UIDomain: "console.parent.example", Expose: "all",
	})
	parentHTTP := httptest.NewServer(parent.Handler())
	defer parentHTTP.Close()

	child := newPeerTestServer(t)
	child.SetGatewayID(gwID)
	child.router.UpdatePublicAccess(domain.PublicAccessSettings{
		Enabled: true, Mode: domain.PublicAccessModeCustomDomain, ExposeUI: true,
		UIDomain: "console.child.example", Expose: "all",
	})

	registration, granted, err := child.registerWithParent(
		httptest.NewRequest(http.MethodGet, "/__probe", nil),
		parentHTTP.URL, "parent", "sub-gw", "a-strong-password", []string{"parent-model"},
	)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if registration.ParentManagementURL != parentManagementURL {
		t.Fatalf("registration parent management URL = %q, want %q", registration.ParentManagementURL, parentManagementURL)
	}

	parentPeer, err := parent.userStore.UserByGatewayID(gwID)
	if err != nil {
		t.Fatalf("parent did not create peer account: %v", err)
	}
	if parentPeer.PeerManagementURL != childManagementURL {
		t.Fatalf("parent stored management URL = %q, want %q", parentPeer.PeerManagementURL, childManagementURL)
	}

	rows, err := child.createPeerUpstreamProviders(
		httptest.NewRequest(http.MethodPost, "/__peer-upstreams", nil),
		"parent", domain.ProtocolOpenAIChat, registration, granted,
	)
	if err != nil {
		t.Fatalf("create upstream providers: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("created rows = %d, want 1", len(rows))
	}
	summary := child.peerUpstreamSummaryOf(rows[0].ID)
	if summary.ParentManagementURL != parentManagementURL {
		t.Fatalf("child summary management URL = %q, want %q", summary.ParentManagementURL, parentManagementURL)
	}

	listRecorder := adminCall(t, parent.handleListPeers, http.MethodGet, "/__peers", nil, nil)
	if listRecorder.Code != http.StatusOK {
		t.Fatalf("list peers status=%d body=%s", listRecorder.Code, listRecorder.Body.String())
	}
	var listed struct {
		Peers []peerSummary `json:"peers"`
	}
	if err := json.Unmarshal(listRecorder.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode peers: %v", err)
	}
	if len(listed.Peers) != 1 || listed.Peers[0].ManagementURL != childManagementURL {
		t.Fatalf("listed peers = %+v, want managementUrl %q", listed.Peers, childManagementURL)
	}

	// 测试连接会重新取上游的 Provider 清单，清单里的当前管理页地址也应更新。
	parent.router.UpdatePublicAccess(domain.PublicAccessSettings{
		Enabled: true, Mode: domain.PublicAccessModeCustomDomain, ExposeAPI: true, ExposeUI: true,
		CustomDomain: "api.parent.example", UIDomain: "console.parent-2.example", Expose: "all",
	})
	refreshed, status, err := child.refreshPeerUpstream(t.Context(), rows[0])
	if err != nil || status != http.StatusOK {
		t.Fatalf("refresh status=%d err=%v", status, err)
	}
	if refreshed.ParentManagementURL != "https://console.parent-2.example" {
		t.Fatalf("refreshed management URL = %q", refreshed.ParentManagementURL)
	}

	// 旧版下游不带字段：保留已存地址；新版明确传空：清除地址。
	payload := peerRegisterPayload(map[string]any{
		"gatewayId": gwID,
		"name":      "child",
		"username":  "sub-gw",
		"password":  "a-strong-password",
	})
	if recorder, _ := peerRegister(t, parent, payload); recorder.Code != http.StatusOK {
		t.Fatalf("re-register without management URL: %d %s", recorder.Code, recorder.Body.String())
	}
	parentPeer, _ = parent.userStore.UserByGatewayID(gwID)
	if parentPeer.PeerManagementURL != childManagementURL {
		t.Fatalf("omitted management URL must preserve %q, got %q", childManagementURL, parentPeer.PeerManagementURL)
	}

	payload["managementUrl"] = ""
	if recorder, _ := peerRegister(t, parent, payload); recorder.Code != http.StatusOK {
		t.Fatalf("re-register with empty management URL: %d %s", recorder.Code, recorder.Body.String())
	}
	parentPeer, _ = parent.userStore.UserByGatewayID(gwID)
	if parentPeer.PeerManagementURL != "" {
		t.Fatalf("empty management URL must clear the stored address, got %q", parentPeer.PeerManagementURL)
	}
}
