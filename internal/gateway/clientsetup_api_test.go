package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/clidesktop"
	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

// /__clients/setup 会写本机文件、落盘 API 密钥，所以除了管理员身份还必须
// 来自回环地址：反代后面的网关永远看到 127.0.0.1 的对端，只查身份等于让公网
// 域名上的管理员改掉本机配置。

func newSetupServer(t *testing.T) *Server {
	t.Helper()
	home := t.TempDir()
	// 用宿主真实的 GOOS，并把各平台的配置根都指进临时目录：这样无论 CI 在
	// Linux / macOS / Windows 上跑，写出来的都是宿主能真跑的路径，而不是把
	// macOS 的路径硬套到 Windows 上。
	for _, key := range []string{"XDG_CONFIG_HOME", "APPDATA", "LOCALAPPDATA"} {
		t.Setenv(key, filepath.Join(home, ".env", strings.ToLower(key)))
	}
	oldHome, oldGOOS := clidesktop.Home, clidesktop.GOOS
	clidesktop.Home = func() (string, error) { return home, nil }
	clidesktop.GOOS = runtime.GOOS
	t.Cleanup(func() { clidesktop.Home, clidesktop.GOOS = oldHome, oldGOOS })

	router := NewRouter(domain.GatewayState{
		Providers: []domain.Provider{{
			ID: "p1", Name: "P1", Protocol: domain.ProtocolClaude,
			AuthType: domain.AuthTypeAPIKey, BaseURL: "https://example.invalid",
			DefaultModel: "glm-5.3",
		}},
		Routes: []domain.Route{{
			ID: "r1", Name: "R1", ProviderID: "p1",
			OutputProtocol: domain.ProtocolClaude, Enabled: true,
		}},
		APIKeys: []domain.APIKey{{ID: "k1", Name: "K1", Key: "sk-gw", RouteID: "r1", Enabled: true}},
	})
	return NewServer(router, monitor.NewStore())
}

// asAdmin marks the request as an authenticated administrator. It goes through
// withPrincipal so the handler sees exactly what the real auth middleware
// attaches.
func asAdmin(server *Server, request *http.Request) *http.Request {
	identity := adminIdentity()
	return withPrincipal(request, identity, server.principalFor(identity))
}

func setupRequest(remoteAddr, host string) *http.Request {
	// 不传 model，验证后端默认值；前端当前会显式传 default[1m]，两边应保持一致。
	body := `{"baseUrl":"https://gw.example.com/anthropic","gatewayUrl":"https://gw.example.com","token":"sk-gw-test"}`
	request := httptest.NewRequest(http.MethodPost, "/__clients/setup", strings.NewReader(body))
	request.RemoteAddr = remoteAddr
	request.Host = host
	return request
}

func TestSetupClientsRejectsRemoteCallers(t *testing.T) {
	server := newSetupServer(t)
	// 已认证的管理员，但来自另一台机器：必须拒绝。
	request := asAdmin(server, setupRequest("203.0.113.9:5555", "127.0.0.1:18093"))
	recorder := httptest.NewRecorder()
	server.handleSetupClients(recorder, request)

	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body = %s", recorder.Code, recorder.Body.String())
	}
}

func TestSetupClientsRejectsProxyHostHeader(t *testing.T) {
	server := newSetupServer(t)
	// 反代场景：对端确实是回环，但 Host 是公网域名 —— 坐在公网那头的人
	// 不能因此被当成本机操作员。
	request := asAdmin(server, setupRequest("127.0.0.1:5555", "llm.example.com"))
	recorder := httptest.NewRecorder()
	server.handleSetupClients(recorder, request)

	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body = %s", recorder.Code, recorder.Body.String())
	}
}

func TestSetupClientsRejectsAnonymous(t *testing.T) {
	server := newSetupServer(t)
	// 没有身份：本机也不写。写入要经过管理员这一步。
	request := setupRequest("127.0.0.1:5555", "127.0.0.1:18093")
	recorder := httptest.NewRecorder()
	server.handleSetupClients(recorder, request)

	if recorder.Code != http.StatusUnauthorized && recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 401/403", recorder.Code)
	}
}

func TestSetupClientsWritesBothClientsForLocalAdmin(t *testing.T) {
	server := newSetupServer(t)
	request := asAdmin(server, setupRequest("127.0.0.1:5555", "127.0.0.1:18093"))
	recorder := httptest.NewRecorder()
	server.handleSetupClients(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var payload struct {
		OK     bool   `json:"ok"`
		Error  string `json:"error"`
		Result struct {
			CLIPath     string `json:"cliPath"`
			DesktopPath string `json:"desktopPath"`
		} `json:"result"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !payload.OK {
		t.Fatalf("ok = false: %s", payload.Error)
	}

	// CLI 侧：路径由服务自己报出来，测试不去猜宿主的分隔符。
	raw, err := os.ReadFile(payload.Result.CLIPath)
	if err != nil {
		t.Fatalf("CLI settings not written at %q: %v", payload.Result.CLIPath, err)
	}
	var cli map[string]any
	if err := json.Unmarshal(raw, &cli); err != nil {
		t.Fatal(err)
	}
	env, _ := cli["env"].(map[string]any)
	if env["ANTHROPIC_BASE_URL"] != "https://gw.example.com/anthropic" {
		t.Errorf("CLI base URL = %v", env["ANTHROPIC_BASE_URL"])
	}
	if env["ANTHROPIC_MODEL"] != "default[1m]" {
		t.Errorf("CLI model = %v", env["ANTHROPIC_MODEL"])
	}

	// Desktop 侧：profile 与 _meta.json 都落在服务报告的 3p 目录下。
	library := filepath.Join(payload.Result.DesktopPath, "configLibrary")
	if _, err := os.Stat(filepath.Join(library, "_meta.json")); err != nil {
		t.Fatalf("desktop _meta.json not written under %q: %v", library, err)
	}
	entries, err := os.ReadDir(library)
	if err != nil {
		t.Fatalf("desktop profile dir not written: %v", err)
	}
	if len(entries) < 2 {
		t.Fatalf("want a profile and _meta.json, got %v", entries)
	}
}

func TestSetupClientsCodexSyncsAgentsMDScheduleMode(t *testing.T) {
	server := newSetupServer(t)
	home, err := clidesktop.Home()
	if err != nil {
		t.Fatal(err)
	}
	body := `{"client":"codex","baseUrl":"http://127.0.0.1:18093/openai/v1","token":"sk-gw-test","codexProviderId":"key1","codexScheduleMode":"provider_index"}`
	request := asAdmin(server, httptest.NewRequest(http.MethodPost, "/__clients/setup", strings.NewReader(body)))
	request.RemoteAddr = "127.0.0.1:5555"
	request.Host = "127.0.0.1:18093"
	recorder := httptest.NewRecorder()
	server.handleSetupClients(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	raw, err := os.ReadFile(filepath.Join(home, ".codex", "AGENTS.md"))
	if err != nil {
		t.Fatalf("read AGENTS.md: %v", err)
	}
	if !strings.Contains(string(raw), "schedule-mode: provider_index") {
		t.Fatalf("AGENTS.md 未按 codexScheduleMode 生成对应规则:\n%s", raw)
	}
}

func TestSetupClientsClaudeProviderIndexUsesFirstRowAlias(t *testing.T) {
	server := newSetupServer(t)
	home, err := clidesktop.Home()
	if err != nil {
		t.Fatal(err)
	}
	body := `{"baseUrl":"http://127.0.0.1:18093/anthropic","gatewayUrl":"http://127.0.0.1:18093","token":"sk-gw-test","claudeScheduleMode":"provider_index"}`
	request := asAdmin(server, httptest.NewRequest(http.MethodPost, "/__clients/setup", strings.NewReader(body)))
	request.RemoteAddr = "127.0.0.1:5555"
	request.Host = "127.0.0.1:18093"
	recorder := httptest.NewRecorder()
	server.handleSetupClients(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	raw, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var settings struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		t.Fatal(err)
	}
	if settings.Env["ANTHROPIC_MODEL"] != "p1[1m]" {
		t.Fatalf("Claude provider_index ANTHROPIC_MODEL = %q, want p1[1m]", settings.Env["ANTHROPIC_MODEL"])
	}
}
