//go:build !darwin || !cgo

package main

import "github.com/luca/llm-protocol-gateway/internal/domain"

// configureWidgetCallbacks 在非 macOS 平台上保留空实现，保证全平台正常编译。
func configureWidgetCallbacks(_ func(x, y float64), _ func(action string)) {}

// applyDesktopWidgetWindow 在非 macOS 平台上保留空实现。
func applyDesktopWidgetWindow(_ string, _ domain.DesktopWidgetSettings) {}

// destroyDesktopWidgetWindow 在非 macOS 平台上保留空实现。
func destroyDesktopWidgetWindow() {}
