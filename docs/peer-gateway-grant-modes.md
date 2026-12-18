# 网关互联：下游 Provider 授权模式

父网关在「网关互联 → 注册到本机的下游网关」里管理每个下游能使用哪些输入 Provider。

卡片顶部提供「供下游接入的本机地址」条，按当前监听与域名暴露状态一键复制**公网接入地址**（仅取 API 面公网域名，分离部署时绝不误用 UI 域名）与**局域网接入地址**（仅在开启局域网监听且探测到真实网卡 IP 时可复制；未开启时提供跳转「公网访问」开启）。
授权有两种模式：

注册本身还可以要求审批：默认关闭，注册后立即可用；开启后新注册或重新注册的
下游先进入「待审批」，管理员点「审批」后才启用。待审批记录保留已签发的对端
凭据，因此批准时不需要重新注册，也不会把凭据再次回传到管理端。

## 指定 Provider

- 保存当前勾选的 Provider 列表。
- 之后父网关新增 Provider 不会自动授权给下游。
- 适合需要严格限制下游资源范围的场景。

## 全部 Provider · 动态

- 授权当前以及未来新增的所有可启用 Provider。
- 父网关后续新增 Provider 时不需要重新编辑授权。
- 子网关会每 5 分钟同步一次父网关清单；手动点「测试连接」也会立即同步。
- 下游请求始终由父网关按当下 Provider 集合判断，授权收回或 Provider 禁用会立即影响新请求。

## 下游归属与授权审计

下游网关注册时会创建一行 `users(kind=peer)`，但这只是网关身份，不等于具体某个人。
为了让人和用量都能对上，网关额外维护：

- `users.owner_user_id`：仅 peer 行使用，表示这个下游网关归属哪个真实用户。
- `peer_grant_audits`：每次管理员手工调整下游授权时，记录授权人、授权时间、
  授权模式以及调整前后的 Provider 列表。

口径：

- 下游第一次被管理员调整授权时，如果还没有归属用户，默认归属到本次操作人。
- 后续其他管理员调整授权只追加审计，不会自动转移归属。
- 归属可以在「网关互联」中单独修改，也可以清空。
- 无归属的下游流量只进入 Provider 全量 Token，不计入任何人的个人 Token。
- 有归属的下游流量，其 peer 凭据产生的 Token 会计入所属用户的个人 Token。

## 下游网关用量统计

「用量统计」会把下游网关送进本机的 ingress 流量单独聚合，展示请求数、输入 / 输出
Token、缓存读取 / 写入 Token、已计价成本与计价覆盖率。口径如下：

- 只统计 `peer_direction=ingress` 的流量；本机转发给上游父网关的 `egress` 流量
  不会出现在“下游网关”排行里，避免上下游重复记账。
- 管理员看到所有下游网关；普通用户只看到自己名下 Key 对应的下游网关，包含
  已经通过 `users.owner_user_id` 归属给自己的 peer 账号。
- 网关名称按当前 peer 账号实时解析；请求日志与日聚合只保存稳定的
  `gateway_id`，改显示名不会改写历史数据。
- 日聚合使用 `downstream_gateway` 全量桶和 `key_downstream_gateway` Key 维度桶，
  永久保留。升级到 schema v4 时会从未过期的请求日志回放补齐这两类桶；超出请求
  日志保留期的历史只能保留原有总量，无法补出当时的下游网关归属。
- 无归属的下游网关仍进入管理员的全量统计，但不进入任何普通用户的个人统计。

## 请求日志链路口径

请求日志里的 `provider` 和父子网关链路描述的是**同一次最终服务结果**：

- `provider_id` 是最终实际服务这次请求的 Provider。
- `ingress` 表示最终这次请求由哪个下游网关送进本机。
- `egress` 表示最终这次请求由本机转发给了哪个上游网关。
- 故障转移先尝试上游网关、失败后又切到本地 Provider 成功时，最终 `egress`
  必须为空；已经尝试过的上游只保留在 `analysis.attempts` 中，不能继续挂在链路
  字段上。
- 请求在响应头返回前被取消或超时，才允许用注册快照里的父网关身份兜底，并把
  方向标为 `egress`；这仍属于该候选最终独占这次请求的情况。
- 当对端强制覆盖触发跨协议转换（如 `OpenAI Responses -> Gemini`）时，请求日志的
  `protocol_flow` 会记录实际转换流向标签，而不是只写 Provider 默认协议。

这样可以避免控制台同时出现“Provider 列是本地 OpenCode，链路却指向上游网关”
的矛盾展示。

## 实现口径

- 数据库的 `user_resource_grants` 只在动态模式下保存一个内部标记
  `peer:all-providers`，不会把当前 Provider 全量写死。
- 授权读取时按实时 Provider 集合展开，因此新增、恢复 Provider 不需要回写历史授权。
- 该内部标记只对 `kind=peer` 的下游网关账号生效。普通用户即使误带同名字符串，
  也不会获得额外 Provider。
- 子网关的后台同步按 `upstreamKey` 去重：同一个父网关下的多个成员只查询一次清单。

## 控制台接口

`PATCH /__settings/peer-approval`

```json
{"required":true}
```

`POST /__peers/{id}/approve`：启用待审批下游；body 可同时带
`providerIds` 或 `grantMode=all`，把审批与首次授权合成一个动作。

`GET /__peers/owners`

返回可选的本地用户列表，用于设置下游网关所属用户。

`PATCH /__peers/{id}/owner`

```json
{
  "ownerUserId": "user-id"
}
```

传空字符串表示清空归属。

`PATCH /__peers/{id}/grants`

指定列表：

```json
{
  "grantMode": "selected",
  "providerIds": ["provider-a", "provider-b"]
}
```

动态全量：

```json
{
  "grantMode": "all"
}
```

为兼容旧版控制台，未携带 `grantMode` 时仍按 `selected` 处理；此时
`providerIds` 必填，空数组表示收回全部授权。

## 重启与自动续签

网关互联使用两把独立凭据：

- `gwpeer-…`：流量 bearer，只用于 `/__peer/*` 模型与清单请求。
- `gwrefresh-…`：续签凭据，只能调用 `POST /__peer/renew`，不能作为模型密钥。

父子任一端重启后，流量 bearer 仍然从 SQLite 恢复；如果 bearer 被轮换、误删或
临时失效，子网关会：

1. 用 `gwrefresh-…` 调用父网关 `/__peer/renew`；
2. 原子换发新的 bearer + refresh；
3. 更新同一上游的全部成员 Provider；
4. 自动重放刚才那次请求。

旧版只有单凭据的记录会在下一次后台刷新时调用 `POST /__peer/refresh-token`，
用仍然有效的 bearer 一次性升级为双凭据；用户不需要重新填写用户名密码。

续签凭据存储在 peer Provider 的隐藏字段中，使用 `oauth_refresh_token` 列持久化，
不会出现在控制台、Provider 导出或 API 响应里。父端吊销账号时会同时删除两类凭据。

## 卡片展示继承

父网关通过 `/__peer/providers` 额外下发一份安全的卡片快照，包括：

- 上游连接类型（如 WorkBuddy、Qoder、Claude OAuth）。
- 可展示的账号标签。
- 厂商分组，用于复用父端品牌图标。
- 最近一次额度缓存（WorkBuddy credits、Claude/ChatGPT/Cursor 窗口、智谱、OpenCode Go、DeepSeek 余额等）。

子网关把快照保存在对应成员 Provider 的快照中，输入 Provider 卡片会沿用同样的图标、
账号副标题、连接徽章和额度进度条样式。额度卡片明确标记“数据来自上游网关，只读”，
不会在下游重复请求 WorkBuddy 等厂商接口。父端额度缓存未 warm 时只隐藏额度部分，
不会把未知状态画成 0%。

卡片上的今日 Token 也按上下游语义分开：

- 总量由父网关在 `/__peer/providers` 响应里下发，口径是父网关当天该 Provider 的
  全量 Token（输入 + 输出），包含父端所有用户与下游流量。
- 「我的用量」只统计子网关本机、当前用户名下 Key 在该成员 Provider 上的流量。
- 旧版父网关没有下发今日总量时，子端显示 `— / 我的用量`，绝不拿子网关自己的
  转发量冒充父端全量。
- 列表按今日 Token 倒序时，父端总量未知不会按 0 处理：排序会回退到本机已观测
  的转发量；父端总量已下发时优先使用它，并在快照暂时落后时取两者较大值。


## 下游请求参数覆盖（Provider + Model + 思考深度）

父网关可以在「网关互联 → 注册到本机的下游网关」为每个下游点「请求覆盖」，在上游强制改写该下游发来的请求参数（不需下游修改配置或重注册，保存后立即生效）：

- **Provider 与 Model（必须组合选择）**：要么同时选择目标 Provider 与目标 Model，要么同时留空保持默认透传。强制覆盖时，父网关会忽略下游建议的 `providerId` 与请求体里的 `model`，目标 Provider 仍必须在当前已授权集合内；若下游请求协议与目标 Provider 原生协议不一致，父网关会自动走内置协议转换器转发。
- **OpenCode Go 仅 Chat 模型强制转换与对端日志防失真**：若覆盖目标为 OpenCode Go 的非 Responses 原生模型（如 `deepseek-v4.1-flash`、`glm-5.3` 等），父网关会将下游 `openai_responses` 请求转为 `openai_chat` 发往 `/chat/completions` 并自动补齐 `x-opencode-session`；成功的对端请求在父网关仅留存摘要；失败（非 2xx 或 SSE 错误帧）则保留完整请求体（最多 32 MiB，落库前脱敏），客户端主动取消（499）仍只留摘要。未上报 `usage` 时不再拿摘要长度估算成 `29` token，且即使上游返回 HTTP 200 SSE 错误帧也会提取错误摘要记入 `errorDescription`。
- **思考深度（可选，默认透传）**：支持 `low` / `medium` / `high` / `xhigh` / `max`，留空时完全透传下游原请求里的 `reasoning` / `thinking` 参数；设定后既可与 `Provider + Model` 一起生效，也可在保持 `Provider + Model` 透传的前提下单独覆盖思考深度。
- **请求覆盖防连坐保护**：父网关命中请求覆盖时会在内部对端响应附带 `X-Gateway-Model-Overridden`（由下游消费并剥离，不透传给终端客户端），下游据此在保留本次失败转移能力的同时，不再把父网关整条通道或原请求模型误判进入冷却；同时 CloudBase 连接器透传 `HTTP 413` 而不伪装成 `502`，单次请求体超限（`413`）不会触发渠道停用。
- 接口：`PATCH /__peers/{id}/override`（`providerId`、`model`、`thinkingDepth`），`GET /__peers` 同步返回 `overrideProviderId`、`overrideModel`、`overrideThinkingDepth`。

## 上游密钥隔离边界（下游管理员不可见）

- 上游 `/__peer/providers` 等互联接口只下发安全卡片快照与模型清单，绝不下发任何上游 Provider 的 `apiKeySource` 或 OAuth 凭据。
- 下游网关同步生成的 `authType = "peer"` 成员 Provider，其凭据端点 `GET /__providers/{id}/credentials`、`GET /__providers/{id}/auth-preview` 及批量凭据接口 `GET /__providers/credentials` 均对 `peer` 类型强制拒绝或排除；**即使下游登录身份为本级管理员，也无法查看或获取上游 Provider 的密钥**。
