package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

// 模型级协议健康记忆解决的是「路径存在但模型在该协议上不稳定」的问题。
// 它只记录协议合同错误（404/405、模型不支持、schema/响应形状错误），
// 不把鉴权、限流、上下文超长、客户端断开当成协议问题。
const (
	modelProtocolStateSettingKey = "modelProtocolHealthV1"
	modelProtocolStateVersion    = 1
	modelProtocolPreferenceMax   = 2048
	modelProtocolHealthMax       = 4096
	modelProtocolSessionMax      = 10000
	modelProtocolSessionTTL      = 2 * time.Hour
	modelProtocolHealthKeep      = 24 * time.Hour
	modelProtocolFailureBase     = 2 * time.Minute
	modelProtocolFailureMax      = 30 * time.Minute
)

// protocolFailureClass 是一次上游尝试的失败语义。只有 switchable 的类别
// 才允许换协议；其它类别必须交给 Provider 级 failover、模型冷却或直接报错。
type protocolFailureClass string

const (
	protocolFailureNone      protocolFailureClass = ""
	protocolFailureEndpoint  protocolFailureClass = "endpoint_missing"
	protocolFailureModel     protocolFailureClass = "model_unsupported"
	protocolFailureSchema    protocolFailureClass = "schema_mismatch"
	protocolFailureMalformed protocolFailureClass = "malformed_response"
	protocolFailureAuth      protocolFailureClass = "auth"
	protocolFailureRateLimit protocolFailureClass = "rate_limit"
	protocolFailureTransient protocolFailureClass = "transient"
)

// protocolFailureSwitchable 判断这个失败是否值得在同一 Provider 换协议试一次。
func protocolFailureSwitchable(class protocolFailureClass) bool {
	switch class {
	case protocolFailureEndpoint, protocolFailureModel, protocolFailureSchema, protocolFailureMalformed:
		return true
	default:
		return false
	}
}

// providerUsesModelProtocolHealth 判断 Provider 是否参与模型级协议记忆。
// API Key 与网关互联都可能在同一 Provider 下声明多条协议；OAuth 订阅的
// 线协议由账号适配器固定，不能按协议切换。
func providerUsesModelProtocolHealth(provider domain.Provider) bool {
	return provider.AuthType == "" || provider.AuthType == domain.AuthTypeAPIKey || provider.AuthType == domain.AuthTypePeer
}

// modelProtocolCapabilityProfile 把一次请求需要的协议能力压成短字符串。
// 同一模型在纯文本和带 tools 的请求上可能表现不同，不能共用一个健康结论。
type modelProtocolCapabilityProfile string

// modelProtocolCapabilityForRequest 生成稳定的能力画像，当前区分流式、工具和思考。
func modelProtocolCapabilityForRequest(req map[string]any) modelProtocolCapabilityProfile {
	stream := false
	if value, ok := req["stream"].(bool); ok {
		stream = value
	}
	tools := false
	if list, ok := req["tools"].([]any); ok && len(list) > 0 {
		tools = true
	}
	thinking := false
	if value, ok := req["reasoning_effort"].(string); ok && strings.TrimSpace(value) != "" {
		thinking = true
	}
	if value, ok := req["reasoning"].(map[string]any); ok && len(value) > 0 {
		thinking = true
	}
	if value, ok := req["thinking"].(map[string]any); ok && len(value) > 0 {
		thinking = true
	}
	if value, ok := req["thinking"].(string); ok && strings.TrimSpace(value) != "" {
		thinking = true
	}
	if generation, ok := req["generationConfig"].(map[string]any); ok {
		if value, exists := generation["thinkingConfig"]; exists && value != nil {
			thinking = true
		}
	}
	return modelProtocolCapabilityProfile(fmt.Sprintf("s%dt%dh%d", boolBit(stream), boolBit(tools), boolBit(thinking)))
}

// boolBit 把 bool 转成能力画像中的 0/1。
func boolBit(value bool) int {
	if value {
		return 1
	}
	return 0
}

// modelProtocolFamilyOrder 给出模型家族优先的原生协议顺序。它是协议选择
// 的第一性规则，健康记忆只能在此基础上做有证据的覆盖。
func modelProtocolFamilyOrder(model string) []domain.Protocol {
	if isGeminiFamilyModel(model) {
		return []domain.Protocol{domain.ProtocolGemini, domain.ProtocolOpenAIResponses, domain.ProtocolOpenAIChat}
	}
	if isOpenAIResponsesFamilyModel(model) {
		return []domain.Protocol{domain.ProtocolOpenAIResponses, domain.ProtocolOpenAIChat}
	}
	return nil
}

type modelProtocolHealthKey struct {
	providerID string
	model      string
	client     domain.Protocol
	upstream   domain.Protocol
	capability modelProtocolCapabilityProfile
}

type modelProtocolPreferenceKey struct {
	providerID string
	model      string
	client     domain.Protocol
	capability modelProtocolCapabilityProfile
}

type modelProtocolSessionKey struct {
	sessionKey string
	providerID string
	model      string
	client     domain.Protocol
	capability modelProtocolCapabilityProfile
}

type modelProtocolHealthState struct {
	nextRetry      time.Time
	failureStreak  int
	failureClass   protocolFailureClass
	configRevision string
}

type modelProtocolPreference struct {
	protocol       domain.Protocol
	configRevision string
	updatedAt      time.Time
}

type modelProtocolSessionPin struct {
	protocol  domain.Protocol
	expiresAt time.Time
}

// modelProtocolCandidate 是本次请求的一条候选协议，source 用于日志解释
// 为什么先选它（session_pin / preference / model_native / client / fallback）。
type modelProtocolCandidate struct {
	protocol domain.Protocol
	source   string
}

type modelProtocolRegistry struct {
	mu          sync.Mutex
	health      map[modelProtocolHealthKey]modelProtocolHealthState
	preferences map[modelProtocolPreferenceKey]modelProtocolPreference
	sessions    map[modelProtocolSessionKey]modelProtocolSessionPin
	store       modelProtocolStateStore
	persistMu   sync.Mutex
}

// modelProtocolStateStore 是 settings 表上的一小块持久化接口；没有 store 时
// 注册表仍然完整工作，只是重启后不保留偏好。
type modelProtocolStateStore interface {
	Setting(string) string
	SetSetting(string, string) error
}

func newModelProtocolRegistry() *modelProtocolRegistry {
	return &modelProtocolRegistry{
		health:      make(map[modelProtocolHealthKey]modelProtocolHealthState),
		preferences: make(map[modelProtocolPreferenceKey]modelProtocolPreference),
		sessions:    make(map[modelProtocolSessionKey]modelProtocolSessionPin),
	}
}

// attachStore 读取持久化的稳定接口和短期失败状态。配置版本不匹配的旧记录
// 仍保留在文件里，但读取策略会忽略，下一次成功会自然覆盖。
func (r *modelProtocolRegistry) attachStore(store modelProtocolStateStore) {
	if r == nil || store == nil {
		return
	}
	r.store = store
	raw := strings.TrimSpace(store.Setting(modelProtocolStateSettingKey))
	if raw == "" {
		return
	}
	var persisted persistedModelProtocolState
	if err := json.Unmarshal([]byte(raw), &persisted); err != nil || persisted.Version != modelProtocolStateVersion {
		slog.Warn("model protocol state could not be decoded", "error", err)
		return
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, item := range persisted.Health {
		next, err := time.Parse(time.RFC3339, item.NextRetry)
		if err != nil || !now.Before(next.Add(modelProtocolHealthKeep)) {
			continue
		}
		key := modelProtocolHealthKey{
			providerID: item.ProviderID, model: normalizeModelAvailabilityName(item.Model),
			client: domain.Protocol(item.ClientProtocol), upstream: domain.Protocol(item.UpstreamProtocol),
			capability: modelProtocolCapabilityProfile(item.Capability),
		}
		r.health[key] = modelProtocolHealthState{
			nextRetry: next, failureStreak: item.FailureStreak,
			failureClass: protocolFailureClass(item.FailureClass), configRevision: item.ConfigRevision,
		}
	}
	for _, item := range persisted.Preferences {
		key := modelProtocolPreferenceKey{
			providerID: item.ProviderID, model: normalizeModelAvailabilityName(item.Model),
			client: domain.Protocol(item.ClientProtocol), capability: modelProtocolCapabilityProfile(item.Capability),
		}
		r.preferences[key] = modelProtocolPreference{
			protocol: domain.Protocol(item.Protocol), configRevision: item.ConfigRevision,
			updatedAt: parseProtocolTime(item.UpdatedAt),
		}
	}
	r.pruneLocked(now)
}

func parseProtocolTime(raw string) time.Time {
	value, _ := time.Parse(time.RFC3339, strings.TrimSpace(raw))
	return value
}

// recordProtocolSuccess 清理该协议冷却，并记住这个模型在当前客户端/能力下
// 的稳定协议。只有偏好发生变化时才写 settings，避免每个成功请求都落盘。
func (r *modelProtocolRegistry) recordProtocolSuccess(provider domain.Provider, model string, clientProtocol, upstreamProtocol domain.Protocol, capability modelProtocolCapabilityProfile, sessionKey string) bool {
	if r == nil {
		return false
	}
	now := time.Now()
	revision := providerProtocolConfigRevision(provider)
	model = normalizeModelAvailabilityName(model)
	healthKey := modelProtocolHealthKey{providerID: provider.ID, model: model, client: clientProtocol, upstream: upstreamProtocol, capability: capability}
	prefKey := modelProtocolPreferenceKey{providerID: provider.ID, model: model, client: clientProtocol, capability: capability}
	r.mu.Lock()
	delete(r.health, healthKey)
	old, existed := r.preferences[prefKey]
	changed := !existed || old.protocol != upstreamProtocol || old.configRevision != revision
	r.preferences[prefKey] = modelProtocolPreference{protocol: upstreamProtocol, configRevision: revision, updatedAt: now}
	if sessionKey != "" {
		r.sessions[modelProtocolSessionKey{sessionKey: sessionKey, providerID: provider.ID, model: model, client: clientProtocol, capability: capability}] = modelProtocolSessionPin{protocol: upstreamProtocol, expiresAt: now.Add(modelProtocolSessionTTL)}
	}
	r.pruneLocked(now)
	r.mu.Unlock()
	if changed {
		r.persist()
	}
	return changed
}

// recordProtocolFailure 记录一次可切换的协议合同失败，并返回冷却截止时间。
// 鉴权、限流、超时等失败由调用方过滤，不能写入这张表。
func (r *modelProtocolRegistry) recordProtocolFailure(provider domain.Provider, model string, clientProtocol, upstreamProtocol domain.Protocol, capability modelProtocolCapabilityProfile, class protocolFailureClass) (time.Time, int) {
	if r == nil || !protocolFailureSwitchable(class) {
		return time.Time{}, 0
	}
	now := time.Now()
	model = normalizeModelAvailabilityName(model)
	key := modelProtocolHealthKey{providerID: provider.ID, model: model, client: clientProtocol, upstream: upstreamProtocol, capability: capability}
	revision := providerProtocolConfigRevision(provider)
	r.mu.Lock()
	state := r.health[key]
	if state.configRevision != "" && state.configRevision != revision {
		state.failureStreak = 0
	}
	state.failureStreak++
	state.failureClass = class
	state.configRevision = revision
	state.nextRetry = now.Add(modelProtocolFailureBackoff(class, state.failureStreak))
	r.health[key] = state
	r.pruneLocked(now)
	r.mu.Unlock()
	r.persist()
	return state.nextRetry, state.failureStreak
}

// modelProtocolFailureBackoff 让一次协议失败短暂冷却；连续失败逐步拉长，
// 但最多 30 分钟。成功会删除记录，所以不会永久封禁接口。
func modelProtocolFailureBackoff(class protocolFailureClass, streak int) time.Duration {
	base := modelProtocolFailureBase
	if class == protocolFailureEndpoint || class == protocolFailureModel || class == protocolFailureSchema {
		base = 5 * time.Minute
	}
	if streak < 1 {
		streak = 1
	}
	shift := min(streak-1, 3)
	ttl := base << shift
	if ttl > modelProtocolFailureMax {
		ttl = modelProtocolFailureMax
	}
	return ttl
}

// providerDeclaredProtocolsForAttempt 按实际优先顺序返回 Provider 已声明的
// 协议：客户端协议在前（能直通就先直通），其次是 Provider 默认协议，再是
// 探测清单与端点覆盖。只返回声明过的协议，避免把未探测的路径当成可用能力。
func providerDeclaredProtocolsForAttempt(provider domain.Provider, clientProtocol domain.Protocol) []domain.Protocol {
	ordered := make([]domain.Protocol, 0, 5)
	seen := make(map[domain.Protocol]bool, 5)
	add := func(protocol domain.Protocol) {
		protocol = domain.Protocol(strings.TrimSpace(string(protocol)))
		if protocol == "" || seen[protocol] || !providerDeclaresProtocol(provider, protocol) {
			return
		}
		seen[protocol] = true
		ordered = append(ordered, protocol)
	}
	add(clientProtocol)
	add(provider.Protocol)
	for _, raw := range provider.ProtocolSupport {
		add(domain.Protocol(raw))
	}
	// ProtocolEndpoints 是 map，排序后遍历保证候选顺序稳定、日志可复现。
	keys := make([]string, 0, len(provider.ProtocolEndpoints))
	for key := range provider.ProtocolEndpoints {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		add(domain.Protocol(key))
	}
	return ordered
}

// protocolPlanForAttempt 生成单 Provider 的协议候选。Gemini/GPT 仍优先模型
// 原生协议；其它模型也使用 Provider 声明的协议清单与健康记忆（先试客户端
// 协议直通，再回退到 Provider 默认协议），避免所有模型每轮重复撞同一个失败
// 接口。最多返回两个候选，避免四协议盲目轮询。
func (r *modelProtocolRegistry) protocolPlanForAttempt(provider domain.Provider, model string, clientProtocol domain.Protocol, capability modelProtocolCapabilityProfile, sessionKey string) ([]modelProtocolCandidate, bool) {
	if r == nil {
		return nil, false
	}
	if !providerUsesModelProtocolHealth(provider) {
		return nil, false
	}
	model = normalizeModelAvailabilityName(model)
	pinnedProtocol, pinned := explicitModelNativeProtocol(provider, model)
	pinnedSource := "model_registration"
	familyOrder := modelProtocolFamilyOrder(model)
	if !pinned && len(familyOrder) == 0 {
		// Command Code 的 Claude 型号、OpenCode Go 的 SubQ 等由 Provider 规则
		// 强制指定线协议；它们不是“模型原生优先”，而是不能改投另一条协议。
		if required := modelRequiredProtocol(provider, model); required != "" {
			pinnedProtocol, pinned, pinnedSource = required, true, "model_required"
		}
	}
	if pinned && !providerDeclaresProtocol(provider, pinnedProtocol) {
		if pinnedSource == "model_registration" {
			// 显式注册冲突时宁可跳过这个 Provider，也不能悄悄换到另一条协议。
			return nil, true
		}
	}
	supported := make([]domain.Protocol, 0, 4)
	familyNative := len(familyOrder) > 0
	if !pinned {
		for _, protocol := range familyOrder {
			if providerDeclaresProtocol(provider, protocol) {
				supported = append(supported, protocol)
			}
		}
		if len(supported) == 0 {
			// Provider 没有声明这类模型的原生协议时，仍按它实际声明的协议
			// 建立健康记忆；否则该模型会永久退回无记忆的旧直通分支。
			supported = providerDeclaredProtocolsForAttempt(provider, clientProtocol)
			familyNative = false
		}
		if len(supported) == 0 {
			return nil, false
		}
		// 协议健康记忆的用途是“同一 Provider 换协议”。只声明一条协议的
		// Provider 没有可切换的候选，失败应继续交给模型/Provider 冷却处理，
		// 否则会把模型级 429 盖成“所有协议冷却”的 503。
		if !familyNative && len(supported) < 2 {
			return nil, false
		}
	}
	now := time.Now()
	revision := providerProtocolConfigRevision(provider)
	r.mu.Lock()
	defer r.mu.Unlock()
	available := func(protocol domain.Protocol) bool {
		state, ok := r.health[modelProtocolHealthKey{providerID: provider.ID, model: model, client: clientProtocol, upstream: protocol, capability: capability}]
		if !ok {
			return true
		}
		if state.configRevision != "" && state.configRevision != revision {
			return true
		}
		return !now.Before(state.nextRetry)
	}
	inSupported := func(protocol domain.Protocol) bool {
		for _, item := range supported {
			if item == protocol {
				return true
			}
		}
		return false
	}
	if pinned {
		// 硬绑定只保留这一条协议候选。失败后由上层换 Provider，不在同一个
		// Provider 内降级到 Chat/Responses。
		if !available(pinnedProtocol) {
			return nil, true
		}
		return []modelProtocolCandidate{{protocol: pinnedProtocol, source: pinnedSource}}, false
	}
	order := make([]modelProtocolCandidate, 0, len(supported))
	add := func(protocol domain.Protocol, source string) {
		if protocol == "" || !inSupported(protocol) || !available(protocol) {
			return
		}
		for _, item := range order {
			if item.protocol == protocol {
				return
			}
		}
		order = append(order, modelProtocolCandidate{protocol: protocol, source: source})
	}
	if sessionKey != "" {
		sessionKey := modelProtocolSessionKey{sessionKey: sessionKey, providerID: provider.ID, model: model, client: clientProtocol, capability: capability}
		if pin, ok := r.sessions[sessionKey]; ok && now.Before(pin.expiresAt) {
			add(pin.protocol, "session_pin")
		} else if ok {
			delete(r.sessions, sessionKey)
		}
	}
	if pref, ok := r.preferences[modelProtocolPreferenceKey{providerID: provider.ID, model: model, client: clientProtocol, capability: capability}]; ok && (pref.configRevision == "" || pref.configRevision == revision) {
		add(pref.protocol, "preference")
	}
	if familyNative && len(familyOrder) > 0 {
		add(familyOrder[0], "model_native")
	}
	add(clientProtocol, "client")
	add(provider.Protocol, "provider_default")
	for _, protocol := range supported {
		add(protocol, "fallback")
	}
	if len(order) == 0 {
		return nil, true
	}
	if len(order) > 2 {
		order = order[:2]
	}
	return order, false
}

// protocolPlanLogText 把候选列表压成日志文本，避免在请求热路径打印大对象。
func protocolPlanLogText(plan []modelProtocolCandidate) string {
	parts := make([]string, 0, len(plan))
	for _, item := range plan {
		parts = append(parts, string(item.protocol)+":"+item.source)
	}
	return strings.Join(parts, ",")
}

// pruneLocked 控制健康表、偏好表和会话 pin 的最大行数，并清理过期数据。
func (r *modelProtocolRegistry) pruneLocked(now time.Time) {
	for key, state := range r.health {
		if state.nextRetry.IsZero() || now.After(state.nextRetry.Add(modelProtocolHealthKeep)) {
			delete(r.health, key)
		}
	}
	for key, pin := range r.sessions {
		if !now.Before(pin.expiresAt) {
			delete(r.sessions, key)
		}
	}
	for len(r.health) > modelProtocolHealthMax {
		var oldestKey modelProtocolHealthKey
		var oldest time.Time
		for key, state := range r.health {
			if oldest.IsZero() || state.nextRetry.Before(oldest) {
				oldest, oldestKey = state.nextRetry, key
			}
		}
		delete(r.health, oldestKey)
	}
	for len(r.preferences) > modelProtocolPreferenceMax {
		var oldestKey modelProtocolPreferenceKey
		var oldest time.Time
		for key, pref := range r.preferences {
			if oldest.IsZero() || pref.updatedAt.Before(oldest) {
				oldest, oldestKey = pref.updatedAt, key
			}
		}
		delete(r.preferences, oldestKey)
	}
	for len(r.sessions) > modelProtocolSessionMax {
		var oldestKey modelProtocolSessionKey
		var oldest time.Time
		for key, pin := range r.sessions {
			if oldest.IsZero() || pin.expiresAt.Before(oldest) {
				oldest, oldestKey = pin.expiresAt, key
			}
		}
		delete(r.sessions, oldestKey)
	}
}

type persistedModelProtocolState struct {
	Version     int                           `json:"version"`
	Preferences []persistedProtocolPreference `json:"preferences,omitempty"`
	Health      []persistedProtocolHealth     `json:"health,omitempty"`
}

type persistedProtocolPreference struct {
	ProviderID     string `json:"providerId"`
	Model          string `json:"model"`
	ClientProtocol string `json:"clientProtocol"`
	Capability     string `json:"capability"`
	Protocol       string `json:"protocol"`
	ConfigRevision string `json:"configRevision,omitempty"`
	UpdatedAt      string `json:"updatedAt"`
}

type persistedProtocolHealth struct {
	ProviderID       string `json:"providerId"`
	Model            string `json:"model"`
	ClientProtocol   string `json:"clientProtocol"`
	UpstreamProtocol string `json:"upstreamProtocol"`
	Capability       string `json:"capability"`
	ConfigRevision   string `json:"configRevision,omitempty"`
	FailureClass     string `json:"failureClass,omitempty"`
	FailureStreak    int    `json:"failureStreak,omitempty"`
	NextRetry        string `json:"nextRetry"`
}

// persist 只在偏好或失败状态发生变化时调用，写入 settings 的一小块 JSON；
// 不把成功请求逐条落库，避免请求热路径变成数据库压力。
func (r *modelProtocolRegistry) persist() {
	if r == nil || r.store == nil {
		return
	}
	r.persistMu.Lock()
	defer r.persistMu.Unlock()
	r.mu.Lock()
	state := persistedModelProtocolState{Version: modelProtocolStateVersion}
	for key, pref := range r.preferences {
		state.Preferences = append(state.Preferences, persistedProtocolPreference{
			ProviderID: key.providerID, Model: key.model, ClientProtocol: string(key.client),
			Capability: string(key.capability), Protocol: string(pref.protocol),
			ConfigRevision: pref.configRevision, UpdatedAt: pref.updatedAt.UTC().Format(time.RFC3339),
		})
	}
	for key, item := range r.health {
		state.Health = append(state.Health, persistedProtocolHealth{
			ProviderID: key.providerID, Model: key.model, ClientProtocol: string(key.client),
			UpstreamProtocol: string(key.upstream), Capability: string(key.capability),
			ConfigRevision: item.configRevision, FailureClass: string(item.failureClass),
			FailureStreak: item.failureStreak, NextRetry: item.nextRetry.UTC().Format(time.RFC3339),
		})
	}
	r.mu.Unlock()
	sort.Slice(state.Preferences, func(i, j int) bool {
		if state.Preferences[i].ProviderID != state.Preferences[j].ProviderID {
			return state.Preferences[i].ProviderID < state.Preferences[j].ProviderID
		}
		if state.Preferences[i].Model != state.Preferences[j].Model {
			return state.Preferences[i].Model < state.Preferences[j].Model
		}
		if state.Preferences[i].ClientProtocol != state.Preferences[j].ClientProtocol {
			return state.Preferences[i].ClientProtocol < state.Preferences[j].ClientProtocol
		}
		return state.Preferences[i].Capability < state.Preferences[j].Capability
	})
	sort.Slice(state.Health, func(i, j int) bool {
		if state.Health[i].ProviderID != state.Health[j].ProviderID {
			return state.Health[i].ProviderID < state.Health[j].ProviderID
		}
		if state.Health[i].Model != state.Health[j].Model {
			return state.Health[i].Model < state.Health[j].Model
		}
		if state.Health[i].ClientProtocol != state.Health[j].ClientProtocol {
			return state.Health[i].ClientProtocol < state.Health[j].ClientProtocol
		}
		if state.Health[i].UpstreamProtocol != state.Health[j].UpstreamProtocol {
			return state.Health[i].UpstreamProtocol < state.Health[j].UpstreamProtocol
		}
		return state.Health[i].Capability < state.Health[j].Capability
	})
	raw, err := json.Marshal(state)
	if err != nil {
		slog.Warn("model protocol state could not be encoded", "error", err)
		return
	}
	if err := r.store.SetSetting(modelProtocolStateSettingKey, string(raw)); err != nil {
		slog.Warn("model protocol state could not be saved", "error", err)
	}
}

// providerProtocolConfigRevision 把会影响协议可用性的配置做成短 hash。
// 不包含密钥内容；BaseURL、协议能力、脚本和端点变化后，旧记忆自动失效。
func providerProtocolConfigRevision(provider domain.Provider) string {
	modelBindings := make([]map[string]string, 0, len(provider.Models))
	for _, model := range provider.Models {
		if strings.TrimSpace(string(model.NativeProtocol)) == "" {
			continue
		}
		modelBindings = append(modelBindings, map[string]string{
			"id":             strings.TrimSpace(model.ID),
			"nativeProtocol": strings.TrimSpace(string(model.NativeProtocol)),
		})
	}
	payload := struct {
		BaseURL           string              `json:"baseUrl"`
		Protocol          domain.Protocol     `json:"protocol"`
		AuthType          string              `json:"authType"`
		AuthHeader        string              `json:"authHeader"`
		ProtocolSupport   []string            `json:"protocolSupport"`
		ProtocolEndpoints map[string]string   `json:"protocolEndpoints"`
		Script            any                 `json:"script,omitempty"`
		ModelBindings     []map[string]string `json:"modelBindings,omitempty"`
	}{
		BaseURL: provider.BaseURL, Protocol: provider.Protocol, AuthHeader: provider.AuthHeader,
		AuthType:        provider.AuthType,
		ProtocolSupport: provider.ProtocolSupport, ProtocolEndpoints: provider.ProtocolEndpoints,
		Script: provider.ProviderScript, ModelBindings: modelBindings,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:12])
}

// classifyProtocolAttemptResult 只把会导致换协议有意义的错误归为 switchable。
// 400 必须带有明确的模型/端点/schema/响应形状证据，不能把所有参数错误都当成协议错误。
func classifyProtocolAttemptResult(status int, body []byte, err error) protocolFailureClass {
	if err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return protocolFailureNone
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return protocolFailureAuth
	}
	if status == http.StatusTooManyRequests {
		return protocolFailureRateLimit
	}
	if status == http.StatusNotFound || status == http.StatusMethodNotAllowed {
		return protocolFailureEndpoint
	}
	if status == 0 || status >= http.StatusInternalServerError {
		return protocolFailureTransient
	}
	text := strings.ToLower(string(body) + " " + errText(err))
	if status == http.StatusBadRequest || status == http.StatusUnprocessableEntity {
		// 不同兼容上游对同一协议形状问题给出的 param 位置不同：
		// Command Code 对 tools、Responses 一些中转对 text.format 都报 400。
		// 先认这些明确的结构字段，避免 "unsupported" 宽词把它们盖成模型不支持。
		if containsAny(text,
			"param: tools", `"param":"tools"`, `"param": "tools"`,
			"param: text.format", `"param":"text.format"`, `"param": "text.format"`,
		) {
			return protocolFailureSchema
		}
		switch {
		case containsAny(text, "not supported", "unsupported", "unknown model", "model not found", "no such model", "must be called via", "native protocol routing", "use the native", "endpoint only", "invalid model"):
			return protocolFailureModel
		case containsAny(text, "schema", "functiondeclarations", "function_call", "tool_choice", "tool call", "invalid json", "malformed json"):
			return protocolFailureSchema
		case containsAny(text, "chat/completions", "responses", "generatecontent", "anthropic", "protocol", "content-type", "content type"):
			return protocolFailureSchema
		default:
			return protocolFailureNone
		}
	}
	if status >= http.StatusOK && status < http.StatusMultipleChoices && err != nil {
		if containsAny(text, "cannot be parsed", "could not be parsed", "invalid json", "malformed", "unexpected content", "no candidates", "empty response", "invalid response") {
			return protocolFailureMalformed
		}
	}
	return protocolFailureNone
}

// containsAny 检查文本中是否出现任意一个关键词。
func containsAny(text string, needles ...string) bool {
	for _, needle := range needles {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}

// forcedUpstreamProtocolKey 用于协议健康回退时明确指定本次尝试的上游协议。
// 它优先于模型家族默认规则，但只由协议候选计划注入。
type forcedUpstreamProtocolKey struct{}

func withForcedUpstreamProtocol(ctx context.Context, protocol domain.Protocol) context.Context {
	if protocol == "" {
		return ctx
	}
	return context.WithValue(ctx, forcedUpstreamProtocolKey{}, protocol)
}

func forcedUpstreamProtocolFrom(ctx context.Context) domain.Protocol {
	if ctx == nil {
		return ""
	}
	protocol, _ := ctx.Value(forcedUpstreamProtocolKey{}).(domain.Protocol)
	return protocol
}
