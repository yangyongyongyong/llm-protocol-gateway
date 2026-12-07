package gateway

import (
	"net/http"
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

// /__auth/setup 只在空实例上允许局域网首设；已在用的实例必须由本机补设内置口令。
func TestLANSetupRefusedOnInstanceInUse(t *testing.T) {
	cases := []struct {
		name  string
		users []domain.User
		state domain.GatewayState
	}{
		{
			name:  "has console users",
			users: []domain.User{{ID: "u1", Username: "luca", Role: domain.UserRoleAdmin, Enabled: true}},
		},
		{
			name:  "has configured providers",
			state: domain.GatewayState{Providers: []domain.Provider{{ID: "p1", Name: "P1", Protocol: domain.ProtocolOpenAIChat}}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := NewServer(NewRouter(tc.state), monitor.NewStore())
			store := newMemoryAdminAuthStore()
			server.SetAdminAuthStore(store)
			server.userStore = newMemoryUserStore(tc.users...)
			status := consolePasswordStatus(t, consolePasswordRequest(server, http.MethodGet, "/__auth/status", "", "192.168.10.5:18093", "192.168.10.6:5000", nil, ""))
			if !status.CanManagePasswords || status.CanSetupAdminPassword || status.Authenticated {
				t.Fatalf("unexpected LAN status for an in-use instance: %+v", status)
			}
			rec := consolePasswordRequest(server, http.MethodPost, "/__auth/setup", `{"password":"test-pass-1"}`, "192.168.10.5:18093", "192.168.10.6:5000", nil, "")
			if rec.Code != http.StatusForbidden {
				t.Fatalf("LAN setup on an in-use instance = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
			}
			if store.Setting(settingAdminPassword) != "" {
				t.Fatal("remote caller changed the admin password of an in-use instance")
			}
			if len(rec.Result().Cookies()) != 0 {
				t.Fatal("refused setup still issued a session cookie")
			}
		})
	}
}

// 本机（桌面端）在不在此列：本机就是管理员，随时可以补设口令。
func TestLoopbackSetupAllowedOnInstanceInUse(t *testing.T) {
	server := NewServer(NewRouter(domain.GatewayState{}), monitor.NewStore())
	store := newMemoryAdminAuthStore()
	server.SetAdminAuthStore(store)
	server.userStore = newMemoryUserStore(domain.User{ID: "u1", Username: "luca", Role: domain.UserRoleAdmin, Enabled: true})
	status := consolePasswordStatus(t, consolePasswordRequest(server, http.MethodGet, "/__auth/status", "", "127.0.0.1:18093", "127.0.0.1:5000", nil, ""))
	if !status.CanSetupAdminPassword || !status.LocalBypass || !status.Authenticated {
		t.Fatalf("unexpected local setup status on an in-use instance: %+v", status)
	}
	rec := consolePasswordRequest(server, http.MethodPost, "/__auth/setup", `{"password":"desktop-pass-1"}`, "127.0.0.1:18093", "127.0.0.1:5000", nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("loopback setup = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if store.Setting(settingAdminPassword) == "" {
		t.Fatal("loopback setup did not store a password")
	}
}

// 空实例可在局域网直连时初始化，但不把其他内网请求当成本机免登录。
func TestLANSetupAllowedOnFreshInstance(t *testing.T) {
	server := NewServer(NewRouter(domain.GatewayState{}), monitor.NewStore())
	store := newMemoryAdminAuthStore()
	server.SetAdminAuthStore(store)
	server.userStore = newMemoryUserStore()
	status := consolePasswordStatus(t, consolePasswordRequest(server, http.MethodGet, "/__auth/status", "", "[fd00::5]:18093", "[fd00::6]:5000", nil, ""))
	if !status.CanSetupAdminPassword || status.Authenticated || status.LocalBypass || !status.RequireAuth {
		t.Fatalf("unexpected fresh LAN auth status: %+v", status)
	}
	rec := consolePasswordRequest(server, http.MethodPost, "/__auth/setup", `{"password":"owner-pass-1"}`, "[fd00::5]:18093", "[fd00::6]:5000", nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("fresh LAN setup = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
}
