package gateway

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	geminiShadowDefaultMaxSessions = 200
	geminiShadowDefaultMaxCalls    = 2048
	geminiShadowDefaultTTL         = 6 * time.Hour
)

// geminiShadowScope 是 Gemini 历史签名的隔离范围。
// 同一个 call_id 在不同 provider 或不同 Codex session 中不能互相复用。
type geminiShadowScope struct {
	ProviderID string
	SessionID  string
}

// geminiShadowCall 是 CC Switch 风格 Gemini shadow 的一条工具调用记录。
// 它保存下一轮重建 functionCall/functionResponse 所需的最小元数据。
type geminiShadowCall struct {
	CallID    string
	Name      string
	Arguments string
	Signature string
	UpdatedAt time.Time
}

type geminiShadowSession struct {
	Calls        map[string]geminiShadowCall
	Order        []string
	Rebased      map[string]struct{}
	RebasedOrder []string
	Updated      time.Time
}

// geminiShadowStore 保存近期 Gemini 工具调用签名，按 provider/session 隔离。
// 与旧的全局 call_id map 不同，它不会把一个会话的签名泄漏到另一个会话。
type geminiShadowStore struct {
	Mu                 sync.Mutex
	Sessions           map[geminiShadowScope]*geminiShadowSession
	SessionOrder       []geminiShadowScope
	MaxSessions        int
	MaxCallsPerSession int
	TTL                time.Duration
	Now                func() time.Time
}

var geminiShadows = newGeminiShadowStore()

// validGeminiShadowScope 要求 provider 和 session 都存在。
// 没有会话标识的请求不能退化成 provider 级共享表，否则会把不同对话的
// call id/签名混在一起；这类请求继续走无状态转换与旧兼容兜底。
func validGeminiShadowScope(scope geminiShadowScope) bool {
	return strings.TrimSpace(scope.ProviderID) != "" && strings.TrimSpace(scope.SessionID) != ""
}

// newGeminiShadowStore 创建有界、可测试的 Gemini shadow 存储。
func newGeminiShadowStore() *geminiShadowStore {
	return &geminiShadowStore{
		Sessions:           map[geminiShadowScope]*geminiShadowSession{},
		MaxSessions:        geminiShadowDefaultMaxSessions,
		MaxCallsPerSession: geminiShadowDefaultMaxCalls,
		TTL:                geminiShadowDefaultTTL,
		Now:                time.Now,
	}
}

// geminiShadowScopeForRequest 从请求头和 Responses 元数据取会话标识。
func geminiShadowScopeForRequest(r *http.Request, req map[string]any, providerID string) geminiShadowScope {
	return geminiShadowScope{
		ProviderID: strings.TrimSpace(providerID),
		SessionID:  strings.TrimSpace(requestSessionID(r, req)),
	}
}

// nowTime 返回测试可控的当前时间。
func (s *geminiShadowStore) nowTime() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// pruneLocked 清理过期 session，并保持 session LRU 不超过上限。
func (s *geminiShadowStore) pruneLocked(now time.Time) {
	for scope, session := range s.Sessions {
		if now.Sub(session.Updated) > s.TTL {
			delete(s.Sessions, scope)
		}
	}
	if s.MaxSessions <= 0 {
		return
	}
	for len(s.Sessions) > s.MaxSessions && len(s.SessionOrder) > 0 {
		scope := s.SessionOrder[0]
		s.SessionOrder = s.SessionOrder[1:]
		delete(s.Sessions, scope)
	}
}

// touchSessionLocked 取或创建 session，并刷新 session LRU。
func (s *geminiShadowStore) touchSessionLocked(scope geminiShadowScope, now time.Time) *geminiShadowSession {
	session := s.Sessions[scope]
	if session == nil {
		session = &geminiShadowSession{
			Calls:   map[string]geminiShadowCall{},
			Rebased: map[string]struct{}{},
			Updated: now,
		}
		s.Sessions[scope] = session
	}
	session.Updated = now
	for index, current := range s.SessionOrder {
		if current == scope {
			s.SessionOrder = append(s.SessionOrder[:index], s.SessionOrder[index+1:]...)
			break
		}
	}
	s.SessionOrder = append(s.SessionOrder, scope)
	return session
}

// recordRebase 记录一个会话里由旧签名后端签发的 call id。后续请求只把这些
// 历史调用改写为“已完成”的文本底线，新产生的调用仍保持结构化并正常回放签名。
// 这与 Provider 侧每次把全部历史持久展平不同，不会让新工具轮次持续退化。
func (s *geminiShadowStore) recordRebase(scope geminiShadowScope, callIDs []string) int {
	if !validGeminiShadowScope(scope) {
		return 0
	}
	now := s.nowTime()
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.pruneLocked(now)
	session := s.touchSessionLocked(scope, now)
	added := 0
	for _, raw := range callIDs {
		callID := strings.TrimSpace(raw)
		if callID == "" {
			continue
		}
		if _, exists := session.Rebased[callID]; exists {
			continue
		}
		session.Rebased[callID] = struct{}{}
		session.RebasedOrder = append(session.RebasedOrder, callID)
		added++
	}
	if s.MaxCallsPerSession > 0 {
		for len(session.RebasedOrder) > s.MaxCallsPerSession {
			oldest := session.RebasedOrder[0]
			session.RebasedOrder = session.RebasedOrder[1:]
			delete(session.Rebased, oldest)
		}
	}
	return added
}

// rebaseIDs 复制当前会话需要文本化的旧调用 id，避免在遍历请求时长时间持锁。
func (s *geminiShadowStore) rebaseIDs(scope geminiShadowScope) map[string]struct{} {
	if !validGeminiShadowScope(scope) {
		return nil
	}
	now := s.nowTime()
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.pruneLocked(now)
	session := s.Sessions[scope]
	if session == nil || len(session.Rebased) == 0 {
		return nil
	}
	session.Updated = now
	out := make(map[string]struct{}, len(session.Rebased))
	for callID := range session.Rebased {
		out[callID] = struct{}{}
	}
	return out
}

// geminiRebasedCallText 把失效签名的历史 functionCall 保留为可读、不可再执行的记录。
func geminiRebasedCallText(call map[string]any) string {
	name := strings.TrimSpace(stringValue(call["name"]))
	callID := strings.TrimSpace(stringValue(call["id"]))
	args := responsesValueToText(call["args"])
	return fmt.Sprintf(
		"[历史工具调用，已执行完成，禁止再次执行] name=%s id=%s args=%s",
		name, callID, args,
	)
}

// geminiRebasedResponseText 把同一旧调用的结果保留为文本上下文，模型无需再运行它。
func geminiRebasedResponseText(response map[string]any) string {
	name := strings.TrimSpace(stringValue(response["name"]))
	callID := strings.TrimSpace(stringValue(response["id"]))
	result := responsesValueToText(response["response"])
	return fmt.Sprintf(
		"[历史工具结果，已返回，后续不要再次调用同一历史工具] name=%s id=%s result=%s",
		name, callID, result,
	)
}

// applyRebase 只改写已登记为旧签名后端的 functionCall/functionResponse。
// 其他工具调用继续以 Gemini 原生结构发送，因此恢复后的新轮次仍保留签名。
func (s *geminiShadowStore) applyRebase(scope geminiShadowScope, req map[string]any) int {
	rebaseIDs := s.rebaseIDs(scope)
	if len(rebaseIDs) == 0 || req == nil {
		return 0
	}
	contents, ok := req["contents"].([]any)
	if !ok || len(contents) == 0 {
		return 0
	}
	changed := 0
	for _, rawContent := range contents {
		content, ok := rawContent.(map[string]any)
		if !ok {
			continue
		}
		parts, ok := content["parts"].([]any)
		if !ok {
			continue
		}
		out := make([]any, 0, len(parts))
		contentChanged := false
		for _, rawPart := range parts {
			part, ok := rawPart.(map[string]any)
			if !ok {
				out = append(out, rawPart)
				continue
			}
			if call, ok := part["functionCall"].(map[string]any); ok {
				if _, stale := rebaseIDs[strings.TrimSpace(stringValue(call["id"]))]; stale {
					out = append(out, map[string]any{"text": geminiRebasedCallText(call)})
					changed++
					contentChanged = true
					continue
				}
			}
			if response, ok := part["functionResponse"].(map[string]any); ok {
				if _, stale := rebaseIDs[strings.TrimSpace(stringValue(response["id"]))]; stale {
					out = append(out, map[string]any{"text": geminiRebasedResponseText(response)})
					changed++
					contentChanged = true
					continue
				}
			}
			out = append(out, part)
		}
		if contentChanged {
			content["parts"] = out
		}
	}
	return changed
}

// geminiRequestFunctionCallIDs 收集当前 Gemini 请求里的全部真实 functionCall id。
func geminiRequestFunctionCallIDs(req map[string]any) []string {
	if req == nil {
		return nil
	}
	seen := make(map[string]struct{})
	out := make([]string, 0, 4)
	for _, rawContent := range asMapSlice(req["contents"]) {
		content, _ := rawContent.(map[string]any)
		for _, rawPart := range asMapSlice(content["parts"]) {
			part, _ := rawPart.(map[string]any)
			call, _ := part["functionCall"].(map[string]any)
			callID := strings.TrimSpace(stringValue(call["id"]))
			if callID == "" {
				continue
			}
			if _, exists := seen[callID]; exists {
				continue
			}
			seen[callID] = struct{}{}
			out = append(out, callID)
		}
	}
	return out
}

// recordCall 记录一条 Gemini 工具调用；空签名也可以先缓存，后续收到真实签名后覆盖。
func (s *geminiShadowStore) recordCall(scope geminiShadowScope, call geminiShadowCall) {
	call.CallID = strings.TrimSpace(call.CallID)
	call.Name = strings.TrimSpace(call.Name)
	call.Arguments = strings.TrimSpace(call.Arguments)
	call.Signature = strings.TrimSpace(call.Signature)
	if call.CallID == "" || !validGeminiShadowScope(scope) {
		return
	}
	now := call.UpdatedAt
	if now.IsZero() {
		now = s.nowTime()
	}
	call.UpdatedAt = now
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.pruneLocked(now)
	session := s.touchSessionLocked(scope, now)
	if old, ok := session.Calls[call.CallID]; ok {
		if call.Name == "" {
			call.Name = old.Name
		}
		if call.Arguments == "" {
			call.Arguments = old.Arguments
		}
		if call.Signature == "" {
			call.Signature = old.Signature
		}
	}
	session.Calls[call.CallID] = call
	for index, current := range session.Order {
		if current == call.CallID {
			session.Order = append(session.Order[:index], session.Order[index+1:]...)
			break
		}
	}
	session.Order = append(session.Order, call.CallID)
	if s.MaxCallsPerSession > 0 {
		for len(session.Order) > s.MaxCallsPerSession {
			oldest := session.Order[0]
			session.Order = session.Order[1:]
			delete(session.Calls, oldest)
		}
	}
	s.pruneLocked(now)
}

// lookupCall 读取 provider/session 范围内的工具调用。
func (s *geminiShadowStore) lookupCall(scope geminiShadowScope, callID string) (geminiShadowCall, bool) {
	callID = strings.TrimSpace(callID)
	if callID == "" || !validGeminiShadowScope(scope) {
		return geminiShadowCall{}, false
	}
	now := s.nowTime()
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.pruneLocked(now)
	session := s.Sessions[scope]
	if session == nil {
		return geminiShadowCall{}, false
	}
	call, ok := session.Calls[callID]
	if !ok {
		return geminiShadowCall{}, false
	}
	session.Updated = now
	return call, true
}

// lookupSignature 按 call_id/name 查找真实签名；工具名不一致时拒绝复用。
func (s *geminiShadowStore) lookupSignature(scope geminiShadowScope, callID, name string) string {
	call, ok := s.lookupCall(scope, callID)
	if !ok || strings.TrimSpace(call.Signature) == "" {
		return ""
	}
	if strings.TrimSpace(name) != "" && call.Name != "" && !strings.EqualFold(call.Name, strings.TrimSpace(name)) {
		return ""
	}
	return call.Signature
}

// lookupName 按 call_id 查找工具名，供只有 functionResponse 的历史补全使用。
func (s *geminiShadowStore) lookupName(scope geminiShadowScope, callID string) string {
	call, ok := s.lookupCall(scope, callID)
	if !ok {
		return ""
	}
	return call.Name
}

// isGeminiShadowCallType 判断 Responses 输入中的工具调用项。
func isGeminiShadowCallType(kind string) bool {
	switch strings.TrimSpace(kind) {
	case "function_call", "custom_tool_call", "tool_search_call":
		return true
	default:
		return false
	}
}

// isGeminiShadowOutputType 判断 Responses 输入中的工具结果项。
func isGeminiShadowOutputType(kind string) bool {
	switch strings.TrimSpace(kind) {
	case "function_call_output", "custom_tool_call_output", "tool_search_output":
		return true
	default:
		return false
	}
}

// geminiShadowFunctionCallItem 把缓存调用还原成 Responses function_call item。
func geminiShadowFunctionCallItem(call geminiShadowCall) map[string]any {
	return map[string]any{
		"type":      "function_call",
		"call_id":   call.CallID,
		"name":      call.Name,
		"arguments": call.Arguments,
		"status":    "completed",
	}
}

// enrichResponsesInput 从 shadow 补回缺失的 function_call item。
// Codex 的 previous_response_id 续跑有时只带 function_call_output；
// 没有对应的 function_call 时，Chat/Gemini 会把 tool_result 变成孤儿。
func (s *geminiShadowStore) enrichResponsesInput(scope geminiShadowScope, req map[string]any) int {
	if req == nil {
		return 0
	}
	input, ok := req["input"].([]any)
	if !ok || len(input) == 0 {
		return 0
	}
	existing := make(map[string]struct{})
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if item == nil || !isGeminiShadowCallType(stringValue(item["type"])) {
			continue
		}
		if callID := strings.TrimSpace(stringValue(item["call_id"])); callID != "" {
			existing[callID] = struct{}{}
		}
	}
	// 和 CC Switch 的 CodexChatHistoryStore 一样，先按本轮 output 顺序收集
	// 缺失调用，再整组插到本轮第一个对应 output 前。并行工具调用必须形成
	// 同一组 model.functionCall，不能变成 call1/output1/call2/output2。
	restoreGroup := make([]geminiShadowCall, 0, 2)
	restoreIDs := make(map[string]struct{})
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if item == nil || !isGeminiShadowOutputType(stringValue(item["type"])) {
			continue
		}
		callID := strings.TrimSpace(stringValue(item["call_id"]))
		if callID == "" {
			continue
		}
		if _, ok := existing[callID]; ok {
			continue
		}
		if _, ok := restoreIDs[callID]; ok {
			continue
		}
		if call, ok := s.lookupCall(scope, callID); ok && call.Name != "" {
			restoreIDs[callID] = struct{}{}
			restoreGroup = append(restoreGroup, call)
		}
	}
	if len(restoreGroup) == 0 {
		return 0
	}

	out := make([]any, 0, len(input)+len(restoreGroup))
	restoredGroup := false
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if item == nil {
			out = append(out, raw)
			continue
		}
		kind := stringValue(item["type"])
		callID := strings.TrimSpace(stringValue(item["call_id"]))
		if isGeminiShadowCallType(kind) && callID != "" {
			if call, ok := s.lookupCall(scope, callID); ok {
				if strings.TrimSpace(stringValue(item["name"])) == "" && call.Name != "" {
					item["name"] = call.Name
				}
				if strings.TrimSpace(stringValue(item["arguments"])) == "" && call.Arguments != "" {
					item["arguments"] = call.Arguments
				}
			}
			existing[callID] = struct{}{}
		}
		if !restoredGroup && isGeminiShadowOutputType(kind) {
			if _, ok := restoreIDs[callID]; ok {
				for _, call := range restoreGroup {
					out = append(out, geminiShadowFunctionCallItem(call))
					existing[call.CallID] = struct{}{}
				}
				restoredGroup = true
			}
		}
		out = append(out, item)
	}
	if restoredGroup {
		req["input"] = out
	}
	return len(restoreGroup)
}
