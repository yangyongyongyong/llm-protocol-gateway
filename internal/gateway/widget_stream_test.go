package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
	"github.com/luca/llm-protocol-gateway/internal/store"
)

// TestDesktopWidgetSettingsAndCallback 验证桌面 Mini 悬浮条设置的读写、持久化及热回调触发。
func TestDesktopWidgetSettingsAndCallback(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := db.Save(domain.GatewayState{}); err != nil {
		t.Fatal(err)
	}

	server := NewServer(NewRouter(domain.GatewayState{}), monitor.NewStore(), db)
	var callbackCalls int
	var lastCfg domain.DesktopWidgetSettings
	server.SetDesktopWidgetChangeHandler(func(cfg domain.DesktopWidgetSettings) {
		callbackCalls++
		lastCfg = cfg
	})

	getReq := asLocalAdmin(httptest.NewRequest(http.MethodGet, "/__settings/desktop-widget", nil))
	getRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET status=%d body=%s", getRec.Code, getRec.Body.String())
	}
	var got struct {
		Settings         domain.DesktopWidgetSettings `json:"settings"`
		DesktopAvailable bool                         `json:"desktopAvailable"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.DesktopAvailable || got.Settings.Enabled {
		t.Fatalf("unexpected initial response: %+v", got)
	}
	if got.Settings.DockMode != domain.WidgetDockFloating {
		t.Fatalf("unexpected default dock mode: %q", got.Settings.DockMode)
	}
	if len(got.Settings.Metrics) != 2 || got.Settings.Metrics[0] != "speed" || got.Settings.Metrics[1] != "outputTokens" {
		t.Fatalf("unexpected default metrics: %+v", got.Settings.Metrics)
	}

	patchReq := asLocalAdmin(httptest.NewRequest(http.MethodPatch, "/__settings/desktop-widget",
		strings.NewReader(`{"enabled":true,"dockMode":"menu_bar","metrics":["speed","outputTokens","cacheHitRate","requestedModel","model","invalid_metric"],"opacity":40,"idleBehavior":"auto_hide","holdSeconds":20}`)))
	patchRec := httptest.NewRecorder()
	server.Handler().ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH status=%d body=%s", patchRec.Code, patchRec.Body.String())
	}
	if callbackCalls != 1 || !lastCfg.Enabled || lastCfg.DockMode != domain.WidgetDockMenuBar || lastCfg.Opacity != 55 || len(lastCfg.Metrics) != 5 {
		t.Fatalf("callback not triggered with normalized config: calls=%d cfg=%+v", callbackCalls, lastCfg)
	}
	persisted, err := db.Load(domain.GatewayState{})
	if err != nil {
		t.Fatal(err)
	}
	if persisted.DesktopWidget.DockMode != domain.WidgetDockMenuBar {
		t.Fatalf("persisted dock mode = %q, want menu_bar", persisted.DesktopWidget.DockMode)
	}
	if _, err := server.SetDesktopWidgetDockMode(domain.WidgetDockFloating); err != nil {
		t.Fatal(err)
	}
	if callbackCalls != 2 || lastCfg.DockMode != domain.WidgetDockFloating {
		t.Fatalf("native dock mode callback mismatch: calls=%d dock=%q", callbackCalls, lastCfg.DockMode)
	}
}

// TestWidgetOutputSpeedAndBackgroundFilter 验证输出速度口径与后台记忆请求过滤逻辑。
func TestWidgetOutputSpeedAndBackgroundFilter(t *testing.T) {
	// 流式样本：总耗时 1500ms，首字 500ms -> 生成耗时 1000ms，输出 120 tok => 120 tok/s（exact=true）
	speed, exact := computeWidgetOutputSpeed(monitor.RequestLog{
		OutputTokens:  120,
		LatencyMillis: 1500,
		TTFTMillis:    500,
		Analysis:      monitor.RequestAnalysis{Captured: true, Stream: true},
	})
	if !exact || speed != 120.0 {
		t.Fatalf("stream speed = %v exact=%v, want 120.0/true", speed, exact)
	}

	// 缓冲写回样本：总耗时 13353ms，首字 13352ms（差值仅 1ms），应退回整次请求平均估算速度
	buffered, exactBuffered := computeWidgetOutputSpeed(monitor.RequestLog{
		OutputTokens:  1025,
		LatencyMillis: 13353,
		TTFTMillis:    13352,
		Analysis:      monitor.RequestAnalysis{Captured: true, Stream: true},
	})
	if exactBuffered || buffered != 76.8 {
		t.Fatalf("buffered speed = %v exact=%v, want 76.8/false", buffered, exactBuffered)
	}

	// 非流式样本：总耗时 2000ms，输出 100 tok => 50 tok/s（exact=false）
	approx, exact2 := computeWidgetOutputSpeed(monitor.RequestLog{
		OutputTokens:  100,
		LatencyMillis: 2000,
		TTFTMillis:    2000,
	})
	if exact2 || approx != 50.0 {
		t.Fatalf("non-stream speed = %v exact=%v, want 50.0/false", approx, exact2)
	}

	server := NewServer(NewRouter(domain.GatewayState{
		Providers: []domain.Provider{{ID: "p1", Name: "主账号", Protocol: domain.ProtocolOpenAIChat}},
	}), monitor.NewStore())

	// 先落一笔主请求，再落一笔记忆整理后台请求：默认 ignoreBackground=true 时 lastCall 仍保留主请求。
	mainReq := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", nil)
	server.publishWidgetCall(mainReq, monitor.RequestLog{
		Time:          time.Now(),
		ProviderID:    "p1",
		Model:         "gpt-5",
		ProtocolFlow:  "OpenAI Responses -> OpenAI Responses",
		Status:        200,
		OutputTokens:  300,
		LatencyMillis: 2000,
		TTFTMillis:    500,
		Analysis:      monitor.RequestAnalysis{Captured: true, Stream: true},
	})

	bgReq := httptest.NewRequest(http.MethodPost, "/openai/v1/responses", nil)
	bgReq.Header.Set("X-Openai-Subagent", "memory_consolidation")
	server.publishWidgetCall(bgReq, monitor.RequestLog{
		Time:          time.Now(),
		ProviderID:    "p1",
		Model:         "default[1m]",
		Status:        200,
		OutputTokens:  15,
		LatencyMillis: 300,
		TTFTMillis:    200,
	})

	snap := server.widgetSnapshot()
	if snap.LastCall == nil || snap.LastCall.Model != "gpt-5" || snap.LastCall.ProviderName != "主账号" {
		t.Fatalf("ignoreBackground should keep primary call, got %+v", snap.LastCall)
	}
}

// TestWidgetStreamPublishesInFlightAndCompletion 验证 /__widget/stream SSE 实时推送连接快照、在飞态与完成态。
func TestWidgetStreamPublishesInFlightAndCompletion(t *testing.T) {
	server := NewServer(NewRouter(domain.GatewayState{
		Providers: []domain.Provider{{ID: "pod", Name: "Pod", Protocol: domain.ProtocolGemini}},
	}), monitor.NewStore())
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/__widget/stream", nil)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d", resp.StatusCode)
	}

	frames := make(chan monitorStreamFrame, 16)
	go func() {
		scanner := bufio.NewScanner(resp.Body)
		for {
			f, ok := readMonitorStreamFrame(t, scanner)
			if !ok {
				close(frames)
				return
			}
			frames <- f
		}
	}()

	// 1. 首帧 snapshot
	select {
	case f := <-frames:
		if f.Event != "snapshot" {
			t.Fatalf("first event = %q, want snapshot", f.Event)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for initial widget snapshot")
	}

	// 2. 请求开始 -> inFlight=1
	done := server.beginWidgetRequest(httptest.NewRequest(http.MethodPost, "/openai/v1/responses", nil))
	select {
	case f := <-frames:
		var snap WidgetSnapshot
		if err := json.Unmarshal([]byte(f.Data), &snap); err != nil {
			t.Fatal(err)
		}
		if snap.InFlight != 1 {
			t.Fatalf("inFlight after begin = %d, want 1", snap.InFlight)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for inFlight state frame")
	}

	// 3. 请求落账 + 结束 -> 收到速率和输出 Token 量
	server.publishWidgetCall(httptest.NewRequest(http.MethodPost, "/openai/v1/responses", nil), monitor.RequestLog{
		Time:             time.Now(),
		ProviderID:       "pod",
		Model:            "p5[1m] -> gemini-4-hydrogen",
		Status:           200,
		InputTokens:      1000,
		OutputTokens:     240,
		CacheTokens:      600,
		CacheWriteTokens: 150,
		LatencyMillis:    2500,
		TTFTMillis:       500,
		Analysis:         monitor.RequestAnalysis{Captured: true, Stream: true},
	})
	done()

	var finalSnap WidgetSnapshot
	deadline := time.After(2 * time.Second)
	for {
		select {
		case f := <-frames:
			if err := json.Unmarshal([]byte(f.Data), &finalSnap); err != nil {
				t.Fatal(err)
			}
			if finalSnap.InFlight == 0 && finalSnap.LastCall != nil && finalSnap.LastCall.OutputTokens == 240 {
				if finalSnap.LastCall.OutputTokPerSec != 120.0 {
					t.Fatalf("speed = %v, want 120.0", finalSnap.LastCall.OutputTokPerSec)
				}
				if finalSnap.LastCall.CacheTokens != 600 || finalSnap.LastCall.CacheWriteTokens != 150 {
					t.Fatalf("cache read/write = %d/%d, want 600/150", finalSnap.LastCall.CacheTokens, finalSnap.LastCall.CacheWriteTokens)
				}
				if finalSnap.LastCall.Model != "p5[1m] -> gemini-4-hydrogen" {
					t.Fatalf("model = %q, want mapped model pair", finalSnap.LastCall.Model)
				}
				return
			}
		case <-deadline:
			t.Fatalf("did not receive final completed widget frame; last=%+v", finalSnap)
		}
	}
}
