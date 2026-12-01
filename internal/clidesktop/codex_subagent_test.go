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
