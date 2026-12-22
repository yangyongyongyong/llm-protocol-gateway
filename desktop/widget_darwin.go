//go:build darwin && cgo

package main

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework Cocoa -framework WebKit

#include <stdlib.h>

extern void lpgWidgetShow(const char *urlCStr, int hasPos, double x, double y);
extern void lpgWidgetHide(void);
extern void lpgWidgetDestroy(void);
*/
import "C"

import (
	"sync"
	"time"
	"unsafe"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

type desktopWidgetHost struct {
	mu           sync.Mutex
	onMove       func(x, y float64)
	onAction     func(action string)
	moveTimer    *time.Timer
	pendingX     float64
	pendingY     float64
	hasPendingXY bool
}

var globalWidgetHost = &desktopWidgetHost{}

//export goWidgetDidMove
func goWidgetDidMove(x, y C.double) {
	globalWidgetHost.handleMove(float64(x), float64(y))
}

//export goWidgetAction
func goWidgetAction(action *C.char) {
	if action == nil {
		return
	}
	name := C.GoString(action)
	globalWidgetHost.mu.Lock()
	cb := globalWidgetHost.onAction
	globalWidgetHost.mu.Unlock()
	if cb != nil {
		cb(name)
	}
}

// handleMove 对用户的连续拖拽事件做 400ms 防抖，避免拖动时高频写 SQLite。
func (h *desktopWidgetHost) handleMove(x, y float64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pendingX = x
	h.pendingY = y
	h.hasPendingXY = true
	if h.moveTimer != nil {
		h.moveTimer.Stop()
	}
	h.moveTimer = time.AfterFunc(400*time.Millisecond, func() {
		h.mu.Lock()
		if !h.hasPendingXY {
			h.mu.Unlock()
			return
		}
		px, py := h.pendingX, h.pendingY
		h.hasPendingXY = false
		cb := h.onMove
		h.mu.Unlock()
		if cb != nil {
			cb(px, py)
		}
	})
}

// configureWidgetCallbacks 注册桌面悬浮窗位置变更与前端动作回调。
func configureWidgetCallbacks(onMove func(x, y float64), onAction func(action string)) {
	globalWidgetHost.mu.Lock()
	globalWidgetHost.onMove = onMove
	globalWidgetHost.onAction = onAction
	globalWidgetHost.mu.Unlock()
}

// applyDesktopWidgetWindow 根据配置在 macOS 上显示、更新位置或隐藏原生透明悬浮条。
func applyDesktopWidgetWindow(url string, cfg domain.DesktopWidgetSettings) {
	if !cfg.Enabled {
		C.lpgWidgetHide()
		return
	}
	cURL := C.CString(url)
	defer C.free(unsafe.Pointer(cURL))
	hasPos := C.int(0)
	var x, y C.double
	if cfg.PosX != nil && cfg.PosY != nil {
		hasPos = 1
		x = C.double(*cfg.PosX)
		y = C.double(*cfg.PosY)
	}
	C.lpgWidgetShow(cURL, hasPos, x, y)
}

// destroyDesktopWidgetWindow 在应用退出时销毁悬浮面板和 WebKit handler。
func destroyDesktopWidgetWindow() {
	globalWidgetHost.mu.Lock()
	if globalWidgetHost.moveTimer != nil {
		globalWidgetHost.moveTimer.Stop()
		globalWidgetHost.moveTimer = nil
	}
	globalWidgetHost.hasPendingXY = false
	globalWidgetHost.mu.Unlock()
	C.lpgWidgetDestroy()
}
