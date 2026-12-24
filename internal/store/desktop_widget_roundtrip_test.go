package store

import (
	"path/filepath"
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

// TestDesktopWidgetSettingsRoundTrip 验证桌面 Mini 悬浮条配置在 SQLite 中的默认值与持久化往返。
func TestDesktopWidgetSettingsRoundTrip(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "gateway.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	loadedDefault, err := db.Load(domain.GatewayState{})
	if err != nil {
		t.Fatal(err)
	}
	if loadedDefault.DesktopWidget.Enabled {
		t.Fatal("桌面悬浮条默认应关闭")
	}
	if loadedDefault.DesktopWidget.DockMode != domain.WidgetDockFloating {
		t.Fatalf("桌面悬浮条默认停靠模式应为 floating，实际: %q", loadedDefault.DesktopWidget.DockMode)
	}
	if !loadedDefault.DesktopWidget.IgnoreBackground {
		t.Fatal("默认应忽略后台请求")
	}
	if len(loadedDefault.DesktopWidget.Metrics) != 2 ||
		loadedDefault.DesktopWidget.Metrics[0] != domain.WidgetMetricSpeed ||
		loadedDefault.DesktopWidget.Metrics[1] != domain.WidgetMetricOutputTokens {
		t.Fatalf("默认展示指标不匹配: %+v", loadedDefault.DesktopWidget.Metrics)
	}

	px, py := 1280.5, 42.0
	want := domain.DesktopWidgetSettings{
		Enabled:          true,
		DockMode:         domain.WidgetDockMenuBar,
		Metrics:          []string{domain.WidgetMetricSpeed, domain.WidgetMetricOutputTokens, domain.WidgetMetricTTFT},
		IgnoreBackground: false,
		IdleBehavior:     domain.WidgetIdleAutoHide,
		HoldSeconds:      25,
		Opacity:          85,
		PosX:             &px,
		PosY:             &py,
	}
	if err := db.Save(domain.GatewayState{DesktopWidget: want}); err != nil {
		t.Fatal(err)
	}

	reloaded, err := db.Load(domain.GatewayState{})
	if err != nil {
		t.Fatal(err)
	}
	got := reloaded.DesktopWidget
	if !got.Enabled || got.DockMode != domain.WidgetDockMenuBar || got.IgnoreBackground || got.IdleBehavior != domain.WidgetIdleAutoHide || got.HoldSeconds != 25 || got.Opacity != 85 {
		t.Fatalf("持久化回读配置不一致: %+v", got)
	}
	if got.PosX == nil || *got.PosX != 1280.5 || got.PosY == nil || *got.PosY != 42.0 {
		t.Fatalf("持久化坐标不一致: %+v", got)
	}
	if len(got.Metrics) != 3 || got.Metrics[2] != domain.WidgetMetricTTFT {
		t.Fatalf("持久化指标列表不一致: %+v", got.Metrics)
	}
}
