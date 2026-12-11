package gateway

import (
	"bytes"
	"encoding/json"
	"strings"
)

// normalizeResponsesToolSchemasForUpstream 在 Responses 请求送出前补齐工具
// schema 的 strict 元数据。
//
// OpenAI Responses 的 function 工具即使没有 strict=true，也有兼容上游会按
// “strict schema”解释 required/additionalProperties；Codex 的真实工具链里存在
// 嵌套对象，必须递归补齐，不能只看顶层。这里只做加法（补 false / required），
// 不改参数含义，幂等，失败时保留原请求体。
func normalizeResponsesToolSchemasForUpstream(body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return body
	}
	tools, _ := payload["tools"].([]any)
	if len(tools) == 0 {
		return body
	}
	changed := false
	for _, raw := range tools {
		tool, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if normalizeResponsesToolSchema(tool) {
			changed = true
		}
	}
	if !changed {
		return body
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return body
	}
	return encoded
}

// normalizeResponsesToolSchema 处理 Responses flat function 工具与 Chat nested 工具。
func normalizeResponsesToolSchema(tool map[string]any) bool {
	if tool == nil {
		return false
	}
	changed := false
	if fn, ok := tool["function"].(map[string]any); ok {
		if schema, ok := fn["parameters"].(map[string]any); ok {
			ensureObjectAdditionalProperties(schema)
			changed = true
		}
		if schema, ok := fn["input_schema"].(map[string]any); ok {
			ensureObjectAdditionalProperties(schema)
			changed = true
		}
		return changed
	}
	toolType := strings.ToLower(strings.TrimSpace(stringValue(tool["type"])))
	if toolType != "" && toolType != "function" && toolType != "custom" {
		return false
	}
	for _, key := range []string{"parameters", "input_schema"} {
		if schema, ok := tool[key].(map[string]any); ok {
			ensureObjectAdditionalProperties(schema)
			changed = true
		}
	}
	if custom, ok := tool["custom"].(map[string]any); ok {
		for _, key := range []string{"parameters", "input_schema"} {
			if schema, ok := custom[key].(map[string]any); ok {
				ensureObjectAdditionalProperties(schema)
				changed = true
			}
		}
	}
	return changed
}

// ensureResponsesToolSchemaJSON 是测试与调用方共用的便捷入口，返回是否是合法 JSON。
func ensureResponsesToolSchemaJSON(raw []byte) bool {
	var payload any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	return decoder.Decode(&payload) == nil
}

// ensureObjectAdditionalProperties 只补对象 schema 的 additionalProperties=false，
// 并递归子 schema；它刻意不改 required。非 strict 工具里可选参数仍然是可选，
// 不能为了绕过一个上游校验就把调用语义收紧。
func ensureObjectAdditionalProperties(schema map[string]any) {
	if schema == nil {
		return
	}
	nodeType := strings.TrimSpace(stringValue(schema["type"]))
	if nodeType == "object" || (nodeType == "" && schemaHasObjectKeywords(schema)) {
		schema["additionalProperties"] = false
		if properties, ok := schema["properties"].(map[string]any); ok {
			for _, child := range properties {
				if childSchema, ok := child.(map[string]any); ok {
					ensureObjectAdditionalProperties(childSchema)
				}
			}
		}
	}
	if child, ok := schema["items"].(map[string]any); ok {
		ensureObjectAdditionalProperties(child)
	}
	for _, key := range []string{"anyOf", "oneOf", "allOf"} {
		if children, ok := schema[key].([]any); ok {
			for _, raw := range children {
				if child, ok := raw.(map[string]any); ok {
					ensureObjectAdditionalProperties(child)
				}
			}
		}
	}
	for _, key := range []string{"$defs", "definitions"} {
		if defs, ok := schema[key].(map[string]any); ok {
			for _, child := range defs {
				if childSchema, ok := child.(map[string]any); ok {
					ensureObjectAdditionalProperties(childSchema)
				}
			}
		}
	}
}
