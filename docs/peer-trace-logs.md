# 跨网关请求追踪

## 目标

网关互联后，一次请求可能在本地网关和多个上游网关各留下一条日志。单看任何
一侧，只能看到"我把请求送出去了"或"我收到了请求"，无法回答到底哪一跳失败。

本功能给每条模型请求分配稳定 `trace_id`，并允许按它一次拉取整条链路的日志。

## 标识

- 请求头：`X-Gateway-Trace-Id`
- 日志列：`request_logs.trace_id`
- 响应头：同一个 `X-Gateway-Trace-Id`，客户端可直接复制

发起方没有带该头时，网关生成 128-bit 随机值；后续每一跳原样转发。只接受
16–128 位 `[A-Za-z0-9._-]`，畸形值会被替换，不会进入日志或上游。

## 查询

控制台 / CLI（本机需要 `logs.view`）：

```bash
gatewayctl trace <traceId>
gatewayctl trace <traceId> --since 2026-12-13T19:00:00+08:00 --until 2026-12-13T20:00:00+08:00
gatewayctl trace <traceId> --raw

curl -sS 'http://127.0.0.1:18093/__peer-traces?traceId=<traceId>'
```

对端网关按同一 trace id 查询：

```http
GET /__peer/logs?traceId=<traceId>&since=<RFC3339>&until=<RFC3339>
Authorization: Bearer gwpeer-...
```

`/__peer/logs` 不接受空 trace、通配符或列表查询，只按精确 id 查，避免对端凭据
变成日志浏览入口。

## 响应

```json
{
  "traceId": "...",
  "gateway": {"gatewayId": "gw_self", "gatewayName": "本机", "reachable": true, "logs": []},
  "peers": [
    {"gatewayId": "gw_parent", "gatewayName": "vps1", "reachable": true, "logs": []},
    {"gatewayId": "gw_down", "reachable": false, "error": "..."}
  ]
}
```

每跳只返回关联所需的字段：时间、方向、对端、Provider、模型、状态、耗时、
错误摘要与用量；正文、客户端 IP 和凭据不下发。

## 排障口径

| 现象 | 结论 |
| --- | --- |
| 本机有日志、上游 `logs=[]` | 请求没到上游，查凭据、路由或网关地址 |
| 本机 `egress`、上游 `ingress` 同 trace 同状态 | 两跳一致，问题在上游之后的 Provider |
| 本机 200、上游 4xx/5xx | 上游侧服务失败；按上游 `error` 继续查 Provider |
| 某 peer `reachable:false` | 该上游当前不可达；其它 peer 结果仍然有效 |
| `peerDirection=ingress` | 当前网关是接收下游流量的上游侧 |
| `peerDirection=egress` | 当前网关是把流量送出的下游侧 |

## CLI

`gatewayctl trace` 是对 `/__peer-traces` 的薄封装；`--raw` 输出原始 JSON，便于
AI 或脚本继续解析。完整 CLI 文档见 `docs/gatewayctl.md`，Agent 使用说明见
`.agents/skills/llm-protocol-gateway-trace/SKILL.md`。
