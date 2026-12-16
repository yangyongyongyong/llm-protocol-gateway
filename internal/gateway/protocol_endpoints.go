package gateway

import (
	"net/url"
	"strings"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

// Per-protocol upstream roots. A single BaseURL is not always enough: an
// aggregator such as OpenCode Go serves OpenAI Chat/Responses at /zen/go/v1
// and Claude at /inference/go/anthropic/v1. Stored values are roots; the
// request builders append the protocol's standard endpoint path.
const (
	openCodeGoClaudeRoot = "https://opencode.ai/inference/go/anthropic/v1"
)

var protocolEndpointOrder = []domain.Protocol{
	domain.ProtocolOpenAIChat,
	domain.ProtocolOpenAIResponses,
	domain.ProtocolClaude,
	domain.ProtocolGemini,
}

// normalizeProtocolEndpointsMap trims keys/values and drops empty entries.
// A nil map keeps the old single-BaseURL behavior; an empty map clears the
// overrides.
func normalizeProtocolEndpointsMap(endpoints map[string]string) map[string]string {
	if endpoints == nil {
		return nil
	}
	out := make(map[string]string, len(endpoints))
	for protocol, raw := range endpoints {
		protocol = strings.TrimSpace(protocol)
		if protocol == "" {
			continue
		}
		if value := normalizeProtocolEndpointRoot(domain.Protocol(protocol), raw); value != "" {
			out[protocol] = value
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// normalizeProtocolEndpointRoot strips a configured full endpoint suffix so a
// value like https://host/v1/messages and https://host/v1 mean the same root.
// A Claude root ending at /anthropic (Anthropic SDK style) gains /v1, because
// the runtime appends /messages, not /v1/messages.
func normalizeProtocolEndpointRoot(protocol domain.Protocol, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		trimmed := strings.TrimRight(raw, "/")
		switch protocol {
		case domain.ProtocolOpenAIChat:
			trimmed = trimEndpointSuffix(trimmed, "/chat/completions")
		case domain.ProtocolOpenAIResponses:
			trimmed = trimEndpointSuffix(trimmed, "/responses")
		case domain.ProtocolClaude:
			trimmed = trimEndpointSuffix(trimmed, "/messages/count_tokens")
			trimmed = trimEndpointSuffix(trimmed, "/messages")
		case domain.ProtocolGemini:
			trimmed = trimGeminiModelMethodSuffix(trimmed)
		}
		return trimmed
	}
	path := strings.TrimRight(parsed.Path, "/")
	lowerPath := strings.ToLower(path)
	switch protocol {
	case domain.ProtocolOpenAIChat:
		path = trimEndpointSuffix(path, "/chat/completions")
	case domain.ProtocolOpenAIResponses:
		path = trimEndpointSuffix(path, "/responses")
	case domain.ProtocolClaude:
		path = trimEndpointSuffix(path, "/messages/count_tokens")
		path = trimEndpointSuffix(path, "/messages")
		if strings.HasSuffix(strings.ToLower(path), "/anthropic") {
			path = strings.TrimRight(path, "/") + "/v1"
		}
	case domain.ProtocolGemini:
		path = trimGeminiModelMethodSuffix(path)
	}
	_ = lowerPath
	parsed.Path = path
	parsed.RawPath = ""
	return strings.TrimRight(parsed.String(), "/")
}

func trimEndpointSuffix(value, suffix string) string {
	if strings.HasSuffix(strings.ToLower(value), strings.ToLower(suffix)) {
		return strings.TrimRight(value[:len(value)-len(suffix)], "/")
	}
	return value
}

// trimGeminiModelMethodSuffix 把完整的 Gemini 方法 URL 收回协议根。
// 例如 /v1beta/models/gemini-x:generateContent -> /v1beta。
func trimGeminiModelMethodSuffix(value string) string {
	value = strings.TrimRight(strings.TrimSpace(value), "/")
	lower := strings.ToLower(value)
	for _, action := range []string{":streamgeneratecontent", ":generatecontent"} {
		if index := strings.LastIndex(lower, action); index >= 0 {
			value = value[:index]
			lower = lower[:index]
			break
		}
	}
	if index := strings.LastIndex(lower, "/models/"); index >= 0 {
		value = value[:index]
	}
	return strings.TrimRight(value, "/")
}

// inferProviderProtocol 在 Provider 没有声明协议时，根据 BaseURL 和显式端点
// 自动推导兜底协议。这里不猜未知厂商的私有协议，只识别标准路径和主机特征。
func inferProviderProtocol(provider domain.Provider) domain.Protocol {
	base := strings.TrimSpace(provider.BaseURL)
	if base != "" {
		parsed, err := url.Parse(base)
		if err == nil {
			host := strings.ToLower(parsed.Hostname())
			path := strings.ToLower(strings.TrimRight(parsed.Path, "/"))
			if !strings.Contains(path, "/openai") && (host == "generativelanguage.googleapis.com" ||
				(host == "aiplatform.googleapis.com" && strings.Contains(path, "/publishers/google/models")) ||
				strings.Contains(path, ":generatecontent") ||
				strings.Contains(path, ":streamgeneratecontent") ||
				strings.Contains(path, "/v1beta")) {
				return domain.ProtocolGemini
			}
			if host == "api.anthropic.com" || strings.Contains(path, "/anthropic") || strings.HasSuffix(path, "/messages") {
				return domain.ProtocolClaude
			}
			if strings.HasSuffix(path, "/responses") {
				return domain.ProtocolOpenAIResponses
			}
			if strings.HasSuffix(path, "/chat/completions") {
				return domain.ProtocolOpenAIChat
			}
		}
	}
	// BaseURL 本身没有强信号时，只有一个显式端点才能证明它是什么协议。
	var only domain.Protocol
	count := 0
	for _, protocol := range protocolEndpointOrder {
		if strings.TrimSpace(provider.ProtocolEndpoints[string(protocol)]) == "" {
			continue
		}
		count++
		only = protocol
	}
	if count == 1 {
		return only
	}
	return domain.ProtocolOpenAIChat
}

func providerProtocolEndpointRoot(provider domain.Provider, protocol domain.Protocol) string {
	if len(provider.ProtocolEndpoints) == 0 {
		return ""
	}
	raw := provider.ProtocolEndpoints[string(protocol)]
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	return normalizeProtocolEndpointRoot(protocol, raw)
}

// protocolEndpointRootIsBaseURL reports whether a per-protocol root is just
// another spelling of the provider's BaseURL. Such an override carries no
// information (an empty value already means "inherit BaseURL"), and saving it
// makes the console show URLs the operator never typed.
func protocolEndpointRootIsBaseURL(protocol domain.Protocol, root, baseURL string) bool {
	normalizedRoot := strings.TrimRight(normalizeProtocolEndpointRoot(protocol, root), "/")
	if normalizedRoot == "" {
		return true
	}
	normalizedBase := strings.TrimRight(normalizeProtocolEndpointRoot(protocol, baseURL), "/")
	if normalizedBase == "" {
		return false
	}
	return strings.EqualFold(normalizedRoot, normalizedBase)
}

// mergeProbedProtocolEndpoints merges probe results into existing overrides.
// Values that only restate BaseURL are dropped: leaving the field empty already
// means "inherit BaseURL", and persisting the same URL back would make the
// console look like it invented endpoints on its own. Operator-declared roots
// that differ from BaseURL are always kept.
func mergeProbedProtocolEndpoints(baseURL string, existing map[string]string, results []protocolDetection) map[string]string {
	out := make(map[string]string, len(existing)+len(results))
	for protocol, root := range existing {
		kind := domain.Protocol(protocol)
		if protocolEndpointRootIsBaseURL(kind, root, baseURL) {
			continue
		}
		if normalized := normalizeProtocolEndpointRoot(kind, root); normalized != "" {
			out[protocol] = normalized
		}
	}
	for _, item := range results {
		if !item.Supported {
			continue
		}
		root := firstNonEmpty(item.Root, item.URL)
		if protocolEndpointRootIsBaseURL(item.Protocol, root, baseURL) {
			continue
		}
		if normalized := normalizeProtocolEndpointRoot(item.Protocol, root); normalized != "" {
			out[string(item.Protocol)] = normalized
		}
	}
	return out
}

// dropProtocolEndpointsRestatingBase removes endpoint overrides that only
// repeat BaseURL. Request-time resolution already falls back to BaseURL, so
// dropping them changes nothing functionally and keeps the editor free of
// URLs the operator never entered (probes from older builds persisted them).
func dropProtocolEndpointsRestatingBase(baseURL string, endpoints map[string]string) map[string]string {
	if len(endpoints) == 0 {
		return endpoints
	}
	out := make(map[string]string, len(endpoints))
	for protocol, root := range endpoints {
		if protocolEndpointRootIsBaseURL(domain.Protocol(protocol), root, baseURL) {
			continue
		}
		out[protocol] = root
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// resolveProviderClaudeMessagesURL returns the Claude /messages endpoint,
// preferring the per-protocol root then BaseURL, then the official Anthropic
// URL. OpenCode Go gets its official Claude root even before a probe has
// persisted the mapping.
func resolveProviderClaudeMessagesURL(provider domain.Provider) string {
	if root := providerProtocolEndpointRoot(provider, domain.ProtocolClaude); root != "" {
		return appendClaudeMessagesPath(root, true)
	}
	if isOpenCodeGoProvider(provider) {
		return appendClaudeMessagesPath(openCodeGoClaudeRoot, true)
	}
	base := strings.TrimRight(strings.TrimSpace(provider.BaseURL), "/")
	if base == "" || strings.Contains(strings.ToLower(base), "anthropic.com") {
		return claudeMessagesURL
	}
	return appendClaudeMessagesPath(base, false)
}

func appendClaudeMessagesPath(base string, normalized bool) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return claudeMessagesURL
	}
	lower := strings.ToLower(base)
	if strings.HasSuffix(lower, "/messages/count_tokens") {
		return base
	}
	if normalized && strings.HasSuffix(lower, "/anthropic") {
		return base + "/v1/messages"
	}
	if strings.HasSuffix(lower, "/messages") {
		return base
	}
	return base + "/messages"
}

func resolveProviderClaudeCountTokensURL(provider domain.Provider) string {
	if root := providerProtocolEndpointRoot(provider, domain.ProtocolClaude); root != "" {
		return appendClaudeCountTokensPath(root)
	}
	if isOpenCodeGoProvider(provider) {
		return appendClaudeCountTokensPath(openCodeGoClaudeRoot)
	}
	base := strings.TrimRight(strings.TrimSpace(provider.BaseURL), "/")
	if base == "" {
		return claudeCountTokensURL
	}
	return appendClaudeCountTokensPath(base)
}

func appendClaudeCountTokensPath(base string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	lower := strings.ToLower(base)
	if strings.Contains(lower, "count_tokens") {
		return base
	}
	if strings.HasSuffix(lower, "/messages") {
		return base + "/count_tokens"
	}
	if strings.HasSuffix(lower, "/anthropic") {
		return base + "/v1/messages/count_tokens"
	}
	if strings.HasSuffix(lower, "/v1") {
		return base + "/messages/count_tokens"
	}
	return base + "/v1/messages/count_tokens"
}

// resolveProtocolProbeRoot picks the root used for probing a protocol: the
// explicit mapping first, otherwise the heuristic candidates.
func providerProtocolEndpointMapForProbe(provider domain.Provider) map[domain.Protocol]string {
	out := make(map[domain.Protocol]string, len(provider.ProtocolEndpoints))
	for _, protocol := range protocolEndpointOrder {
		if root := providerProtocolEndpointRoot(provider, protocol); root != "" {
			out[protocol] = root
		}
	}
	return out
}
