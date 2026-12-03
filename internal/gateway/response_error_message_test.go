package gateway

import "testing"

// OpenAI Responses 的成功响应带 "error": null；它不是错误，日志不能因此变红。
func TestExtractResponseErrorMessageIgnoresNilError(t *testing.T) {
	cases := []string{
		`{"id":"resp_1","object":"response","status":"completed","error":null}`,
		`{"id":"resp_1","status":"incomplete","error":null,"incomplete_details":{"reason":"max_output_tokens"}}`,
	}
	for _, body := range cases {
		if got := extractResponseErrorMessage([]byte(body)); got != "" {
			t.Fatalf("error = %q, want empty for %s", got, body)
		}
	}
	if got := extractResponseErrorMessage([]byte(`{"error":{"message":"boom","type":"api_error"}}`)); got != "boom" {
		t.Fatalf("real error = %q, want boom", got)
	}
	if got := extractResponseErrorMessage([]byte(`{"code":6004,"msg":"您的使用量已超出频率限制"}`)); got != "6004: 您的使用量已超出频率限制" {
		t.Fatalf("WorkBuddy error = %q", got)
	}
	if got := extractResponseErrorMessage([]byte(`{"code":0,"msg":"ok"}`)); got != "" {
		t.Fatalf("successful code envelope must not look like an error: %q", got)
	}
}

func TestExtractResponseErrorMessageHandlesSSEErrorsWithoutFalsePositives(t *testing.T) {
	failedSSE := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\"}}\n\n" +
		"event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"context_length_exceeded\",\"message\":\"context window exceeded\"}}}\n\n"
	if got := extractResponseErrorMessage([]byte(failedSSE)); got != "context_length_exceeded: context window exceeded" {
		t.Fatalf("failedSSE = %q, want context_length_exceeded: context window exceeded", got)
	}

	errSSE := "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"MissingSessionID\",\"message\":\"Request is missing x-opencode-session\"}}\n\n"
	if got := extractResponseErrorMessage([]byte(errSSE)); got != "MissingSessionID: Request is missing x-opencode-session" {
		t.Fatalf("errSSE = %q", got)
	}

	normalSSE := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r2\",\"error\":null}}\n\n" +
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"checking error handling\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"error\":null}}\n\ndatadata: [DONE]\n\n"
	if got := extractResponseErrorMessage([]byte(normalSSE)); got != "" {
		t.Fatalf("normalSSE falsely treated as error: %q", got)
	}
}
