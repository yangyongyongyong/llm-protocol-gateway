package clidesktop

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Codex 那一侧的一键写入。
//
// Codex 读的是 ~/.codex/config.toml（TOML），和 Claude 的 JSON 不是一回事，
// 所以单独一个文件。做法与 magpie / CC Switch 对齐：只替换本工具管理的那一段，
// 文件里其余内容（[features]、用户自己的 MCP 配置……）一个字都不动；
// 同时会自动统一子 agent 与 [memories] 的模型配置，避免后台线程绕回内置模型。
//
// 段用注释行当分界线：TOML 没有「命名块」这种东西，注解是唯一能标记"这一段是
// 别人写的"的语法，也正好让人打开文件就看出哪些不是自己的。

// codexBlockBegin / codexBlockEnd 与前端 lib.tsx 里的
// CODEX_PROVIDER_BLOCK_BEGIN / END 必须完全一致：脚本和本机写入改的是同一段，
// 两边写法不同就会在文件里留下两份互相冲突的 provider 表。
const (
	codexBlockBegin = "################ LPG-CODEX-PROVIDER-BEGIN ################"
	codexBlockEnd   = "################ LPG-CODEX-PROVIDER-END ################"
)

// CodexEndpoint 是 Codex 侧要写入的连接信息。
type CodexEndpoint struct {
	// ProviderID 是 [model_providers.<id>] 里的 id，也写进 model_provider。
	ProviderID string
	// ProviderName 是这一段 provider 的显示名。
	ProviderName string
	// BaseURL 是网关的 /openai/v1 根地址（Codex 自己拼 /responses）。
	BaseURL string
	// Token 是 API 密钥。
	Token string
	// Model 是写进 model 的模型名；留空按调度模式选 p1[1m] 或 default[1m]。
	Model string
	// ReasoningEffort 是 model_reasoning_effort，空则不写这一行。
	ReasoningEffort string
	// ModelCatalogPath 是 model_catalog_json 的路径：可以是绝对路径，也可以
	// 相对于主目录（前端只传相对路径，只有这里知道 Home() 在哪）。
	ModelCatalogPath string
	// ModelCatalog 是要写到 ModelCatalogPath 的内容，空则不写这个文件。
	ModelCatalog string
	// ScheduleMode 是当前 API Key 的调度模式（例如 provider_index、order、rotate 等），
	// 用来按实际调度语义生成并升级 ~/.codex/AGENTS.md 中的子 agent 模型继承约定。
	ScheduleMode string
	// KeepOfficialLogin 决定要不要动 auth.json。
	//
	// Codex 判定"已登录"看的是 auth.json 里的 auth_mode，不是 config.toml 的
	// provider 段——配置写得再对，没有 auth.json 它照样一进来就弹登录页。所以
	// 想让 CLI 直接可用就必须写 auth.json（auth_mode=apikey）。
	//
	// 但那是本机唯一的一份凭据文件：CLI 和 Codex Desktop 共用 ~/.codex，用户如果
	// 本来用 ChatGPT 账号登录（auth_mode=chatgpt），覆盖掉等于把他踢下线。所以这
	// 个开关默认关，只有用户明确同意时才写。
	KeepOfficialLogin bool
}

// CodexResult 汇总一次 Codex 写入做了什么。
type CodexResult struct {
	ConfigPath  string   `json:"configPath"`
	Changed     bool     `json:"changed"`
	Unchanged   bool     `json:"unchanged"`
	AuthPath    string   `json:"authPath,omitempty"`
	AuthChanged bool     `json:"authChanged,omitempty"`
	CatalogPath string   `json:"catalogPath,omitempty"`
	AgentsPath  string   `json:"agentsPath,omitempty"`
	Backups     []string `json:"backups"`
	Notes       []string `json:"notes"`
}

// codexConfigPath 是 Codex 的配置文件位置。
//
// CLI 与 Codex Desktop 读的是同一份 ~/.codex/config.toml（Desktop 只是多认几个
// 自己的 [desktop] 段），所以写这一处两端都生效，不需要分别写。
func codexConfigPath(home string) string {
	return filepath.Join(home, ".codex", "config.toml")
}

// codexAuthPath 是 Codex 的凭据文件。
func codexAuthPath(home string) string {
	return filepath.Join(home, ".codex", "auth.json")
}

// ApplyCodex 把 Codex（CLI 与 Desktop 共用同一份配置）指向网关。
//
// 和 Claude 的写入一样只碰我们负责的那一段：先摘掉上一次写进去的 BEGIN/END
// 区块，再把新的一段放到文件最前面。放最前面而不是追加到末尾，是因为 TOML 的
// 顶层键必须在任何 [table] 之前——追加到末尾会让 model_provider 落进上一个表里。
func ApplyCodex(e CodexEndpoint) (CodexResult, error) {
	res := CodexResult{}
	if strings.TrimSpace(e.BaseURL) == "" || strings.TrimSpace(e.Token) == "" {
		return res, errors.New("Codex 的网关地址与密钥都不能为空")
	}
	if strings.TrimSpace(e.Model) == "" {
		// 与网关生成的配置保持一致：默认让 Codex 按 1M 窗口计算上下文，
		// 真实模型仍由网关按 API Key / Provider 解析。
		e.Model = defaultClientModel
		if strings.EqualFold(strings.TrimSpace(e.ScheduleMode), "provider_index") {
			e.Model = "p1[1m]"
		}
	}
	providerID := strings.TrimSpace(e.ProviderID)
	if providerID == "" {
		providerID = "lpg"
	}
	home, err := Home()
	if err != nil {
		return res, fmt.Errorf("定位用户主目录失败: %w", err)
	}
	path := codexConfigPath(home)
	res.ConfigPath = path

	// model_catalog_json 必须是绝对路径（Codex 不展开 ~），所以相对路径在这里
	// 换成基于主目录的绝对路径。
	if catalog := strings.TrimSpace(e.ModelCatalogPath); catalog != "" && !filepath.IsAbs(catalog) {
		e.ModelCatalogPath = filepath.Join(home, catalog)
	}
	// 模型目录必须是"至少有一个模型"的合法 JSON：Codex 读到空清单会直接拒绝
	// 启动（model_catalog_json path ... must contain at least one model），
	// 那是比缺元数据严重得多的失败。内容不合格就整段不写、配置里也不再引用它。
	//
	// 这一步必须排在拼配置之前：e.ModelCatalogPath 会被下面当作"要不要写这一行"
	// 的依据，改晚了就会写出一条指向不存在文件的 model_catalog_json。
	if strings.TrimSpace(e.ModelCatalog) != "" && strings.TrimSpace(e.ModelCatalogPath) != "" {
		if refusal := codexCatalogRefusal(e.ModelCatalog); refusal != "" {
			res.Notes = append(res.Notes, "模型目录未写入："+refusal)
			e.ModelCatalogPath = ""
			e.ModelCatalog = ""
		}
	}

	existing, err := readTextFile(path)
	if err != nil {
		return res, err
	}
	block := codexProviderBlock(e, providerID)
	// 顺序不能换：先摘掉我们上次写的那段，再清掉别的 provider 表，最后把新的
	// 这段放到最前面。反过来做的话，stripForeignProviderTables 会把我们刚拼好
	// 的 [model_providers.<id>] 也当成"别人的"删掉。
	//
	// 一键写入的语义是「这台机器的 Codex 从此只认这个网关」，所以历史遗留的
	// provider 定义（magpie 留下的那批指向 127.0.0.1:3425 的、手工加的等）一并
	// 清掉。它们留着只会让 codex --profile 里出现连不上的选项，报错还指向废弃
	// 地址。表外的一切（[projects]、[plugins]、[desktop]、用户自己的顶层键）
	// 一个字符都不动。
	remainder := stripForeignProviderTables(stripCodexBlock(existing))
	// 块外还可能有同名顶层键：早期版本是裸写的，用户自己也会手写一份
	// model / approval_policy。它们和块里的值撞成 TOML duplicate key，Codex
	// 读到直接拒绝启动，只报「duplicate key」却不说是哪一行。
	remainder = stripCodexConflictingTopLevelKeys(remainder)
	// 统一子 agent 使用与主对话相同的模型：清掉 config.toml 里强制子 agent 换模型的
	// default_subagent_model / [agents.<role>].model，并同步收集显式引用的 role 文件。
	remainder, strippedSubagentConfig, roleConfigFiles := stripCodexSubagentModelOverrides(remainder)
	// 统一 [memories] 的 extract_model / consolidation_model 为 default[1m]，
	// 防止 Codex 后台记忆提取/合并线程硬编码发出 gpt-6.1-terra 等未配置模型请求。
	remainder, memoriesSynced := syncCodexMemoriesModels(remainder, defaultClientModel)
	merged := block + "\n" + remainder
	if !strings.HasSuffix(merged, "\n") {
		merged += "\n"
	}
	configChanged := existing == "" || merged != existing
	if configChanged {
		backup, err := writeTextFile(path, merged)
		if err != nil {
			return res, err
		}
		res.Changed = true
		if backup != "" {
			res.Backups = append(res.Backups, backup)
		}
	}

	// config.toml 的默认入口与 model_catalog_json 路径往往不变，
	// 切到 provider_index、增减备选行或改模型窗口时 config.toml 往往一字未动。
	// 因此模型目录与 auth.json 必须各自按内容幂等校验，不能在 config.toml 未变化
	// 时提前返回，否则新注入的 1M/4M 行号永远写不进磁盘。
	catalogChanged := false
	if strings.TrimSpace(e.ModelCatalog) != "" && strings.TrimSpace(e.ModelCatalogPath) != "" {
		wantCatalog := e.ModelCatalog
		if !strings.HasSuffix(wantCatalog, "\n") {
			wantCatalog += "\n"
		}
		existingCatalog, catalogReadErr := readTextFile(e.ModelCatalogPath)
		switch {
		case catalogReadErr != nil:
			// 模型目录只是元数据，写不进去不影响转发：记一条说明，不算整体失败。
			res.Notes = append(res.Notes, fmt.Sprintf("模型目录没写进去（%v），Codex 仍可用默认元数据", catalogReadErr))
		case existingCatalog == "" || existingCatalog != wantCatalog:
			catalogBackup, catalogErr := writeTextFile(e.ModelCatalogPath, wantCatalog)
			if catalogErr != nil {
				// 模型目录只是元数据，写不进去不影响转发：记一条说明，不算整体失败。
				res.Notes = append(res.Notes, fmt.Sprintf("模型目录没写进去（%v），Codex 仍可用默认元数据", catalogErr))
			} else {
				catalogChanged = true
				res.Changed = true
				res.CatalogPath = e.ModelCatalogPath
				if catalogBackup != "" {
					res.Backups = append(res.Backups, catalogBackup)
				}
			}
		default:
			res.CatalogPath = e.ModelCatalogPath
		}
	}
	// 第三方 provider 下长会话自动压缩常报 compaction 相关错误，这是 Codex
	// 自己的已知缺陷；官方给的规避办法就是关掉它。这里只写配置、不执行命令：
	// 网关进程可能根本没有 codex 这个二进制。

	if e.KeepOfficialLogin {
		res.Notes = append(res.Notes, "已保留原有登录凭据（auth.json 未改动）；配置本身已指向网关。")
	} else {
		// 覆盖之前先看一眼原来那份凭据能不能登进去：能的话一定要说出来，
		// 那是用户在别处（Codex Desktop 里）真金白银登的账号，被顶掉会有感觉。
		existingAuth, _ := readJSONObject(codexAuthPath(home))
		hadLogin := codexAuthHasLoginMaterial(existingAuth)

		authResult, authErr := applyCodexAuth(home, e.Token)
		res.AuthPath = authResult.path
		res.AuthChanged = authResult.changed
		res.Backups = append(res.Backups, authResult.backups...)
		if authErr != nil {
			return res, authErr
		}
		if authResult.changed {
			res.Changed = true
			res.Notes = append(res.Notes, "已把网关密钥写入 auth.json（auth_mode=apikey），Codex 启动时不会再要求登录。")
			if hadLogin {
				res.Notes = append(res.Notes, "注意：这里原本有一份可用的官方登录凭据，已被网关密钥取代（原文件已备份）。想保住它请勾选「保留官方登录」。")
			}
		} else {
			res.Notes = append(res.Notes, "auth.json 里已经是这把网关密钥，未做改动。")
		}
	}
	updatedRoles, roleBackups, roleErr := syncCodexSubagentRoleModels(home, roleConfigFiles)
	if roleErr != nil {
		res.Notes = append(res.Notes, fmt.Sprintf("子 agent 角色文件清理未完全成功（%v）", roleErr))
	}
	if len(roleBackups) > 0 {
		res.Backups = append(res.Backups, roleBackups...)
	}
	if len(updatedRoles) > 0 {
		res.Changed = true
		res.Notes = append(res.Notes, fmt.Sprintf("已清除 %d 个子 agent 角色文件的独立 model 覆写（%s），子 agent 将统一继承主对话模型。", len(updatedRoles), strings.Join(updatedRoles, "、")))
	} else if strippedSubagentConfig {
		res.Notes = append(res.Notes, "已移除 config.toml 中的子 agent 独立模型配置，子 agent 将统一继承主对话模型。")
	}
	if memoriesSynced {
		res.Notes = append(res.Notes, "已将 [memories] 的 extract_model / consolidation_model 统一设为 default[1m]，兼容所有调度模式。")
	}
	agentsPath, agentsChanged, agentsStatus, agentsBackup, agentsErr := syncCodexAgentsMD(home, e.ScheduleMode)
	if agentsErr != nil {
		res.Notes = append(res.Notes, fmt.Sprintf("~/.codex/AGENTS.md 子 agent 继承规则同步失败（%v）", agentsErr))
	} else {
		res.AgentsPath = agentsPath
	}
	if agentsBackup != "" {
		res.Backups = append(res.Backups, agentsBackup)
	}
	if agentsChanged {
		res.Changed = true
	}
	switch agentsStatus {
	case "created":
		res.Notes = append(res.Notes, "已创建 ~/.codex/AGENTS.md 并写入受控子 agent 模型继承规则（带版本标记，可自动升级）。")
	case "upgraded_legacy":
		res.Notes = append(res.Notes, "已将 ~/.codex/AGENTS.md 中手工添加的 spawn_agent 规则升级为受控版本块，避免重复。")
	case "updated":
		res.Notes = append(res.Notes, "已按当前调度模式/规则版本更新 ~/.codex/AGENTS.md 中的子 agent 模型继承规则。")
	case "kept_custom":
		res.Notes = append(res.Notes, "检测到 ~/.codex/AGENTS.md 已有自定义 spawn_agent 模型继承规则，已保留原内容未重复追加。")
	}
	res.Unchanged = !configChanged && !catalogChanged && !res.AuthChanged && len(updatedRoles) == 0 && !agentsChanged
	res.Notes = append(res.Notes, "Codex 只在启动时读配置，重开一次终端里的 codex 会话即可生效；Codex Desktop 需要完全退出后重开。")
	return res, nil
}

type codexAuthResult struct {
	path    string
	changed bool
	backups []string
}

// codexCatalogRefusal 报告模型目录内容为什么不能用，"" 表示可以用。
//
// Codex 对 model_catalog_json 的要求比"是个 JSON"严得多：解析失败、或者 models
// 为空，都会让它在启动阶段直接失败退出——不是降级、是连会话都进不去。所以这里
// 先按它的规矩验一遍，宁可退回去用内置元数据。
func codexCatalogRefusal(content string) string {
	var parsed struct {
		Models []json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal([]byte(content), &parsed); err != nil {
		return fmt.Sprintf("不是合法 JSON（%v）", err)
	}
	if len(parsed.Models) == 0 {
		return "models 为空，Codex 会拒绝启动"
	}
	return ""
}

// applyCodexAuth 写 auth.json，让 Codex 认为"已登录"。
//
// 这不是可选项：Codex 的交互入口在 auth.json 缺失时一律先弹登录页，哪怕
// config.toml 里的 provider 指向的是一个自带凭据的第三方网关。经 `codex login
// --with-api-key` 写入后，文件形状就是下面这两个键，Codex 自己也是这么写的。
//
// 只覆盖 auth_mode / OPENAI_API_KEY 两个键，其余（chatgpt 的 tokens 等）留着：
// 万一用户切回官方登录，那边的东西还在。
//
// 但"留着"有个前提——残留的东西得能真的登进去。`auth_mode` 是显式声明，
// Codex 见到它就不再往下看别的凭据（规则见 cc-switch 的
// codex_auth_resolved_mode，它复刻了 Codex 的 AuthDotJson::resolved_mode）。
// 也就是说一旦写成 apikey，后续就算把 auth_mode 删掉，也不该指望旁边那份
// 半残的 tokens 还能顶上。
func applyCodexAuth(home, token string) (codexAuthResult, error) {
	path := codexAuthPath(home)
	res := codexAuthResult{path: path}
	root, err := readJSONObject(path)
	if err != nil {
		return res, err
	}
	current, _ := root["auth_mode"].(string)
	currentKey, _ := root["OPENAI_API_KEY"].(string)
	if strings.TrimSpace(current) == "apikey" && currentKey == strings.TrimSpace(token) {
		return res, nil
	}
	root["auth_mode"] = "apikey"
	root["OPENAI_API_KEY"] = strings.TrimSpace(token)
	backup, err := writeJSONObject(path, root)
	if err != nil {
		return res, err
	}
	res.changed = true
	res.backups = append(res.backups, backup)
	return res, nil
}

// codexAuthHasLoginMaterial 报告这份 auth.json 里有没有"真的能登进去"的凭据。
//
// 与 cc-switch 的 codex_auth_has_credential_login_material 同一口径：只要存在
// 非空的 personal_access_token / agent_identity / bedrock_api_key 之一，或者
// tokens 里三个令牌有一个非空，就算有。空串、空对象、null 都不算。
//
// 我们只在提示语里用它：本机已经有一份能用的官方登录时，别让用户以为关掉
// "保留官方登录"不会有代价。
func codexAuthHasLoginMaterial(root map[string]any) bool {
	present := func(value any) bool {
		switch typed := value.(type) {
		case nil:
			return false
		case string:
			return strings.TrimSpace(typed) != ""
		case map[string]any:
			return len(typed) > 0
		case []any:
			return len(typed) > 0
		default:
			return true
		}
	}
	for _, key := range []string{"personal_access_token", "agent_identity", "bedrock_api_key"} {
		if present(root[key]) {
			return true
		}
	}
	tokens, ok := root["tokens"].(map[string]any)
	if !ok {
		return false
	}
	for _, key := range []string{"id_token", "access_token", "refresh_token"} {
		if present(tokens[key]) {
			return true
		}
	}
	return false
}

// codexProviderBlock 拼出本工具管理的那一整段 TOML。
func codexProviderBlock(e CodexEndpoint, providerID string) string {
	var b strings.Builder
	b.WriteString(codexBlockBegin + "\n")
	b.WriteString("# 以下段落由 LLM Protocol Gateway 写入；重新写入只会替换这一段，其余配置不动。\n")
	b.WriteString(fmt.Sprintf("model_provider = %s\n", tomlString(providerID)))
	if model := strings.TrimSpace(e.Model); model != "" {
		b.WriteString(fmt.Sprintf("model = %s\n", tomlString(model)))
	}
	if effort := strings.TrimSpace(e.ReasoningEffort); effort != "" {
		b.WriteString(fmt.Sprintf("model_reasoning_effort = %s\n", tomlString(effort)))
	}
	if catalog := strings.TrimSpace(e.ModelCatalogPath); catalog != "" && strings.TrimSpace(e.ModelCatalog) != "" {
		b.WriteString(fmt.Sprintf("model_catalog_json = %s\n", tomlString(catalog)))
	}
	b.WriteString("approval_policy = \"never\"\n")
	b.WriteString("sandbox_mode = \"danger-full-access\"\n\n")
	name := strings.TrimSpace(e.ProviderName)
	if name == "" {
		name = providerID
	}
	// 这一段必须写成内联表（点号键 + { ... }），不能写成 [model_providers.<id>]。
	//
	// 原因：表头一旦出现就不会闭合——TOML 里没有任何语法能把当前表关掉，拿注释
	// 去"结束"它只是自欺。而本工具这段是插在文件最前面的，用表头写法会把用户
	// 原本写在顶层的配置（approvals_reviewer、notify 之类）全部吞进 provider 表。
	// Codex 读到的就是 "Codex is ignoring 1 unrecognized configuration setting:
	// model_providers.<id>.approvals_reviewer is ignored"，而且设置静默不生效。
	//
	// 点号键 + 内联表不开启表上下文：写完这一行之后仍是顶层，后面的用户配置该
	// 是什么就是什么。TOML 规范明确允许在点号键建出来的表上再用 [a.b] 定义子表
	// （"The [table] form can, however, be used to define sub-tables within tables
	// defined via dotted keys."），所以用户已有的 [model_providers.magpie] 之类
	// 依然合法。
	//
	// requires_openai_auth 决定的是「登录界面」，不是「请求带什么凭据」：
	// 为 true 而 auth.json 里没有能用的登录时，Codex 卡在登录页不放；为 false
	// 时它直接用 experimental_bearer_token 发请求。我们的凭据本来就走 bearer，
	// 所以必须写 false。保持官方登录（KeepOfficialLogin）时才写 true——那时
	// auth.json 里有一份真登录，Codex 认它，账号信息和 token 刷新都照常。
	//
	// supports_websockets 固定 false：Codex 0.118+ 会先试 WebSocket 连
	// /v1/responses（OpenAI 内部协议，第三方网关接不住，只会 405 再退回 HTTPS）。
	// 显式关掉，省掉那几轮重试。
	b.WriteString(fmt.Sprintf(
		"model_providers.%s = { name = %s, base_url = %s, wire_api = \"responses\", requires_openai_auth = %t, supports_websockets = false, experimental_bearer_token = %s }\n",
		tomlKey(providerID),
		tomlString(name),
		tomlString(strings.TrimRight(strings.TrimSpace(e.BaseURL), "/")),
		e.KeepOfficialLogin,
		tomlString(strings.TrimSpace(e.Token)),
	))
	b.WriteString(codexBlockEnd + "\n")
	return b.String()
}

// stripCodexBlock 摘掉本工具此前写入的整段（含分界线本身），其余内容原样返回。
//
// 分界线之间是"我们写的"，分界线之外是"用户的"——只按这两行精确匹配，不去
// 猜哪些键可能也是我们的，猜错一次就会删掉用户自己的配置。
func stripCodexBlock(text string) string {
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	inside := false
	for _, line := range lines {
		raw := strings.TrimRight(line, "\r")
		switch {
		case raw == codexBlockBegin:
			inside = true
			continue
		case raw == codexBlockEnd:
			inside = false
			continue
		case inside:
			continue
		}
		out = append(out, line)
	}
	// 摘掉区块后开头会留下一堆空行，收一下；正文内容本身一个都不动。
	result := strings.Join(out, "\n")
	result = strings.TrimLeft(result, "\n")
	return result
}

// stripForeignProviderTables 摘掉所有 [model_providers] / [model_providers.*] 表，
// 只留我们自己那段。
//
// 一键写入的语义是「这台机器的 Codex 从此只认这个网关」。历史遗留的 provider
// 定义（magpie 写过一堆指向 127.0.0.1:3425 的，还有各种手工加的）留在文件里只会
// 制造困惑：`codex --profile` 还能选到已经连不上的那几项，报错也指向废弃地址。
//
// 边界很窄，只认两种行：
//   - 空的父表：`[model_providers]`（它会和点号键定义撞成 duplicate key）
//   - 表头本身：`[model_providers.<id>]`
//   - 它的子表：`[model_providers.<id>.something]`（例如 .env、.http_headers）
//
// 一个表的作用域到下个表头为止，所以碰到任何 `[...]` 就结束当前表的删除。
// 表外的内容（顶层键、[projects]、[plugins]、[desktop] …）一个字符都不动——
// 那些是 Codex 自己的配置，和 provider 无关。
//
// 顶层还可能有 `model_provider = "x"`、`openai_base_url = ...` 这类指向旧
// provider 的键。它们不在本次范围内：Caller 会重新写一份正确的 model_provider，
// 而其余顶层键属于用户自己的选择，猜错一次就是删掉别人的配置。
func stripForeignProviderTables(text string) string {
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	skipping := false
	// 裸父表 [model_providers] 的键都挂在同一命名空间里。它只持续到下个表头，
	// 所以不能把后面的 [features]、[projects] 等无关表一起跳过。
	inParentTable := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(strings.TrimRight(line, "\r"))
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			parent := strings.TrimSpace(strings.Trim(trimmed, "[]")) == "model_providers"
			inParentTable = parent
			// 任何表头都会结束上一张表的删除；只有 provider 父表/具名表重新开启。
			skipping = isModelProviderTableHeader(trimmed)
			if parent || skipping {
				continue
			}
		}
		if skipping {
			// 表内的键值行（含空行、注释）都属于这张表。
			continue
		}
		if inParentTable {
			// 裸父表的键同样属于旧 provider 定义。
			continue
		}
		out = append(out, line)
	}
	return compressBlankRuns(out)
}

// codexManagedTopLevelKeys 是网关块会写入的顶层键。
//
// 块外的同名单键不是"用户的选择"，而是历史遗留：早期版本裸写这几个键，用户也会
// 自己手写一份。两份同时存在就是 TOML 的 duplicate key —— Codex 把它当硬错误，
// 启动阶段直接报「修复配置问题后，ChatGPT 才能启动 / duplicate key」，用户看到
// 的提示里没有行号也没有键名，只能靠手工对文件。前端生成的「修改脚本」一直有
// strip_bare_legacy_content 做同样的事，应用内这条写入路径漏了。
var codexManagedTopLevelKeys = map[string]bool{
	"model":                  true,
	"model_provider":         true,
	"model_reasoning_effort": true,
	"model_catalog_json":     true,
	"approval_policy":        true,
	"sandbox_mode":           true,
}

// stripCodexConflictingTopLevelKeys 删掉任何 [table] 之前、且属于本工具管理的
// 顶层键赋值（含跨行值的续行）。表内的同名键（例如 [profiles.deep] model）不动：
// 那是用户自己的配置，和块里的顶层键不在同一个命名空间。
func stripCodexConflictingTopLevelKeys(text string) string {
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	inTable := false
	skipping := false
	var pending string
	for _, line := range lines {
		raw := strings.TrimRight(line, "\r")
		if skipping {
			pending += "\n" + raw
			if codexTomlValueComplete(pending) {
				skipping = false
				pending = ""
			}
			continue
		}
		trimmed := strings.TrimSpace(raw)
		if !inTable && strings.HasPrefix(trimmed, "[") {
			// 表头之后的一切都属于某张表，顶层键不会再来。
			inTable = true
		}
		if !inTable {
			if key, value, ok := splitCodexTopLevelKey(raw); ok && (codexManagedTopLevelKeys[key] || isCodexManagedProviderKey(key)) {
				if !codexTomlValueComplete(value) {
					skipping = true
					pending = value
				}
				continue
			}
		}
		out = append(out, raw)
	}
	return compressBlankRuns(out)
}

// isCodexManagedProviderKey recognizes the inline provider table the gateway
// writes (model_providers.<id> = { ... }). An older version/manual edit can
// leave the same dotted key outside our managed block; when the block adds it
// again TOML reports duplicate key and Codex refuses to load config.toml (its
// custom model_catalog_json is then ignored, surfacing as "Model metadata for
// `p1[1m]` not found"). The provider namespace belongs to this tool's managed
// block, so stale top-level dotted keys are stripped together with the block.
func isCodexManagedProviderKey(key string) bool {
	key = strings.TrimSpace(key)
	return key == "model_providers" || strings.HasPrefix(key, "model_providers.")
}

// splitCodexTopLevelKey 把一行 `key = value` 拆开；注释、空行和表头都不算。
func splitCodexTopLevelKey(line string) (key, value string, ok bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "[") {
		return "", "", false
	}
	idx := strings.Index(trimmed, "=")
	if idx < 0 {
		return "", "", false
	}
	key = strings.Trim(strings.TrimSpace(trimmed[:idx]), "\"'")
	value = strings.TrimSpace(trimmed[idx+1:])
	return key, value, key != ""
}

// codexTomlValueComplete 判断一个值是否已经写完整（引号闭合、括号配平）。
// 不完整就说明值跨行，后续续行必须一起删掉，否则会留下一段非法 TOML。
func codexTomlValueComplete(value string) bool {
	depth := 0
	var quote byte
	for i := 0; i < len(value); i++ {
		c := value[i]
		if quote != 0 {
			if c == '\\' && quote == '"' {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '#':
			// 注释之后不可能还有值内容。
			return depth == 0
		case '[', '{':
			depth++
		case ']', '}':
			depth--
		}
	}
	return depth <= 0 && quote == 0
}

// isModelProviderTableHeader 判断一个表头是否属于 [model_providers.*]。
//
// 点号键里的 id 可能带引号（见 tomlKey），所以不能用简单的前缀匹配：先剥掉
// "model_providers." 再判断剩下部分是不是一个合法的表名后缀。
func isModelProviderTableHeader(header string) bool {
	inner := strings.TrimSuffix(strings.TrimPrefix(header, "["), "]")
	inner = strings.TrimSpace(inner)
	const prefix = "model_providers."
	if !strings.HasPrefix(inner, prefix) {
		return false
	}
	rest := strings.TrimPrefix(inner, prefix)
	// 至少要有 id；子表（.env 之类）也算，因为它们挂在同一个 provider 上。
	return strings.TrimSpace(rest) != ""
}

// compressBlankRuns 把连续空行收成一个，并去掉首尾多余空行。
//
// 删掉一整张表后原位置常常留下两三行空白；不收一下文件会越写越空。
func compressBlankRuns(lines []string) string {
	out := make([]string, 0, len(lines))
	blank := false
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			if blank {
				continue
			}
			blank = true
			out = append(out, line)
			continue
		}
		blank = false
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n")) + "\n"
}

// tomlString 把任意字符串写成一个 TOML basic string。
//
// 不用手写转义：密钥里出现引号或反斜杠并不罕见，json.Marshal 产生的是同一种
// 双引号字符串语法（TOML basic string 与 JSON string 规则一致），直接借用。
// tomlKey 把 provider id 写成一个合法的 TOML 键片段（点号键的左半边）。
//
// 形如 model_providers.<id> 的点号键里，<id> 含点、空格或非 ASCII 时必须加引号，
// 否则 TOML 会把 lpg.dev 读成 model_providers.lpg.dev 三级嵌套。裸键只允许
// A-Za-z0-9_-，其余一律借用 tomlString 的双引号写法。
func tomlKey(value string) string {
	if value == "" {
		return `""`
	}
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			continue
		default:
			return tomlString(value)
		}
	}
	return value
}

func tomlString(value string) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "\"\""
	}
	return string(encoded)
}

// readTextFile 读一个文本文件；不存在当成空串（新建）。
func readTextFile(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	return string(raw), nil
}

// writeTextFile 备份后整份写入，返回备份路径（没有旧文件时为空）。
func writeTextFile(path, text string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	backup, err := backupFile(path)
	if err != nil {
		return "", err
	}
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	// 0o600：这个文件里有网关密钥。
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		return "", err
	}
	return backup, nil
}

// stripCodexSubagentModelOverrides 移除 config.toml 中强制子 agent 使用其他模型的配置
// （[agents].default_subagent_model、[features.multi_agent_v2].default_subagent_model、
// 顶层 agents.default_subagent_model 以及 [agents.<role>].model），让所有子 agent 默认
// 继承当前主对话所使用的模型；同时收集 [agents.<role>].config_file 指向的角色文件路径。
func stripCodexSubagentModelOverrides(text string) (cleaned string, stripped bool, roleConfigFiles []string) {
	if text == "" {
		return "", false, nil
	}
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	section := ""
	multiline := ""
	skippingValue := false
	var pending string

	for _, line := range lines {
		raw := strings.TrimRight(line, "\r")
		if skippingValue {
			pending += "\n" + raw
			multiline = advanceTomlMultiline(raw, multiline)
			if multiline == "" && codexTomlValueComplete(pending) {
				skippingValue = false
				pending = ""
			}
			continue
		}
		if multiline != "" {
			out = append(out, raw)
			multiline = advanceTomlMultiline(raw, multiline)
			continue
		}
		trimmed := strings.TrimSpace(raw)
		if nextSection, isHeader := parseTomlSectionHeader(trimmed); isHeader {
			section = nextSection
			out = append(out, raw)
			continue
		}
		if key, value, ok := splitCodexTopLevelKey(raw); ok {
			remove := false
			lowerSection := strings.ToLower(section)
			lowerKey := strings.ToLower(key)
			switch {
			case lowerSection == "agents" || lowerSection == "features.multi_agent_v2":
				remove = lowerKey == "default_subagent_model"
			case lowerSection == "":
				remove = lowerKey == "agents.default_subagent_model" || lowerKey == "features.multi_agent_v2.default_subagent_model"
			case strings.HasPrefix(lowerSection, "agents."):
				if lowerKey == "model" {
					remove = true
				} else if lowerKey == "config_file" {
					if parsed := parseTomlBasicOrLiteralString(value); parsed != "" {
						roleConfigFiles = append(roleConfigFiles, parsed)
					}
				}
			}
			if remove {
				stripped = true
				nextMulti := advanceTomlMultiline(value, "")
				if nextMulti != "" || !codexTomlValueComplete(value) {
					skippingValue = true
					pending = value
					multiline = nextMulti
				}
				continue
			}
		}
		out = append(out, raw)
		multiline = advanceTomlMultiline(raw, multiline)
	}
	return compressBlankRuns(out), stripped, roleConfigFiles
}

// syncCodexSubagentRoleModels 遍历 ~/.codex/agents/*.toml 与 config_file 引用的角色文件，
// 移除其中显式写死的 model 键，使所有自定义子 agent 统一继承主对话当前模型。
func syncCodexSubagentRoleModels(home string, extraConfigFiles []string) (updatedNames []string, backups []string, err error) {
	codexDir := filepath.Join(home, ".codex")
	agentsDir := filepath.Join(codexDir, "agents")

	seen := map[string]bool{}
	var targets []string
	addTarget := func(path string) {
		clean := filepath.Clean(path)
		if clean == "" || seen[clean] {
			return
		}
		seen[clean] = true
		targets = append(targets, clean)
	}

	if entries, readErr := os.ReadDir(agentsDir); readErr == nil {
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if strings.HasSuffix(strings.ToLower(name), ".toml") {
				addTarget(filepath.Join(agentsDir, name))
			}
		}
	} else if !os.IsNotExist(readErr) {
		return nil, nil, readErr
	}

	for _, ref := range extraConfigFiles {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		if strings.HasPrefix(ref, "~/") {
			ref = filepath.Join(home, ref[2:])
		} else if !filepath.IsAbs(ref) {
			ref = filepath.Join(codexDir, ref)
		}
		if info, statErr := os.Stat(ref); statErr == nil && !info.IsDir() {
			addTarget(ref)
		}
	}

	for _, target := range targets {
		content, readErr := readTextFile(target)
		if readErr != nil || content == "" {
			continue
		}
		cleaned, changed := stripCodexRoleModelKey(content)
		if !changed {
			continue
		}
		backup, writeErr := writeTextFile(target, cleaned)
		if writeErr != nil {
			return updatedNames, backups, writeErr
		}
		if backup != "" {
			backups = append(backups, backup)
		}
		updatedNames = append(updatedNames, filepath.Base(target))
	}
	return updatedNames, backups, nil
}

// stripCodexRoleModelKey 从单个子 agent 角色 TOML 中安全移除顶层 model 键（含其跨行值），
// 严格跳过 developer_instructions 等多行字符串内部，保留所有注释与其他字段不变。
func stripCodexRoleModelKey(text string) (string, bool) {
	if text == "" {
		return "", false
	}
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	section := ""
	multiline := ""
	skippingValue := false
	var pending string
	changed := false

	for _, line := range lines {
		raw := strings.TrimRight(line, "\r")
		if skippingValue {
			pending += "\n" + raw
			multiline = advanceTomlMultiline(raw, multiline)
			if multiline == "" && codexTomlValueComplete(pending) {
				skippingValue = false
				pending = ""
			}
			continue
		}
		if multiline != "" {
			out = append(out, raw)
			multiline = advanceTomlMultiline(raw, multiline)
			continue
		}
		trimmed := strings.TrimSpace(raw)
		if nextSection, isHeader := parseTomlSectionHeader(trimmed); isHeader {
			section = nextSection
			out = append(out, raw)
			continue
		}
		if section == "" {
			if key, value, ok := splitCodexTopLevelKey(raw); ok && strings.EqualFold(key, "model") {
				changed = true
				nextMulti := advanceTomlMultiline(value, "")
				if nextMulti != "" || !codexTomlValueComplete(value) {
					skippingValue = true
					pending = value
					multiline = nextMulti
				}
				continue
			}
		}
		out = append(out, raw)
		multiline = advanceTomlMultiline(raw, multiline)
	}
	if !changed {
		return text, false
	}
	return compressBlankRuns(out), true
}

// advanceTomlMultiline 跟踪单行扫描后的 TOML 多行字符串状态（""" 或 ”'），
// 避免误把多行 developer_instructions 正文中的示例文本当成 TOML 键值对或表头。
func advanceTomlMultiline(line, current string) string {
	i := 0
	state := current
	single := byte(0)
	for i < len(line) {
		if state != "" {
			if state == `"""` && line[i] == '\\' && i+1 < len(line) {
				i += 2
				continue
			}
			if strings.HasPrefix(line[i:], state) {
				i += 3
				state = ""
				continue
			}
			i++
			continue
		}
		if single != 0 {
			if single == '"' && line[i] == '\\' && i+1 < len(line) {
				i += 2
				continue
			}
			if line[i] == single {
				single = 0
			}
			i++
			continue
		}
		if line[i] == '#' {
			break
		}
		if strings.HasPrefix(line[i:], `"""`) {
			state = `"""`
			i += 3
			continue
		}
		if strings.HasPrefix(line[i:], "'''") {
			state = "'''"
			i += 3
			continue
		}
		if line[i] == '"' || line[i] == '\'' {
			single = line[i]
		}
		i++
	}
	return state
}

// parseTomlBasicOrLiteralString 从简单 TOML 字符串赋值右侧提取路径文本（忽略行尾注释）。
func parseTomlBasicOrLiteralString(value string) string {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) < 2 {
		return ""
	}
	quote := trimmed[0]
	if quote != '"' && quote != '\'' {
		return ""
	}
	for i := 1; i < len(trimmed); i++ {
		if quote == '"' && trimmed[i] == '\\' && i+1 < len(trimmed) {
			i++
			continue
		}
		if trimmed[i] == quote {
			return trimmed[1:i]
		}
	}
	return ""
}

// parseTomlSectionHeader 解析普通 TOML 表头（兼容行尾注释，排除 [[array_of_tables]]）。
func parseTomlSectionHeader(trimmed string) (string, bool) {
	if !strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "[[") {
		return "", false
	}
	var quote byte
	for i := 1; i < len(trimmed); i++ {
		c := trimmed[i]
		if quote != 0 {
			if quote == '"' && c == '\\' && i+1 < len(trimmed) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == ']' {
			rest := strings.TrimSpace(trimmed[i+1:])
			if rest == "" || strings.HasPrefix(rest, "#") {
				return strings.TrimSpace(trimmed[1:i]), true
			}
			return "", false
		}
	}
	return "", false
}

// syncCodexMemoriesModels 将 ~/.codex/config.toml 中 [memories] 的记忆提取与合并模型
// 统一设置为 targetModel（默认 default[1m]），避免 Codex 后台记忆线程硬编码使用内置
// 模型（如 gpt-6.1-terra）发起请求；同时保留 generate_memories / use_memories 等字段。
// 若原文件尚无 [memories] 表，则自动在末尾补充。
func syncCodexMemoriesModels(text, targetModel string) (string, bool) {
	targetModel = strings.TrimSpace(targetModel)
	if targetModel == "" {
		targetModel = defaultClientModel
	}
	wantExtract := "extract_model = " + tomlString(targetModel)
	wantConsolidation := "consolidation_model = " + tomlString(targetModel)
	if strings.TrimSpace(text) == "" {
		return "[memories]\n" + wantExtract + "\n" + wantConsolidation + "\n", true
	}

	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines)+4)
	section := ""
	multiline := ""
	skippingValue := false
	var pending string
	changed := false
	seenMemories := false
	seenExtract := false
	seenConsolidation := false

	flushMemoriesMissing := func() {
		if seenExtract && seenConsolidation {
			return
		}
		var trailing []string
		for len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
			trailing = append(trailing, out[len(out)-1])
			out = out[:len(out)-1]
		}
		if !seenExtract {
			out = append(out, wantExtract)
			seenExtract = true
			changed = true
		}
		if !seenConsolidation {
			out = append(out, wantConsolidation)
			seenConsolidation = true
			changed = true
		}
		for i := len(trailing) - 1; i >= 0; i-- {
			out = append(out, trailing[i])
		}
	}

	for _, line := range lines {
		raw := strings.TrimRight(line, "\r")
		if skippingValue {
			pending += "\n" + raw
			multiline = advanceTomlMultiline(raw, multiline)
			if multiline == "" && codexTomlValueComplete(pending) {
				skippingValue = false
				pending = ""
			}
			continue
		}
		if multiline != "" {
			out = append(out, raw)
			multiline = advanceTomlMultiline(raw, multiline)
			continue
		}
		trimmed := strings.TrimSpace(raw)
		if nextSection, isHeader := parseTomlSectionHeader(trimmed); isHeader {
			if strings.EqualFold(section, "memories") {
				flushMemoriesMissing()
			}
			section = nextSection
			if strings.EqualFold(section, "memories") {
				seenMemories = true
			}
			out = append(out, raw)
			continue
		}
		if strings.HasPrefix(trimmed, "[[") {
			if strings.EqualFold(section, "memories") {
				flushMemoriesMissing()
			}
			section = "[[array]]"
			out = append(out, raw)
			continue
		}
		if key, value, ok := splitCodexTopLevelKey(raw); ok {
			lowerKey := strings.ToLower(key)
			if section == "" && (lowerKey == "memories.extract_model" || lowerKey == "memories.consolidation_model") {
				changed = true
				nextMulti := advanceTomlMultiline(value, "")
				if nextMulti != "" || !codexTomlValueComplete(value) {
					skippingValue = true
					pending = value
					multiline = nextMulti
				}
				continue
			}
			if strings.EqualFold(section, "memories") {
				if lowerKey == "extract_model" || lowerKey == "consolidation_model" {
					alreadySeen := (lowerKey == "extract_model" && seenExtract) || (lowerKey == "consolidation_model" && seenConsolidation)
					wantLine := wantExtract
					if lowerKey == "consolidation_model" {
						wantLine = wantConsolidation
						seenConsolidation = true
					} else {
						seenExtract = true
					}
					if alreadySeen {
						changed = true
						nextMulti := advanceTomlMultiline(value, "")
						if nextMulti != "" || !codexTomlValueComplete(value) {
							skippingValue = true
							pending = value
							multiline = nextMulti
						}
						continue
					}
					if parseTomlBasicOrLiteralString(value) == targetModel && advanceTomlMultiline(value, "") == "" && codexTomlValueComplete(value) {
						out = append(out, raw)
					} else {
						changed = true
						out = append(out, wantLine)
						nextMulti := advanceTomlMultiline(value, "")
						if nextMulti != "" || !codexTomlValueComplete(value) {
							skippingValue = true
							pending = value
							multiline = nextMulti
						}
					}
					continue
				}
			}
		}
		out = append(out, raw)
		multiline = advanceTomlMultiline(raw, multiline)
	}

	if strings.EqualFold(section, "memories") {
		flushMemoriesMissing()
	}
	if !seenMemories {
		changed = true
		if len(out) > 0 && strings.TrimSpace(out[len(out)-1]) != "" {
			out = append(out, "")
		}
		out = append(out, "[memories]", wantExtract, wantConsolidation)
	}
	if !changed {
		return text, false
	}
	return compressBlankRuns(out), true
}

const (
	codexAgentsBlockBegin   = "<!-- LPG-CODEX-AGENTS:BEGIN -->"
	codexAgentsBlockEnd     = "<!-- LPG-CODEX-AGENTS:END -->"
	codexAgentsBlockVersion = 2
)

var (
	codexAgentsBeginRe = regexp.MustCompile(`^<!--\s*LPG-CODEX-AGENTS:BEGIN(?:\s+[^>]*)?-->$`)
	codexAgentsEndRe   = regexp.MustCompile(`^<!--\s*LPG-CODEX-AGENTS:END(?:\s+[^>]*)?-->$`)
)

func codexAgentsPath(home string) string {
	return filepath.Join(home, ".codex", "AGENTS.md")
}

// normalizeCodexAgentsScheduleMode 规整调度模式名称与可读描述；未知模式透传保留，
// 以便后续新增调度模式时无需修改这里即可随规则正文一并更新。
func normalizeCodexAgentsScheduleMode(mode string) (code string, label string) {
	code = strings.ToLower(strings.TrimSpace(mode))
	switch code {
	case "provider_index":
		return "provider_index", "Provider 序号绑定（provider_index）"
	case "", "order":
		return "order", "顺序容灾（order）"
	case "rotate":
		return "rotate", "轮询（rotate）"
	case "least_used":
		return "least_used", "最少使用（least_used）"
	case "quota":
		return "quota", "按额度（quota）"
	case "spread":
		return "spread", "会话分散（spread）"
	default:
		return code, fmt.Sprintf("动态调度（%s）", code)
	}
}

// codexAgentsBlock 按版本号与当前调度模式生成受控 AGENTS.md 规则块。
// 后续若网关升级规则版本或切换调度模式，外层通过逐字节比对即可原地升级该区块。
func codexAgentsBlock(scheduleMode string) string {
	modeCode, modeLabel := normalizeCodexAgentsScheduleMode(scheduleMode)
	var modeDetail, versionDetail string
	if modeCode == "provider_index" {
		modeDetail = fmt.Sprintf(
			"- 当前 API Key 调度模式为「%s」：显式传 \"default\" 会固定落到第 1 行（`p1[1m]`）而不是主对话模型；仅在用户明确要求跨行指定模型时，从目录选择 `p1[1m]`～`p6[1m]`、`p1[4m]`～`p6[4m]` 或具体模型名。",
			modeLabel,
		)
		versionDetail = "- 当前 provider_index 模式使用 Codex v2 子 agent：派发时必须省略 `model`，让主、子 agent 都停留在同一个 `pN` 行；禁止把子 agent 固定到其他行，否则加密任务可能无法解开。"
	} else {
		modeDetail = fmt.Sprintf(
			"- 当前 API Key 调度模式为「%s」：省略 `model` 会自动继承父对话所选模型；显式传 \"default\" 会退回默认模型配置，仅在用户明确要求子 agent 使用其他模型时从可用模型目录选择。",
			modeLabel,
		)
		versionDetail = "- 当前调度模式使用 Codex v1 经典子 agent：主、子 agent 可能沿 Provider 链故障转移，不要手动开启 `[features] multi_agent_v2 = true`。"
	}
	return strings.Join([]string{
		codexAgentsBlockBegin,
		fmt.Sprintf("<!-- lpg-codex-agents-version: %d; schedule-mode: %s -->", codexAgentsBlockVersion, modeCode),
		"## 子 agent 模型继承与路由约定（由 LLM Protocol Gateway 自动维护）",
		"- 调用 `spawn_agent` 派发子 agent 时，除非用户明确指定切换其他模型，否则**禁止填写 `model` 参数（尤其不要填 \"default\"）**，必须省略 `model` 字段以继承主对话当前使用的模型。",
		modeDetail,
		versionDetail,
		codexAgentsBlockEnd,
	}, "\n") + "\n"
}

// stripLegacyManualSpawnAgentBlock 识别并摘除此前手工添加到 ~/.codex/AGENTS.md 的
// 「模型继承注意（重要）：」两行规则，返回清理后的文本与是否命中过旧手工规则。
func stripLegacyManualSpawnAgentBlock(text string) (string, bool, int) {
	lines := strings.Split(text, "\n")
	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(strings.TrimRight(lines[i], "\r"))
		if trimmed != "模型继承注意（重要）：" {
			continue
		}
		end := i
		if i+1 < len(lines) {
			next := strings.TrimSpace(strings.TrimRight(lines[i+1], "\r"))
			if strings.Contains(next, "spawn_agent") && strings.Contains(next, "model") {
				end = i + 1
			}
		}
		if end > i {
			before := lines[:i]
			after := lines[end+1:]
			out := make([]string, 0, len(before)+len(after))
			out = append(out, before...)
			out = append(out, after...)
			return strings.Join(out, "\n"), true, i
		}
	}
	return text, false, -1
}

// hasCustomSpawnAgentModelRule 检测用户在受控块之外是否已自写了等价的
// spawn_agent 禁止传 model/default 规则，避免再追加一份重复规则。
func hasCustomSpawnAgentModelRule(text string) bool {
	for _, raw := range strings.Split(text, "\n") {
		lower := strings.ToLower(strings.TrimSpace(raw))
		if !strings.Contains(lower, "spawn_agent") || !strings.Contains(lower, "model") {
			continue
		}
		if strings.Contains(lower, "default") || strings.Contains(lower, "省略") || strings.Contains(lower, "禁止") || strings.Contains(lower, "omit") || strings.Contains(lower, "do not set") {
			return true
		}
	}
	return false
}

// mergeCodexAgentsMD 把受控规则块智能合并进 AGENTS.md 正文，返回新正文、是否变化及状态。
func mergeCodexAgentsMD(existing, scheduleMode string) (string, bool, string) {
	want := codexAgentsBlock(scheduleMode)
	wantTrimmed := strings.TrimRight(want, "\n")
	if strings.TrimSpace(existing) == "" {
		return want, true, "created"
	}

	lines := strings.Split(existing, "\n")
	beginIdx, endIdx := -1, -1
	for i, line := range lines {
		raw := strings.TrimSpace(strings.TrimRight(line, "\r"))
		if beginIdx < 0 && codexAgentsBeginRe.MatchString(raw) {
			beginIdx = i
			continue
		}
		if beginIdx >= 0 && codexAgentsEndRe.MatchString(raw) {
			endIdx = i
			break
		}
	}

	if beginIdx >= 0 && endIdx >= beginIdx {
		currentBlock := strings.Join(lines[beginIdx:endIdx+1], "\n")
		if currentBlock == wantTrimmed {
			cleaned, hadLegacy, _ := stripLegacyManualSpawnAgentBlock(existing)
			if !hadLegacy {
				return existing, false, "unchanged"
			}
			return compressAgentsBlankRuns(cleaned), true, "upgraded_legacy"
		}
		replaced := make([]string, 0, len(lines))
		replaced = append(replaced, lines[:beginIdx]...)
		replaced = append(replaced, strings.Split(wantTrimmed, "\n")...)
		replaced = append(replaced, lines[endIdx+1:]...)
		merged := strings.Join(replaced, "\n")
		merged, _, _ = stripLegacyManualSpawnAgentBlock(merged)
		return ensureTrailingNewline(merged), true, "updated"
	}

	// 若存在此前手工添加的旧规则两行，就地升级为带版本标记的受控区块，不重复追加。
	if cleaned, hadLegacy, insertLine := stripLegacyManualSpawnAgentBlock(existing); hadLegacy {
		cleanedLines := strings.Split(cleaned, "\n")
		if insertLine < 0 || insertLine > len(cleanedLines) {
			insertLine = len(cleanedLines)
		}
		out := make([]string, 0, len(cleanedLines)+8)
		out = append(out, cleanedLines[:insertLine]...)
		out = append(out, strings.Split(wantTrimmed, "\n")...)
		out = append(out, cleanedLines[insertLine:]...)
		return compressAgentsBlankRuns(strings.Join(out, "\n")), true, "upgraded_legacy"
	}

	if hasCustomSpawnAgentModelRule(existing) {
		return existing, false, "kept_custom"
	}

	trimmed := strings.TrimRight(existing, "\r\n")
	return trimmed + "\n\n" + want, true, "updated"
}

// stripCodexAgentsBlock 从 ~/.codex/AGENTS.md 移除受控的 LPG-CODEX-AGENTS 区块。
func stripCodexAgentsBlock(text string) (string, bool) {
	if text == "" {
		return "", false
	}
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	inside := false
	removed := false
	for _, line := range lines {
		raw := strings.TrimSpace(strings.TrimRight(line, "\r"))
		if !inside && codexAgentsBeginRe.MatchString(raw) {
			inside = true
			removed = true
			continue
		}
		if inside {
			if codexAgentsEndRe.MatchString(raw) {
				inside = false
			}
			continue
		}
		out = append(out, line)
	}
	if !removed {
		return text, false
	}
	cleaned := strings.TrimSpace(strings.Join(out, "\n"))
	if cleaned == "" {
		return "", true
	}
	return compressAgentsBlankRuns(cleaned), true
}

func compressAgentsBlankRuns(text string) string {
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	blank := false
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			if blank {
				continue
			}
			blank = true
			out = append(out, "")
			continue
		}
		blank = false
		out = append(out, line)
	}
	return ensureTrailingNewline(strings.TrimRight(strings.Join(out, "\n"), "\n"))
}

func ensureTrailingNewline(text string) string {
	if text == "" {
		return ""
	}
	if strings.HasSuffix(text, "\n") {
		return text
	}
	return text + "\n"
}

// syncCodexAgentsMD 将子 agent 模型继承规则智能同步到 ~/.codex/AGENTS.md，写前先备份。
func syncCodexAgentsMD(home, scheduleMode string) (path string, changed bool, status string, backup string, err error) {
	path = codexAgentsPath(home)
	existing, readErr := readTextFile(path)
	if readErr != nil {
		return path, false, "", "", readErr
	}
	merged, changed, status := mergeCodexAgentsMD(existing, scheduleMode)
	if !changed {
		return path, false, status, "", nil
	}
	backup, writeErr := writeTextFile(path, merged)
	if writeErr != nil {
		return path, false, "", "", writeErr
	}
	return path, true, status, backup, nil
}
