package gateway

import (
	"net/url"
	"strings"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

// peerManagementPublicURL 返回本机可供浏览器打开的管理页公网地址。
//
// 这里刻意不复用 API 公网地址优先：两者在自定义域名模式下可以是不同的
// hostname，把 API 域名填到「管理页公网地址」列里会把运维带到错误的入口。
// 快速隧道只有一个公网 URL，才回退到 PublicBaseURL。
func (s *Server) peerManagementPublicURL() string {
	if s == nil || s.router == nil {
		return ""
	}
	return peerManagementPublicURLFromSettings(s.withTunnelRuntime(s.router.State().PublicAccess))
}

func peerManagementPublicURLFromSettings(settings domain.PublicAccessSettings) string {
	if !settings.Enabled || !settings.ExposeUI {
		return ""
	}
	if value := normalizePeerManagementURL(settings.UIPublicBaseURL); value != "" {
		return value
	}
	// 自定义域名/外部 DNS 模式下 API 与 UI 可以是两个 hostname，缺少 UI
	// hostname 时必须返回空，不能拿 API 域名冒充管理页入口。快速隧道只有
	// 一个 PublicURL，才允许这样回退。
	if settings.Mode == domain.PublicAccessModeRandomTunnel {
		return normalizePeerManagementURL(settings.PublicBaseURL)
	}
	return ""
}

// normalizePeerManagementURL 只接受浏览器可以安全打开的 http/https 地址。
// 下游上报的字段会被直接渲染成链接，因此不能把 javascript: 之类的 scheme
// 原样带到上游控制台。
func normalizePeerManagementURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return ""
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
	default:
		return ""
	}
	return strings.TrimRight(raw, "/")
}
