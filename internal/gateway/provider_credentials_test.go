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

func TestProviderCredentialsAdminOnlyAndNeverPeer(t *testing.T) {
	t.Setenv("TEST_LPG_CRED_KEY", "sk-from-env-secret")

	server, settings := newAuthTestServer(t)
	adminHash, err := bcrypt.GenerateFromPassword([]byte("adminpass123"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	userHash, err := bcrypt.GenerateFromPassword([]byte("userpass123"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	_ = settings.SetSetting(settingAdminPassword, string(adminHash))
	_ = settings.SetSetting(settingAdminSession, "test-secret")

	roles := newMemoryRoleStore()
	_ = roles.SaveRole(domain.Role{
		ID:          "secret-operator",
		Name:        "密钥操作员",
		Scope:       domain.ScopeAll,
		Permissions: []domain.Permission{domain.PermProvidersView, domain.PermProvidersSecret},
	})
	server.roles = roles

	server.userStore = newMemoryUserStore(
		domain.User{ID: "u-admin", Username: "boss", Role: domain.UserRoleAdmin, RoleID: domain.RoleIDAdmin, Enabled: true, PasswordHash: string(adminHash)},
		domain.User{ID: "u-normal", Username: "normal", Role: domain.UserRoleUser, RoleID: domain.RoleIDUser, Enabled: true, PasswordHash: string(userHash)},
		domain.User{ID: "u-custom", Username: "op", Role: domain.UserRoleUser, RoleID: "secret-operator", Enabled: true, PasswordHash: string(userHash)},
	)

	add := func(p domain.Provider) {
		t.Helper()
		if _, err := server.router.AddProvider(p); err != nil {
			t.Fatal(err)
		}
	}
	add(domain.Provider{
		ID: "p-local", Name: "local", Protocol: domain.ProtocolOpenAIChat,
		BaseURL: "https://api.example.com/v1", AuthType: domain.AuthTypeAPIKey,
		APIKeySource: "literal:sk-local-plain",
	})
	add(domain.Provider{
		ID: "p-env", Name: "env", Protocol: domain.ProtocolOpenAIChat,
		BaseURL: "https://env.example.com/v1", AuthType: domain.AuthTypeAPIKey,
		APIKeySource: "env:TEST_LPG_CRED_KEY",
	})
	add(domain.Provider{
		ID: "p-custom", Name: "custom", Protocol: domain.ProtocolOpenAIChat,
		BaseURL: "http://127.0.0.1:19999/v1", AuthType: domain.AuthTypeAPIKey,
		CustomProviderID: "cloudbase", APIKeySource: "sk-custom-secret",
	})
	add(domain.Provider{
		ID: "p-owned", Name: "owned-by-user", Protocol: domain.ProtocolOpenAIChat,
		BaseURL: "https://owned.example.com/v1", AuthType: domain.AuthTypeAPIKey,
		APIKeySource: "sk-user-owned", OwnerUserID: "u-normal",
	})
	add(domain.Provider{
		ID: "p-oauth", Name: "oauth", Protocol: domain.ProtocolClaude,
		AuthType: domain.AuthTypeClaudeOAuth,
		ClaudeOAuth: &domain.ClaudeOAuthCredential{
			AccessToken: "claude-access-secret", RefreshToken: "claude-refresh-secret",
		},
	})
	add(domain.Provider{
		ID: "p-sr", Name: "self-reg", Protocol: domain.ProtocolOpenAIChat,
		BaseURL: "https://sr.example.com/v1", AuthType: domain.AuthTypeSelfRegister,
		APIKeySource: "literal:sr-secret",
	})
	add(domain.Provider{
		ID: "p-peer", Name: "upstream-peer", Protocol: domain.ProtocolOpenAIChat,
		BaseURL: "https://upstream.example.com/__peer/v1", AuthType: domain.AuthTypePeer,
		APIKeySource: "literal:gwpeer-downstream-token",
	})

	loginAs := func(username, password string) string {
		t.Helper()
		rec := publicRequest(t, server, http.MethodPost, "/__auth/login",
			`{"username":"`+username+`","password":"`+password+`"}`, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("login(%s) status=%d body=%s", username, rec.Code, rec.Body.String())
		}
		return rec.Result().Cookies()[0].Value
	}

	adminCookie := loginAs("boss", "adminpass123")
	normalCookie := loginAs("normal", "userpass123")
	customCookie := loginAs("op", "userpass123")

	// 1. 未登录、普通用户（哪怕是自己创建的 Provider）、非管理员自定义角色均不得获取明文凭据。
	for _, tc := range []struct {
		name     string
		cookie   string
		path     string
		wantCode int
	}{
		{"unauth list", "", "/__providers/credentials", http.StatusUnauthorized},
		{"unauth item", "", "/__providers/p-local/credentials", http.StatusUnauthorized},
		{"normal user list", normalCookie, "/__providers/credentials", http.StatusForbidden},
		{"normal user owned item", normalCookie, "/__providers/p-owned/credentials", http.StatusForbidden},
		{"custom non-admin list", customCookie, "/__providers/credentials", http.StatusForbidden},
		{"custom non-admin item", customCookie, "/__providers/p-local/credentials", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := publicRequest(t, server, http.MethodGet, tc.path, "", tc.cookie)
			if rec.Code != tc.wantCode {
				t.Fatalf("GET %s status=%d want=%d body=%s", tc.path, rec.Code, tc.wantCode, rec.Body.String())
			}
			for _, forbidden := range []string{"sk-local-plain", "sk-from-env-secret", "sk-user-owned", "gwpeer-downstream-token"} {
				if strings.Contains(rec.Body.String(), forbidden) {
					t.Fatalf("response leaked secret %q: %s", forbidden, rec.Body.String())
				}
			}
		})
	}

	// 2. 本级管理员可以查看本级 API Key / 自定义连接器的明文配置与解析结果。
	for _, tc := range []struct {
		id         string
		wantSource string
		wantKey    string
	}{
		{"p-local", "literal:sk-local-plain", "sk-local-plain"},
		{"p-env", "env:TEST_LPG_CRED_KEY", "sk-from-env-secret"},
		{"p-custom", "sk-custom-secret", "sk-custom-secret"},
	} {
		rec := publicRequest(t, server, http.MethodGet, "/__providers/"+tc.id+"/credentials", "", adminCookie)
		if rec.Code != http.StatusOK {
			t.Fatalf("admin GET %s credentials status=%d body=%s", tc.id, rec.Code, rec.Body.String())
		}
		var payload providerCredentialPayload
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if !payload.Configured || payload.APIKeySource != tc.wantSource || payload.ResolvedKey != tc.wantKey {
			t.Fatalf("%s payload=%+v want source=%q key=%q", tc.id, payload, tc.wantSource, tc.wantKey)
		}
	}

	// 3. 对端 peer、OAuth 与 self_register 均对本级管理员返回 403，绝不泄露密钥或令牌。
	for _, forbiddenID := range []string{"p-peer", "p-oauth", "p-sr"} {
		rec := publicRequest(t, server, http.MethodGet, "/__providers/"+forbiddenID+"/credentials", "", adminCookie)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("admin GET %s credentials status=%d want=403 body=%s", forbiddenID, rec.Code, rec.Body.String())
		}
	}

	// 4. auth-preview 对 peer 同样返回 403，防止通过对话测试预览接口绕过。
	authPreviewPeer := publicRequest(t, server, http.MethodGet, "/__providers/p-peer/auth-preview", "", adminCookie)
	if authPreviewPeer.Code != http.StatusForbidden || strings.Contains(authPreviewPeer.Body.String(), "gwpeer-downstream-token") {
		t.Fatalf("peer auth-preview should be 403 without token, status=%d body=%s", authPreviewPeer.Code, authPreviewPeer.Body.String())
	}

	// 5. 批量接口只包含本地 API Key Provider，绝不包含 peer / OAuth / self_register。
	listRec := publicRequest(t, server, http.MethodGet, "/__providers/credentials", "", adminCookie)
	if listRec.Code != http.StatusOK {
		t.Fatalf("admin GET /__providers/credentials status=%d body=%s", listRec.Code, listRec.Body.String())
	}
	if strings.Contains(listRec.Body.String(), "gwpeer-downstream-token") || strings.Contains(listRec.Body.String(), "claude-access-secret") || strings.Contains(listRec.Body.String(), "sr-secret") {
		t.Fatalf("batch credentials leaked forbidden secrets: %s", listRec.Body.String())
	}
	var batch struct {
		Credentials map[string]providerCredentialPayload `json:"credentials"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &batch); err != nil {
		t.Fatal(err)
	}
	if batch.Credentials["p-local"].ResolvedKey != "sk-local-plain" ||
		batch.Credentials["p-env"].ResolvedKey != "sk-from-env-secret" ||
		batch.Credentials["p-custom"].ResolvedKey != "sk-custom-secret" {
		t.Fatalf("batch missing expected local credentials: %+v", batch.Credentials)
	}
	for _, excluded := range []string{"p-peer", "p-oauth", "p-sr"} {
		if _, exists := batch.Credentials[excluded]; exists {
			t.Fatalf("batch should exclude %s, got %+v", excluded, batch.Credentials[excluded])
		}
	}

	// 6. 本机 loopback 免登录管理员（localBypass）同样可以查本地 key，但仍拿不到 peer。
	localReq := httptest.NewRequest(http.MethodGet, "/__providers/p-local/credentials", nil)
	localReq.Host = "127.0.0.1:18093"
	localReq.RemoteAddr = "127.0.0.1:54321"
	localRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(localRec, localReq)
	if localRec.Code != http.StatusOK || !strings.Contains(localRec.Body.String(), "sk-local-plain") {
		t.Fatalf("localBypass admin GET local credentials failed: status=%d body=%s", localRec.Code, localRec.Body.String())
	}

	localPeerReq := httptest.NewRequest(http.MethodGet, "/__providers/p-peer/credentials", nil)
	localPeerReq.Host = "127.0.0.1:18093"
	localPeerReq.RemoteAddr = "127.0.0.1:54321"
	localPeerRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(localPeerRec, localPeerReq)
	if localPeerRec.Code != http.StatusForbidden {
		t.Fatalf("localBypass admin GET peer credentials status=%d want=403", localPeerRec.Code)
	}

	// 7. /__state 仍必须保持脱敏，不能把明文 Key 混进公共状态接口。
	stateRec := publicRequest(t, server, http.MethodGet, "/__state", "", adminCookie)
	if stateRec.Code != http.StatusOK {
		t.Fatalf("admin GET /__state status=%d", stateRec.Code)
	}
	if strings.Contains(stateRec.Body.String(), "sk-local-plain") || strings.Contains(stateRec.Body.String(), "sk-from-env-secret") {
		t.Fatalf("/__state must remain redacted: %s", stateRec.Body.String())
	}
}

func TestPeerGatewayNeverExposesUpstreamKeyToDownstreamAdmin(t *testing.T) {
	parent := newPeerTestServer(t, domain.Provider{
		ID: "up-p1", Name: "上游秘密通道", Protocol: domain.ProtocolOpenAIChat,
		AuthType: domain.AuthTypeAPIKey, APIKeySource: "literal:sk-upstream-top-secret",
		BaseURL: "https://api.example.com/v1",
		Models:  []domain.Model{{ID: "gpt-4o-mini", ProviderID: "up-p1", Protocol: domain.ProtocolOpenAIChat, InMenu: true}},
	})
	parent.SetGatewayID(otherID)
	parent.router.SetPeerRegistrationAllowCIDRs("127.0.0.1/32")
	_, registered := peerRegister(t, parent, peerRegisterPayload(map[string]any{
		"requestedProviderIds": []string{"up-p1"},
	}))
	parentHTTP := httptest.NewServer(parent.Handler())
	defer parentHTTP.Close()

	// 1. 上游 /__peer/providers 绝不向对端下发上游 Provider 的真实 API Key。
	peerReq := httptest.NewRequest(http.MethodGet, "/__peer/providers", nil)
	peerReq.Header.Set("Authorization", "Bearer "+registered.Token)
	peerReq.RemoteAddr = "127.0.0.1:40000"
	peerRec := httptest.NewRecorder()
	parent.Handler().ServeHTTP(peerRec, peerReq)
	if peerRec.Code != http.StatusOK {
		t.Fatalf("/__peer/providers status=%d body=%s", peerRec.Code, peerRec.Body.String())
	}
	if strings.Contains(peerRec.Body.String(), "sk-upstream-top-secret") {
		t.Fatalf("/__peer/providers leaked upstream key: %s", peerRec.Body.String())
	}

	// 2. 下游通过真实互联注册落地 AuthTypePeer 后，下游本机管理员也拿不到上游 key（且查 peer credentials 被拒）。
	child := newPeerTestServer(t)
	child.SetGatewayID(gwID)
	regBody, _ := json.Marshal(map[string]any{
		"parentUrl":            parentHTTP.URL,
		"username":             "sub-gw-cred-check",
		"password":             "a-strong-password",
		"name":                 "vps1",
		"requestedProviderIds": []string{"up-p1"},
	})
	regReq := httptest.NewRequest(http.MethodPost, "/__peer-upstreams", strings.NewReader(string(regBody)))
	regReq.Header.Set("Content-Type", "application/json")
	regReq.Host = "127.0.0.1"
	regReq.RemoteAddr = "127.0.0.1:40000"
	regRec := httptest.NewRecorder()
	child.Handler().ServeHTTP(regRec, regReq)
	if regRec.Code != http.StatusCreated {
		t.Fatalf("child register status=%d body=%s", regRec.Code, regRec.Body.String())
	}
	var created domain.Provider
	for _, provider := range child.router.State().Providers {
		if provider.AuthType == domain.AuthTypePeer {
			created = provider
			break
		}
	}
	if created.ID == "" || created.AuthType != domain.AuthTypePeer {
		t.Fatalf("expected peer provider in child state, got %+v", child.router.State().Providers)
	}

	// 下游批量接口不包含 peer provider，也不包含上游 key。
	batchReq := httptest.NewRequest(http.MethodGet, "/__providers/credentials", nil)
	batchReq.Host = "127.0.0.1"
	batchReq.RemoteAddr = "127.0.0.1:40000"
	batchRec := httptest.NewRecorder()
	child.Handler().ServeHTTP(batchRec, batchReq)
	if batchRec.Code != http.StatusOK {
		t.Fatalf("child batch credentials status=%d body=%s", batchRec.Code, batchRec.Body.String())
	}
	if strings.Contains(batchRec.Body.String(), created.ID) || strings.Contains(batchRec.Body.String(), "sk-upstream-top-secret") || strings.Contains(batchRec.Body.String(), "gwpeer-") {
		t.Fatalf("downstream batch credentials leaked peer or upstream key: %s", batchRec.Body.String())
	}

	for _, path := range []string{"/__providers/" + created.ID + "/credentials", "/__providers/" + created.ID + "/auth-preview"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = "127.0.0.1"
		req.RemoteAddr = "127.0.0.1:40000"
		rec := httptest.NewRecorder()
		child.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("downstream admin GET %s status=%d want=403 body=%s", path, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "sk-upstream-top-secret") || strings.Contains(rec.Body.String(), "gwpeer-") {
			t.Fatalf("downstream GET %s leaked secret: %s", path, rec.Body.String())
		}
	}
}
