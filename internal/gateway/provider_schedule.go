package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

// Scheduling modes a key can choose. An empty mode is today's behavior, so a
// key that was never touched keeps exactly the routing it has now.
const (
	scheduleModeOrder         = "order"
	scheduleModeRotate        = "rotate"
	scheduleModeLeastUsed     = "least_used"
	scheduleModeQuota         = "quota"
	scheduleModeSpread        = "spread"
	scheduleModeProviderIndex = "provider_index"
)

// ScheduleModes are the values the console may set ("" is accepted and means
// the same as "order").
var ScheduleModes = []string{"", scheduleModeOrder, scheduleModeRotate, scheduleModeLeastUsed, scheduleModeQuota, scheduleModeSpread, scheduleModeProviderIndex}

func normalizeScheduleMode(mode string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(mode))
	switch trimmed {
	case "", scheduleModeOrder, scheduleModeRotate, scheduleModeLeastUsed, scheduleModeQuota, scheduleModeSpread, scheduleModeProviderIndex:
		return trimmed, nil
	default:
		return "", fmt.Errorf("unknown schedule mode %q (expected order, rotate, least_used, quota, spread or provider_index)", mode)
	}
}

// isScheduleModeSpread reports whether the mode balances separate conversations
// across accounts instead of picking by account-level load.
func isScheduleModeSpread(mode string) bool {
	return strings.EqualFold(strings.TrimSpace(mode), scheduleModeSpread)
}

// isScheduleModeProviderIndex reserves p1/p2/... for direct chain-row
// selection. In this mode a request naming pN is bound to exactly that row;
// the normal scheduler is not allowed to move it to another row.
func isScheduleModeProviderIndex(mode string) bool {
	return strings.EqualFold(strings.TrimSpace(mode), scheduleModeProviderIndex)
}

// sessionPinTTL is how long a conversation keeps its account under mode. The
// spread mode holds on longer, because it is the only thing that assigns a
// conversation an account of its own.
func (s *Server) sessionPinTTL(mode string) time.Duration {
	if isScheduleModeSpread(mode) {
		return spreadSessionAffinityTTL
	}
	return sessionAffinityTTL
}

// scheduleInput is what the scheduler decides from. It is deliberately a plain
// value: the ordering is a pure function of it plus the server's runtime
// trackers, which is what makes it testable without any HTTP traffic.
type scheduleInput struct {
	chain  []string
	active string
	mode   string
	keyID  string
	// advance moves the round-robin cursor. Only the request that is about to
	// be sent may do that: the pre-flight attribution (decisionForAPIKey) asks
	// the same question one step earlier and must not consume a step, or every
	// request would skip an account.
	advance bool
}

// failoverAttemptOrder is the order one request tries the chain's providers in.
//
// The chain order is the administrator's priority ranking and ActiveProviderID
// is where this key's last request left off. "order" rotates the chain so the
// active provider comes first: a key that already moved to a backup stops
// re-burning the preferred provider on every request, while still trying the
// providers before it once the backup fails — the loop used to stop at the end
// of the chain, so a key parked on a dead backup could not reach a recovered
// primary until the background probe switched it back up to two minutes later.
// The other modes spread the traffic instead (see the mode constants).
//
// Providers currently tracked as unavailable go last in every mode: the mark
// comes from a real failure or a probe that can be wrong, and a cooled-down
// provider is sometimes the only one that can serve the requested model.
func (s *Server) failoverAttemptOrder(input scheduleInput) []string {
	chain := input.chain
	if len(chain) == 0 {
		return nil
	}
	var ordered []string
	switch strings.ToLower(strings.TrimSpace(input.mode)) {
	case scheduleModeRotate:
		ordered = s.rotateChain(chain, input.keyID, input.advance)
	case scheduleModeLeastUsed:
		ordered = s.leastUsedChain(chain)
	case scheduleModeQuota:
		ordered = s.quotaHeadroomChain(chain)
	case scheduleModeSpread:
		ordered = s.spreadChain(chain)
	case scheduleModeProviderIndex:
		ordered = append([]string(nil), chain...)
	default:
		ordered = rotateChainAt(chain, input.active)
	}
	// Credit preference, after the mode has decided the shape: the mode is the
	// administrator's ranking, this only decides who among equals is asked first
	// (drain the soonest-expiring, hold back the nearly-empty). Off by default —
	// see workbuddy_credit_route.go.
	ordered = s.applyWorkBuddyCreditOrder(ordered)
	return s.healthyFirst(ordered)
}

// rotateChainAt returns chain with activeProviderID moved to the front, keeping
// the relative order of everything else. An empty or unknown active id leaves
// the chain as the administrator wrote it.
func rotateChainAt(chain []string, activeProviderID string) []string {
	index := apiKeyEffectiveProviderIndex(strings.TrimSpace(activeProviderID), chain)
	if index <= 0 || index >= len(chain) {
		return append([]string(nil), chain...)
	}
	return rotateChainFrom(chain, index)
}

func rotateChainFrom(chain []string, index int) []string {
	if index <= 0 || index >= len(chain) {
		return append([]string(nil), chain...)
	}
	rotated := make([]string, 0, len(chain))
	rotated = append(rotated, chain[index:]...)
	return append(rotated, chain[:index]...)
}

// rotateCounters remember where each key is in its round-robin. In-memory on
// purpose: a restart starting the walk over again is not a correctness problem,
// and persisting a counter on every request would put a write on the hot path.
type rotateCounters struct {
	mu      sync.Mutex
	indices map[string]uint64
}

func (s *Server) rotateChain(chain []string, keyID string, advance bool) []string {
	if len(chain) < 2 {
		return append([]string(nil), chain...)
	}
	if s.rotate == nil {
		return append([]string(nil), chain...)
	}
	s.rotate.mu.Lock()
	if s.rotate.indices == nil {
		s.rotate.indices = map[string]uint64{}
	}
	index := s.rotate.indices[keyID] % uint64(len(chain))
	if advance {
		s.rotate.indices[keyID] = index + 1
	}
	s.rotate.mu.Unlock()
	return rotateChainFrom(chain, int(index))
}

// leastUsedChain puts the account carrying the least work first. Requests in
// flight outrank the recent window: they are the live signal, and the window is
// what keeps a just-freed account from being hammered again immediately. A
// provider that has served nothing scores zero on both, so a freshly added
// account gets used at once rather than punished for being new.
func (s *Server) leastUsedChain(chain []string) []string {
	ordered := append([]string(nil), chain...)
	type load struct {
		inflight int
		work     int64
	}
	loads := make(map[string]load, len(ordered))
	for _, providerID := range ordered {
		// A grouped row's lane lives under its account, so in-flight is read
		// through the provider itself; the recent window stays per row.
		provider := domain.Provider{ID: providerID}
		if stored, err := s.router.ProviderByID(providerID); err == nil {
			provider = stored
		}
		loads[providerID] = load{inflight: s.providerInFlight(provider), work: s.providerWorkload(providerID)}
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		left, right := loads[ordered[i]], loads[ordered[j]]
		if left.inflight != right.inflight {
			return left.inflight < right.inflight
		}
		return left.work < right.work
	})
	return ordered
}

// spreadChain puts the account holding the fewest live conversations first, so
// separate conversations land on separate accounts instead of all starting on
// the preferred one. Once a conversation has answered a turn its session pin
// keeps it there (applySessionPin runs after this ordering), so the balance is
// per conversation, not per request. Ties fall back to the live load signals
// least_used uses, and finally to the administrator's chain order.
//
// Only conversations are counted, not accounts: the point of the mode is "one
// account per conversation", which rotate cannot promise because its cursor
// advances per request.
func (s *Server) spreadChain(chain []string) []string {
	ordered := append([]string(nil), chain...)
	type slot struct {
		sessions int
		inflight int
		work     int64
	}
	held := s.sessionPins.countsByProvider()
	slots := make(map[string]slot, len(ordered))
	for _, providerID := range ordered {
		provider := domain.Provider{ID: providerID}
		if stored, err := s.router.ProviderByID(providerID); err == nil {
			provider = stored
		}
		slots[providerID] = slot{sessions: held[providerID], inflight: s.providerInFlight(provider), work: s.providerWorkload(providerID)}
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		left, right := slots[ordered[i]], slots[ordered[j]]
		if left.sessions != right.sessions {
			return left.sessions < right.sessions
		}
		if left.inflight != right.inflight {
			return left.inflight < right.inflight
		}
		return left.work < right.work
	})
	return ordered
}

// quotaHeadroomChain prefers the subscription with the most quota left. Only
// accounts whose quota panel has been read recently have a number: everything
// else sits in the middle (0.5), so a mixed pool of subscription and API-key
// accounts still works and an unread quota never looks empty.
func (s *Server) quotaHeadroomChain(chain []string) []string {
	ordered := append([]string(nil), chain...)
	headroom := make(map[string]float64, len(ordered))
	for _, providerID := range ordered {
		score, ok := s.providerQuotaHeadroom(providerID)
		if !ok {
			score = 0.5
		}
		headroom[providerID] = score
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		return headroom[ordered[i]] > headroom[ordered[j]]
	})
	return ordered
}

// healthyFirst keeps the incoming order inside each group and moves providers
// currently marked unavailable to the end. They are still tried, just last.
func (s *Server) healthyFirst(chain []string) []string {
	if len(chain) < 2 {
		return chain
	}
	healthy := make([]string, 0, len(chain))
	unavailable := make([]string, 0, len(chain))
	now := time.Now()
	for _, providerID := range chain {
		if st, down := s.providerUnavailableSnapshot(providerID); down && (st.nextRetry.IsZero() || now.Before(st.nextRetry)) {
			unavailable = append(unavailable, providerID)
			continue
		}
		healthy = append(healthy, providerID)
	}
	return append(healthy, unavailable...)
}

// nativeProtocolForProvider 返回这台上游可以直通客户端协议时该用的协议。
//
// 只认实测结论（ProtocolSupport），不靠猜：某条路径探到过（非 404）才会进
// 这个清单。声明协议已经一致时返回 false——那种情况本来就该直通，不需要
// 覆盖。当前只对 api_key 型上游启用：订阅 OAuth、对端网关、专有客户端的
// “多协议”不是同一条 baseUrl 派生多条路径的形态。
func nativeProtocolForProvider(provider domain.Provider, clientProtocol domain.Protocol) (domain.Protocol, bool) {
	return nativeProtocolForProviderForModel(provider, clientProtocol, "")
}

// nativeProtocolForProviderForModel 在 nativeProtocolForProvider 基础上结合目标模型
// 判定是否适合直通，避免仅推荐 Chat Completions 的模型走 OpenCode Go 的 /responses 转接层。
func nativeProtocolForProviderForModel(provider domain.Provider, clientProtocol domain.Protocol, model string) (domain.Protocol, bool) {
	if clientProtocol == "" {
		return "", false
	}
	// 对端网关同样适用：上游把多协议能力透传下来后，下游也应该优先按客户端
	// 协议把请求送进父网关，由父网关挑它自己那台同协议的真实上游。
	if provider.AuthType != domain.AuthTypeAPIKey && provider.AuthType != domain.AuthTypePeer {
		return "", false
	}
	// 某个型号已经声明了原生协议（例如 Gemini 型号走 Gemini、GPT 型号走 Responses）
	// 时，不能用客户端协议直通绕过它；否则会把 Gemini 请求发到 /responses，反过来
	// 让客户端或自定义 Provider 再补一层转换。
	if required := modelRequiredProtocol(provider, model); required != "" {
		if required != clientProtocol || provider.Protocol == clientProtocol {
			return "", false
		}
		return clientProtocol, true
	}
	if provider.Protocol == clientProtocol {
		return "", false
	}
	if providerSupportsProtocolForModel(provider, clientProtocol, model) {
		return clientProtocol, true
	}
	return "", false
}

// providerSupportsProtocol 报告这台上游能否按 protocol 直通：声明协议一致，
// 或者实测支持清单里包含它。
func providerSupportsProtocol(provider domain.Provider, protocol domain.Protocol) bool {
	return providerSupportsProtocolForModel(provider, protocol, "")
}

// modelRequiredProtocol 汇总各上游对个别型号的协议硬约束：目录只声明了一种
// 线协议、发到别的路径会被上游 400 的型号（OpenCode Go 的 SubQ、Command Code
// 的 Claude 型号）统一从这里返回，调用方据此改写本次请求的上游协议。
func modelRequiredProtocol(provider domain.Provider, model string) domain.Protocol {
	// 模型级注册是最高优先级：即使模型名不是 gemini-*，或 Provider 默认协议
	// 是 Responses/Chat，也必须按注册的原生接口发送。
	if explicit, ok := explicitModelNativeProtocol(provider, model); ok {
		return explicit
	}
	if required := openCodeGoModelProtocol(provider, model); required != "" {
		return required
	}
	if required := commandCodeModelProtocol(provider, model); required != "" {
		return required
	}
	return preferredNativeModelProtocol(provider, model)
}

// providerDeclaresProtocol 判断 Provider 是否明确声明支持某条协议。
// 这里只读取 Provider 自身与探测清单，不反向调用 modelRequiredProtocol，避免递归。
func providerDeclaresProtocol(provider domain.Provider, protocol domain.Protocol) bool {
	if strings.TrimSpace(string(provider.Protocol)) == string(protocol) {
		return true
	}
	for _, supported := range provider.ProtocolSupport {
		if strings.TrimSpace(supported) == string(protocol) {
			return true
		}
	}
	if _, ok := provider.ProtocolEndpoints[string(protocol)]; ok {
		return true
	}
	return false
}

// modelKeyLastSegment 取模型名最后一段并小写，兼容 google/gemini-*、models/gemini-*。
func modelKeyLastSegment(model string) string {
	key := strings.ToLower(strings.TrimSpace(model))
	key = strings.TrimPrefix(key, "models/")
	if index := strings.LastIndex(key, "/"); index >= 0 {
		key = key[index+1:]
	}
	return key
}

// isGeminiFamilyModel 判断模型是否属于 Gemini 家族。
func isGeminiFamilyModel(model string) bool {
	key := modelKeyLastSegment(model)
	return key == "gemini" || strings.HasPrefix(key, "gemini-") ||
		strings.HasPrefix(key, "gemini_") || strings.HasPrefix(key, "gemini.")
}

// isOpenAIResponsesFamilyModel 判断模型是否属于 GPT / o 系列 Responses 家族。
func isOpenAIResponsesFamilyModel(model string) bool {
	key := modelKeyLastSegment(model)
	if key == "" {
		return false
	}
	if key == "gpt" || strings.HasPrefix(key, "gpt-") || strings.HasPrefix(key, "gpt_") || strings.HasPrefix(key, "gpt.") {
		return true
	}
	if strings.Contains(key, ".gpt-") || strings.Contains(key, ".gpt_") || strings.Contains(key, ".gpt.") {
		return true
	}
	for _, prefix := range []string{"o1", "o3", "o4"} {
		if key == prefix || strings.HasPrefix(key, prefix+"-") || strings.HasPrefix(key, prefix+"_") {
			return true
		}
	}
	return false
}

// preferredNativeModelProtocol 在 Provider 明确支持对应原生协议时，为 Gemini 与
// GPT/o 系列型号选择其原生协议。未声明支持时返回空值，继续沿用原有调度逻辑。
func preferredNativeModelProtocol(provider domain.Provider, model string) domain.Protocol {
	if provider.AuthType != "" && provider.AuthType != domain.AuthTypeAPIKey && provider.AuthType != domain.AuthTypePeer {
		return ""
	}
	if strings.TrimSpace(model) == "" {
		model = provider.DefaultModel
	}
	if isGeminiFamilyModel(model) && providerDeclaresProtocol(provider, domain.ProtocolGemini) {
		return domain.ProtocolGemini
	}
	if isOpenAIResponsesFamilyModel(model) && providerDeclaresProtocol(provider, domain.ProtocolOpenAIResponses) {
		return domain.ProtocolOpenAIResponses
	}
	return ""
}

// providerSupportsProtocolForModel 按具体模型判断能否直通指定协议。除了少数由模型
// 目录强制指定协议的型号（见 modelRequiredProtocol），其余都以上游实测支持清单为准：
// OpenCode Go 的 deepseek 等模型同样接受原生 /responses（实测返回完整 Responses 形状
// 与缓存明细），不再因为模型名落到 Chat 转换层。
func providerSupportsProtocolForModel(provider domain.Provider, protocol domain.Protocol, model string) bool {
	if required := modelRequiredProtocol(provider, model); required != "" {
		return protocol == "" || protocol == required
	}
	if protocol == "" || provider.Protocol == protocol {
		return true
	}
	for _, supported := range provider.ProtocolSupport {
		if domain.Protocol(strings.TrimSpace(supported)) == protocol {
			return true
		}
	}
	return false
}

// decisionForUpstreamProtocol 把本次路由决定改写成指定上游协议；客户端协议
// 与目标协议一致时直通，否则转换。
func decisionForUpstreamProtocol(decision domain.RouteDecision, clientProtocol, upstreamProtocol domain.Protocol) domain.RouteDecision {
	decision.InputProtocol = upstreamProtocol
	decision.Action = "convert"
	if upstreamProtocol == clientProtocol {
		decision.Action = "pass_through"
	}
	decision.ConversionLabel = conversionLabel(clientProtocol, upstreamProtocol)
	return decision
}

// routeDecisionForModel 按模型的独立协议修正本次调度决定；不修改存储中的 Provider。
func routeDecisionForModel(decision domain.RouteDecision, provider domain.Provider, clientProtocol domain.Protocol, model string) domain.RouteDecision {
	if required := modelRequiredProtocol(provider, model); required != "" {
		return decisionForUpstreamProtocol(decision, clientProtocol, required)
	}
	return decision
}

// handleSetProviderResponsesToolSchema is the admin-only provider capability
// switch for the Responses tool-schema repair (POST /__providers/{id}/responses-tool-schema).
func (s *Server) handleSetProviderResponsesToolSchema(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	var payload struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.Enabled == nil {
		writeOpenAIError(w, http.StatusBadRequest, `body must be {"enabled": true|false}`)
		return
	}
	updated, err := s.router.SetProviderResponsesToolSchemaPatch(r.PathValue("id"), *payload.Enabled)
	if err != nil {
		writeOpenAIError(w, http.StatusNotFound, err.Error())
		return
	}
	if err := s.saveState(); err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "failed to save configuration: "+err.Error())
		return
	}
	if *payload.Enabled {
		s.logs.AddApp("info", "provider responses tool schema patch enabled", updated.ID)
	} else {
		s.logs.AddApp("info", "provider responses tool schema patch disabled", updated.ID)
	}
	writeJSON(w, http.StatusOK, redactProviderForClient(updated))
}

// handleSetProviderFirstPacketTimeout is the admin-only per-provider knob for
// how long one attempt may wait for the upstream's response headers before the
// chain moves on. It is a dedicated endpoint like /rtk and /checkin/auto
// because the provider PATCH is partial and an int cannot tell "not sent" from
// "cleared".
func (s *Server) handleSetProviderFirstPacketTimeout(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	var payload struct {
		Seconds *int `json:"seconds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.Seconds == nil {
		writeOpenAIError(w, http.StatusBadRequest, `body must be {"seconds": N}`)
		return
	}
	updated, err := s.router.SetProviderFirstPacketTimeout(r.PathValue("id"), *payload.Seconds)
	if err != nil {
		writeOpenAIError(w, http.StatusNotFound, err.Error())
		return
	}
	if err := s.saveState(); err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "failed to save configuration: "+err.Error())
		return
	}
	if s.logs != nil {
		if updated.FirstPacketTimeoutSec == 0 {
			s.logs.AddApp("info", "provider first-packet timeout cleared", updated.ID)
		} else {
			s.logs.AddApp("info", "provider first-packet timeout set", updated.ID+": "+strconv.Itoa(updated.FirstPacketTimeoutSec)+"s")
		}
	}
	writeJSON(w, http.StatusOK, redactProviderForClient(updated))
}
