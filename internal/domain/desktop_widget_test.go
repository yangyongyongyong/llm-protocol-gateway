package domain

import "testing"

// TestNormalizeDesktopWidgetSettingsDockMode 验证停靠模式默认值、旧配置回落及合法/非法值归一化。
func TestNormalizeDesktopWidgetSettingsDockMode(t *testing.T) {
	defaults := NormalizeDesktopWidgetSettings(DesktopWidgetSettings{})
	if defaults.DockMode != WidgetDockFloating {
		t.Fatalf("zero-value dock mode = %q, want %q", defaults.DockMode, WidgetDockFloating)
	}

	legacy := NormalizeDesktopWidgetSettings(DesktopWidgetSettings{
		Enabled:      true,
		Metrics:      []string{WidgetMetricSpeed},
		IdleBehavior: WidgetIdleSticky,
		HoldSeconds:  15,
		Opacity:      92,
	})
	if legacy.DockMode != WidgetDockFloating {
		t.Fatalf("legacy config without dockMode = %q, want %q", legacy.DockMode, WidgetDockFloating)
	}

	menuBar := NormalizeDesktopWidgetSettings(DesktopWidgetSettings{
		Enabled:  true,
		DockMode: "  menu_bar  ",
		Metrics:  []string{WidgetMetricOutputTokens},
	})
	if menuBar.DockMode != WidgetDockMenuBar {
		t.Fatalf("menu_bar dock mode = %q, want %q", menuBar.DockMode, WidgetDockMenuBar)
	}

	invalid := NormalizeDesktopWidgetSettings(DesktopWidgetSettings{
		Enabled:  true,
		DockMode: "sidebar",
		Metrics:  []string{WidgetMetricSpeed},
	})
	if invalid.DockMode != WidgetDockFloating {
		t.Fatalf("invalid dock mode = %q, want %q", invalid.DockMode, WidgetDockFloating)
	}
}
