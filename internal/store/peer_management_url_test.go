package store

import (
	"path/filepath"
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

func TestPeerManagementURLRoundTrip(t *testing.T) {
	t.Parallel()
	db, err := Open(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	user := domain.User{
		ID: "peer-1", Username: "sub-gw", Role: domain.UserRoleUser, RoleID: domain.RoleIDUser,
		Enabled: true, CreatedAt: "2026-12-04T00:00:00Z", Kind: domain.UserKindPeer,
		GatewayID: "gw_child", PeerManagementURL: "https://console.child.example",
	}
	if err := db.CreateUser(user); err != nil {
		t.Fatal(err)
	}
	loaded, err := db.UserByID(user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.PeerManagementURL != user.PeerManagementURL {
		t.Fatalf("management URL = %q, want %q", loaded.PeerManagementURL, user.PeerManagementURL)
	}

	loaded.PeerManagementURL = ""
	if err := db.UpdateUser(loaded); err != nil {
		t.Fatal(err)
	}
	loaded, err = db.UserByID(user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.PeerManagementURL != "" {
		t.Fatalf("cleared management URL came back as %q", loaded.PeerManagementURL)
	}
}
