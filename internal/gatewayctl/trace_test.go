package gatewayctl

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestTraceCommandForwardsTraceIDAndWindow(t *testing.T) {
	var gotPath, gotTrace, gotSince string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotTrace = r.URL.Query().Get("traceId")
		gotSince = r.URL.Query().Get("since")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"traceId":"4f8b2c9d1e0a7f3b6c5d4e3f2a1b0c9d","gateway":{"gatewayId":"gw_self","logs":[]},"peers":[]}`))
	}))
	defer server.Close()

	code, out, errOut := runCLI(t, []string{
		"--url", server.URL, "--config", filepath.Join(t.TempDir(), "gatewayctl.json"),
		"trace", "4f8b2c9d1e0a7f3b6c5d4e3f2a1b0c9d",
		"--since", "2026-12-13T19:00:00+08:00",
	}, "")
	if code != 0 {
		t.Fatalf("trace exit=%d stderr=%s", code, errOut)
	}
	if gotPath != "/__peer-traces" || gotTrace != "4f8b2c9d1e0a7f3b6c5d4e3f2a1b0c9d" || gotSince != "2026-12-13T19:00:00+08:00" {
		t.Fatalf("path=%q trace=%q since=%q", gotPath, gotTrace, gotSince)
	}
	if !strings.Contains(out, `"traceId": "4f8b2c9d1e0a7f3b6c5d4e3f2a1b0c9d"`) {
		t.Fatalf("output=%s", out)
	}
}
