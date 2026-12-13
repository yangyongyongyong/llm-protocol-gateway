package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitor"
)

// peerTraceLogView is one hop's safe request-log projection. It deliberately
// omits bodies, credentials and client IPs: this endpoint exists to correlate
// failures across gateways, not to turn one trace into a log browser.
type peerTraceLogView struct {
	ID            int64     `json:"id"`
	Time          time.Time `json:"time"`
	TraceID       string    `json:"traceId"`
	GatewayID     string    `json:"gatewayId,omitempty"`
	GatewayName   string    `json:"gatewayName,omitempty"`
	Direction     string    `json:"peerDirection,omitempty"`
	PeerGatewayID string    `json:"peerGatewayId,omitempty"`
	Path          string    `json:"path,omitempty"`
	ProviderID    string    `json:"providerId,omitempty"`
	Model         string    `json:"model,omitempty"`
	Action        string    `json:"action,omitempty"`
	ProtocolFlow  string    `json:"protocolFlow,omitempty"`
	Status        int       `json:"status"`
	LatencyMillis int64     `json:"latencyMs,omitempty"`
	TTFTMillis    int64     `json:"ttftMs,omitempty"`
	Error         string    `json:"error,omitempty"`
	StreamFailed  bool      `json:"streamFailed,omitempty"`
	UsageUnknown  bool      `json:"usageUnknown,omitempty"`
	InputTokens   int64     `json:"inputTokens,omitempty"`
	OutputTokens  int64     `json:"outputTokens,omitempty"`
}

type peerTraceLogHop struct {
	GatewayID   string             `json:"gatewayId"`
	GatewayName string             `json:"gatewayName,omitempty"`
	Reachable   bool               `json:"reachable"`
	Error       string             `json:"error,omitempty"`
	Logs        []peerTraceLogView `json:"logs"`
}

type peerTraceLogsResponse struct {
	TraceID string            `json:"traceId"`
	Gateway peerTraceLogHop   `json:"gateway"`
	Peers   []peerTraceLogHop `json:"peers"`
}

// handlePeerTraceLogs serves GET /__peer/logs?traceId=...&since=...&until=...
// Both sides of a gateway chain can be queried with the same trace id. The peer
// side is fetched with the exact trace id only; there is no "list all logs"
// capability here, which keeps the peer credential from becoming a log reader.
func (s *Server) handlePeerTraceLogs(w http.ResponseWriter, r *http.Request) {
	_, ok := s.requirePeer(w, r)
	if !ok {
		return
	}
	traceID := strings.TrimSpace(r.URL.Query().Get("traceId"))
	if !isGatewayTraceID(traceID) {
		writeOpenAIError(w, http.StatusBadRequest, "traceId is required and must be 16-128 characters of [A-Za-z0-9._-]")
		return
	}
	from, until := parsePeerTraceWindow(r)
	page, err := s.queryTraceLogs(traceID, from, until)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "failed to query trace logs: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, peerTraceLogsResponse{
		TraceID: traceID,
		Gateway: peerTraceLogHop{
			GatewayID: s.GatewayID(), GatewayName: s.GatewayName(), Reachable: true,
			Logs: traceLogViews(page, s.GatewayID(), s.GatewayName()),
		},
		Peers: s.fetchPeerTraceLogs(r.Context(), traceID, from, until),
	})
}

func parsePeerTraceWindow(r *http.Request) (time.Time, time.Time) {
	parse := func(raw string) time.Time {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return time.Time{}
		}
		value, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			value, err = time.Parse(time.RFC3339, raw)
		}
		if err != nil {
			return time.Time{}
		}
		return value
	}
	return parse(r.URL.Query().Get("since")), parse(r.URL.Query().Get("until"))
}

func (s *Server) queryTraceLogs(traceID string, from, until time.Time) (monitor.RequestLogPage, error) {
	if s.requestLogStore != nil {
		s.FlushRequestLogs()
		page, err := s.requestLogStore.QueryRequestLogs(monitor.RequestLogQuery{
			TraceID: traceID, From: from, To: until, Page: 1, PageSize: 500, Status: "all",
		})
		if err == nil {
			return page, nil
		}
	}
	return s.logs.Query(monitor.RequestLogQuery{
		TraceID: traceID, From: from, To: until, Page: 1, PageSize: 500, Status: "all",
	}), nil
}

func traceLogViews(page monitor.RequestLogPage, gatewayID, gatewayName string) []peerTraceLogView {
	out := make([]peerTraceLogView, 0, len(page.Items))
	for _, item := range page.Items {
		out = append(out, peerTraceLogView{
			ID: item.ID, Time: item.Time, TraceID: item.TraceID,
			GatewayID: gatewayID, GatewayName: gatewayName,
			Direction: item.PeerDirection, PeerGatewayID: item.PeerGatewayID,
			Path: item.Path, ProviderID: item.ProviderID, Model: item.Model,
			Action: item.Action, ProtocolFlow: item.ProtocolFlow, Status: item.Status,
			LatencyMillis: item.LatencyMillis, TTFTMillis: item.TTFTMillis,
			Error: item.ErrorDescription, StreamFailed: item.Analysis.StreamFailed,
			UsageUnknown: item.Analysis.UsageUnknown,
			InputTokens:  item.InputTokens, OutputTokens: item.OutputTokens,
		})
	}
	return out
}

// fetchPeerTraceLogs asks every registered upstream for its side of the trace.
// A failure is reported per peer rather than failing the whole response: one
// unreachable gateway must not hide the rows the others already returned.
func (s *Server) fetchPeerTraceLogs(ctx context.Context, traceID string, from, until time.Time) []peerTraceLogHop {
	seen := map[string]bool{}
	out := make([]peerTraceLogHop, 0)
	for _, provider := range s.router.State().Providers {
		if provider.AuthType != domain.AuthTypePeer || provider.Deleted {
			continue
		}
		root, ok := trimPeerParentURL(provider.BaseURL)
		if !ok || seen[root] {
			continue
		}
		seen[root] = true
		hop := s.fetchOnePeerTraceLog(ctx, provider, root, traceID, from, until)
		out = append(out, hop)
	}
	return out
}

func (s *Server) fetchOnePeerTraceLog(ctx context.Context, provider domain.Provider, root, traceID string, from, until time.Time) peerTraceLogHop {
	hop := peerTraceLogHop{}
	if provider.PeerGrants != nil {
		hop.GatewayID = strings.TrimSpace(provider.PeerGrants.ParentGatewayID)
		hop.GatewayName = strings.TrimSpace(provider.PeerGrants.UpstreamName)
	}
	query := url.Values{}
	query.Set("traceId", traceID)
	if !from.IsZero() {
		query.Set("since", from.UTC().Format(time.RFC3339Nano))
	}
	if !until.IsZero() {
		query.Set("until", until.UTC().Format(time.RFC3339Nano))
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, root+peerEndpointPrefix+"logs?"+query.Encode(), nil)
	if err != nil {
		hop.Error = err.Error()
		return hop
	}
	applyProviderAuth(request, provider, "")
	response, err := (&http.Client{Timeout: peerClientTimeout}).Do(request)
	if err != nil {
		hop.Error = err.Error()
		return hop
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if err != nil {
		hop.Error = err.Error()
		return hop
	}
	if response.StatusCode != http.StatusOK {
		hop.Error = summarizeUpstreamHTTPError(response.StatusCode, body)
		return hop
	}
	var payload struct {
		Gateway struct {
			GatewayID   string             `json:"gatewayId"`
			GatewayName string             `json:"gatewayName"`
			Logs        []peerTraceLogView `json:"logs"`
		} `json:"gateway"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		hop.Error = "invalid peer trace response: " + err.Error()
		return hop
	}
	hop.Reachable = true
	hop.GatewayID = payload.Gateway.GatewayID
	hop.GatewayName = payload.Gateway.GatewayName
	hop.Logs = payload.Gateway.Logs
	return hop
}

// handleLocalTraceLogs serves GET /__peer-traces for the console/CLI on the
// gateway that owns the client key. It aggregates local rows and every upstream
// side using the exact trace id, so an operator can see the whole chain in one
// call. It requires logs.view; a peer account cannot call it because /__peers*
// paths go through the normal console permission table.
func (s *Server) handleLocalTraceLogs(w http.ResponseWriter, r *http.Request) {
	if !s.requirePermission(w, r, domain.PermLogsView) {
		return
	}
	traceID := strings.TrimSpace(r.URL.Query().Get("traceId"))
	if !isGatewayTraceID(traceID) {
		writeOpenAIError(w, http.StatusBadRequest, "traceId is required and must be 16-128 characters of [A-Za-z0-9._-]")
		return
	}
	from, until := parsePeerTraceWindow(r)
	page, err := s.queryTraceLogs(traceID, from, until)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "failed to query trace logs: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, peerTraceLogsResponse{
		TraceID: traceID,
		Gateway: peerTraceLogHop{
			GatewayID: s.GatewayID(), GatewayName: s.GatewayName(), Reachable: true,
			Logs: traceLogViews(page, s.GatewayID(), s.GatewayName()),
		},
		Peers: s.fetchPeerTraceLogs(r.Context(), traceID, from, until),
	})
}

// The peer method intentionally does not trust the caller's trace id to choose
// an arbitrary database query: only an exact id, with an optional bounded time
// window, is accepted.
