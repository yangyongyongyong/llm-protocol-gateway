package gateway

import (
	"net/url"
	"strings"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

// Command Code 的 Provider API 把两种模型分成两条线路：
//
//	/provider/v1/chat/completions   开源模型（deepseek/…、google/gemini-… 等）
//	/provider/v1/responses          同上，Responses 形状
//	/provider/v1/messages           Claude 模型（claude-…，Anthropic Messages 形状）
//
// 把 claude-* 发到 Chat 或 Responses 会被上游直接拒绝：
//
//	400 {"error":{"message":"Model \"claude-haiku-4-5-20251001\" must be called
//	     via /provider/v1/messages (Anthropic Messages shape)."}}
//
// 反过来开源模型在 /messages 上也能跑。因此这里只约束 Claude 型号：路由层把它
// 改写成 Claude 协议后，网关既能把 OpenAI/Responses 客户端请求转成 Messages
// 形状，也能让 Claude 客户端原样直通。Preset 见 web/src/provider_presets.ts。
// normalizeCommandCodeProvider 统一 Command Code 的 Provider 根并补齐已知协议能力。
// 官方三个入口都在 /provider/v1 下；用户从 cc-switch 或 Claude Code 文档复制
// /provider 根时，自动规范到 /provider/v1，避免拼出 /provider/chat/completions。
func normalizeCommandCodeProvider(provider *domain.Provider) {
	if provider == nil || provider.AuthType != domain.AuthTypeAPIKey {
		return
	}
	parsed, err := url.Parse(strings.TrimSpace(provider.BaseURL))
	if err != nil || parsed.Scheme == "" {
		return
	}
	if !strings.EqualFold(parsed.Hostname(), "api.commandcode.ai") {
		return
	}
	path := strings.TrimRight(parsed.Path, "/")
	if path != "/provider" && path != "/provider/v1" {
		return
	}
	if path == "/provider" {
		parsed.Path = "/provider/v1"
		parsed.RawPath = ""
	}
	provider.BaseURL = strings.TrimRight(parsed.String(), "/")
	if provider.Protocol == "" {
		provider.Protocol = domain.ProtocolOpenAIChat
	}
	// 已知官方入口，先种下能力清单，避免创建后的首个请求在后台探测完成前
	// 把 Responses/Claude 误降级成 Chat 转换；后续探测仍可覆盖和纠正。
	if len(provider.ProtocolSupport) == 0 {
		provider.ProtocolSupport = []string{
			string(domain.ProtocolOpenAIChat),
			string(domain.ProtocolOpenAIResponses),
			string(domain.ProtocolClaude),
		}
	}
}

// isCommandCodeProvider 只认 api.commandcode.ai 的 /provider 根系，
// 防止 /providers、/provider-v2 或仿冒域名误拿 Command Code 的模型约束。
func isCommandCodeProvider(provider domain.Provider) bool {
	if provider.AuthType != domain.AuthTypeAPIKey {
		return false
	}
	parsed, err := url.Parse(strings.TrimSpace(provider.BaseURL))
	if err != nil || parsed.Scheme == "" {
		return false
	}
	if !strings.EqualFold(parsed.Hostname(), "api.commandcode.ai") {
		return false
	}
	path := strings.TrimRight(strings.ToLower(parsed.Path), "/")
	// 只有 /provider（Claude 入口）与 /provider/v1（OpenAI 入口）；不要误认
	// /providers 或别的兄弟路径。
	return path == "/provider" || strings.HasPrefix(path, "/provider/")
}

// commandCodeModelProtocol 返回 Command Code 对指定模型强制要求的线协议。
// 只有 Claude 型号有要求；其余返回空，表示沿用 Provider 的默认协议。
func commandCodeModelProtocol(provider domain.Provider, model string) domain.Protocol {
	if !isCommandCodeProvider(provider) {
		return ""
	}
	if strings.TrimSpace(model) == "" {
		model = provider.DefaultModel
	}
	model = strings.ToLower(strings.TrimSpace(applyProviderModelMapping(provider, model)))
	if model == "" {
		return ""
	}
	// 目录里的 id 是裸的 claude-*；兼容中转常见的 anthropic/claude-* 写法。
	if model == "claude" || strings.HasPrefix(model, "claude-") || strings.Contains(model, "/claude-") {
		return domain.ProtocolClaude
	}
	return ""
}
