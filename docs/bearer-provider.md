# Bearer 令牌 Provider 说明

本文档说明如何在本网关中配置、使用与运维 **Bearer 令牌（API Key）** 类型的
Provider，以及它的鉴权、健康探测、故障转移与"自注册"机制。适用于对接任意
OpenAI Chat / OpenAI Responses / Claude / Gemini 协议、且用一串密钥做鉴权的上游。

> 与 OAuth 类 Provider（`claude_oauth` / `cursor_oauth` / `chatgpt_oauth`）的区别：
> Bearer Provider 用一个固定密钥直接发往上游，`BaseURL` 可自由设置；OAuth 类
> 由平台托管令牌刷新且 `BaseURL` 被固定到各自上游，不能自注册。

---

## 1. 它是什么

Bearer Provider 对应 `AuthType = "api_key"`（或留空 `""`，等价默认）。核心字段：

| 字段 | 说明 |
| --- | --- |
| `protocol` | 网关内部维护的兜底协议：`openai_chat` / `openai_responses` / `claude` / `gemini`；普通 API Key Provider 不再需要用户手选 |
| `baseUrl` | 上游入口 URL（可为你的 Cloudflare 域名、第三方中转等） |
| `protocolEndpoints` | 按协议覆盖的根地址；已知预设会自动填入，探测只回填与 `baseUrl` 不同的根。自定义连接器 / 内联脚本 Provider 的地址由本地适配器端口派生，不保留该覆盖项 |
| `protocolSupport` | 已识别/实测支持的协议清单，用于优先按客户端协议直通；控制台卡片固定按 OpenAI Chat → OpenAI Responses → Claude → Gemini 顺序并以协议固定色调展示 |
| `apiKeySource` | 密钥来源，见下文格式 |
| `authHeader` | 承载密钥的请求头；单协议 Gemini 用 `x-goog-api-key`、Claude 用 `x-api-key`，其余默认 `Authorization` |
| `defaultModel` | 缺省模型名（客户端未显式指定时兜底） |

对应代码：`internal/domain/types.go`（`Provider` 结构、`AuthTypeAPIKey`）。

---

## 2. 密钥来源 `apiKeySource` 格式

`resolveProviderAuth`（`internal/gateway/server.go`）按前缀解析：

- `literal:<token>` —— 明文密钥，直接落盘保存（当前实现）。
- `env:<ENV_NAME>` —— 从进程环境变量读取，密钥不落盘（推荐用于敏感场景）。
- `keychain:<...>` —— 预留（macOS Keychain，尚未实现，返回空）。
- 无前缀 —— 整个字符串按原始密钥值使用。

示例：

```
apiKeySource = "literal:sk-abc123..."
apiKeySource = "env:MY_UPSTREAM_KEY"
```

---

## 3. 鉴权头如何注入

`applyProviderAuth`（`internal/gateway/server.go`）逻辑：

1. 取 `authHeader`（为空则用 `Authorization`）。
2. 若头是 `Authorization` 且值未以 `bearer ` 开头，自动补 `Bearer ` 前缀。
3. 若 Provider 未配置密钥而客户端请求自带 `Authorization`，则透传客户端的头。

因此：

- OpenAI 系上游：`authHeader = Authorization`，最终发出 `Authorization: Bearer <token>`。
- Claude 上游：`authHeader = x-api-key`，最终发出 `x-api-key: <token>`（不加 Bearer 前缀）。
- 自定义头（如 `X-Api-Key`、`api-key`）也支持，按原样设置、不加前缀。

> 控制台"创建 Provider"表单的默认约定：单协议 Gemini 用 `x-goog-api-key`、
> Claude 用 `x-api-key`；多协议上游默认 `Authorization`。普通 API Key Provider 的
> `protocol` 由预设、BaseURL、显式端点和后台探测自动维护，不再是用户手选项。

---

## 4. BaseURL 与"获取模型"地址推导

> Command Code 预设会自动填入三条官方入口：
> `https://api.commandcode.ai/provider/v1/chat/completions`、
> `https://api.commandcode.ai/provider/v1/responses`、
> `https://api.commandcode.ai/provider/v1/messages`。官方 Provider API 没有 Gemini
> 端点；Claude 型号只能走 Messages，其余模型优先走 Chat/Responses。用户即使粘贴
> cc-switch 文档里的 `/provider` 根，网关也会规范到 `/provider/v1` 后再拼标准路径。
> 额度卡片通过 `/alpha/whoami`、`/alpha/billing/credits`、`/alpha/billing/subscriptions`
> 和 `/alpha/usage/summary` 读取 5 小时、周、月套餐额度；Key 只由后端使用。


拉取模型列表 / 可用性探测会基于 `baseUrl` 推导出一个 `/models` 地址
（`deriveModelsURL`，`internal/gateway/server.go`）：

- host 含 `anthropic.com` → `/v1/models`
- Azure `/deployments/.../chat/completions` → 先尝试 deployments 前缀 + `/v1/models`，
  再尝试前缀 + `/models`；全部失败时才回退到 Provider 已配置目录
- Azure deployment 模板在 Responses 模式下 → 使用同一前缀的统一入口
  `/openai/v1/responses`，模型名放在请求体里（例如 `gpt-5.4-pro`）
- path 含 `/chat/completions` | `/responses` | `/messages` → 就地替换为 `/models`
- 其余情况 → 在 path 末尾追加 `/models`

所以 `baseUrl` 建议直接填到"协议入口"这一层，例如：

```
https://api.example.com/v1/chat/completions   → 探测 https://api.example.com/v1/models
https://api.example.com/v1                     → 探测 https://api.example.com/v1/models
```

---

### 严格 Chat 上游的兼容处理

Responses 客户端（Codex）转 OpenAI Chat 时，网关会对两类常见 400 做兼容：

- `reasoning_effort=max` 但目标模型只支持到 `xhigh` 时，按模型能力降级到最近合法档位。
- 函数工具 `parameters` 顶层是 `oneOf/anyOf/allOf`，或直接带 `enum/const/not` 时，
  会归并为普通 `object` schema；嵌套结构保留。
- Chat 的 `tool_calls[].id` 超过 64 字符时，用原值哈希生成稳定短 ID，调用与结果共用同一 ID。
- Codex namespace 展开后的工具数超过 128 时，按声明顺序保留前 128 个；若固定 `tool_choice`
  指向被裁掉的工具，会退化为自动选择，避免严格 Chat 上游报 `array_above_max_length`。

这些处理只影响发往严格 Chat 上游的转换请求，不改变客户端原始请求日志里的工具定义。

## 5. 健康探测与"异常"状态（重要）

### 5.1 手动检测
控制台的"获取模型 / 对话测试"按钮，或自注册脚本调用 self-check 接口，会发起一次
真实的连通性+鉴权检查（`fetchProviderModels` / `testProviderChat`）。

### 5.2 被标记为"异常"的条件
真实转发失败时先经 `classifyProviderFailover`（`internal/gateway/provider_failover.go`）分成
**软故障 / 硬故障**；两者都会触发备用 Provider 切换，但控制台"异常"更保守：

**硬故障（立刻标异常）**
- 明确的订阅/账单耗尽文案（`usage limit`、`insufficient_quota`、`credit balance` 等）
- 明确的凭证失效（`invalid_grant`、`revoked`、`invalid api key` 等）
- 对 `claude_oauth`：若缓存的 5h utilization ≥ 95%，上述 usage 文案保持硬故障；**< 95% 则降级为软故障**（避免额度面板未满却整卡标红）

**软故障（连续 3 次 / 60s 才标异常）**
- 传输层错误（连接失败/超时等）
- HTTP 429 / 529 / 502 / 503 / 504
- HTTP 401 / 403（无硬故障关键字时，例如 token 刷新竞态）
- 带短期限流关键字的 400（`rate_limit` / `overloaded` 等）

> 注意：普通的 400（如 thinking 块签名类错误）**不会** failover / 标记异常——它们由 thinking
> 整流器就地修复重试，见 `internal/gateway/thinking_rectifier.go`。
>
> **Responses 的历史推理不可移植**：客户端回放的历史 `reasoning` 可能由另一个账号/后端签发，
> 通用 Responses 上游会报 `Referenced reasoning item ... was not found or has expired`
> 或 `invalid_encrypted_content`。网关在收到这类 400 后自动去掉历史 reasoning 项重试一次，
> 不需要为每个新模型单独适配；reasoning 只是内部推理态，不丢用户消息或工具结果。
>
> **工具 schema 的 strict 元数据**：Responses 直通前会递归补齐 function/custom 工具对象
> 的 `additionalProperties` 与 `required`。部分兼容上游（如 muse）即使没有显式 strict，
> 也会要求嵌套对象声明这些字段；这是通用协议兼容，不按模型名特判。
>
> 打标时 app log 会写 `provider marked unavailable kind=soft|hard reason=...`。

### 5.3 异常后的周期性重探
后台协程 `StartProviderFailoverRecovery`（开机启动，`internal/app/runtime.go`）：

- 每 **2 分钟**一轮（`providerFailoverRecoveryInterval`，首轮开机后 30s）。
- `reprobeUnavailableProviders`：对当前"异常"的 Provider 各发一次 **带 Bearer 的
  `GET /models`**（30s 超时），成功即清除异常标记并停止重探；仍失败则把倒计时顺延
  到下一轮。
- `recoverAPIKeyPreferredProviders`：当某个 Key 已切到备用 Provider 时，探测更高
  优先级的前置 Provider，可用即自动回切。

**关键结论：** 只有"异常期间"的 Provider 才会被后台探测（约每 2 分钟 1 次 `GET
/models`），恢复即停；**健康 Provider 无任何后台探测流量**。控制台的 `nextRetryAt`
即下一次重探时间。

### 5.4 Cloudflare 域名的注意事项
若 `baseUrl` 是你的 Cloudflare 隧道域名：异常期间约 30 次/小时的 `/models` 探测量
很低，不会因频率触发 Cloudflare 侧封禁。真正需要担心的"网络管控封禁"通常是域名/边缘
IP 被 GFW 识别，和请求频率无关。如需降频，可调大 `providerFailoverRecoveryInterval`
（`provider_failover.go`）。另需知悉：网关自身公网隧道健康探测 `healLoop`
（`internal/tunnel/manager.go`，默认每 15s 打 `/__health`）是一直在跑的、频率更高。

---

## 6. 故障转移（多 Provider 备选）

给 API Key 配置 `fallbackProviderIds` 后：主 Provider 失败（同 5.2 判定）会自动切到
下一个备选；前置 Provider 恢复后由 5.3 的回切逻辑自动切回。链路见
`executeProtocolFlowWithFailover`（`internal/gateway/provider_failover.go`）。

备选模型规则按协议区分：

- **与主 Provider 同协议**：请求里的模型名优先原样带给备选；若备选的模型目录里没有该模型
  且配置了 `defaultModel`，会用备选自己的默认模型兜底。
- **当前 Provider 支持客户端协议**：普通模型优先按客户端协议直通；`ProtocolSupport` 已实测支持的
  多协议上游会在当前 Provider 内先尝试同协议直通。直通失败且尚未向客户端提交内容时，才回退
  到该 Provider 自动维护的兜底协议做转换。Gemini 型号与 GPT/o 系列例外：它们先走模型原生
  Gemini / Responses 协议，客户端协议不同由网关转换。
- **模型级协议健康记忆**：网关按 `Provider × Model × 客户端协议 × 上游协议 × 能力`
  （stream/tools/thinking）记录协议合同错误、短期冷却和已学稳定接口。只有 404/405、模型不支持、
  schema 不匹配或响应形状错误才允许在同一 Provider 内换一次协议；鉴权、限流、超时、上下文超限
  和客户端断开不会触发换协议。单请求最多两次协议尝试，成功后会复用稳定接口并固定同会话协议。
  持久化键为 settings 的 `modelProtocolHealthV1`，只保存 Provider/模型/协议/能力等路由元数据，
  不含密钥或请求正文；Base URL、端点、`protocolSupport` 或 Provider 脚本变化会自动使旧记录失效。
- **当前 Provider 不支持客户端协议**：网关自动做协议转换，不要求用户锁定模型。
  `fallbackModels` 与 `fallbackProviderIds` 按位置对齐，是每个链路行的固定模型（旧客户端仍可发送
  `fallbackModelOverrides`，读取时会按 Provider 首次出现归一化）；未配置时仍按
  “请求模型 → 备选目录 → 备选默认模型”的顺序自动解析。同一 Provider 可以重复出现在不同行，
  每行保留自己的固定模型。

### 6.1 尝试顺序：整条链都可以回头试
一次请求先把链路过滤成**候选集**（`failoverAttemptOrder`，`internal/gateway/provider_schedule.go`）：
被撤销授权的、被禁用的都不进候选；跨协议备选不会因为没锁模型而被排除，协议转换由网关负责。
被标"异常"的候选排到最后但**不会被丢掉**（异常来自一次真实失败或探测，可能已经过期，
而它有时是唯一能服务该模型的账号）。

Key 的 `activeProviderId`（粘滞）只决定起点：链被旋转成"粘滞的那条在最前"，因此
既不会每次都回去骚扰首选，又能在粘滞备选也失败时**在同一请求内回头试前序 Provider**。
旧实现是从粘滞下标一直往后走，停在链尾，前序 Provider 要等 5.3 的回切探测（最长 2 分钟）才用得上。

Provider 的使用顺序完全由 Key 的调度规则决定：首选、备选、会话 pin、`rotate` /
`least_used` / `spread` 等选出的顺序不会因为协议是否可直通而改变。协议直通/转换只在
**当前被选中的 Provider 内部**判断，不参与 Provider 之间的排序。

### 6.2 会话粘性（prompt cache 优先于均衡）
`ActiveProviderId` 是 Key 级的，一把 Key 同时跑几个 Agent 时会互相顶掉，
每次换账号都把上游已经建好的 prompt cache 作废。现在按会话记：

- 会话标识取自请求自己报的身份：`Session_id` / `X-Session-Id` / `X-Claude-Code-Session-Id` 头，
  body 的 `session_id`，`metadata.session_id`，Claude Code 的 `metadata.user_id` 里
  `_session_` 之后的后缀，以及 Codex 用来路由缓存的 `prompt_cache_key`（`requestSessionID`，
  `internal/gateway/provider_affinity.go`）。裸 `user_id` 不算会话，它把多个会话合在一起。
- 哈希成 `keyID + 首选 Provider + 调度模式 + 完整备选链 + session` 的摘要后查 pin 表
  （纯内存，30 分钟滑动过期，上限 1 万条）。谁回答了这一轮，pin 就跟到谁；pin 指向的
  Provider 挂了或已不在链上，pin 立刻作废。改首选、切换调度模式、增删备选或调整备选
  顺序都会生成新的命名空间，旧 pin 不会继续压过新配置；空的默认模式与显式 `order`
  共用同一命名空间。`spread` 模式下窗口放宽到 2 小时，并在请求发出前先占位，避免两个
  同时开场的新会话都读到空表而挤到同一个账号。
- 优先级：**会话 pin > 调度模式 > Key 粘滞**；`provider_index` 的 `pN` 行绑定例外，它优先于
  会话 pin 与 Key 粘滞。pin 生效的那一轮不回写 `activeProviderId`，
  否则两个会话会把 Key 级粘滞来回抖动、每请求一次落库写。
- 每个 Key 有「会话粘滞」开关（`sessionAffinityDisabled`，控制台在调度模式旁）。关闭后
  既不读取也不写入会话 pin，`order` 模式也不再以 Key 粘滞位为起点：每一轮都从配置的
  链路优先级重新选择。已有 pin 不删除，重新开启后在有效期内继续生效；`provider_index`
  本来就不读取粘滞，开关只留给切回其他模式时使用。
- 没带任何会话标识的请求行为不变，仍走 Key 级粘滞（除非上面的开关已关闭）。

### 6.3 调度模式 `scheduleMode`
Key 级（也可存进"方案" `KeyProfile`，切方案一起切），空 = 现状：

| 值 | 行为 |
| :-- | :-- |
| `` / `order` | 按链路顺序，粘滞的 Provider 排最前 |
| `rotate` | 每个请求换下一个候选，内存游标，重启从头开始 |
| `least_used` | 在飞请求数最少的先用，其次看近 6 分钟实际处理过的 token（**缓存命中不计**） |
| `quota` | 额度余量多的先用，数据来自额度面板已缓存的快照（Claude / ChatGPT / Cursor / 智谱 / DeepSeek / OpenCode Go），读不到的排在中位，**绝不在请求路径上打上游** |
| `spread` | **会话分散**：新会话落到「当前挂着的活跃会话数最少」的账号，同数再按在飞/近 6 分钟负载、最后按链路顺序；定下后由会话 pin 钉住，两小时滑动。两个会话两个账号就各占一个，失败照常沿链漂移并改钉到新账号 |
| `provider_index` | **按行绑定**：`pN[1m]` 与 `pN[4m]` 都只请求第 N 行，不读取或写入会话粘性；兼容旧客户端的裸 `pN`，以及固定命中第 1 行的 `default` / `default[1m]`。同一 Provider 可重复成多行并各锁不同模型，超出当前链路的行号返回 400。客户端直接发送具体模型名时，先匹配锁定行或目录 Provider；若模型或匹配行不可用，才按配置的 Provider + Model 行顺序依次转换兜底，并在日志显示 `原模型 -> 实际模型`。 |

Codex 序号绑定模式的一键配置默认选 `p1[1m]`。模型选择器固定显示 `p1[1m]`～`p6[1m]`，再显示 `p1[4m]`～`p6[4m]`，不按已配置行数截断；`default[1m]` 和真实模型的元数据仍保留，供后台记忆和已有会话使用。`[1m]` / `[4m]` 分别给客户端声明 `1,000,000` / `4,000,000` token 名义窗口，**不会扩大上游实际能力**。
`/v1/models`、`/openai/v1/models`、`/anthropic/v1/models` 仍列出真实模型、`default` / `default[1m]` 和 Key 自定义模型；序号绑定时再注入上述两组，不新增裸 `pN`。Claude Code 的一键配置在序号绑定模式下默认写 `p1[1m]`，其模型选择器可选 `p1[1m]`～`p6[1m]`，与 Codex 的默认入口对齐；Claude Code / Claude Desktop 的扩展窗口仍按它们支持的 1M 档识别。

**Codex 子 agent 版本按目录行控制**：`provider_index` 的 `pN` / `default` 是硬绑定单行，主、子 agent 省略 `model` 时会命中同一个 `pN`，因此模型目录给这些行写 `"multi_agent_version": "v2"`；`order` / `rotate` / `least_used` / `quota` / `spread` 可能沿 Provider 链故障转移，`provider_index` 下直接请求的具体模型名也允许兜底，所以这些目录项写 `"v1"` 使用明文经典委派。手动在 `config.toml` 写 `[features] multi_agent_v2 = true` 会覆盖目录值；若要保留按调度模式区分的行为，不要全局打开它。修改模型目录后需完整重启 Codex app-server / Desktop 才会重新读取。

**OpenCode Go 的 4M 模型**：把网关密钥某一行固定到 OpenCode Go 的 `subq-savant-1.4-free`，再在 Codex 选择同一行的 `[4m]`。该模型的真实目录窗口为 `4,194,304` token，且只走 `https://opencode.ai/inference/go/openai/v1/responses`。网关识别后自动选择该端点，保留 Go 凭据和稳定会话头；Codex 的 `function_call` 与 `function_call_output` 一并按原生协议回传，避免旧 Chat 兼容层拒绝工具输出。现有的 `…/zen/go/v1` Provider 地址可以不改，其他模型继续使用各自的协议。

**模型目录上限与请求预算不同**：OpenCode Go 的 `GET /inference/go/v1/models` 为该型号同时声明 `limit.context=4194304` 和 `limit.output=4194304`。这是目录上限，不代表任意请求都能生成同样多的 token。网关当前通用模型目录采用按型号及窗口推导的输出预算（例如 ≥1M 的常规兜底为 `128000`），不是对厂商上限的实测；也不会因目录值变大而替原生 Responses 请求注入一个 4M 上限。

普通 `gpt-*` 在厂商或上游没有给出更大窗口时按 272K 发布，`gpt-5.5`、`gpt-5.6` 等有明确更大规格的模型仍保留其声明窗口。
切换调度模式或调整备选链路后再次点击「一键写入本机（Codex CLI + Desktop）」，即便 `config.toml` 本身未变化，也会同步对比并刷新 `lpg-model-catalog.json` 与 `auth.json`。
同时会自动清除 `config.toml` 中的 `default_subagent_model` / `[agents.<role>].model` 以及 `~/.codex/agents/*.toml` 里硬编码的独立 `model` 覆写（先备份再清理），确保 Codex 所有子 agent 统一继承当前主对话所使用的模型；并将 `[memories]` 的 `extract_model` / `consolidation_model` 统一设为 `default[1m]`（若无 `[memories]` 表则自动补充，保留 `generate_memories` / `use_memories` 等开关），兼容所有调度模式。
同时会在 `~/.codex/AGENTS.md` 智能维护带版本与调度模式标记的受控区块（`<!-- LPG-CODEX-AGENTS:BEGIN --> ... <!-- LPG-CODEX-AGENTS:END -->`），提示模型调用 `spawn_agent` 时省略 `model`（不要填 `"default"`）以继承主对话模型：支持随调度模式或规则版本原地升级，自动将此前手工添加的旧规则迁移为受控块、识别用户自写的等价规则不重复追加，并在执行「还原为官方 provider」脚本时一并清理该受控块。

非法取值在保存时被拒绝（`normalizeScheduleMode`），不会静默退化成 `order`。

### 6.4 首包超时（假死的上游换掉，而不是拖死）
Provider 上的 `firstPacketTimeoutSec`：网关等这台**响应头**的最长时间，超时即放弃这次尝试、
继续下一个候选。定时器只管到响应头到达为止，所以开播之后思考两分钟的模型不会被误伤
（`doUpstreamHTTP`，`internal/gateway/upstream_timeout.go`；上限 600s，0 = 使用网关默认 600s）。

实现上它返回的是自定义错误而不是 `context.Canceled`——后者会被 5.2 的判定当成
"客户端已经断开"而停止 failover。专用接口保存：`POST /__providers/{id}/first-packet-timeout`
`{"seconds": N}`（Provider 的 PATCH 是增量的，数字 0 分不清"没传"和"关掉"）。

### 6.5 并发闸门（先由网关拒绝，别让厂商判你异常）
Provider 上的 `maxConcurrentRequests` + `queueWaitSeconds`：

- 超出的请求**在发出前**被拒，返回 429 且带 `Retry-After`；若链上还有别的候选，
  先自动换过去，换不出去才把 429 交给客户端。
- 被闸门挡住**不算 Provider 故障**：不写软故障计数、不标"异常"，忙碌的健康账号不会被误判。
- `queueWaitSeconds > 0` 才排队，等不到位置同样 429；排队用广播唤醒，等待者超时或客户端断开都会退出队列。
- 专用接口：`POST /__providers/{id}/concurrency` `{"maxConcurrentRequests": N, "queueWaitSeconds": N?}`，
  上限 1000 / 排队上限 60s；把上限清 0 时排队秒数一并归零（`internal/gateway/provider_lanes.go`）。

### 6.6 调度轨迹（为什么是它、换了谁）
每次请求把决策过程记进请求日志的 `analysis` 里（与上下文统计同一个 JSON，无需新表）：
`scheduleMode` / `candidates`（排好序的候选）/ `sessionPinned` / `attempts[]`
（每个候选：provider、model、status、`reason`、耗时、`deferred` 回答被丢弃、`skipped` 根本没发出）。
控制台在 API 日志详情的「调度轨迹」里逐条列出；主表 Provider 列还会直接显示红色的「失败 N」：
只要某次请求真的有候选发出过并失败（HTTP 非 2xx、直通失败、连接错误、首包超时、回答被丢弃），
不必点开详情就能看到失败次数，悬停可看每个失败候选的 Provider、模型、状态码和错误摘要。
被跳过（未授权/未锁定模型）或客户端主动断开的不算失败。早于该功能的日志没有这些字段，
页面直说"未记录"，不补一个看起来像真相的空链。reason 取值见 `internal/gateway/schedule_trace.go`。

### 6.7 等待上游首包时的 SSE 心跳
流式请求（包括下游网关经 `/__peer/chat/completions` 的直通）如果 10 秒内还没等到上游任何响应，网关会先向下游提交 `200 + text/event-stream`，之后每 15 秒写一条 `: ping` 注释帧，直到上游真正开始返回。这样 Cloudflare 等反代不会把长时间静默的源站连接当成空闲连接掐掉。

代价是响应已提前提交：若上游随后失败，客户端收到的是对应协议的 SSE error 帧，而不是原始 HTTP 状态码；快速请求仍在 10 秒宽限内走普通 HTTP 错误与故障转移路径。心跳本身不计入 TTFT。

响应头由预流心跳包装器单独缓冲，真正提交正常响应的 `WriteHeader`、`Write` 或 `Flush` 时才在锁内一次性合并到底层 writer；后台心跳只写固定的 SSE 头。这样上游响应头复制与超时心跳不会并发修改同一个 `http.Header`。

---

## 7. 自注册（Self-Registration）——为轮转 URL 的自建后端准备

当你的上游跑在一个会变动的反代/内网穿透地址后面（如 quick tunnel 每次重启换 URL），
可以让上游自己的脚本在地址变化时回填 `baseUrl` / `apiKeySource`，无需登录控制台。

> 仅支持 `api_key`（Bearer）类型；OAuth 类 Provider 会被明确拒绝。

### 7.1 生成自注册令牌（控制台会话鉴权，owner/admin）
```
POST /__providers/{id}/self-register-token
→ { "token": "<原始令牌，仅此一次可见>", "preview": "....abcd", "createdAt": ... }
```
令牌仅在生成时返回一次，不可再取回；重新生成会使旧令牌立即失效。撤销：
```
POST /__providers/{id}/self-register-token/revoke
```

### 7.2 机器侧回填（仅用自注册令牌鉴权，无 Cookie/CSRF）
```
PATCH /__providers/{id}/self-register
Authorization: Bearer <自注册令牌>
Content-Type: application/json

{
  "baseUrl": "https://new-address.example.com/v1/chat/completions",
  "apiKeySource": "literal:sk-...",     // 可选
  "protocol": "openai_chat",             // 可选：openai_chat|openai_responses|claude
  "authHeader": "Authorization"          // 可选；改 protocol 未给时按惯例推导
}
```
- 四个字段至少提供一个。
- `baseUrl` 有 SSRF 防护（`validateSelfRegisterBaseURL`）：必须 http/https，且不允许
  loopback / 私网 IP / `localhost` / `*.local` / `*.internal` 等内网目标。
- 成功回填后会自动清除该 Provider 的"异常"标记。

### 7.3 协议 conformance（推荐）与旧自检
机器侧用自注册令牌调用：
```
POST /__providers/{id}/self-check/conformance
Authorization: Bearer <自注册令牌>
```
按 Provider 当前 `protocol` 跑一套用例：

| id | 级别 | 含义 |
| --- | --- | --- |
| `models` | required | `/models` 鉴权连通 |
| `nonstream_shape` | required | 非流式 JSON 形状 + 可提取助手文本 |
| `stream_shape` | required | SSE 事件序列（Chat 需 `[DONE]`；Responses/Claude 需对应事件） |
| `usage_fields` | recommended | usage 字段齐全（Responses 需 `input_tokens_details.cached_tokens`，即使为 0） |
| `cache_hit` | recommended | 两轮探测是否回报 cache 命中 |

返回要点：`success`/`passedRequired` 表示必过项全过；`passedAll` 含建议项；`cases[].hint` 给出修复提示。  
脚本应改完再重跑，直到 `success=true`（不要在网关侧重试死循环）。

控制台会话可用：`POST /__providers/{id}/conformance`（owner/admin）。

兼容旧接口（仍可用）：
```
POST /__providers/{id}/self-check/health   # 连通性+鉴权
POST /__providers/{id}/self-check/chat      # 端到端对话（固定 prompt）
```

---

## 8. curl 速查

创建（管理员，示例走控制台内部接口）：
```
POST /__providers
{ "name":"MyUpstream", "protocol":"openai_chat",
  "baseUrl":"https://api.example.com/v1/chat/completions",
  "apiKeySource":"literal:sk-...", "authHeader":"Authorization",
  "defaultModel":"gpt-4o" }
```

测试可用性：
```
POST /__providers/{id}/test
```

机器侧自注册（轮转地址回填）：
```
curl -X PATCH https://<网关公网域名>/__providers/<id>/self-register \
  -H "Authorization: Bearer <自注册令牌>" \
  -H "Content-Type: application/json" \
  -d '{"baseUrl":"https://new.example.com/v1/chat/completions"}'
```

---

## 10. 成本账本（价格表）

网关按自己的价格表给每次请求算成本，让用量页能回答「这周花了多少」。价格由操作员
按厂商公布的费率卡录入，**不是账单**，也不会去抓第三方价目表：这个网关前置的大多是
编程套餐、订阅登录和国内中转，任何公开按 token 报价的表都盖不住它们，而猜出来的单价
会被静悄悄加进总额——比「没有价」危险得多。

- 单位：**美元 / 百万 token**，四档互斥：`inputUsdPerMTok`（未命中缓存的输入）、
  `outputUsdPerMTok`、`cacheReadUsdPerMTok`、`cacheWriteUsdPerMTok`。
- 键是 `providerId + modelId`，`modelId: "*"` 是该 Provider 的默认档，具体模型行优先。
- 我们记的 `inputTokens` 已包含缓存读与缓存写，计价时**必须先减掉这两块**再按
  未缓存单价算，否则同一批 token 被计两次（`costOf` 有专门的回归测试钉住这点）。
- 跨协议转换（`Chat ↔ Responses`、`Claude ↔ Responses`、`Gemini ↔ Chat/Responses`，含流式、
  非流式及中断收尾）会完整透传缓存读取（`cached_tokens` / `cache_read_input_tokens`）与
  缓存写入（`cache_creation_input_tokens`），非流式 `Gemini -> Chat` 亦按同一口径记录缓存，
  确保下游网关与本机账本不漏算缓存命中。
- 成本在请求结束时算定并落到请求日志（`costMicros` + `priced`）与永久日桶
  （`cost_micros`、`cache_write_tokens`、`priced_count`），所以事后改价不会重写历史
  请求的成本；升级之前的历史数据没有成本列，页面显示「未计价」而不是 $0.00。
- 上游缺少用量时，API 日志和诊断显示「未知」、逐条 CSV 留空；统计仍计请求数，但不按
  请求体或截断的 SSE 副本估算 token，也不计价或参与历史补算。明确上报的零用量仍是 0。
- 日桶同时记 `priced_count`（有可用上报用量且按价格行计价的请求数）。**成本总额只累加已计价的那部分**，
  所以金额必须和覆盖率一起读：控制台在 KPI 角标上写「部分未计价」，把「大半没设价」
  显示成「很便宜」是这本账最不能犯的错。
- 积分制订阅（Qoder / WorkBuddy 等）**不要**填美元价：留空即未计价。

接口（管理员）：`GET /__prices`、`POST /__prices`（整体 upsert）、
`DELETE /__prices/{providerId}/{modelId}`、`POST /__prices/backfill`（按当前价格表补算指定日期区间内
`priced=0` 的历史请求并同步累加进 `usage_daily_buckets`，绝不重写已有 `priced=1` 的记录）。删除 Provider
时它的价格行随之下架（全量保存时清理），避免回收后的 id 继承到别人的单价。

控制台（用量页 & 模型列表）：

- 概览多一张「区间已计价成本」KPI，附覆盖角标与「已计价的每次」均价；份额口径可切到
  **成本份额**，Provider 环图、协议环图、模型排行与密钥/用户排行一起换轨，没有金额的
  行显示 `—`，不写 `$0.0000`。
- **成本报表（BI）Tab**：直接读取预聚合的 `provider_model` / `key_provider_model` 日桶（`byProviderModel`），
  提供「按 Provider 分组展开 → Model 明细」与「平铺二维表」视图、搜索/仅看已计价/排序、管理员快捷设价，
  并严格区分三态费用（未计价留空/`—`、部分计价带覆盖角标、$0 已计价显示 `$0.0000`）。
- 走势图的每日气泡里带当天成本与覆盖率。
- 头部「价格表」打开录入面板：单价按最多 6 位有效小数展示（去掉末尾多余 0，避免 `0.003`、`0.075`
  被两位小数截成 `0.00`），输入框使用 `step="any"`；并内置「补算区间未计价」入口，可一键把保留日志中
  `priced=0` 的请求按当前价格补算入账并实时刷新统计。普通用户看不到入口（`/__prices` 是管理员接口）。
- **模型列表 → 设置**弹窗（管理员）：除配置上下文窗口外，也支持显式覆盖单模型「最大输出上限」（保留上游 `/models` 返回的 `limit.output` / `max_output_tokens` / `max_tokens` 并持久化到 SQLite，模型列表与卡片同步展示，仅作用于 Claude/Trae 默认 `max_tokens` 下发与上下文压缩预留），并集成四档美元单价配置，支持在「全局（*）」与
  「仅当前 Provider」间切换作用域，按 `lookupPrice` 四级优先级回显当前生效来源与单价。
- API 日志的请求详情里成本是一枚 chip：`$0.0270` 或「未计价」，鼠标悬浮说明「按请求结束时
  的价格表算出，改价不回算」。日志密集表刻意不加第 14 列——列宽是按不横向滚动倒推的，
  成本在详情、日聚合与 CSV 里给。
- CSV 导出（概览与成本报表）均带「已计价成本 USD」与「已计价请求数」两列，并额外导出「Provider × 模型成本」分段。

> 加成本列时踩过的坑：日聚合的成本要穿过十几个「一行一行累加」的合并循环，漏一个不报错，
> 只是那一维的金额静默变 0。`internal/monitor/usage_cost_test.go` 与
> `internal/store/model_prices_test.go` 因此把每个维度、每别名合并（`MergeModelDayStats`）
> 和按密钥下钻视图（`UsageStatsRangeForKeys`）都逐一断言了金额，而不只是总数。

---

## 11. 每密钥额度

密钥可以自己带一份预算，用完就在网关被拒，不再打到上游。它是**治理闸门**，不是预付费钱包：
目的是「这把 Key 今天最多花这么多」，不是精确计费。

- 三个字段一起才有意义：`quotaWindow`（`day` / `month`）、`quotaTokens`、`quotaCostMicros`。
  两个上限都是 0 时窗口一并清空（不门控任何东西的窗口只是界面噪声）；设了上限却没给窗口一律
  **400 拒绝**，因为这种配置只能回一个「不知何时恢复」的 429。
- 窗口按**网关本机时区**的日历重置：日本地 0 点、月 1 号 0 点，上界独占。生产 VPS 是
  `TZ=Asia/Shanghai`，所以「每天 0 点重新开始」就是他会对用户说的那句话；用 UTC 日界会让
  +08:00 的部署早上 8 点才"新的一天"。
- 判定口径与用量页一致：**输入（已含缓存）+ 输出**。`InputTokens` 落库时已归一化，
  所以额度计算绝不再加 `CacheTokens`，否则缓存命中的那部分被算两遍。
- **入口只预扣 prompt**：请求的 prompt 在入口就能估出来（字符类估算，中文按约 1 token/字，
  不用 `bytes/4`——那会把中文 prompt 少算约 4 倍），而回答的 token 与成本要等上游结束才知道。
  所以一波并发的超出量是「这些在途请求真实产生的量」，下一个请求即被拒。预扣在响应结束后释放。
- 成本额度只跟**已完成**的已计价用量比较：在途请求还没有价格。上游没设价格行时成本恒为 0，
  这条上限永远不会触发，所以要用成本限额最好同时给一个 `quotaTokens`。
- 拒绝是 429 + `Retry-After`（到重置的秒数）+ `X-Quota-Reset-At`（RFC3339），响应体按**客户端
  协议**形状写（Claude 用 `{"type":"error"}`，OpenAI 两种用 `{"error":{...}}`）。它走
  `errKeyQuotaExceeded` → `upstreamErrorStatus`，**不会**被当成上游故障：不换账号（换到哪个
  Provider 都会被同一把 Key 拒）、不把账号判死、不扣上游的额度。
- 拦截点在 `executeProtocolFlowWithFailover` 开头（Chat / Responses / Claude / compact 四条流
  共用一处），`/v1/images/generations` 走自己的路径所以单独门一次；`/v1/messages/count_tokens`
  不打上游，不门。
- 额度只能**管理员**设置：普通用户给自己提预算就是权限提升。`PATCH /__apikeys/{id}` 是部分更新，
  三个额度字段没出现在请求体里时从当前密钥带回（脚本调用不像控制台那样重发全部字段）。

顺带修掉一个同类的老坑：`PATCH` 不带 `enabled` 从前等于把它写成 `false`，密钥会**静默停用**；
停用的密钥在 token 解析阶段就不匹配了，于是流量不再报 401，而是落到路由的默认 Provider 上继续跑。
现在缺省即保留原值，`key_quota_test.go` 钉住这一点。

窗口用量从监控的日桶读（`KeyWindowUsage` 只走窗口内的几天，不重建控制台快照）；重启后由
`usage_daily_buckets` 回填，所以额度不会被一次重启洗白。

## 12. 本级管理员明文查看密钥

- `/__state` 及 `GET/POST/PATCH /__providers` 始终对 `apiKeySource` 脱敏（只保留 `apiKeyConfigured: true/false`），不会在公共状态快照或浏览器本地缓存中暴露密钥。
- 新增仅限**本级管理员**调用的凭据查询接口：
  - `GET /__providers/credentials`：批量返回本级所有本地 API Key / 自定义连接器 Provider 的 `apiKeySource` 与 `resolvedKey`；
  - `GET /__providers/{id}/credentials`：返回单个本地 API Key / 自定义连接器 Provider 的明文配置与解析结果。
- 安全边界：
  - 普通用户（含自建 Provider 的所有者）及非管理员自定义角色均返回 `403`；
  - 对端互联 Provider（`authType = "peer"`）、OAuth / 订阅类以及 `self_register` 一律返回 `403`（批量接口也会剔除）；
  - `/__providers/{id}/auth-preview` 对 `authType = "peer"` 同样返回 `403`。
- 控制台仅在「输入 Provider」**编辑弹窗**中对本级管理员按需拉取并明文展示本级 API Key（含一键复制；`env:VAR_NAME` 会保留配置源并额外显示当前解析后的明文），Provider 卡片/列表预览保持简洁不展示密钥。

## 13. 代码索引

- 结构与常量：`internal/domain/types.go`
- 鉴权注入 / 密钥解析：`internal/gateway/server.go`（`applyProviderAuth` / `resolveProviderAuth`）
- 模型地址推导：`internal/gateway/server.go`（`deriveModelsURL` / `fetchProviderModels`）；模型列表窗口解析同时兼容 `limit.context` / `limit.input`（OpenCode Go 等格式）
- OpenCode Go 路由与会话头：`internal/gateway/opencode_zen.go`（`openCodeGoModelProtocol` / `applyOpenCodeGoOpenAISessionHeaders` / `openCodeGoNativeResponsesModel`）
- 异常判定与后台重探：`internal/gateway/provider_failover.go`
- 流式直通与终态防误判：`internal/gateway/passthrough_stream.go`（`streamPassThroughResponse` 在终态帧已交付客户端后，不再因客户端随后正常断链而将 `200` 误判为 `499` 已取消）
- 流错误日志：优先从实际发出的 SSE 识别错误，即使错误帧超过前 256 KiB 日志副本也保留脱敏摘要。已发出的 HTTP 状态不改；API 日志显示「流失败」，筛选与汇总将它归入故障类。返回错误帧后不再追加 HTTP/JSON，`max_output_tokens` 导致的正常终止不归为流故障。
- 候选排序 / 会话粘性 / 负载与额度 / 并发闸门 / 轨迹：`internal/gateway/provider_schedule.go`、
  `provider_affinity.go`、`provider_load.go`、`provider_lanes.go`、`schedule_trace.go`
- 首包超时：`internal/gateway/upstream_timeout.go`（在 `doHTTPWithTiming` 内生效）
- 成本账本：`internal/gateway/pricing.go`、`internal/store/model_prices.go`
- 每密钥额度：`internal/gateway/key_quota.go`（窗口 / 预扣 / 429 形状），
  `internal/monitor/usage_key_window.go`（窗口用量读取）
- 后台恢复循环启动：`internal/app/runtime.go`（`StartProviderFailoverRecovery`）
- 自注册 / 自检 / conformance：`internal/gateway/provider_self_register.go`、`provider_conformance.go`
- thinking 签名整流器：`internal/gateway/thinking_rectifier.go`

> 后台自动请求策略：监控轻探测（已排除 `authType=peer` 对端互联成员）、后台额度/Token 刷新、故障转移恢复探测、网关互联定时同步、保存 Provider 时自动协议探测、页面额度自动轮询及桌面端自动更新均**默认开启**以保证完整体验，同时全部在「监控中心 → 设置」或「桌面端更新设置」提供独立开关可随时关闭（热生效）。
