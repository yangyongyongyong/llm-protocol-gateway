package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

func TestAPIRequestLogTraceRoundTripAndFilter(t *testing.T) {
	t.Parallel()
	store, err := Open(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	const traceID = "4f8b2c9d1e0a7f3b6c5d4e3f2a1b0c9d"
	now := time.Now().UTC()
	for _, row := range []monitor.RequestLog{
		{Time: now, TraceID: traceID, Path: "/v1/chat/completions", Status: 200},
		{Time: now.Add(time.Second), TraceID: "other-trace-id-123456", Path: "/v1/chat/completions", Status: 200},
		{Time: now.Add(2 * time.Second), Path: "/v1/chat/completions", Status: 200},
	} {
		if err := store.AppendRequestLog(row); err != nil {
			t.Fatal(err)
		}
	}
	page, err := store.QueryRequestLogs(monitor.RequestLogQuery{TraceID: traceID, Page: 1, PageSize: 10, Status: "all"})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].TraceID != traceID {
		t.Fatalf("trace filter = %+v", page.Items)
	}
	all, err := store.QueryRequestLogs(monitor.RequestLogQuery{Page: 1, PageSize: 10, Status: "all"})
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Items) != 3 || all.Items[0].TraceID != "" {
		t.Fatalf("legacy/no-trace rows must survive: %+v", all.Items)
	}
}
