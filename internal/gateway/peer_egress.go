package gateway

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

// 下游把请求送进父网关的那一扇门。
//
// 整条下游链路只留这一个出口，理由很实际：一次 provider 请求最终变成 []byte
// 的地方有四类（OpenAI chat 直通、经 OpenAI 的转换、Responses、Claude），而对端
// 要的信封、链路头、凭据三样东西一个都不能漏。分散到各自写一遍，漏掉的那一处
// 不会在本机报错，只会变成父网关回一句 400 "payload is required" 或 401，很难
// 追到是网关自己的 bug；集中在这里，四处各自只多一个早返回分支。
//
// 包体的协议不必单独传：对端 provider 的 Protocol 就是它那一侧的声明，而
// executeProtocolFlow 正是按它决定直通还是转换，所以走到这里时 body 一定是
// 这个协议的形状。把这个值随包体告诉父网关，父网关才能在授权集里挑出真正读得懂
// 它的 provider，而不是把一份 openai_chat 的请求喂给 Claude 端点。
//
// providerId 同理：上游授权了 N 个 provider 时，子网关这边就是 N 条 provider，
// 每一条对应上游的一个。用户把其中一条选进备选，意思就是"这条请求走上游的那一个
// provider"，所以这里要把它的 id 带上去；留空（升级前注册的老记录）时上游仍按
// 授权集自己挑，行为和以前完全一样。
func (s *Server) sendPeerDoor(ctx context.Context, r *http.Request, provider domain.Provider, model string, body []byte, accept string) (*http.Response, error) {
	// Mark the hop before the network round trip: a cancellation or timeout
	// returns before the parent's X-Gateway-Id header exists, and that must
	// still be logged as "egress attempted", not as a local direct request.
	//
	// The registered parent ID is the best identity available if the header never
	// arrives. It is overwritten by the response header below when that arrives;
	// this is only a fallback for interrupted requests, never a substitute for
	// verifying the live peer.
	notePeerEgressAttempt(ctx, provider.ID)
	if grants := provider.PeerGrants; grants != nil && strings.TrimSpace(grants.ParentGatewayID) != "" {
		notePeerEgressFallback(ctx, provider.ID, grants.ParentGatewayID)
	}
	wrapped, err := buildPeerForwardBody(peerGrantedProviderID(provider), provider.Protocol, body)
	if err != nil {
		return nil, err
	}
	send := func(current domain.Provider) (*http.Response, error) {
		request, requestErr := http.NewRequestWithContext(ctx, http.MethodPost, resolveProviderChatURL(current, model), bytes.NewReader(wrapped))
		if requestErr != nil {
			return nil, requestErr
		}
		request.Header.Set("Content-Type", "application/json")
		if accept != "" {
			request.Header.Set("Accept", accept)
		} else {
			request.Header.Set("Accept", "application/json")
		}
		// 凭据只用自己的那一把。applyProviderAuth 只认 provider 配置的 apiKeySource，
		// 传空 incomingAuth 等于把「客户端带来的 Authorization」彻底排除在这条路
		// 之外：客户端的密钥漏到父网关，和父网关的凭据漏回客户端，都是这条分支要
		// 防的事。
		applyProviderAuth(request, current, "")
		// 链路头整段替换而不是追加：客户端自带的那份不可信（见 extendGatewayHop）。
		hop := parseGatewayHop(r)
		// parseGatewayHop already derives the same trace id for legacy callers,
		// but prefer the timing carrier when this request came through the
		// middleware so a retry after credential renewal keeps one trace.
		traceID := requestTimingFrom(ctx).traceIDValue()
		if traceID == "" {
			traceID = hop.TraceID
		}
		hop.TraceID = traceID
		if traceID != "" {
			request.Header.Set(headerGatewayTraceID, traceID)
		}
		for key, value := range extendGatewayHop(hop, s.GatewayID()) {
			request.Header.Set(key, value)
		}
		return doHTTPWithTiming(ctx, &http.Client{Timeout: 0}, request)
	}
	response, err := send(provider)
	if response == nil {
		return nil, err
	}
	// 父网关重启、凭据轮换或旧版本误删 bearer 后，第一次请求可能只回 401。
	// 有续签凭据时在这里静默换一组并重放一次，用户不会看到一次失败、更不会
	// 被要求重新登录。只有 401 触发；5xx / 网络错误不能误轮换凭据。
	if response.StatusCode == http.StatusUnauthorized && strings.TrimSpace(provider.PeerRefreshToken) != "" {
		renewed, renewErr := s.renewPeerUpstreamCredential(ctx, provider)
		if renewErr == nil {
			_ = response.Body.Close()
			provider = renewed
			response, err = send(provider)
			if response == nil {
				return nil, err
			}
		} else {
			s.logs.AddApp("warn", "peer request auto renew failed", fmt.Sprintf("provider=%s: %v", provider.ID, renewErr))
		}
	}
	// 响应头里的网关身份是本机唯一能可靠得知「门后面是谁」的时刻：注册响应回显
	// 的是本机自己的 ID，本地也不另存父网关身份。拿不到就不写，宁可日志少一列，
	// 也不要在链路栏里填一个猜出来的 ID。
	//
	// 读完就摘掉：这个头是给网关看的，不该沿着响应继续传给最终客户端——那等于
	// 把父网关的身份公开给每一个用这个下游的人。
	if gatewayID := strings.TrimSpace(response.Header.Get(peerIdentityHeader)); gatewayID != "" {
		notePeerEgress(ctx, provider.ID, gatewayID)
		response.Header.Del(peerIdentityHeader)
	}
	if strings.TrimSpace(response.Header.Get(peerModelOverriddenHeader)) != "" {
		if t := requestTimingFrom(ctx); t != nil {
			t.notePeerModelOverridden(provider.ID)
		}
		response.Header.Del(peerModelOverriddenHeader)
	}
	return response, err
}

// notePeerEgress 把本次请求转发到的父网关记到请求计时器上。
//
// 挂在 requestTiming 上而不是像 ingress 那样换一个 *http.Request：发送点在很深
// 的地方（每个协议各有一个 send 闭包），而写日志用的是最外层那个 r，换出去的
// 请求传不回来。requestTiming 在 handler 入口就挂好、写日志时再读一次，正是
// 这种「路上才知道、最后才用」的值该待的地方（schedule trace 同理）。
func notePeerEgress(ctx context.Context, providerID, gatewayID string) {
	if t := requestTimingFrom(ctx); t != nil {
		t.notePeerEgress(providerID, gatewayID)
	}
}

// notePeerEgressAttempt 标记这个具体 Provider 正在走对端网关，但还不能确定
// 对方身份。providerID 用来确保最终日志只接受“最终服务 Provider”的 egress。
// 取消/超时会让 sendPeerDoor 在响应头到达前返回；若没有这个标记，日志会把
// 一次真实的 egress 误写成“直连”。
func notePeerEgressAttempt(ctx context.Context, providerID string) {
	if t := requestTimingFrom(ctx); t != nil {
		t.beginPeerEgressAttempt(providerID)
	}
}

// notePeerEgressFallback records the registered parent identity as a fallback
// for interrupted egress attempts. It is separate from notePeerEgress so the
// live X-Gateway-Id header always wins when it arrives.
func notePeerEgressFallback(ctx context.Context, providerID, gatewayID string) {
	if t := requestTimingFrom(ctx); t != nil {
		t.notePeerEgressFallback(providerID, gatewayID)
	}
}
