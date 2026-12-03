package gateway

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// 保证源码、Go 内置脚本和可导入的连接器始终一致。
func TestCloudBaseConnectorArtifactsMatch(t *testing.T) {
	root := filepath.Join("..", "..", "connectors", "tencent-cloudbase-growth")
	source, err := os.ReadFile(filepath.Join(root, "adapter.py"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(source, mustReadBuiltinCloudBaseAdapter(t)) {
		t.Fatal("CloudBase adapter source differs from builtin copy")
	}
	bundle, err := os.ReadFile(filepath.Join(root, "tencent-cloudbase-growth.custom-connector.json"))
	if err != nil {
		t.Fatal(err)
	}
	var artifact struct {
		CustomProvider struct {
			Script struct{ Source string }
		}
	}
	if err := json.Unmarshal(bundle, &artifact); err != nil {
		t.Fatal(err)
	}
	if string(source) != artifact.CustomProvider.Script.Source {
		t.Fatal("CloudBase adapter source differs from import bundle")
	}
}

// 通过回环假 aiProxy 验证实际内置 adapter 的 HTTP 和 SSE 工具续轮。
func TestBuiltinCloudBaseAdapterToolRoundTrip(t *testing.T) {
	python := findPython(t)
	path := filepath.Join(t.TempDir(), "adapter.py")
	if err := writeTestFile(path, mustReadBuiltinCloudBaseAdapter(t)); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(python, "-B", filepath.Join("testdata", "tencent_cloudbase_adapter_roundtrip.py"), path)
	cmd.Env = append(cmd.Environ(), "PROVIDER_SCRIPT_PORT=0", "PROVIDER_SCRIPT_MAX_CONCURRENCY=0", "UPSTREAM_API_KEY=mock-key", "NO_PROXY=127.0.0.1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("CloudBase adapter HTTP regression failed: %v\n%s", err, out)
	}
}

// 内置适配器必须能读取上游各种缓存字段，并把它们写进 Responses / Claude 的
// usage。CloudBase SDK 的字段名不固定，丢掉任何一个都会让统计长期显示 0。
func TestBuiltinCloudBaseAdapterPreservesCacheUsage(t *testing.T) {
	python := findPython(t)
	source := string(mustReadBuiltinCloudBaseAdapter(t))
	for _, snippet := range []string{
		"def cache_read_tokens",
		"prompt_cache_hit_tokens",
		"input_tokens_details",
		"cache_read_input_tokens",
		"cache_creation_input_tokens",
	} {
		if !strings.Contains(source, snippet) {
			t.Fatalf("builtin adapter is missing %q", snippet)
		}
	}
	script := `import importlib.util, json
spec = importlib.util.spec_from_file_location("adapter", "__ADAPTER_PATH__")
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)
usage = {"prompt_tokens": 500, "completion_tokens": 7, "total_tokens": 507, "prompt_cache_hit_tokens": 400, "cache_creation_input_tokens": 20}
tool_call = {"id":"call_1","type":"function","function":{"name":"shell","arguments":json.dumps({"cmd":"pwd"})}}
completion = {"id":"c1","model":"m","choices":[{"message":{"role":"assistant","content":"checking","tool_calls":[tool_call]},"finish_reason":"tool_calls"}],"usage":usage}
completion = m.normalize_completion(completion, "m")
responses = m.completion_to_response(completion, "m", {"max_output_tokens":64,"input":"hi","store":False}, [{"role":"user","content":"hi"}])
claude = m.completion_to_claude(completion, "m")
print(json.dumps({"responses_usage":responses["usage"],"claude_usage":claude["usage"],"phases":[x.get("phase") for x in responses["output"]]}))
`
	path := filepath.Join(t.TempDir(), "adapter.py")
	if err := writeTestFile(path, mustReadBuiltinCloudBaseAdapter(t)); err != nil {
		t.Fatal(err)
	}
	// Python accepts forward slashes on every platform; inserting a raw Windows
	// path here would turn C:\Users into a \U Unicode escape.
	script = strings.ReplaceAll(script, "__ADAPTER_PATH__", filepath.ToSlash(path))
	cmd := exec.Command(python, "-c", script)
	cmd.Env = append(cmd.Environ(), "PROVIDER_SCRIPT_PORT=19999")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("adapter cache usage check failed: %v\n%s", err, out)
	}
	got := strings.TrimSpace(string(out))
	if !strings.Contains(got, `"cached_tokens": 400`) ||
		!strings.Contains(got, `"cache_read_input_tokens": 400`) ||
		!strings.Contains(got, `"input_tokens": 80`) {
		t.Fatalf("unexpected normalized usage: %s", got)
	}
	if !strings.Contains(got, `"commentary"`) {
		t.Fatalf("preamble before tool call must be commentary: %s", got)
	}
}

// 读取生产构建会嵌入的 CloudBase 适配脚本。
func mustReadBuiltinCloudBaseAdapter(t *testing.T) []byte {
	t.Helper()
	providers := builtinCustomProviders()
	if len(providers) != 1 {
		t.Fatalf("builtin providers = %d", len(providers))
	}
	return []byte(providers[0].Script.Source)
}

// findPython 在 CI 的三个平台上找可用的解释器：Linux/macOS 是 python3，
// Windows 的安装通常只提供 py 启动器。找不到就跳过，不让环境差异把测试判失败。
func findPython(t *testing.T) string {
	t.Helper()
	for _, candidate := range []string{"python3", "python", "py"} {
		if _, err := exec.LookPath(candidate); err == nil {
			return candidate
		}
	}
	t.Skip("no python interpreter available")
	return ""
}

// 将嵌入脚本写到具有最小权限的测试临时目录。
func writeTestFile(path string, body []byte) error {
	return os.WriteFile(path, body, 0o600)
}

// 验证 CloudBase aiProxy 返回 HTTP 413（含 JSON 与非 JSON 页面）时适配器准确返回 413，不再伪装成 502。
func TestBuiltinCloudBaseAdapterPreserves413PayloadTooLarge(t *testing.T) {
	python := findPython(t)
	// 适配器路径通过环境变量传入：Windows 路径里的反斜杠直接拼进 Python
	// 字符串会被当成 \U 转义，导致 SyntaxError。
	script := `import importlib.util, os
spec = importlib.util.spec_from_file_location("adapter", os.environ["ADAPTER_PATH"])
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)

s1, c1 = m.resolve_cloudbase_error_status("UPSTREAM_ERROR", "aiProxy returned HTTP 413", 413)
assert (s1, c1) == (413, "PAYLOAD_TOO_LARGE"), (s1, c1)
s2, c2 = m.resolve_cloudbase_error_status("UPSTREAM_ERROR", "aiProxy returned HTTP 413", 502)
assert (s2, c2) == (413, "PAYLOAD_TOO_LARGE"), (s2, c2)

orig_post = m.post_function
try:
    m.post_function = lambda payload, timeout, url="": (413, b"<html>413 Request Entity Too Large</html>", "text/html")
    comp, err = m.call_cloudbase_chat([{"role": "user", "content": "hi"}], "deepseek-v4.1-flash-1017")
    assert comp is None and err[0] == 413 and err[1] == "PAYLOAD_TOO_LARGE", err
finally:
    m.post_function = orig_post
print("OK")
`
	adapterPath := filepath.Join(t.TempDir(), "adapter.py")
	if err := writeTestFile(adapterPath, mustReadBuiltinCloudBaseAdapter(t)); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(python, "-B", "-c", script)
	cmd.Env = append(cmd.Environ(), "ADAPTER_PATH="+adapterPath,
		"PROVIDER_SCRIPT_PORT=0", "PROVIDER_SCRIPT_MAX_CONCURRENCY=0", "UPSTREAM_API_KEY=mock-key")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("413 preservation test failed: %v\n%s", err, out)
	}
}
