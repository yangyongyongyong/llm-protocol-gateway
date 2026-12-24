# gatewayctl：给 AI 与脚本用的网关 CLI

`gatewayctl` 是网关管理 API 的薄封装。默认输出 JSON，适合 AI 工具调用、Shell
脚本和 CI；所有动作与浏览器控制台走同一套鉴权、RBAC、审计和持久化路径。

## 获取

- 压缩包：与 `gateway` 同级，文件名为 `gatewayctl`（Windows 为 `gatewayctl.exe`）
- macOS App：`/Applications/LLM Protocol Gateway.app/Contents/Resources/bin/gatewayctl`
- Docker：`docker exec llm-protocol-gateway /app/gatewayctl status`
- 源码：`go run ./cmd/gatewayctl`

```bash
gatewayctl --help
gatewayctl status
```

本机 `127.0.0.1` 请求沿用控制台的 loopback 管理员免密规则。远程网关先保存登录会话：

```bash
printf '%s\n' "$ADMIN_PASSWORD" | \
  gatewayctl --url https://gateway.example.com login --username admin --password-stdin
```

会话 cookie 保存在用户配置目录的 `llm-protocol-gateway/gatewayctl.json`，权限
`0600`；CLI 不保存管理员密码。也可用 `GATEWAYCTL_URL`、`GATEWAYCTL_USERNAME`、
`GATEWAYCTL_PASSWORD` 做非交互调用。

## 上游继承

注册上游后，上游授权的 Provider、模型和卡片快照会自动继承到本机：

```bash
printf '%s\n' "$UPSTREAM_PASSWORD" | gatewayctl upstream add \
  --url https://parent.example.com \
  --username peer-mac-mini \
  --name vps1 \
  --password-stdin \
  --provider provider-a,provider-b

gatewayctl upstream list
gatewayctl upstream refresh --id <providerId>
```

注册用户名和密码保存在本机 SQLite。重新注册/重连可省略账号密码，服务端自动填入：

```bash
gatewayctl upstream reconnect --id <providerId>
```

显式查看和复制由本机记住的凭据：

```bash
gatewayctl upstream credentials --id <providerId>
```

该命令和对应 HTTP 接口都要求 `peers.manage`。普通列表只返回
`credentialsStored: true/false`，不会批量下发密码；`/__state` 和 Provider 导出也
不会混入这组登录密码。

## 下游审批与授权

```bash
gatewayctl downstream list
gatewayctl downstream policy --require-approval
gatewayctl downstream approve --id <userId> --all
gatewayctl downstream authorize --id <userId> --provider provider-a,provider-b
gatewayctl downstream revoke --id <userId>
```

`approve` 会启用下游账号并恢复访问；`authorize` 只改 Provider 授权。
`policy --require-approval` 让新注册/重新注册的下游先进入「待审批」；
`policy --auto-approve` 恢复注册后立即可用。
`revoke` 会立即删掉下游流量凭据，但保留账号、归属和授权记录。被吊销的下游用本机
保存的用户名密码重新注册即可恢复。

## 跨网关排查（trace）

跨网关请求会携带同一个 `X-Gateway-Trace-Id`，每一跳的请求日志都落为
`trace_id`。用 trace id 可以一次拿到本机与所有已注册上游的对应日志：

```bash
gatewayctl trace 4f8b2c9d1e0a7f3b6c5d4e3f2a1b0c9d
gatewayctl trace 4f8b2c9d1e0a7f3b6c5d4e3f2a1b0c9d --since 2026-12-13T19:00:00+08:00 --until 2026-12-13T20:00:00+08:00
```

响应里 `gateway.logs` 是本机日志，`peers[]` 是逐个上游拉回的日志；每个 peer 的
`reachable` / `error` 独立，某台上游不可达不会抹掉其它已拿到的结果。客户端请求
的响应头也会回显 `X-Gateway-Trace-Id`，可以直接复制。

对应 HTTP 接口：

- 控制台/CLI：`GET /__peer-traces?traceId=...`
- 对端网关：`GET /__peer/logs?traceId=...`（只接受精确 trace，不接受列表查询）

## 内网穿透 URL

```bash
gatewayctl tunnel status
gatewayctl tunnel url
gatewayctl tunnel url --raw
gatewayctl tunnel url --ui --raw
gatewayctl tunnel start
gatewayctl tunnel stop
```

`url` 会优先返回运行中的隧道地址，其次返回已保存的公网基址。`--raw` 只输出 URL，
便于传给另一个命令。

## Provider 今日消费与 Key 序号绑定（下游控量用）

下游如果需要根据每个 Provider 今日消费金额来控制路由/切换 `pN` 模型，可以直接
使用内置子命令或 HTTP 接口（金额单位为美元 `costUsd` 与微美元 `costMicros`，
`1 USD = 1,000,000 costMicros`，按网关价格表统计，`unpricedCount` 表示未配单价
的请求数）：

```bash
# 查看今日所有 Provider 花费（默认 JSON，实时冲刷队列）
gatewayctl provider spend

# 只看指定 Provider 或今日有流量的 Provider，或加 --table 看表格
gatewayctl provider spend --provider pod
gatewayctl provider spend --active-only --table
gatewayctl provider spend --date 2026-12-24

# 查看 Key 列表与 provider_index 序号绑定（p1..pN 对应的 Provider、模型及今日消费）
gatewayctl apikey list
gatewayctl apikey bindings --id key1
gatewayctl apikey bindings --name key1 --table
```

若下游程序只持有网关模型 API Key（`sk-gw-...`）或对端网关凭据（`gwpeer-...`），
不方便走控制台登录时，可通过 `GATEWAYCTL_API_KEY` 或直接请求数据面/对端 HTTP
接口：

```bash
# 仅持有模型 API Key（sk-gw-...）的下游（在 localhost 或公网 API 域名均可访问）：
# 返回该 Key 的 p1..pN 绑定明细 + 关联 Provider 今日花费
curl -sS -H "Authorization: Bearer $GATEWAY_API_KEY" \
  http://127.0.0.1:18093/v1/gateway/provider-spend

# 或者用 gatewayctl 配合环境变量：
GATEWAYCTL_API_KEY="$GATEWAY_API_KEY" gatewayctl provider spend
GATEWAYCTL_API_KEY="$GATEWAY_API_KEY" gatewayctl apikey bindings

# 已注册互联的下游网关（gwpeer-...）：只返回授权给该下游的 Provider 花费
curl -sS -H "Authorization: Bearer $PEER_TOKEN" \
  https://api.example.com/__peer/providers/spend
```

## Provider 与通用 API

```bash
gatewayctl provider list
printf '%s\n' "$UPSTREAM_API_KEY" | gatewayctl provider add \
  --name openai-main --protocol openai_chat \
  --base-url https://api.openai.com/v1 --api-key-stdin

gatewayctl api GET /__state
gatewayctl api PATCH /__settings/peer-max-hops --data '{"hops":4}'
```

`api` 是给 AI 的逃生口：已有或未来新增的控制台 JSON API 都能直接调用，不需要每次
扩展 CLI 子命令。注意不要把密码、API Key 放进可被 shell 历史或进程列表长期保留的
参数里，优先使用 stdin 或受保护的临时文件。

## 相关 HTTP 接口

| 动作 | 接口 |
| --- | --- |
| 各 Provider 今日消费 | `GET /__providers/spend[?date=YYYY-MM-DD&providerId=...&activeOnly=1]` |
| Key 序号绑定与花费 | `GET /__apikeys/bindings[?id=...&name=...&date=YYYY-MM-DD]` |
| 下游凭据查自身链路消费 | `GET /v1/gateway/provider-spend[?date=YYYY-MM-DD&providerId=...&activeOnly=1]` |
| 对端查授权 Provider 消费 | `GET /__peer/providers/spend[?date=YYYY-MM-DD&providerId=...&activeOnly=1]` |
| 本机已连接的上游 | `GET /__peer-upstreams` |
| 注册/继承上游 | `POST /__peer-upstreams` |
| 自动填入凭据重连 | `POST /__peer-upstreams/{id}/reconnect` |
| 读取保存的登录凭据 | `GET /__peer-upstreams/{id}/credentials` |
| 下游列表 | `GET /__peers` |
| 注册审批策略 | `PATCH /__settings/peer-approval` |
| 审批下游 | `POST /__peers/{id}/approve` |
| 修改下游授权 | `PATCH /__peers/{id}/grants` |
| 吊销下游 | `DELETE /__peers/{id}` |
| 跨网关 trace 日志 | `GET /__peer-traces?traceId=...` |
| 对端按 trace 查日志 | `GET /__peer/logs?traceId=...` |
| 公网隧道状态/URL | `GET /__public` |
