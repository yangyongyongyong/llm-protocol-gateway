package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
	"github.com/luca/llm-protocol-gateway/internal/store"
)

// TestBackgroundAutoSettingsDefaultOnAndPersist 验证后台自动请求开关：
// 1) 零值/初始状态全部默认为开启（true）；
// 2) 通过 PATCH /__settings/background-auto 可独立关闭或开启并持久化到 SQLite；
// 3) 关闭 protocolAutoDetect 后，autoDetectProtocolsEnabled() 立即热生效返回 false。
func TestBackgroundAutoSettingsDefaultOnAndPersist(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "gateway.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	if err := db.Save(domain.GatewayState{}); err != nil {
		t.Fatal(err)
	}
	router := NewRouter(domain.GatewayState{})
	server := NewServer(router, monitor.NewStore(), db)

	getReq := asLocalAdmin(httptest.NewRequest(http.MethodGet, "/__settings/background-auto", nil))
	getRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET status=%d body=%s", getRec.Code, getRec.Body.String())
	}
	var got map[string]bool
	if err := json.Unmarshal(getRec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"oauthUsageRefresh", "failoverRecovery", "peerUpstreamSync", "protocolAutoDetect"} {
		if !got[key] {
			t.Fatalf("expected %s to default to true, got %#v", key, got)
		}
	}
	if !server.autoDetectProtocolsEnabled() {
		t.Fatal("expected autoDetectProtocolsEnabled to default to true")
	}

	patchReq := asLocalAdmin(httptest.NewRequest(http.MethodPatch, "/__settings/background-auto",
		strings.NewReader(`{"oauthUsageRefresh":false,"protocolAutoDetect":false}`)))
	patchRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH status=%d body=%s", patchRec.Code, patchRec.Body.String())
	}
	if server.autoDetectProtocolsEnabled() {
		t.Fatal("expected autoDetectProtocolsEnabled to turn false after PATCH")
	}

	// 重启后重新从 SQLite 加载，开关状态应保持持久化。
	loaded, err := db.Load(domain.GatewayState{})
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.BackgroundAuto.OAuthUsageRefreshDisabled || !loaded.BackgroundAuto.ProtocolAutoDetectDisabled {
		t.Fatalf("expected disabled flags persisted, got %+v", loaded.BackgroundAuto)
	}
	if loaded.BackgroundAuto.FailoverRecoveryDisabled || loaded.BackgroundAuto.PeerUpstreamSyncDisabled {
		t.Fatalf("untouched switches must stay enabled, got %+v", loaded.BackgroundAuto)
	}
}
