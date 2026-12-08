package gateway

import (
	"encoding/json"
	"testing"
)

func TestNormalizeOpenCodeGoResponsesToolOutputFlattensStructuredResults(t *testing.T) {
	t.Parallel()
	input := `{"model":"subq-savant-1.4-free","input":[{"type":"function_call_output","call_id":"c1","output":[{"type":"input_text","text":"first"},{"type":"input_image","image_url":"data:image/png;base64,abc"}]},{"type":"message","role":"user","content":"next"}]}`
	got := normalizeOpenCodeGoResponsesToolOutput([]byte(input), "subq-savant-1.4-free")
	var payload map[string]any
	if err := json.Unmarshal(got, &payload); err != nil {
		t.Fatalf("normalized body is not JSON: %v", err)
	}
	items := payload["input"].([]any)
	output := items[0].(map[string]any)["output"]
	if _, ok := output.(string); !ok {
		t.Fatalf("structured tool output must become a string, got %T (%v)", output, output)
	}
	if output != "first" {
		t.Fatalf("text content should be preserved, got %q", output)
	}

	// A non-SubQ model keeps the original bytes untouched.
	other := `{"model":"gpt-6-luna","input":[{"type":"function_call_output","call_id":"c1","output":[{"type":"input_text","text":"first"}]}]}`
	if got := normalizeOpenCodeGoResponsesToolOutput([]byte(other), "gpt-6-luna"); string(got) != other {
		t.Fatalf("non-SubQ model was rewritten: %s", got)
	}

	// String output is already native and must not be re-encoded.
	native := `{"model":"subq-savant-1.4-free","input":[{"type":"function_call_output","call_id":"c1","output":"ok"}]}`
	if got := normalizeOpenCodeGoResponsesToolOutput([]byte(native), "subq-savant-1.4-free"); string(got) != native {
		t.Fatalf("native string output changed: %s", got)
	}
}
