---
name: llm-protocol-gateway-trace
description: Trace one model request across LLM Protocol Gateway peers. Use when a request crosses an upstream/downstream gateway and the operator needs both sides' request logs correlated by trace id.
---

# LLM Protocol Gateway cross-gateway trace

Use this skill when a model request goes through one or more peer gateways and
the failure is ambiguous: the client sees one error while each gateway may show
a different status.

## Prerequisites

The local app bundles `gatewayctl` at:

```text
/Applications/LLM Protocol Gateway.app/Contents/Resources/bin/gatewayctl
```

Local loopback requests use the console's local-admin bypass. For a remote
gateway, log in once with a console account that has `logs.view`:

```bash
GATEWAYCTL_URL=https://gateway.example.com \
  printf '%s\n' "$ADMIN_PASSWORD" | \
  gatewayctl login --username admin --password-stdin
```

## Trace id

Every model request gets an `X-Gateway-Trace-Id` header. The same id is forwarded
to the next gateway and is also returned in the response header, so it can be
copied from the client or from a local request log.

## Commands

```bash
# Query the whole chain reachable from this gateway.
gatewayctl trace <traceId>

# Narrow the window when a trace id is reused in a long session.
gatewayctl trace <traceId> \
  --since 2026-12-13T19:00:00+08:00 \
  --until 2026-12-13T20:00:00+08:00

# Raw JSON for another script.
gatewayctl trace <traceId> --raw
```

The response shape is:

```json
{
  "traceId": "...",
  "gateway": {"gatewayId": "gw_self", "reachable": true, "logs": []},
  "peers": [
    {"gatewayId": "gw_upstream", "gatewayName": "vps1", "reachable": true, "logs": []},
    {"gatewayId": "gw_other", "reachable": false, "error": "..."}
  ]
}
```

`gateway.logs` is this machine; `peers[]` is each registered upstream. A peer
that fails to answer has `reachable:false`; the other peers' rows are still
returned.

## Interpretation

1. Compare the `status`, `error`, `latencyMs`, `providerId`, and `model` of the
   same `traceId` on each hop.
2. An ingress row on the parent (`peerDirection=ingress`) and an egress row on
   the child (`peerDirection=egress`) are the two halves of one peer hop.
3. If the child succeeded but the parent failed, the problem is after the peer
   boundary (parent provider selection, upstream account, or parent-side
   conversion).
4. If the parent has no row for the trace id, the request never reached it
   (credential, routing, or client-side cancellation).
5. Trace views deliberately omit request/response bodies; use the existing
   `/__logs` UI or `gatewayctl api GET '/__logs?id=...'` when a body is needed.

## HTTP fallback

If the CLI is unavailable, call the management endpoint directly:

```bash
curl -sS 'http://127.0.0.1:18093/__peer-traces?traceId=<traceId>'
```

The peer side uses `GET /__peer/logs?traceId=<traceId>` with its own peer
credential. Both endpoints accept only an exact trace id; neither is a log
listing API.
