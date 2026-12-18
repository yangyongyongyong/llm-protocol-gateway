package gateway

import (
	"fmt"
	"net/http"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

// 对端透传的执行段。
//
// 这里刻意不重写"怎么连上游"：凭据、协议头、适配器、各种 OAuth 刷新、流式
// 转发、用量解析都在各协议既有的直通函数里，重写一遍等于把它们全部重新实现
// 一次，而且必然会漏掉某个 provider 的特殊处理（Claude 的 /messages 路径就是
// 一个：通用的 OpenAI 式拼接会把它打到 /chat/completions 上）。下游的价值恰恰
// 是"上游已经连好的那些"，所以这里只做三件事：选定 provider、把它交给那个
// 协议自己的直通函数、记一条日志。

// servePeerProtocol 在选定的 provider 上执行一次透传请求。
func (s *Server) servePeerProtocol(w http.ResponseWriter, r *http.Request, account peerAccount, decision domain.RouteDecision, model string, payload []byte) {
	s.servePeerProtocolWithLogModel(w, r, account, decision, model, model, payload)
}

// servePeerProtocolWithLogModel 支持在记录日志时保留“下游请求模型 -> 覆盖后模型”。
func (s *Server) servePeerProtocolWithLogModel(w http.ResponseWriter, r *http.Request, account peerAccount, decision domain.RouteDecision, model, logModel string, payload []byte) {
	provider, err := s.router.ProviderByID(decision.ProviderID)
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "granted provider is no longer available: "+err.Error())
		return
	}
	// 下游送来的 payload 协议可能不是这台 Provider 声明的那一种：上游实测
	// 支持它（selectPeerProvider 已确认）时，本次就按 payload 的协议直通。
	// 只改这一次尝试的副本，不落库、不影响其它请求。
	if decision.InputProtocol != "" {
		provider.Protocol = decision.InputProtocol
	}
	started := time.Now()
	r = r.Clone(r.Context())
	traceID := ensureGatewayTraceID(r.Header.Get(headerGatewayTraceID))
	r.Header.Set(headerGatewayTraceID, traceID)
	w.Header().Set(headerGatewayTraceID, traceID)
	// 下游的凭据不能以任何形式继续往上游走。Claude 直通在没有配置自己的 key
	// 时会回退到客户端的 Authorization，而这里那个头正是对端凭据——先摘掉，
	// 让"provider 自己的凭据"成为唯一可能的来源。
	r, timing := attachRequestTiming(r, started)
	timing.setTraceID(traceID)
	w = timing.attachTxCounter(w)
	r.Header.Del("Authorization")
	r.Header.Del("X-Api-Key")
	// 告下游"门后面是谁"：下游靠这个头在它自己的日志里记下 egress 对端。
	// 必须是本网关身份，而不是任何外部输入。
	w.Header().Set(peerIdentityHeader, s.GatewayID())

	var (
		status   int
		usage    TokenUsage
		recorded []byte
		callErr  error
	)
	// 对端直通不经过 executeProtocolFlowWithFailover，必须在这里单独挂预流心跳：
	// 上游长时间不回首包时，先向下游提交 SSE 并持续发 ": ping"，避免 Cloudflare
	// 或下游客户端把静默连接掐掉。快速请求仍在 10 秒宽限内走普通 HTTP 状态。
	var pre *preStreamHeartbeat
	if requestBodyIsStreaming(r, payload) {
		pre = newPreStreamHeartbeat(w, provider.Protocol)
		w = pre
	}
	defer func() {
		if pre == nil {
			return
		}
		if callErr != nil && pre.HeartbeatStarted() && !isClientCanceled(r, callErr) {
			pre.WriteError(callErr)
		}
		pre.Stop()
		if pre.HeartbeatStarted() {
			s.logs.AddApp("info", "peer pre-stream heartbeat used", fmt.Sprintf("gateway=%s elapsed=%s", account.gatewayIDValue(), time.Since(started).Round(time.Second)))
		}
	}()
	// 按 provider 的协议选直通函数。上游 payload 的协议在选 provider 时已经
	// 对齐过（见 selectPeerProvider），所以这里不存在"协议对不上"的分支。
	switch provider.Protocol {
	case domain.ProtocolClaude:
		status, usage, recorded, callErr = s.proxyClaudeMessages(w, r, provider, payload)
	case domain.ProtocolOpenAIResponses:
		status, usage, recorded, callErr = s.proxyOpenAIResponses(w, r, provider, model, payload, true)
	default:
		status, usage, recorded, callErr = s.proxyOpenAIChat(w, r, provider, model, payload, true)
	}
	if callErr != nil {
		// 直通函数自己已经写了响应体时不要重复写；它只在连不上上游时才返回
		// 一个尚未动过响应的错误。
		clientCanceled := isClientCanceled(r, callErr)
		if !clientCanceled {
			if committed := timing.recordCommittedStreamError(callErr); committed != 0 {
				s.recordPeerRequestLogWithFlow(r, started, account, provider, logModel, firstNonEmpty(decision.ConversionLabel, string(provider.Protocol)), committed, usage, payload, nil)
				return
			}
		}
		// 下游主动取消不是上游故障：记 499 并只保留摘要，否则日志/统计会把
		// 客户端关闭连接误报成 502，掩盖真正的上游失败。
		statusCode := upstreamErrorStatus(callErr)
		if clientCanceled {
			statusCode = statusClientClosedRequest
		}
		s.recordPeerRequestLogWithFlow(r, started, account, provider, logModel, firstNonEmpty(decision.ConversionLabel, string(provider.Protocol)), statusCode, usage, payload, []byte(callErr.Error()))
		if status == 0 && !clientCanceled {
			writeOpenAIError(w, statusCode, "upstream request failed: "+callErr.Error())
		}
		return
	}
	s.recordPeerRequestLogWithFlow(r, started, account, provider, logModel, firstNonEmpty(decision.ConversionLabel, string(provider.Protocol)), status, usage, payload, recorded)
	s.touchPeerSeen(account)
}

// servePeerConverted 在下游请求协议与强制覆盖 Provider 的协议不同时，走网关协议转换器转发。
func (s *Server) servePeerConverted(
	w http.ResponseWriter,
	r *http.Request,
	account peerAccount,
	provider domain.Provider,
	decision domain.RouteDecision,
	model string,
	logModel string,
	req map[string]any,
	clientProtocol domain.Protocol,
	payload []byte,
) {
	started := time.Now()
	r = r.Clone(r.Context())
	traceID := ensureGatewayTraceID(r.Header.Get(headerGatewayTraceID))
	r.Header.Set(headerGatewayTraceID, traceID)
	w.Header().Set(headerGatewayTraceID, traceID)
	r, timing := attachRequestTiming(r, started)
	timing.setTraceID(traceID)
	w = timing.attachTxCounter(w)
	r.Header.Del("Authorization")
	r.Header.Del("X-Api-Key")
	w.Header().Set(peerIdentityHeader, s.GatewayID())
	route := domain.Route{
		ProviderID:     provider.ID,
		OutputProtocol: clientProtocol,
		Enabled:        true,
	}
	status, usage, recorded, callErr := s.executeProtocolFlow(w, r, route, decision, model, req, clientProtocol, true)
	if callErr != nil {
		if !isClientCanceled(r, callErr) {
			if committed := timing.recordCommittedStreamError(callErr); committed != 0 {
				s.recordPeerRequestLogWithFlow(r, started, account, provider, logModel, firstNonEmpty(decision.ConversionLabel, string(provider.Protocol)), committed, usage, payload, nil)
				return
			}
		}
		clientCanceled := isClientCanceled(r, callErr)
		errStatus := upstreamErrorStatus(callErr)
		if clientCanceled {
			errStatus = statusClientClosedRequest
		}
		s.recordPeerRequestLogWithFlow(r, started, account, provider, logModel, firstNonEmpty(decision.ConversionLabel, string(provider.Protocol)), errStatus, usage, payload, []byte(callErr.Error()))
		if status == 0 && !clientCanceled {
			if clientProtocol == domain.ProtocolClaude {
				writeClaudeError(w, errStatus, "upstream request failed: "+callErr.Error())
			} else {
				writeOpenAIError(w, errStatus, "upstream request failed: "+callErr.Error())
			}
		}
		return
	}
	s.recordPeerRequestLogWithFlow(r, started, account, provider, logModel, firstNonEmpty(decision.ConversionLabel, string(provider.Protocol)), status, usage, payload, recorded)
	s.touchPeerSeen(account)
}

// recordPeerRequestLog 记一条对端请求。
//
// 正常成功的对端对话只留用量，不留正文：那一次对话是子网关的用户跟模型说的，
// 父网关不是它的服务对象。但只要本次失败（HTTP 非 2xx、或 200 SSE 里带错误帧），
// 就保留下游送来的完整请求体，供父网关定位协议兼容/历史回放问题；客户端主动
// 取消（499）例外，仍只留摘要。所有正文落库前都走同一套脱敏。
func (s *Server) recordPeerRequestLog(r *http.Request, started time.Time, account peerAccount, provider domain.Provider, model string, status int, usage TokenUsage, requestBody, responseBody []byte) {
	s.recordPeerRequestLogWithFlow(r, started, account, provider, model, string(provider.Protocol), status, usage, requestBody, responseBody)
}

// recordPeerRequestLogWithFlow 记录一条对端请求日志，并显式写入实际协议转换流向标签。
func (s *Server) recordPeerRequestLogWithFlow(r *http.Request, started time.Time, account peerAccount, provider domain.Provider, model, protocolFlow string, status int, usage TokenUsage, requestBody, responseBody []byte) {
	summary := fmt.Sprintf(`{"peerGatewayId":%q,"providerId":%q,"model":%q}`, account.gatewayIDValue(), provider.ID, model)
	failed := status < 200 || status >= 300 || extractResponseErrorMessage(responseBody) != ""
	loggedRequestBody := []byte(summary)
	var errorBody []byte
	if failed {
		// 失败原因要留：包含 HTTP >= 400 或 HTTP 200 SSE 流内错误帧。
		errorBody = responseBody
		if status != statusClientClosedRequest && len(requestBody) > 0 {
			loggedRequestBody = requestBody
		}
	}
	s.recordRequestLogFromRequest(r, started, account.Key, true, "", provider.ID, model, "peer",
		firstNonEmpty(protocolFlow, string(provider.Protocol)), requestPathOf(r), status, usage, loggedRequestBody, errorBody)
}
