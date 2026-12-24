# macOS App（Wails）与 Web 暴露开关

## 产物

| 产物 | 用途 |
|------|------|
| `desktop/build/bin/LLM Protocol Gateway.app` | 日常本机 App（窗口 + 菜单栏） |
| `cmd/gateway` + LaunchAgent | 无 UI 常驻（可选） |

二者**二选一**占用 `18093` 端口，不要同时跑。

## 分发能力（别人拿到 App 能否直接用）

`./scripts/build-macos-app.sh` 会把下列内容打进 `.app/Contents/Resources`：

| 内容 | 路径 |
|------|------|
| 管理页 UI | `Resources/web-dist/` |
| cloudflared | `Resources/bin/cloudflared` |
| bun | `Resources/bin/bun` |
| gatewayctl | `Resources/bin/gatewayctl` |
| Cursor bridge | `Resources/cursor-bridge/`（含 node_modules） |

运行时优先使用包内二进制，**无需**本机安装 Go / Node / brew / 仓库源码。

仍需注意：

- 目标机架构需匹配（当前默认 `arm64`；Intel 用 `ARCH=amd64 ./scripts/build-macos-app.sh`）
- 未做 Apple 公证时，首次打开可能需「右键 → 打开」或去掉隔离属性
- Cloudflare 登录证书仍写在用户目录 `~/.cloudflared`（正常）

AI / 脚本可调用 App 内置 CLI：

```bash
"/Applications/LLM Protocol Gateway.app/Contents/Resources/bin/gatewayctl" status
```

完整命令见 [gatewayctl](gatewayctl.md)。

## 用户数据目录（更新 App 不丢数据）

配置、SQLite、隧道配置、Cursor token 等**全部写在用户目录**，不在 `.app` 包内。替换 / 重装 `LLM Protocol Gateway.app` 不会删除这些数据。

| 内容 | macOS 默认路径 |
|------|----------------|
| 数据根目录 | `~/Library/Application Support/llm-protocol-gateway/` |
| 配置 | `…/config.json` |
| SQLite | `…/gateway.db` |
| Cloudflare 隧道配置 | `…/cloudflare/` |
| Cursor access token | `…/cursor/access-token` |
| cloudflared 登录证书 | `~/.cloudflared/` |

可用环境变量覆盖：`GATEWAY_CONFIG`、`GATEWAY_DB`。

设置页「数据目录」卡片会列出上述绝对路径并支持复制；菜单「文件 → 打开数据目录」可在 Finder 中打开根目录。API：`GET /__settings/paths`（也包含在 `GET /__state` 的 `dataPaths` 字段）。

## 构建

```bash
# 需要：Go、Node、Wails CLI（go install github.com/wailsapp/wails/v2/cmd/wails@latest）
./scripts/build-macos-app.sh
open "desktop/build/bin/LLM Protocol Gateway.app"
```

## 替换系统 App（事务化）

不要手工在 `/Applications` 里覆盖或先删旧 App。更新系统安装位置统一使用：

```bash
bash scripts/install-macos-app-bundle.sh "desktop/build/bin/LLM Protocol Gateway.app" --version 1.0.99-dev
```

脚本按以下顺序执行，任一关键步骤失败自动回滚：

1. 校验新 bundle 的可执行文件、`Info.plist` 和版本号；
2. 将现有 `/Applications/LLM Protocol Gateway.app` 完整备份为带时间戳目录；
3. 在同卷暂存新 bundle，再用 rename 原子切换；
4. 停止旧 App 进程并启动新 App；
5. 轮询 `/__app/version`，确认运行版本就是目标版本；
6. 超时或启动失败时恢复旧 bundle、重启旧版本并返回失败。

`install-macos.sh` 的在线安装也复用同一脚本，因此不会再把“下载成功”误当成“安装成功”。

构建脚本会校验 `desktop/build/appicon.png` 的品牌图标哈希，并在打包后核对
`Contents/Resources/iconfile.icns`。如果临时构建副本缺少该 PNG，Wails 会回退到
自带的黑白 W 模板图标；现在这种情况会直接让构建失败，不会再生成“图标被换掉”的 App。
若确实要更换品牌图标，需要同步更新 `scripts/build-macos-app.sh` 中的两个图标哈希。

## Web 访问开关

- **关闭（默认，新装 App）**：HTTP 只绑 `127.0.0.1`，局域网 / 穿透打不开管理页；本机 App / 浏览器仍可用。
- **开启**：绑 `0.0.0.0`，可用局域网 URL；再开 Cloudflare 隧道可远程操作。
- UI 入口：「公网访问」页顶部，或「设置」页；菜单栏「网关 → 开启/关闭 Web 访问」。
- API：`PATCH /__settings/web-exposed`，body：`{"enabled":true|false}`。
- 关闭 Web 时若公网隧道在跑，会自动停止隧道。

安全提示：管理页**无登录**，勿对不可信网络长期暴露；远程优先走 Cloudflare，并仅在必要时段开启。

## 公网访问的三种方式

1. **临时公网地址（Cloudflare Quick Tunnel）**：无需登录，适合测试；地址是临时的 `*.trycloudflare.com`，管理页与 API 共用一个地址。
2. **Cloudflare 自有域名**：登录 Cloudflare 后使用账户内的域名，由网关创建具名隧道以及 API/UI 的 DNS 路由。
3. **外部 DNS / 自有反代**：用户只填写 API/管理页域名。网关不创建隧道、不修改 DNS、不申请证书；DNS、TLS、端口转发和反向代理均由用户在其他平台维护。

外部 DNS 是网关级全局配置，所有用户和 API Key 共用同一组 API / 管理页域名，不按用户或 Key 拆分。该模式仍使用 Host 分离：API 域名只提供模型协议和 `/__health`，管理页域名只提供控制台。`PATCH /__public-access` 保存时 `mode=external_dns`，`provider=external`。

同一个 Cloudflare 账号可以供多台电脑使用。每台电脑的具名隧道名按本机稳定网关身份派生为 `llm-protocol-gateway-<12 位哈希>`，本地配置也写在该身份专属的 `tunnel-<哈希>.yml` 中；两台电脑仍应使用各自的 API/管理页子域名。若远端已存在同名隧道但本机没有其凭据，网关会拒绝自动删除；若 DNS 已指向另一条隧道，网关会拒绝静默覆盖，避免两台电脑互相顶掉。

页面底部的「公网开关自动化令牌」只允许本机/局域网脚本调用 `POST /__public/control` 开关公网入口，不是模型 API Key，也不能管理 Provider、密钥或用户。

## 防止系统休眠

设置页提供「防止系统休眠」开关，默认关闭。开启后，macOS 使用 `caffeinate -i` 持有系统空闲睡眠断言，Windows 使用 `SetThreadExecutionState(ES_SYSTEM_REQUIRED)`；只阻止系统因空闲休眠，不阻止显示器关闭。

- 关闭开关、退出 App 或正常关闭网关时会释放断言，恢复系统原有休眠策略。
- 合盖、低电量保护、手动关机、系统更新等仍可能中断网关，不能把它当作 UPS。
- 该开关只允许本机访问：`GET /__desktop/sleep-prevention`，写入 `PATCH /__desktop/sleep-prevention`，body 为 `{"enabled":true|false}`。
- 目前仅支持 macOS 和 Windows；Linux 不显示此设置。

## 桌面 Mini 悬浮条（macOS）

macOS 桌面 App 提供一个纯数据 Mini 悬浮条（透明 `WKWebView` 加载 `/widget`），可在不切窗口的前提下盯住每次模型调用结果，并支持两种停靠方式：

- **停靠方式**：可在设置页选择「自由悬浮」或「固定在顶部菜单栏右侧」；旧配置缺少 `dockMode` 时自动按 `floating` 处理，不影响已经开启的悬浮条。
  - **自由悬浮**：置顶且不抢焦点的 `NSPanel`，按住任意区域可拖到桌面任意角落（跨越全屏桌面跟随）；位置以防抖方式写入 SQLite `desktopWidgetV1`，应用退出前会强制落盘最后一次待保存坐标；从菜单栏模式切回时恢复此前位置与尺寸。
  - **固定在顶部菜单栏右侧**：使用 macOS 原生 `NSStatusItem`，由系统绘制并保留菜单栏位置记忆；菜单栏空间有限，最多展示已选顺序中的前 4 项指标，点击菜单栏项可选择「打开控制台」「悬浮条设置」「切回自由悬浮」或「隐藏悬浮条」。
- **默认展示指标**：输出速度（`tok/s`，流式优先按首字后耗时精算、非流式估算带 `~`）与输出 Token 量；可在设置页勾选并排序「输入 Token」「缓存命中率」（同时兼容缓存读取与缓存写入，含总输入归一化与首轮只写标示）「首字耗时 TTFT」「总耗时」「请求模型」「实际模型」「承接 Provider」「并发推理数」「单次费用」。
- **实时性与噪声过滤**：通过内存态 `GET /__widget/stream` SSE 实时更新在飞请求数与刚完成的调用摘要，零 SQLite 写盘开销；默认开启「忽略后台请求」，过滤 `memory_consolidation`、自检探活与 `count_tokens_stub`。点击或操作悬浮条不会抢走终端/IDE 焦点。
- **入口**：控制台「设置 → 桌面 Mini 悬浮条」（支持预览与重置位置），或菜单栏「网关 → 切换桌面 Mini 悬浮条」。API：`GET/PATCH /__settings/desktop-widget`（`PATCH` 支持 `dockMode: "floating" | "menu_bar"`）、`GET /__widget/snapshot`、`GET /__widget/stream`。

## 与 LaunchAgent 切换

LaunchAgent 标签：`com.luca.llm-protocol-gateway`。

- App 启动时若检测到 `18093` 被占用，会提示是否停止后台服务并由 App 托管。
- 也可菜单「网关 → 停止 LaunchAgent 后台服务」，或手动：

```bash
launchctl bootout "gui/$(id -u)/com.luca.llm-protocol-gateway"
```

从 App 切回无头：

```bash
# 先退出 App，再
launchctl bootstrap "gui/$(id -u)" ~/Library/LaunchAgents/com.luca.llm-protocol-gateway.plist
# 或按你现有的 install 脚本重新加载
```

## 无头模式

```bash
go build -o .cache/gateway-dev ./cmd/gateway
GATEWAY_ADDR=0.0.0.0:18093 ./.cache/gateway-dev
```

`GATEWAY_ADDR` 仍可覆盖绑定地址；此时 UI 切换 `webExposed` 会持久化偏好，但需去掉环境变量后重启才能真正 rebind。

## App 自动更新

桌面 App 内置原生更新器（`internal/desktopupdate`），窗口关闭后仍随 App 进程检查：

- 启动约 5 秒后检查一次，之后按设置每 1 / 6 / 24 小时检查；
- 默认自动检查、自动下载、空闲时自动重启安装，并开启异常自动回退；
- 自动安装会等待网关没有模型请求；手动点击安装则立即重启；
- macOS 只替换完整 `.app`，不会覆盖正在运行的可执行文件；
- 更新地址：`https://github.com/yangyongyongyong/llm-protocol-gateway/releases/latest/download/update.json`；
- 稳定清单地址读取失败时，会向 GitHub Releases API 查询固定版本的 `update.json` 与
  `update.json.sig`，重新读取并验证签名；不会只凭 API 的版本号/哈希下载安装包；
- 内置公钥的普通构建必须先通过 Ed25519 清单签名验证，每份安装包还必须匹配
  已验证清单中的 SHA-256；签名损坏、版本错配或缺失时都拒绝更新；
- 设置页「App 自动更新」可以打开/关闭自动检查、自动下载和空闲自动安装。

发布工作流会为每个 Release 生成 `update.json`。仓库已内置验签公钥，正常发布
必须配置匹配的更新私钥并提供签名：

1. `UPDATE_PUBLIC_KEY`：Repository variable，放 Ed25519 raw public key 的 base64；
2. `UPDATE_SIGNING_KEY`：Repository secret，放 Ed25519 private key 的 PEM 文本。

签名会生成 `update.json.sig`。公钥固定在本仓库的 `internal/desktopupdate/update_public_key.txt` 并自动编进 App，不依赖构建机环境变量；`UPDATE_SIGNING_KEY` 私钥只保存在 GitHub Secret。`UPDATE_PUBLIC_KEY` 仅作为 CI/发版的显式覆盖值。

生成一对发布签名密钥：

```bash
openssl genpkey -algorithm ED25519 -out update-signing-key.pem
openssl pkey -in update-signing-key.pem -pubout -outform DER \
  | tail -c 32 | base64 > update-public-key.txt
```

`update-public-key.txt` 的内容提交到 `internal/desktopupdate/update_public_key.txt`（如有轮换，同时更新 `UPDATE_PUBLIC_KEY`）；`update-signing-key.pem` 的内容只放到 `UPDATE_SIGNING_KEY`。私钥不要提交到仓库。

### 检查更新报错的区别

- **附件确实缺失**：GitHub API 返回的附件列表没有 `update.json` 或 `update.json.sig`。
  应补齐该 Release 的签名发布产物，不能关闭校验规避。
- **附件存在但读不到**：会提示「Release 已发布更新清单，但读取 update.json 失败」
  并保留 `EOF`、TLS 断连或超时等真实原因；不再把网络故障误报为缺签名文件。
- **签名校验失败 / 清单版本不一致**：停止更新，不回退到未验证的安装包。

GitHub 的页面/API 和 Release 附件下载属于不同域名。页面可访问不代表
`release-assets.githubusercontent.com` 可访问；这个域名若经 VPN/代理转发失败，会在
TLS 握手阶段出现 EOF。应检查当前网络对 GitHub 附件域名的路由，更新器不会擅自改
系统代理、VPN 或关闭 TLS/Ed25519 校验。

## 版本号唯一来源

发布版本的唯一输入是 release tag（例如 `v1.0.20`）。构建脚本必须把同一个版本写入：

- 前端 `__APP_VERSION__`
- 网关 `gateway.BuildVersion`
- 桌面 `main.version`（`-X main.version`；写成模块路径 linker 会静默忽略）
- macOS `Info.plist` 的 `CFBundleShortVersionString` 与 `CFBundleVersion`

`desktop/wails.json` 里的 `productVersion` 只是 Wails 的本地占位值，发布时会被构建脚本覆盖；不要再把它当成版本源。发布 workflow 会在上传前校验以上字段，缺一项即失败，避免出现清单写 1.0.20、安装包写 0.1.3 的错位。
