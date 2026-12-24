<p align="center">
  <img src="web/public/logo.svg" width="104" height="104" alt="LLM Protocol Gateway">
</p>

<h1 align="center">LLM Protocol Gateway</h1>

<p align="center">
  把 <b>OpenAI Chat / OpenAI Responses / Claude / Gemini</b> 四种协议、<br>
  API Key、官方订阅、第三方中转，统一收敛成一个<b>可控、可观测、可容灾</b>的网关。
</p>

<p align="center">
  <a href="https://yangyongyongyong.github.io/llm-protocol-gateway/">介绍站</a> ·
  <a href="#-界面预览">界面预览</a> ·
  <a href="#-核心能力">核心能力</a> ·
  <a href="#-下载与安装">下载</a> ·
  <a href="#-快速开始">快速开始</a> ·
  <a href="#-部署">部署</a> ·
  <a href="#-文档">文档</a> ·
  <a href="#-开源协议">开源协议</a>
</p>

---

## 它解决什么问题

- **协议对不上**：客户端只会说 OpenAI Chat，上游只给 Claude / Gemini / Responses —— 网关按 12 条协议矩阵全部做 1-hop 直接转换，转换逻辑统一沉淀在网关。
- **账号很分散**：官方 API Key、Claude/ChatGPT/Cursor 订阅、Qoder/Trae/ZCode/WorkBuddy 等账号，统一成同一套 Provider 与密钥体系。
- **总要手工切**：一个上游限流、封号、掉线，整条链路就断 —— 网关带备选链、冷却、回切探测与会话粘性。
- **花了多少说不清**：按模型配置价格表，逐请求记账到微美元，配合每密钥额度与用量分析，把成本和配额都摊在明面上。

一套 Go 核心，同一份前端，既可跑成 **Docker / K8s 服务**，也能打包成 **macOS 菜单栏 App**。

---

## 🖼️ 界面预览

> 截图取自真实运行的网关，账号邮箱、组织名、用户名、服务器地址等已做脱敏替换，请求量与金额保留原值。

### 输入 Provider：一个页面看清所有上游

卡片直接展示订阅额度、刷新时间、可用状态与失败原因；顶部可按连接方式筛选，勾选后可批量导出/导入（含 OAuth 凭据），也能对单个账号做模型同步、对话测试和签到。

![输入 Provider](docs/images/input-providers.png)

### API 密钥：一个 Key，多套转发方案

同一个密钥可保存多套完整方案（首选 Provider、备选链、模型映射、思考深度），点选即时生效；右侧四个页签分别管理转发方案与容灾链路、绑定关系与模型覆写、客户端配置与调用示例、额度与用量治理。

Claude Code 与非序号绑定的 Codex 一键配置默认使用 `default[1m]`。使用「Provider 序号绑定」时，Codex 和 Claude Code 的一键配置都默认选 `p1[1m]`；Claude Code 可在其模型选择器中使用 `p1[1m]`～`p6[1m]` 固定命中 Key 链路第 1～6 行。Codex 模型选择器还额外提供 `p1[4m]`～`p6[4m]`。`[1m]` / `[4m]` 是客户端上下文窗口标记，同一序号的窗口变体固定命中同一行，实际可用窗口仍取决于该行模型；同一 Provider 可重复占多行并分别锁定模型。旧版客户端仍可请求裸 `pN`，不再注入菜单。网关的 `/v1/models`、`/openai/v1/models`、`/anthropic/v1/models` 也会公布相关保留名、Key 固定模型、模型别名两端和各行固定模型。普通 `gpt-*` 模型未声明更大窗口时按 272K 处理。Codex 模型目录还会给 `provider_index` 的 `pN` / `default` 行声明 v2 子 agent；其他可能跨上游故障转移的目录项保持 v1。

![API 密钥](docs/images/api-keys.png)

### 接入地址：四种协议的端点与试跑命令

OpenAI Chat、OpenAI Responses、Claude、Gemini 四个端点集中展示，附局域网/公网地址和可直接粘贴的 `curl` 示例。

![接入地址](docs/images/output-providers.png)

### 用量统计：请求、Token、缓存与成本

按区间统计请求数、Token、缓存命中率、首字延迟与往返耗时；成本卡片同时标注计价覆盖率，未计价的请求不会被写成 $0。网关互联流量还会按「下游网关」单独聚合，支持今天 / 本月 / 自定义区间，并随概览永久保留。

![用量统计](docs/images/usage-stats.png)

### API 日志：全链路逐请求追踪

记录密钥、请求/实际模型、推理强度、账号、协议、输入输出、缓存读写、耗时与成本；顶部给出当前页的调度决策摘要（尝试、失败、未发请求）。客户端主动断开记为 `499`，在日志中以中性「已取消」展示并单独筛选，不计入 4xx 异常。

点右上角「列设置」可勾选要显示的列，拖动把手或点上下箭头调整表格从左到右的顺序；至少保留一列。「恢复默认」会还原全部列及其原始顺序。修改立即生效，同一账号在当前浏览器或桌面端刷新后仍保留，只影响列表展示，不改变请求日志内容和记录规则。

右上角同时提供「实时低延迟 / 护盘节流」刷新模式切换与「立即刷新」按钮：默认「实时低延迟」通过 `GET /__logs/stream` SSE 在请求完成后立即增量显示新日志（无新请求时不产生刷盘与查询）；切换到「护盘节流」则改为低频轮询且后台轮询不强制刷盘（`noFlush=1`），保持 60 秒攒批落盘以减少磁盘写入。

输入 Provider 支持管理员侧分组：分组只用于归类、筛选和批量移动，不影响 Provider 可见性或用户授权；普通用户仍由用户在「用户管理」中直接分配具体 Provider。详见 [Provider 分组](docs/provider-groups.md)。

![API 日志](docs/images/traffic-logs.png)

### 监控中心：集群拓扑、SLA 与实时事件流

总览页把调用端构成、上游集群、SLA、请求分布与集群健康度放在一屏；账号矩阵、告警中心、事件流、规则引擎、调度设置分别成页。

![监控中心](docs/images/monitoring-overview.png)

事件流把请求、探测、自动签到、系统内核事件合成一条时间线，可按类型过滤，并保留原始 payload 便于复盘。

![事件流](docs/images/monitoring-events.png)

### 模型列表：所有模型一屏检索

汇总所有 Provider 的模型，支持按名称/正则搜索、按能力过滤（思考、视觉、长上下文、免费档），也能按 Provider 筛选和复制模型名。

![模型列表](docs/images/models.png)

---

## ⚙️ 核心能力

### 1. 四协议互转，12 条转换路径

| 入站 \ 出站 | OpenAI Chat | OpenAI Responses | Claude | Gemini |
| --- | --- | --- | --- | --- |
| **OpenAI Chat** | 透传 | 转换 | 转换 | 转换 |
| **OpenAI Responses** | 转换 | 透传 | 转换 | 转换 |
| **Claude** | 转换 | 转换 | 透传 | 转换 |
| **Gemini** | 转换 | 转换 | 转换 | 透传 |

- 协议相同直接透传，不同则按四协议矩阵全部走 1-hop 直接转换（含 `Chat ↔ Gemini`、`Claude ↔ Gemini`、`Responses ↔ Gemini` 及 `Claude ↔ Responses`），完整保留缓存读写、工具调用、thinking signature、图像与流式终止帧，并均有回归测试覆盖。Responses→Gemini 的签名/工具元数据按 Provider + Session 保存，真实 Gemini `functionCall.id` 会逐字保留；`previous_response_id` 只带工具结果时会从 shadow 整组补回对应的并行 function call，避免跨会话签名复用、孤儿 tool result 和并行调用被拆散。
- 自定义/本机 Gemini Provider 会收到网关的 `X-Gateway-Session-Id`，用于把同一运行时会话粘滞到签发签名的原后端的 pod 与 api-key；该内部标识不会发往公网 Gemini。Provider 只负责 Ocean 传输兼容，不删除签名、不展平工具历史。
- 原签名后端不可用时，网关只对已经登记为旧签名后端的 `functionCall` / `functionResponse` 做一次“已完成”文本化并重试一次；恢复边界按会话保存，新产生的工具调用仍以结构化、真实 id 和签名继续回放，避免全历史永久展平导致工具循环。
- 模型目录支持 `nativeProtocol` 硬绑定（`POST /__providers/{id}/model-protocol`，模型设置里也可选）。例如非 `gemini-*` 名称的模型显式绑定 `gemini` 后，无论客户端发 Responses/Chat/Claude/Gemini，网关都只走 Gemini 原生入口；协议失败时不会在同一 Provider 内回退到 Responses/Chat。
- 型号级原生协议优先：同一 Provider 声明同时支持 Responses 与 Gemini 时，Gemini 型号固定走 Gemini 原生接口，GPT/o 系列固定走 Responses；客户端协议不同由网关转换，不会把 Gemini 型号直通到 `/responses`。
- 模型级协议健康记忆：网关按 `Provider × Model × 客户端协议 × 上游协议 × 能力`（stream/tools/thinking）记住合同错误、短期冷却和已学稳定接口。Gemini/GPT 型号在原生接口失败后可在同一 Provider 内最多换一次协议；同一 Provider 单请求最多两次协议尝试，成功即沉淀稳定接口并固定同会话协议。鉴权、限流、超时、上下文超限和客户端断开不会触发换协议，配置变更会自动使旧记忆失效。
- Responses → Chat 转换会兼容严格 OpenAI/Azure 校验：`gpt-5.5` 等不认 `max` 的模型自动降到 `xhigh`，函数工具顶层 `oneOf/anyOf/allOf` 会归并为普通 object schema，避免 Codex 的 MCP 工具导致整条会话 400。
- 超长 Codex 工具调用 id 会稳定缩短到 64 字符内；namespace 展开超过 Azure 的 128 个工具上限时按声明顺序裁剪，避免整条 Responses 会话被 400 拒绝。
- 流式响应支持**心跳保活**（长思考静默时不至于被客户端判定超时）、空响应重试、仅思考无正文时重试/切换。
- Claude 方向自动在工具尾块、system 尾块与倒数第二条 user 消息注入 `cache_control` 断点，保持上游 prompt 缓存命中。
- 除对话外，还透传 `/v1/embeddings`、`/v1/audio/transcriptions|translations`、`/v1/images/generations`。

### 2. 14 种接入方式，60 个常用预设

| 连接方式 | 说明 |
| --- | --- |
| API Key | 任意 OpenAI/Claude/Gemini 兼容上游、中转站或自建服务 |
| Bearer 自注册 | 本地/内网模型服务用 Provider 级令牌自动回填地址（`PATCH /__providers/{id}/self-register`） |
| Claude OAuth | Claude.ai 订阅账号，自动续期 + 缓存断点注入 |
| ChatGPT / Codex OAuth | ChatGPT 订阅账号，与 Codex CLI 同款登录 |
| Cursor OAuth | Cursor 订阅账号 |
| Qoder（国际版） | 浏览器设备码授权，或粘贴 `pt-` 个人访问令牌 |
| Qoder CN | qoder.cn 手机号账号，主机与账号与国际版不通用 |
| WorkBuddy / WorkBuddy AI | 腾讯 CodeBuddy 套餐的国内版与国际版（workbuddy.ai） |
| ZCode / ZCode BigModel | Z.ai / 智谱的 GLM Coding Plan，含重置卡展示与消费 |
| Trae CN / Trae Global | 字节 Trae 国内外版订阅，含免费档 |
| OpenCode Zen Free | Zen 免费模型无需密钥，填入密钥可同卡访问付费模型 |
| OpenCode Go | API Key 套餐，卡片展示 5 小时 / 周 / 月三档额度；`subq-savant-1.4-free` 按 `4,194,304` token 登记并走 Go 原生 Responses |

添加 Provider 时提供 60 个预设（24 个厂商、16 个中转、12 个订阅、4 个本地），也可选「自定义」手填 Base URL。**密钥与 OAuth 令牌只留在网关进程里，任何页面都不会下发。**

API Key Provider 不再要求手选「默认协议」：预设会带出已知的多协议端点，网关按 Base URL、端点和保存后的真实探测自动维护兜底协议与 `protocolSupport`。客户端使用哪种协议仍由 API Key/路由的「输出协议」决定。Command Code 预设会直接填入官方 `/provider/v1/chat/completions`、`/provider/v1/responses`、`/provider/v1/messages` 三条入口；官方没有 Gemini 端点，Claude 型号会自动约束到 Messages。 Provider 卡片还会从 Command Code `/alpha` 控制面读取并展示 5 小时、周、月套餐额度。

自定义连接器可通过 `ProviderScript.quotaPath` 声明只读额度接口（标准字段含总额、已用、剩余、百分比、币种、重置时间和可选 `windows`）。网关据此自动在 Provider 卡片和编辑弹窗显示额度；未声明 `quotaPath` 的连接器不探测、不显示，保持旧连接器兼容。详见 [Provider 脚本文档](docs/provider-script.md#可选额度接口quotapath)。

Base URL 支持 `{model}` 占位符（例如 Azure OpenAI 的
`/openai/deployments/{model}/chat/completions?api-version=...`）。deployment 路径本身
不能直接枚举，网关会继续探测同主机的 `/v1/models`、前缀 `/models` 等候选目录；
只有这些目录都不可用时才沿用 Provider 已配置的模型目录，不会误把账号标成异常。
新版 Codex 的 Responses 请求会改走同主机的 `/openai/v1/responses`（model 放 body），不会错误拼成 `/deployments/{model}/responses`。

### 3. 调度与容灾

- **六种调度模式**：按链路顺序、轮询、最空闲优先、额度最多优先、会话分散（不同会话落在不同账号，每个会话独占一个账号两小时），以及 Provider 序号绑定（`provider_index`：客户端选 `pN[1m]` 或 `pN[4m]` 固定命中链路第 N 行）。
- **会话粘性**：同一密钥 + 同一会话固定落在同一 Provider 上（30 分钟滑动窗口，最多 1 万个会话键；会话分散模式下为 2 小时），避免多账号轮换打断上下文；每个 Key 可关闭，关闭后每轮按调度模式重新选择。
- **冷却与回切**：软失败按梯度冷却，冷却期结束自动回切；异常账号的探测只走轻量请求，健康账号不产生额外流量。
- **限流闸门**：每个 Provider 可设最大并发、首包超时与 RPM，账号级 `LaneGroup` 把多个模型归并到同一配额池。
- **备选链**：首选 Provider 限流 / 5xx / 鉴权失败 / 连接错误时自动切下一个，并在日志里留下调度轨迹。链路行允许重复同一 Provider，每行的 `fallbackModels` 可锁不同模型。
- **固定模型跟随 Provider**：备选「设为首选」按交换处理，新首选的备选模型进入主模型覆盖，旧首选的原主模型进入备选覆盖；同时清空 Key 级粘滞位，按完整 Provider 链路隔离旧会话 affinity，下一次请求立即使用新首选。协议直通只优化备选顺序，不会越过显式首选。

### 4. 成本账本与每密钥额度

- 价格表（及「模型列表 → 设置」）按模型维护输入、输出、缓存读、缓存写单价（USD / 百万 token，支持小数精确展示与 `step="any"` 录入），逐请求换算成微美元入库，并支持对指定区间 `priced=0` 历史请求按当前价格一键补算。
- 「用量统计 → 成本报表」基于预聚合 `provider_model` / `key_provider_model` 日桶提供 `Provider → 模型 → 区间累计费用` 分组与平铺 BI 报表；未配置价格的请求留空显示「未计价」并给出覆盖率，**绝不按 $0 记账**。
- 密钥可设置日 / 月额度：Token 上限、成本上限，请求前预扣、超限直接 429，避免单个调用方吃满账号。
- 单个 Provider 可开启 **RTK 工具输出压缩**（本机安装 `rtk` 后生效），减少上行 Token，节省量在用量页单独统计。

### 5. 观测与告警

- **API 日志 / 用量统计**：全链路耗时、TTFT、缓存命中、成本、流量；父子网关流量可按下游网关拆分查看。
- **监控中心**：集群容灾与 SLA 矩阵、轻量探测（chat + tools 两发、不消耗订阅额度）、事件流、18 条内置规则（可启停、改阈值）、静默窗口。
- **告警通道**：飞书、钉钉、企业微信、Telegram，可按严重级别过滤。
- **机器状态**：CPU（整机 + 逐核）、负载、内存构成、挂载卷、磁盘吞吐、网卡收发、网关卡顿相关的进程指标（RSS / 线程 / 句柄 / goroutine），加上近 60 分钟趋势图；「诊断」给出带处置建议的体检结论，「诊断包」导出含 GC 与数据库信息的 JSON，便于附在问题反馈里。Linux 走 `/proc`，macOS / Windows 走 gopsutil（系统计数器），三个平台启动即可用。网关自身常驻采样（有人在看 3 秒一档、无人看降到 15 秒）并通过 SSE 推送，样本保留 24 小时，所以曲线在页面关着、网关重启后依然连续。

### 6. 运维能力

- **公网访问**：支持 Cloudflare 临时隧道、Cloudflare 自有域名和外部 DNS/自有反代三种模式；外部 DNS 为网关级全局配置，API 与 UI 可分别使用不同域名，并互相屏蔽对方的路由。
- **额度保活**：按「每天定点 / 每 N 小时 / 每 N 分钟」定时发一条极短探测，把订阅额度窗口钉在固定时刻，支持静默时段。
- **每日签到**：Qoder 两站与 WorkBuddy 国内版的积分活动可托管，按北京时间划分日期，失败自动重试。
- **一键发布**：`deploy/release-all.sh` 一条命令完成「提交 → 推两个仓库 → 打 vX.Y.Z tag → Docker 蓝绿（sjc）+ 裸机部署（gc）→ 等新版本上线」；支持 `--dry-run`、`--bump`、`--skip-gc`、`--skip-sjc`。
- **WorkBuddy 任务中心**：成长任务列表、一键完成可自动任务（按动作表逐项推进，只有服务端确认领奖才算完成）、活跃上报、保活（续期令牌 + 活跃上报 + 签到 + 补领达标未领的奖励），外加「每日自动任务」「每日保活」两个开关；小程序专属任务与专家召唤链一并覆盖，国际版账号只读。
- **用户与角色**：管理员可用全部 Provider；普通用户只看到输入 Provider、模型列表、API 密钥、API 日志、用量统计、额度保活六个页面，且只能操作自己的数据。
- **网关互联授权**：父网关可给下游指定 Provider，也可选择「全部 Provider · 动态」；下游成员卡片继承上游的账号、连接类型与额度快照，流量 bearer 与自动续签凭据分离，重启后自动恢复。
- **`gatewayctl` AI 运维接口**：支持查询各 Provider 今日花费（`provider spend`）及 API Key 序号绑定明细（`apikey bindings`，含 `p1..pN` 对应的 Provider/模型与消费），上游继承/重连、下游审批与授权、Provider 管理、内网穿透 URL 和通用管理 API 都可用 JSON CLI 操作；也提供下游 API Key（`GET /v1/gateway/provider-spend`）与对端凭据（`GET /__peer/providers/spend`）消费查询接口。
- **登录**：公网管理页只接受已有账号和密码，不允许设密；本机 `127.0.0.1` 直连免登录。内置 `admin` 密码在本机「设置 → 管理密码」配置，独立控制台账号可用自己的密码登录，不依赖内置 `admin` 是否设置。

---

## 📥 下载与安装

预编译产物由 [Release 工作流](.github/workflows/release.yml) 在 `v*` tag 上构建，
在 [Releases](https://github.com/yangyongyongyong/llm-protocol-gateway/releases) 下载，
每个版本附带 `SHA256SUMS`。介绍站 <https://yangyongyongyong.github.io/llm-protocol-gateway/>
会读取最新 Release 并自动填充下载链接。

### 桌面 App（带界面）

| 平台 | 产物 | 说明 |
| --- | --- | --- |
| macOS 11+ | `llm-protocol-gateway-desktop-darwin-arm64.dmg` / `-amd64.dmg`（另有 `.zip`） | 挂载后把 App 拖进 Applications；未公证，首次打开请右键 →「打开」 |
| Windows 10/11 | `llm-protocol-gateway-desktop-windows-amd64.exe` | 未签名，SmartScreen 提示时选「更多信息 → 仍要运行」 |
| Linux x86_64 | `llm-protocol-gateway-desktop-linux-amd64.AppImage` / `.deb` | 需要 GTK3 与 WebKitGTK 4.0/4.1 |

macOS 也可以一条命令安装到 `/Applications`：

```bash
curl -fsSL https://raw.githubusercontent.com/yangyongyongyong/llm-protocol-gateway/main/scripts/install-macos.sh | bash
```

### 无界面服务（gateway + web-dist）

| 系统 | 架构 | 产物 |
| --- | --- | --- |
| Linux | amd64 / arm64 / armv7 | `llm-protocol-gateway_<版本>_linux_<架构>.tar.gz` |
| macOS | arm64 / amd64 | `llm-protocol-gateway_<版本>_darwin_<架构>.tar.gz` |
| Windows | amd64 / arm64 | `llm-protocol-gateway_<版本>_windows_<架构>.zip` |

压缩包内 `gateway` 与 `web-dist/` 必须保持同级，用包内的 `start.sh` / `start.cmd` 启动
（脚本会设置 `GATEWAY_WEB_DIST`，直接运行二进制打不开控制台）。本地出包：

```bash
bash scripts/release.sh package 0.4.0          # 默认全部 7 个平台到 dist/ + SHA256SUMS
bash scripts/release.sh package 0.4.0 linux/amd64 windows/amd64
bash scripts/release.sh desktop 0.4.0 windows/amd64   # Windows 桌面 exe（含图标与版本资源）
```

---

## 🚀 快速开始

```bash
cd web
npm install
npm run dev        # 编译网关 + 必要时的 web/dist，启动看护进程与 Vite
```

- 开发界面：`http://127.0.0.1:5173`（Vite HMR）
- 网关 API / 管理页：`http://127.0.0.1:18093`

只起后端：

```bash
go run ./cmd/gateway
GATEWAY_ADDR=127.0.0.1:18090 go run ./cmd/gateway   # 自定义端口
```

> 只跑 `go run ./cmd/gateway` 时，管理页依赖仓库内的 `web/dist`；先 `cd web && npm run build`，或改用 `npm run dev`。

常用校验与构建：

```bash
go build ./... && go test ./...   # 编译 + 全量测试
cd web && npm run build           # tsc -b && vite build
cd web && npm run verify          # 健康检查网关与 Vite 代理
```

本地状态默认存放在用户配置目录（macOS 为 `~/Library/Application Support/llm-protocol-gateway/`，Linux 为 `~/.config/llm-protocol-gateway/`），可用 `GATEWAY_DB` 指定 SQLite 位置。

---

## 📦 部署

### Docker / Compose / Kubernetes

镜像已发布到 Docker Hub（`linux/amd64` + `linux/arm64`）：[`yangyongyong/llm-protocol-gateway`](https://hub.docker.com/r/yangyongyong/llm-protocol-gateway)

```bash
docker run -d --name llm-protocol-gateway \
  -p 18093:18093 \
  -v llm-gateway-data:/data \
  --restart unless-stopped \
  yangyongyong/llm-protocol-gateway:latest

curl -s http://127.0.0.1:18093/__health
```

- 仓库根目录的 `docker-compose.yml`：`docker compose up -d`
- Kubernetes：`deploy/k8s.yaml`（Namespace + PVC + Deployment + Service + `/__health` 探针，单副本）
- 完整说明（环境变量、发布流程、持久化）见 **[容器部署](docs/deploy.md)**
- 无 Docker 的服务器可参考 **[裸机部署（systemd）](docs/deploy-linux-bare-metal.md)**

### 桌面 App

Wails 打包的桌面应用覆盖 macOS / Windows / Linux，内置同一套核心与 `web/dist`，关闭窗口后继续在后台运行；
macOS 版内置 `cloudflared`，可直接开启 Cloudflare 公网访问；桌面 App 可从 GitHub Release 自动更新，并在新版本启动失败或健康检查异常时自动回退上一版。预编译包见上方的「下载与安装」，同时提供 macOS 桌面纯数据 Mini 悬浮条（支持自由悬浮与固定在顶部菜单栏右侧，实时展示输出速度、输出 Token 量、缓存命中率等可配指标）。
macOS 本地构建与使用细节见 **[macOS App](docs/macos-app.md)**。

```bash
bash scripts/build-macos-app.sh                      # macOS
bash scripts/release.sh desktop 0.4.0 windows/amd64  # Windows（交叉编译）
bash scripts/package-desktop-linux.sh                # Linux AppImage / deb
```

---

## 🧭 控制台导航

| 分组 | 页面 |
| --- | --- |
| 核心配置 | 输入 Provider · API 密钥 · 接入地址 · 额度保活 |
| 数据洞察 | 模型列表 · 用量统计 · API 日志 |
| 系统管理 | 公网访问 · 监控中心 · 用户管理 · 机器状态 · 设置 |

---

## 📚 文档

- [Bearer 令牌 Provider](docs/bearer-provider.md) —— 配置、鉴权、健康探测、故障转移、自注册
- [gatewayctl：AI / 脚本 CLI](docs/gatewayctl.md) —— 上游继承、下游审批授权、隧道 URL 与通用 API
- [容器部署（Docker / Compose / K8s）](docs/deploy.md)
- [Linux 裸机部署（systemd）](docs/deploy-linux-bare-metal.md)
- [macOS App](docs/macos-app.md)
- [已知问题 / 踩坑记录](docs/known-issues.md)

---

## 🔌 验证接口

```bash
curl http://127.0.0.1:18093/__health
curl http://127.0.0.1:18093/__state
curl http://127.0.0.1:18093/v1/models

curl -s http://127.0.0.1:18093/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $GATEWAY_API_KEY" \
  -d '{"model":"gpt-5.5","messages":[{"role":"user","content":"hi"}]}'
```

---

## 🔒 安全说明

- API Key、OAuth 令牌、Tunnel Token 不会批量出现在 `/__state` 或普通列表响应中。
- 网关互联的上游登录密码保存在本机 SQLite，仅供 `peers.manage` 通过显式
  `GET /__peer-upstreams/{id}/credentials` / `gatewayctl upstream credentials`
  读取并复制；密码不会进入普通列表、`/__state` 或 Provider 导出的互联快照。
- 远程访问必须使用已配置的控制台账号登录；只有本机 loopback 直连才免登录。
- 新建控制台账号、设置或更改密码仅限本机或局域网直连。空实例可在内网首设；已有用户或业务配置的实例应在本机补设内置管理员密码，不能从远程接管。
- 上游凭证、请求/响应正文与日志均存放在本地 SQLite，请自行做好磁盘与备份的访问控制。
- 截图与文档不得包含真实密钥、账号邮箱或服务器地址。

---

## 📄 开源协议

本项目采用 **[MIT + NO CLAUDE License (`MITNC-1.0`)](LICENSE)**（SPDX：`LicenseRef-MITNC-1.0`，上游规范见 [the-shop/mitnc](https://github.com/the-shop/mitnc)）：

- **一般授权（MIT 条款）**：除协议第 2 条列明的受限主体（Excluded Party）外，任何个人或组织均可免费使用、复制、修改、合并、发布、分发、再授权及出售本项目的源码、文档与衍生作品，仅需保留原版权声明、本协议全文及第 2 条的流转约束。
- **排除主体（No Claude Exclusion）**：明确不向 Anthropic, PBC 及其关联实体、代表其行事的人员，以及其拥有或控制的爬虫、训练/微调/蒸馏/评估流水线、产品与内部研究模型授予任何版权、专利或其他许可，并保留所有文本与数据挖掘（TDM）权利（详见 [LICENSE](LICENSE) 第 2 条）。
- **第三方声明**：仓库中包含或适配的第三方开源组件与字体仍适用各自原有协议，详见 [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)。

---

本项目在 [LINUX DO 社区](https://linux.do) 发布与讨论，感谢社区佬友的反馈与建议。
