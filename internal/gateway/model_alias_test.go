package gateway

import (
	"strings"
	"testing"

	"github.com/luca/llm-protocol-gateway/internal/domain"
)

func TestResolveAPIKeyModelAlias(t *testing.T) {
	aliases := map[string]string{
		"opus4.8": "claude-opus-4-8",
		"sonnet5": "claude-sonnet-5",
	}

	if got, mapped := resolveAPIKeyModelAlias(aliases, "opus4.8"); got != "claude-opus-4-8" || !mapped {
		t.Fatalf("alias resolve got=%q mapped=%v", got, mapped)
	}
	if got, mapped := resolveAPIKeyModelAlias(aliases, "claude-opus-4-8"); got != "claude-opus-4-8" || mapped {
		t.Fatalf("real model passthrough got=%q mapped=%v", got, mapped)
	}
	if got, mapped := resolveAPIKeyModelAlias(aliases, "OPUS4.8"); got != "claude-opus-4-8" || !mapped {
		t.Fatalf("case-insensitive alias got=%q mapped=%v", got, mapped)
	}
}

func TestResolveConsumerModelLogsAliasMapping(t *testing.T) {
	router := NewRouter(domain.GatewayState{
		Providers: []domain.Provider{{ID: "p1", DefaultModel: "default-model"}},
		Routes:    []domain.Route{{ID: "r1", ProviderID: "p1"}},
	})
	route := domain.Route{ID: "r1", ProviderID: "p1"}
	key := domain.APIKey{
		ModelAliases: map[string]string{"opus4.8": "claude-opus-4-8"},
	}

	model, logModel := resolveConsumerModel(router, route, key, true, "opus4.8")
	if model != "claude-opus-4-8" {
		t.Fatalf("model=%q", model)
	}
	if logModel != "opus4.8 -> claude-opus-4-8" {
		t.Fatalf("logModel=%q", logModel)
	}

	_, logModel = resolveConsumerModel(router, route, key, true, "claude-opus-4-8")
	if logModel != "claude-opus-4-8" {
		t.Fatalf("direct real model logModel=%q", logModel)
	}
}

func TestFinalizeRequestLogModelKeepsAliasAfterFailover(t *testing.T) {
	got := finalizeRequestLogModel("luca-glm5.2 -> glm5.2", "glm5.2", "glm5.2-backup")
	if got != "luca-glm5.2 -> glm5.2-backup" {
		t.Fatalf("got=%q", got)
	}
	if got := finalizeRequestLogModel("glm5.2", "glm5.2", "glm5.2"); got != "glm5.2" {
		t.Fatalf("passthrough got=%q", got)
	}
	if got := finalizeRequestLogModel("", "glm5.2", ""); got != "glm5.2" {
		t.Fatalf("empty logModel got=%q", got)
	}
	if got := finalizeRequestLogModel("gpt-5.6-terra", "gpt-5.6-terra", "gemini-4-hydrogen"); got != "gpt-5.6-terra -> gemini-4-hydrogen" {
		t.Fatalf("fallback conversion logModel got=%q", got)
	}
	if got := finalizeRequestLogModel("m1[1m]", "m1", "m1"); got != "m1" {
		t.Fatalf("context tag only got=%q, want m1", got)
	}
}

func TestResolveModelOverrideAlwaysWins(t *testing.T) {
	router := NewRouter(domain.GatewayState{
		Providers: []domain.Provider{{ID: "p1", DefaultModel: "default-model"}},
		Routes:    []domain.Route{{ID: "r1", ProviderID: "p1"}},
	})
	route := domain.Route{ID: "r1", ProviderID: "p1"}

	if got := router.ResolveModel(route, "claude-opus-4-8", "claude-opus-4-7[1m]"); got != "claude-opus-4-8" {
		t.Fatalf("opus request should still use override, got %q", got)
	}
	if got := router.ResolveModel(route, "claude-opus-4-8", "claude-haiku-4-5-20251001"); got != "claude-opus-4-8" {
		t.Fatalf("haiku request should still use override, got %q", got)
	}
	if got := router.ResolveModel(route, "claude-opus-4-8", "sonnet"); got != "claude-opus-4-8" {
		t.Fatalf("sonnet alias should still use override, got %q", got)
	}
	if got := router.ResolveModel(route, "", "claude-opus-4-7[1m]"); got != "claude-opus-4-7[1m]" {
		t.Fatalf("without override request model should pass through, got %q", got)
	}
}

func TestResolveConsumerModelFallsBackToDefaultWhenNotInProviderModels(t *testing.T) {
	router := NewRouter(domain.GatewayState{
		Providers: []domain.Provider{{
			ID:           "tuyadev",
			DefaultModel: "gpt-5.5",
			Models:       []domain.Model{{ID: "gpt-5.5"}, {ID: "gpt-4o"}},
		}},
		Routes: []domain.Route{{ID: "r1", ProviderID: "tuyadev"}},
	})
	route := domain.Route{ID: "r1", ProviderID: "tuyadev"}
	key := domain.APIKey{}

	model, logModel := resolveConsumerModel(router, route, key, true, "claude-sonnet-5")
	if model != "gpt-5.5" {
		t.Fatalf("expected default model fallback, got %q", model)
	}
	if logModel != "claude-sonnet-5 -> gpt-5.5" {
		t.Fatalf("logModel=%q", logModel)
	}

	model, _ = resolveConsumerModel(router, route, key, true, "gpt-4o")
	if model != "gpt-4o" {
		t.Fatalf("listed model should pass through, got %q", model)
	}
}

func TestResolveConsumerModelStripsProviderPinnedPrefix(t *testing.T) {
	router := NewRouter(domain.GatewayState{
		Providers: []domain.Provider{{
			ID:           "qoder-cn-账号",
			DefaultModel: "dfmodel",
			Models:       []domain.Model{{ID: "dfmodel"}, {ID: "qwen/qwen3-coder"}},
		}},
		Routes: []domain.Route{{ID: "r1", ProviderID: "qoder-cn-账号"}},
	})
	route := domain.Route{ID: "r1", ProviderID: "qoder-cn-账号"}

	model, logModel := resolveConsumerModel(router, route, domain.APIKey{}, true, "qoder-cn/dfmodel")
	if model != "dfmodel" {
		t.Fatalf("provider-pinned prefix should resolve to the catalog id, got %q", model)
	}
	if logModel != "qoder-cn/dfmodel -> dfmodel" {
		t.Fatalf("logModel=%q", logModel)
	}

	model, logModel = resolveConsumerModel(router, route, domain.APIKey{}, true, "qwen/qwen3-coder")
	if model != "qwen/qwen3-coder" || logModel != "qwen/qwen3-coder" {
		t.Fatalf("a slash model the provider lists must pass through, got model=%q logModel=%q", model, logModel)
	}

	model, _ = resolveConsumerModel(router, route, domain.APIKey{}, true, "other/dfmodel")
	if model != "dfmodel" {
		t.Fatalf("unknown namespace should still resolve to the listed tail, got %q", model)
	}

	model, _ = resolveConsumerModel(router, route, domain.APIKey{}, true, "other/unknown")
	if model != "dfmodel" {
		t.Fatalf("unresolvable request should fall back to the default, got %q", model)
	}
}

func TestErrorMessageFromValueUsesBodyDump(t *testing.T) {
	msg, errType := errorMessageFromValue(map[string]any{"code": "DeploymentNotFound", "detail": "model missing"}, "")
	if msg != "model missing" {
		t.Fatalf("unexpected message %q", msg)
	}
	if errType != "DeploymentNotFound" {
		t.Fatalf("unexpected type %q", errType)
	}
	if !strings.Contains(msg, "model") {
		t.Fatalf("expected model in message")
	}
}
