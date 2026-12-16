package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

// parseExplicitModelProtocol 把模型目录/API 的协议别名收成网关标准协议。
// enabled=false 表示 auto/空值；未知值返回错误，供配置与脚本发现路径显式暴露。
func parseExplicitModelProtocol(value string) (protocol domain.Protocol, enabled bool, err error) {
	raw := strings.ToLower(strings.TrimSpace(value))
	switch raw {
	case "", "auto", "inherit", "default":
		return "", false, nil
	case "openai_chat", "chat", "openai-chat":
		return domain.ProtocolOpenAIChat, true, nil
	case "openai_responses", "responses", "openai-responses":
		return domain.ProtocolOpenAIResponses, true, nil
	case "claude", "anthropic", "messages":
		return domain.ProtocolClaude, true, nil
	case "gemini", "google_gemini", "generate_content":
		return domain.ProtocolGemini, true, nil
	default:
		return "", false, fmt.Errorf("unsupported model nativeProtocol %q", strings.TrimSpace(value))
	}
}

// providerModelForID 找模型记录；先大小写无关精确匹配，再在唯一时匹配最后一段。
func providerModelForID(provider domain.Provider, model string) (domain.Model, bool) {
	model = strings.TrimSpace(model)
	if model == "" {
		model = strings.TrimSpace(provider.DefaultModel)
	}
	if model == "" {
		return domain.Model{}, false
	}
	for _, item := range provider.Models {
		if strings.EqualFold(strings.TrimSpace(item.ID), model) {
			return item, true
		}
	}
	wantTail := modelKeyLastSegment(model)
	var found domain.Model
	matches := 0
	for _, item := range provider.Models {
		if modelKeyLastSegment(item.ID) != wantTail {
			continue
		}
		found = item
		matches++
	}
	if matches == 1 {
		return found, true
	}
	return domain.Model{}, false
}

// explicitModelNativeProtocol 返回模型显式绑定的上游协议；没有绑定返回 false。
func explicitModelNativeProtocol(provider domain.Provider, model string) (domain.Protocol, bool) {
	item, ok := providerModelForID(provider, model)
	if !ok || strings.TrimSpace(string(item.NativeProtocol)) == "" {
		return "", false
	}
	protocol, enabled, err := parseExplicitModelProtocol(string(item.NativeProtocol))
	if err != nil || !enabled {
		return "", false
	}
	return protocol, true
}

// validateProviderModelProtocols 保证显式模型协议不会指向 Provider 未声明的入口。
func validateProviderModelProtocols(provider domain.Provider) error {
	for _, item := range provider.Models {
		if strings.TrimSpace(string(item.NativeProtocol)) == "" {
			continue
		}
		protocol, enabled, err := parseExplicitModelProtocol(string(item.NativeProtocol))
		if err != nil {
			return fmt.Errorf("model %q: %w", item.ID, err)
		}
		if !enabled {
			continue
		}
		if !providerDeclaresProtocol(provider, protocol) {
			return fmt.Errorf(
				"model %q declares nativeProtocol %q, but provider %q does not declare that protocol",
				item.ID, protocol, provider.Name,
			)
		}
	}
	return nil
}

// mergeProviderProtocolSupportFromModels 把模型目录里的显式协议声明合并到
// Provider 支持矩阵。脚本发现返回 model.protocol 本身就是在声明它实现了该入口。
func mergeProviderProtocolSupportFromModels(provider *domain.Provider) {
	if provider == nil {
		return
	}
	has := func(protocol domain.Protocol) bool {
		if provider.Protocol == protocol {
			return true
		}
		for _, raw := range provider.ProtocolSupport {
			if domain.Protocol(strings.TrimSpace(raw)) == protocol {
				return true
			}
		}
		return false
	}
	for _, item := range provider.Models {
		protocol, enabled, err := parseExplicitModelProtocol(string(item.NativeProtocol))
		if err != nil || !enabled || has(protocol) {
			continue
		}
		provider.ProtocolSupport = append(provider.ProtocolSupport, string(protocol))
	}
}

// carryModelRoutingOverrides 在目录刷新/Provider PATCH 时保留已注册的模型级
// 原生协议。上游本次显式给了新协议就用新值，没给不等于清空；清空走专用接口。
func carryModelRoutingOverrides(incoming, existing []domain.Model) []domain.Model {
	out := carryModelContextOverrides(incoming, existing)
	if len(out) == 0 || len(existing) == 0 {
		return out
	}
	bindings := make(map[string]domain.Protocol, len(existing))
	for _, item := range existing {
		if strings.TrimSpace(string(item.NativeProtocol)) != "" {
			bindings[strings.ToLower(strings.TrimSpace(item.ID))] = item.NativeProtocol
		}
	}
	if len(bindings) == 0 {
		return out
	}
	copied := false
	for index := range out {
		if strings.TrimSpace(string(out[index].NativeProtocol)) != "" {
			continue
		}
		binding := bindings[strings.ToLower(strings.TrimSpace(out[index].ID))]
		if binding == "" {
			continue
		}
		if !copied {
			out = append([]domain.Model(nil), out...)
			copied = true
		}
		out[index].NativeProtocol = binding
	}
	return out
}

// SetProviderModelProtocol 给单个模型注册原生上游协议；空值/auto 清回自动。
// 显式绑定必须落在 Provider 已声明的协议支持矩阵里，避免保存一个必 404 的组合。
func (r *Router) SetProviderModelProtocol(providerID, modelID, rawProtocol string) (domain.Provider, error) {
	providerID = strings.TrimSpace(providerID)
	modelID = strings.TrimSpace(modelID)
	if providerID == "" || modelID == "" {
		return domain.Provider{}, fmt.Errorf("provider id and model id are required")
	}
	protocol, enabled, err := parseExplicitModelProtocol(rawProtocol)
	if err != nil {
		return domain.Provider{}, err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for providerIndex := range r.state.Providers {
		provider := &r.state.Providers[providerIndex]
		if provider.ID != providerID {
			continue
		}
		if enabled && !providerDeclaresProtocol(*provider, protocol) {
			return domain.Provider{}, fmt.Errorf(
				"provider %q does not declare native protocol %q; add it to protocolSupport or protocolEndpoints first",
				provider.Name, protocol,
			)
		}
		for modelIndex := range provider.Models {
			if !strings.EqualFold(strings.TrimSpace(provider.Models[modelIndex].ID), modelID) {
				continue
			}
			if enabled {
				provider.Models[modelIndex].NativeProtocol = protocol
			} else {
				provider.Models[modelIndex].NativeProtocol = ""
			}
			r.rebuildModelsLocked()
			return *provider, nil
		}
		return domain.Provider{}, fmt.Errorf("provider %q has no model %q", providerID, modelID)
	}
	return domain.Provider{}, fmt.Errorf("provider %q not found", providerID)
}

// handleSetProviderModelProtocol 是模型设置里的“原生上游协议”旋钮。
// 空值/auto 退回模型名+Provider 默认的自动规则；显式值走硬绑定且不回退。
func (s *Server) handleSetProviderModelProtocol(w http.ResponseWriter, r *http.Request) {
	if !s.requireProviderOwnerForUser(w, r, r.PathValue("id")) {
		return
	}
	var payload struct {
		Model          string  `json:"model"`
		NativeProtocol *string `json:"nativeProtocol"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.NativeProtocol == nil {
		writeOpenAIError(w, http.StatusBadRequest, `body must be {"model":"id","nativeProtocol":"gemini|openai_responses|openai_chat|claude|auto"}`)
		return
	}
	updated, err := s.router.SetProviderModelProtocol(
		r.PathValue("id"), payload.Model, *payload.NativeProtocol,
	)
	if err != nil {
		status := http.StatusBadRequest
		if strings.Contains(err.Error(), "not found") || strings.Contains(err.Error(), "has no model") {
			status = http.StatusNotFound
		}
		writeOpenAIError(w, status, err.Error())
		return
	}
	if err := s.saveState(); err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "failed to save configuration: "+err.Error())
		return
	}
	protocol, enabled, _ := parseExplicitModelProtocol(*payload.NativeProtocol)
	if enabled {
		s.logs.AddApp("info", "model native protocol set", fmt.Sprintf(
			"provider=%s model=%s protocol=%s", updated.ID, strings.TrimSpace(payload.Model), protocol,
		))
	} else {
		s.logs.AddApp("info", "model native protocol cleared", fmt.Sprintf(
			"provider=%s model=%s", updated.ID, strings.TrimSpace(payload.Model),
		))
	}
	writeJSON(w, http.StatusOK, redactProviderForClient(updated))
}
