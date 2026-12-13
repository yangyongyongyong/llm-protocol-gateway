package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"
	"time"
)

// headerGatewayTraceID correlates every hop of one logical model request across
// gateways. It is generated at the first gateway the request reaches, forwarded
// unchanged by every peer hop, and written to request_logs.trace_id on each hop.
const headerGatewayTraceID = "X-Gateway-Trace-Id"

// ensureGatewayTraceID returns the incoming trace id when it is well-formed, or
// generates a new 128-bit one. The value is deliberately opaque and bounded:
// clients may send a trace id, but a malformed/oversized header must not be
// forwarded or stored.
func ensureGatewayTraceID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw != "" && len(raw) <= 128 && isGatewayTraceID(raw) {
		return raw
	}
	return newGatewayTraceID()
}

func isGatewayTraceID(value string) bool {
	if len(value) < 16 || len(value) > 128 {
		return false
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func newGatewayTraceID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "trace-" + strings.ReplaceAll(time.Now().UTC().Format(time.RFC3339Nano), ":", "")
	}
	return hex.EncodeToString(buf)
}

// ensureRequestTraceID assigns a trace id to timing and, for ingress requests,
// stamps it into the response so the caller can immediately query all hops.
func ensureRequestTraceID(r *http.Request, timing *requestTiming) string {
	if timing == nil {
		return ""
	}
	traceID := timing.traceIDValue()
	if traceID == "" && r != nil {
		traceID = gatewayTraceIDFromContext(r.Context())
	}
	if traceID == "" && r != nil {
		traceID = ensureGatewayTraceID(r.Header.Get(headerGatewayTraceID))
		timing.setTraceID(traceID)
	}
	if r != nil && traceID != "" {
		r.Header.Set(headerGatewayTraceID, traceID)
	}
	return traceID
}

// withGatewayTraceID gives model traffic a trace id before it reaches any
// protocol handler. It is installed before admin auth so both model traffic and
// the trace endpoint's eventual log row share the same value. The same id is echoed back so the caller can query the
// upstream hop even when the response body itself is opaque or streaming.
func (s *Server) withGatewayTraceID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r != nil && carriesModelTraffic(requestPathOf(r)) {
			traceID := ensureGatewayTraceID(r.Header.Get(headerGatewayTraceID))
			r.Header.Set(headerGatewayTraceID, traceID)
			w.Header().Set(headerGatewayTraceID, traceID)
			// The middleware runs before the handler attaches requestTiming, so
			// stash the id on the context in a tiny carrier that attachRequestTiming
			// picks up. Without this, the id in the log would be regenerated and the
			// downstream would never match the upstream row.
			r = r.WithContext(context.WithValue(r.Context(), gatewayTraceContextKey{}, traceID))
		}
		next.ServeHTTP(w, r)
	})
}

type gatewayTraceContextKey struct{}

func gatewayTraceIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(gatewayTraceContextKey{}).(string)
	return strings.TrimSpace(id)
}
