package clidesktop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// TestApplyCodexStripsSubagentModelOverrides 验证一键写入 Codex 时：
//  1. 移除 config.toml 中 [agents]/[features.multi_agent_v2] 的 default_subagent_model 与 [agents.<role>].model，
//     保留其他配置（如 max_concurrent_threads_per_session、[profiles.*].model）；
//  2. 移除 ~/.codex/agents/*.toml 与 [agents.<role>].config_file 角色文件中的顶层 model，
//     不误删 developer_instructions 多行字符串内的文本与注释；
//  3. 重复执行完全幂等，不会再次修改或生成冗余备份。
func TestApplyCodexStripsSubagentModelOverrides(t *testing.T) {
	home := withHome(t)
	codexDir := filepath.Join(home, ".codex")
	agentsDir := filepath.Join(codexDir, "agents")
	customDir := filepath.Join(codexDir, "custom-agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(customDir, 0o755); err != nil {
		t.Fatal(err)
	}

	configBody := `[features]
memories = true

[features.multi_agent_v2]
default_subagent_model = "gpt-5.5"
wait_agent_enabled = true

[agents]
max_concurrent_threads_per_session = 6
default_subagent_model = "gpt-5.6-terra"
default_subagent_reasoning_effort = "low"

[agents.log_scout]
description = "log scout"
model = "gpt-5.2"

[agents.reviewer]
config_file = "custom-agents/reviewer.toml"

[profiles.deep]
model = "keep-profile-model"
`
	writeFile(t, filepath.Join(codexDir, "config.toml"), configBody)

	logScoutBody := `name = "log_scout"
description = "只读日志侦察兵"
# 保留这条历史注释
model = "gpt-5.2"
model_reasoning_effort = "low"
sandbox_mode = "danger-full-access"
approval_policy = "never"

developer_instructions = """
用中文回答。
示例片段：
model = "inside-multiline-must-stay"
"""
`
	logScoutPath := filepath.Join(agentsDir, "log-scout.toml")
	writeFile(t, logScoutPath, logScoutBody)

	reviewerBody := `name = "reviewer"
model = "gpt-5.5"
model_reasoning_effort = "high"
`
	reviewerPath := filepath.Join(customDir, "reviewer.toml")
	writeFile(t, reviewerPath, reviewerBody)

	res, err := ApplyCodex(codexEndpoint())
	if err != nil {
		t.Fatalf("ApplyCodex: %v", err)
	}
	if !res.Changed {
		t.Fatal("首次执行应当报告 Changed=true")
	}

	// 1) 验证 config.toml 合法且已去掉子 agent 独立模型，保留其他设置。
	gotConfig := readFile(t, filepath.Join(codexDir, "config.toml"))
	var parsedConfig map[string]any
	if _, err := toml.Decode(gotConfig, &parsedConfig); err != nil {
		t.Fatalf("config.toml TOML 解析失败: %v\n%s", err, gotConfig)
	}
	if strings.Contains(gotConfig, "default_subagent_model") {
		t.Fatalf("default_subagent_model 应被清除：\n%s", gotConfig)
	}
	if strings.Contains(gotConfig, `gpt-5.2`) {
		t.Fatalf("[agents.log_scout].model 应被清除：\n%s", gotConfig)
	}
	for _, keep := range []string{
		"max_concurrent_threads_per_session = 6",
		`default_subagent_reasoning_effort = "low"`,
		"wait_agent_enabled = true",
		`model = "keep-profile-model"`,
	} {
		if !strings.Contains(gotConfig, keep) {
			t.Fatalf("config.toml 误删了保留项 %q：\n%s", keep, gotConfig)
		}
	}

	// 2) 验证角色文件合法且仅清除了顶层 model，多行指令与注释完好保留。
	gotScout := readFile(t, logScoutPath)
	var parsedScout map[string]any
	if _, err := toml.Decode(gotScout, &parsedScout); err != nil {
		t.Fatalf("log-scout.toml TOML 解析失败: %v\n%s", err, gotScout)
	}
	if _, exists := parsedScout["model"]; exists {
		t.Fatalf("log-scout.toml 顶层 model 应被移除，实际为 %v", parsedScout["model"])
	}
	if !strings.Contains(gotScout, "# 保留这条历史注释") {
		t.Fatalf("log-scout.toml 注释被误删：\n%s", gotScout)
	}
	if !strings.Contains(gotScout, `model = "inside-multiline-must-stay"`) {
		t.Fatalf("developer_instructions 多行字符串内文本被误删：\n%s", gotScout)
	}

	gotReviewer := readFile(t, reviewerPath)
	var parsedReviewer map[string]any
	if _, err := toml.Decode(gotReviewer, &parsedReviewer); err != nil {
		t.Fatalf("reviewer.toml TOML 解析失败: %v\n%s", err, gotReviewer)
	}
	if _, exists := parsedReviewer["model"]; exists {
		t.Fatalf("reviewer.toml 顶层 model 应被移除，实际为 %v", parsedReviewer["model"])
	}

	// 3) 幂等性验证：再次执行必须 Unchanged=true。
	res2, err := ApplyCodex(codexEndpoint())
	if err != nil {
		t.Fatalf("第二次 ApplyCodex: %v", err)
	}
	if !res2.Unchanged {
		t.Fatalf("第二次执行应当幂等（Unchanged=true），实际 backups=%v notes=%v", res2.Backups, res2.Notes)
	}
}

// TestApplyCodexSyncsMemoriesModelsToDefault1M 验证一键写入 Codex 时：
//  1. 已存在 [memories] 时保留 generate_memories / use_memories 等字段，
//     并将 extract_model 与 consolidation_model 统一设为 default[1m]（覆盖旧值如 p1[1m] / gpt-6.1-terra）；
//  2. 清理顶层残留的 memories.extract_model / memories.consolidation_model 避免 duplicate key；
//  3. 重复执行完全幂等，不会再次修改或生成冗余备份。
func TestApplyCodexSyncsMemoriesModelsToDefault1M(t *testing.T) {
	home := withHome(t)
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	configBody := `memories.extract_model = "p1[1m]"

[memories]
generate_memories = true
use_memories = true
extract_model = "p1[1m]"
consolidation_model = "gpt-6.1-terra"

[hooks.state]
trusted = true
`
	writeFile(t, filepath.Join(codexDir, "config.toml"), configBody)

	res, err := ApplyCodex(codexEndpoint())
	if err != nil {
		t.Fatalf("ApplyCodex: %v", err)
	}
	if !res.Changed {
		t.Fatal("首次执行应当报告 Changed=true")
	}

	gotConfig := readFile(t, filepath.Join(codexDir, "config.toml"))
	var parsed struct {
		Memories struct {
			GenerateMemories   bool   `toml:"generate_memories"`
			UseMemories        bool   `toml:"use_memories"`
			ExtractModel       string `toml:"extract_model"`
			ConsolidationModel string `toml:"consolidation_model"`
		} `toml:"memories"`
		Hooks map[string]any `toml:"hooks"`
	}
	if _, err := toml.Decode(gotConfig, &parsed); err != nil {
		t.Fatalf("config.toml TOML 解析失败: %v\n%s", err, gotConfig)
	}
	if !parsed.Memories.GenerateMemories || !parsed.Memories.UseMemories {
		t.Fatalf("[memories] 原有开关被破坏: %+v", parsed.Memories)
	}
	if parsed.Memories.ExtractModel != "default[1m]" || parsed.Memories.ConsolidationModel != "default[1m]" {
		t.Fatalf("[memories] 模型未统一为 default[1m]: %+v", parsed.Memories)
	}
	if parsed.Hooks["state"] == nil {
		t.Fatalf("[hooks.state] 应保留:\n%s", gotConfig)
	}

	res2, err := ApplyCodex(codexEndpoint())
	if err != nil {
		t.Fatalf("第二次 ApplyCodex: %v", err)
	}
	if !res2.Unchanged {
		t.Fatalf("第二次执行应当幂等（Unchanged=true），实际 backups=%v notes=%v", res2.Backups, res2.Notes)
	}
}

// TestApplyCodexAppendsMemoriesModelsWhenSectionMissing 验证没有 [memories] 表时会自动补充。
func TestApplyCodexAppendsMemoriesModelsWhenSectionMissing(t *testing.T) {
	home := withHome(t)
	if _, err := ApplyCodex(codexEndpoint()); err != nil {
		t.Fatalf("ApplyCodex: %v", err)
	}
	gotConfig := readFile(t, filepath.Join(home, ".codex", "config.toml"))
	var parsed struct {
		Memories struct {
			ExtractModel       string `toml:"extract_model"`
			ConsolidationModel string `toml:"consolidation_model"`
		} `toml:"memories"`
	}
	if _, err := toml.Decode(gotConfig, &parsed); err != nil {
		t.Fatalf("config.toml TOML 解析失败: %v\n%s", err, gotConfig)
	}
	if parsed.Memories.ExtractModel != "default[1m]" || parsed.Memories.ConsolidationModel != "default[1m]" {
		t.Fatalf("缺少 [memories] 时未自动补充 default[1m]: %+v\n%s", parsed.Memories, gotConfig)
	}
}

// TestApplyCodexSyncsAgentsMD 验证智能维护 ~/.codex/AGENTS.md：
//  1. 无文件时新建并写入带版本与调度模式标记的受控区块；
//  2. 切换调度模式（如 order -> provider_index -> 未来新模式）或旧版本标记时原地升级；
//  3. 遇到此前手工加的两行「模型继承注意（重要）：」规则时就地迁移为受控区块，不重复；
//  4. 遇到用户自写的其他 spawn_agent 禁传 model 规则时保留原内容不重复追加；
//  5. stripCodexAgentsBlock 只摘除受控区块，保留用户规则和 AionUi 区块。
func TestApplyCodexSyncsAgentsMD(t *testing.T) {
	// 1) 新建 + 幂等 + 模式升级
	home := withHome(t)
	e := codexEndpoint()
	e.ScheduleMode = "order"
	res, err := ApplyCodex(e)
	if err != nil {
		t.Fatalf("ApplyCodex(order): %v", err)
	}
	agentsPath := filepath.Join(home, ".codex", "AGENTS.md")
	if res.AgentsPath != agentsPath {
		t.Fatalf("AgentsPath = %q, want %q", res.AgentsPath, agentsPath)
	}
	gotOrder := readFile(t, agentsPath)
	if !strings.Contains(gotOrder, "<!-- lpg-codex-agents-version: 2; schedule-mode: order -->") {
		t.Fatalf("缺少版本与 order 标记:\n%s", gotOrder)
	}
	if !strings.Contains(gotOrder, "v1 经典子 agent") {
		t.Fatalf("order 模式缺少 v1 子 agent 说明:\n%s", gotOrder)
	}

	resRepeat, err := ApplyCodex(e)
	if err != nil {
		t.Fatalf("repeat ApplyCodex: %v", err)
	}
	if !resRepeat.Unchanged {
		t.Fatalf("重复执行应保持幂等 Unchanged=true，实际 backups=%v notes=%v", resRepeat.Backups, resRepeat.Notes)
	}

	// 切换调度模式到 provider_index，应原地升级而不是追加第二份
	e.ScheduleMode = "provider_index"
	if _, err := ApplyCodex(e); err != nil {
		t.Fatalf("ApplyCodex(provider_index): %v", err)
	}
	gotIndex := readFile(t, agentsPath)
	if strings.Count(gotIndex, codexAgentsBlockBegin) != 1 {
		t.Fatalf("切换模式后出现了多份区块:\n%s", gotIndex)
	}
	if !strings.Contains(gotIndex, "schedule-mode: provider_index") || !strings.Contains(gotIndex, "p1") {
		t.Fatalf("未升级为 provider_index 说明:\n%s", gotIndex)
	}
	if !strings.Contains(gotIndex, "v2 子 agent") || !strings.Contains(gotIndex, "同一个 `pN` 行") {
		t.Fatalf("provider_index 未说明 v2 同行约束:\n%s", gotIndex)
	}

	// 未知未来调度模式也应正常生成动态描述，不写死报错
	e.ScheduleMode = "smart_latency"
	if _, err := ApplyCodex(e); err != nil {
		t.Fatalf("ApplyCodex(smart_latency): %v", err)
	}
	gotFuture := readFile(t, agentsPath)
	if !strings.Contains(gotFuture, "schedule-mode: smart_latency") || !strings.Contains(gotFuture, "动态调度（smart_latency）") {
		t.Fatalf("未来新调度模式未动态适配:\n%s", gotFuture)
	}

	// 2) 迁移此前手工添加的两行规则（不重复追加）
	home2 := withHome(t)
	agents2 := filepath.Join(home2, ".codex", "AGENTS.md")
	_ = os.MkdirAll(filepath.Dir(agents2), 0o755)
	legacyContent := `- 请用中文回答

派活前先一句话说明派几个、各自负责什么,再开始。

模型继承注意（重要）：
- 调用 ` + "`spawn_agent`" + ` 派发子 agent 时，除非用户明确指定切换其他模型，否则**禁止填写 ` + "`model`" + ` 参数（尤其不要填 "default"）**，必须省略 ` + "`model`" + ` 字段以继承主对话当前使用的模型；显式传 "default" 在网关序号绑定模式下会被路由到第 1 行模型（` + "`p1`" + `）。

<!-- AIONUI:KNOWLEDGE_POLICY:BEGIN -->
keep-aionui
<!-- AIONUI:KNOWLEDGE_POLICY:END -->
`
	writeFile(t, agents2, legacyContent)
	e2 := codexEndpoint()
	e2.ScheduleMode = "provider_index"
	if _, err := ApplyCodex(e2); err != nil {
		t.Fatalf("ApplyCodex(legacy migrate): %v", err)
	}
	gotMigrated := readFile(t, agents2)
	if strings.Contains(gotMigrated, "模型继承注意（重要）：") {
		t.Fatalf("旧手工两行应被原地升级为受控块，不应残留重复:\n%s", gotMigrated)
	}
	if strings.Count(gotMigrated, codexAgentsBlockBegin) != 1 {
		t.Fatalf("受控块数量应为 1:\n%s", gotMigrated)
	}
	if !strings.Contains(gotMigrated, "keep-aionui") || !strings.Contains(gotMigrated, "- 请用中文回答") {
		t.Fatalf("用户原有规则与 AionUi 块应原样保留:\n%s", gotMigrated)
	}

	// 还原移除受控块后，AionUi 与用户规则依然完整
	stripped, removed := stripCodexAgentsBlock(gotMigrated)
	if !removed || strings.Contains(stripped, codexAgentsBlockBegin) || !strings.Contains(stripped, "keep-aionui") {
		t.Fatalf("stripCodexAgentsBlock 结果异常 (removed=%v):\n%s", removed, stripped)
	}

	// 3) 用户自写了其他表述的 spawn_agent 禁传规则时，保留原内容不重复追加
	home3 := withHome(t)
	agents3 := filepath.Join(home3, ".codex", "AGENTS.md")
	_ = os.MkdirAll(filepath.Dir(agents3), 0o755)
	customContent := "- 自定义：调用 spawn_agent 时禁止设置 model 字段（不要传 default）。\n"
	writeFile(t, agents3, customContent)
	if _, err := ApplyCodex(e2); err != nil {
		t.Fatalf("ApplyCodex(custom rule): %v", err)
	}
	gotCustom := readFile(t, agents3)
	if gotCustom != customContent {
		t.Fatalf("用户自写等价规则不应被覆写或重复追加:\n%s", gotCustom)
	}
}
