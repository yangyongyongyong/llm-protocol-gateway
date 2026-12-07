package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"golang.org/x/crypto/bcrypt"
)

// consolePasswordRequest 用指定 TCP 来源和 Host 经过完整中间件测试登录与设密。
func consolePasswordRequest(s *Server, method, target, body, host, remoteAddr string, headers map[string]string, cookie string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.Host, r.RemoteAddr = host, remoteAddr
	r.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	if cookie != "" {
		r.AddCookie(&http.Cookie{Name: adminSessionCookieName, Value: cookie})
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

// consolePasswordStatus 解码会话状态，不依赖浏览器实现。
func consolePasswordStatus(t *testing.T, w *httptest.ResponseRecorder) AuthStatusFull {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var status AuthStatusFull
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	return status
}

// 即使实例全新，公网、代理及伪造转发头也不能首设管理员密码。
func TestPublicSetupAlwaysRefused(t *testing.T) {
	for _, tc := range []struct {
		name, host, remoteAddr string
		headers                map[string]string
	}{
		{"direct public", "198.51.100.10:18093", "203.0.113.60:51234", nil},
		{"public domain over local proxy without forwarded headers", "console.example.test", "127.0.0.1:51234", nil},
		{"loopback Host rewritten by public tunnel", "localhost:18093", "127.0.0.1:51234", map[string]string{"CF-Ray": "test"}},
		{"private Host rewritten by LAN proxy", "192.168.10.5:18093", "192.168.10.9:51234", map[string]string{"X-Forwarded-For": "203.0.113.60"}},
		{"forwarding headers cannot prove LAN", "192.168.10.5:18093", "203.0.113.60:51234", map[string]string{"X-Forwarded-For": "192.168.10.9", "X-Forwarded-Host": "localhost"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, store := newAuthTestServer(t)
			status := consolePasswordStatus(t, consolePasswordRequest(server, http.MethodGet, "/__auth/status", "", tc.host, tc.remoteAddr, tc.headers, ""))
			if status.CanManagePasswords || status.CanSetupAdminPassword || status.LocalBypass || !status.RequireAuth {
				t.Fatalf("public entry advertised trusted capabilities: %+v", status)
			}
			w := consolePasswordRequest(server, http.MethodPost, "/__auth/setup", `{"password":"test-pass-1"}`, tc.host, tc.remoteAddr, tc.headers, "")
			if w.Code != http.StatusForbidden || len(w.Result().Cookies()) != 0 || store.Setting(settingAdminPassword) != "" || store.Setting(settingAdminSession) != "" {
				t.Fatalf("public setup must not create credentials or a session, got %d (%s)", w.Code, w.Body.String())
			}
		})
	}
}

// 用户表中已有可用账号时，内置 admin 为空也不应阻塞登录、会话恢复与授权。
func TestNamedConsoleLoginWithoutBuiltInAdminPassword(t *testing.T) {
	server, store := newAuthTestServer(t)
	hash, err := bcrypt.GenerateFromPassword([]byte("existing-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	server.userStore = newMemoryUserStore(domain.User{
		ID: "alice", Username: "alice", Role: domain.UserRoleUser, RoleID: domain.RoleIDUser,
		Enabled: true, PasswordHash: string(hash),
	})
	bad := publicRequest(t, server, http.MethodPost, "/__auth/login", `{"username":"alice","password":"wrong-password"}`, "")
	if bad.Code != http.StatusUnauthorized || store.Setting(settingAdminSession) != "" {
		t.Fatalf("invalid password issued a session or initialized its secret: %d", bad.Code)
	}
	w := publicRequest(t, server, http.MethodPost, "/__auth/login", `{"username":"alice","password":"existing-password"}`, "")
	status := consolePasswordStatus(t, w)
	if status.Configured || !status.Authenticated || status.CanManagePasswords || status.Role != "user" || status.UserID != "alice" {
		t.Fatalf("named login returned unexpected capabilities or identity: %+v", status)
	}
	cookie := sessionCookieFrom(t, w.Result().Cookies())
	if !cookie.HttpOnly || store.Setting(settingAdminPassword) != "" || store.Setting(settingAdminSession) == "" {
		t.Fatal("named login must issue an HttpOnly cookie without initializing the built-in account")
	}
	status = consolePasswordStatus(t, publicRequest(t, server, http.MethodGet, "/__auth/status", "", cookie.Value))
	if !status.Authenticated || status.UserID != "alice" {
		t.Fatalf("user session did not survive the next request: %+v", status)
	}
	if w := publicRequest(t, server, http.MethodGet, "/__state", "", cookie.Value); w.Code != http.StatusOK {
		t.Fatalf("own console state denied after login: %d", w.Code)
	}
	if w := publicRequest(t, server, http.MethodGet, "/__users", "", cookie.Value); w.Code != http.StatusForbidden {
		t.Fatalf("ordinary user gained access to admin endpoints: %d", w.Code)
	}
}

// 公网即便登录成管理员，也不能改/重置密码或创建带初始口令的控制台账号。
func TestPublicAdminCannotWriteConsolePasswords(t *testing.T) {
	server, store := newAuthTestServer(t)
	server.userStore = newMemoryUserStore(domain.User{
		ID: "alice", Username: "alice", Role: domain.UserRoleUser, Enabled: true, PasswordHash: "user-hash-original",
	})
	hash, err := bcrypt.GenerateFromPassword([]byte("existing-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetSetting(settingAdminPassword, string(hash)); err != nil {
		t.Fatal(err)
	}
	w := publicRequest(t, server, http.MethodPost, "/__auth/login", `{"username":"admin","password":"existing-password"}`, "")
	status := consolePasswordStatus(t, w)
	if !status.Configured || !status.Authenticated || status.CanManagePasswords || status.CanSetupAdminPassword {
		t.Fatalf("unexpected public admin status: %+v", status)
	}
	cookie := sessionCookieFrom(t, w.Result().Cookies()).Value
	secret := store.Setting(settingAdminSession)
	for path, body := range map[string]string{
		"/__auth/setup":                 `{"password":"changed-password"}`,
		"/__auth/password":              `{"currentPassword":"existing-password","newPassword":"changed-password"}`,
		"/__users/alice/reset-password": `{"password":"changed-password"}`,
		"/__users":                      `{"username":"new-user","password":"changed-password"}`,
	} {
		w := publicRequest(t, server, http.MethodPost, path, body, cookie)
		if w.Code != http.StatusForbidden || len(w.Result().Cookies()) != 0 {
			t.Fatalf("public %s = %d, want 403 without cookie (%s)", path, w.Code, w.Body.String())
		}
	}
	users, err := server.userStore.ListUsers()
	if err != nil || len(users) != 1 || users[0].PasswordHash != "user-hash-original" || store.Setting(settingAdminPassword) != string(hash) || store.Setting(settingAdminSession) != secret {
		t.Fatal("denied public operations changed credentials")
	}
}

// 公网 Origin 的浏览器请求即使打到回环入口，也不能操作本地密码。
func TestCrossSiteConsolePasswordWriteRefused(t *testing.T) {
	server, store := newAuthTestServer(t)
	w := consolePasswordRequest(server, http.MethodPost, "/__auth/password", `{"newPassword":"test-password"}`, "127.0.0.1:18093", "127.0.0.1:51234", map[string]string{"Origin": "https://console.example.test"}, "")
	if w.Code != http.StatusForbidden || store.Setting(settingAdminPassword) != "" {
		t.Fatalf("cross-site password change must fail without side effects, got %d", w.Code)
	}
}
