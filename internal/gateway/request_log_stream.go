package gateway

import (
	"bytes"
	"encoding/json"
	"strings"
)

const (
	streamFailureSummaryLimit = 1024
	streamFailureLineLimit    = 1024 * 1024
)

// streamFailureLog 只观察实际送出的 SSE 行，保留有界错误摘要，不缓存整个回答。
// 无法装入缓冲的单行会跳到下一个换行，后续事件仍可识别。
type streamFailureLog struct {
	line     []byte
	skipLine bool
	event    string
	message  string
}

// observe 按换行处理任意分片的 SSE 数据；心跳或正文不会被当作失败。
func (s *streamFailureLog) observe(p []byte) {
	for len(p) > 0 && s.message == "" {
		part, rest, complete := bytes.Cut(p, newlineByte)
		p = rest
		if !s.skipLine {
			switch {
			case len(s.line)+len(part) > streamFailureLineLimit:
				s.line = nil
				s.skipLine = true
			case complete && len(s.line) == 0:
				s.inspectLine(part)
			default:
				s.line = append(s.line, part...)
				if complete {
					s.inspectLine(s.line)
					s.line = s.line[:0]
				}
			}
		}
		if complete {
			s.skipLine = false
		}
	}
}

// inspectLine 只在结构化报错事件里读取消息；普通 delta 引用同名字段不算报错。
func (s *streamFailureLog) inspectLine(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		s.event = ""
		return
	}
	if field, ok := bytes.CutPrefix(line, []byte("event:")); ok {
		s.event = ""
		switch string(bytes.TrimSpace(field)) {
		case "error":
			s.event = "error"
		case "response.failed":
			s.event = "response.failed"
		case "response.incomplete":
			s.event = "response.incomplete"
		}
		return
	}
	if payload := dataPayload(line); len(payload) > 0 {
		if message := sseFrameFailureMessage(payload, s.event); message != "" {
			s.setFailure(message)
		}
	}
}

// setFailure 先脱敏再截断，防止只截了一半的凭据逃过脱敏规则。
func (s *streamFailureLog) setFailure(message string) {
	s.message = truncateForLog([]byte(scrubSensitiveMessage(message)), streamFailureSummaryLimit)
}

// failure 返回捕获到的报错，兼容最后一行 JSON 完整但没有换行的上游。
func (s *streamFailureLog) failure() string {
	if s.message == "" && !s.skipLine && len(s.line) > 0 {
		s.inspectLine(s.line)
	}
	return s.message
}

// streamTailHasFailure 判断最后一条 SSE data 是否已明确失败；已有终态不补第二个错误帧。
func streamTailHasFailure(tail []byte) bool {
	var payload []byte
	for len(tail) != 0 {
		index := bytes.LastIndexByte(tail, '\n')
		line := bytes.TrimSpace(tail[index+1:])
		tail = tail[:max(index, 0)]
		if len(line) == 0 {
			if payload != nil {
				break
			}
			continue
		}
		if line[0] == ':' {
			continue // 心跳不会改变已发送的终态。
		}
		if payload == nil {
			payload = dataPayload(line)
			if len(payload) == 0 || payload[0] != '{' {
				return false
			}
			continue
		}
		if name, ok := bytes.CutPrefix(line, []byte("event:")); ok {
			return sseFrameFailureMessage(payload, string(bytes.TrimSpace(name))) != ""
		}
		break
	}
	return sseFrameFailureMessage(payload, "") != ""
}

// sseFrameFailureMessage 检查 SSE 的事件名与顶层结构，不在模型文本中搜索错误词。
func sseFrameFailureMessage(raw []byte, eventName string) string {
	if len(raw) == 0 || raw[0] != '{' {
		return ""
	}
	// 普通输出是热路径：只有可能包含错误结构的帧才解 JSON。
	if eventName == "" && !bytes.Contains(raw, errorFieldMark) && !bytes.Contains(raw, failedFrameMark) && !bytes.Contains(raw, incompleteFrameMark) {
		return ""
	}
	var payload map[string]any
	if json.Unmarshal(raw, &payload) != nil {
		return ""
	}
	return ssePayloadFailureMessage(payload, eventName)
}

var (
	errorFieldMark      = []byte(`"error"`)
	failedFrameMark     = []byte(`"response.failed"`)
	incompleteFrameMark = []byte(`"response.incomplete"`)
)

// ssePayloadFailureMessage 解析标准错误信封，并把正常的输出长度终止与流异常分开。
func ssePayloadFailureMessage(payload map[string]any, eventName string) string {
	eventType := strings.TrimSpace(stringValue(payload["type"]))
	if eventType == "" {
		eventType = eventName
	}
	switch eventType {
	case "error":
		if errMap, ok := payload["error"].(map[string]any); ok {
			if msg := formatAPIErrorMessage(errMap); msg != "" {
				return msg
			}
		}
		return firstNonEmpty(strings.TrimSpace(stringValue(payload["message"])), strings.TrimSpace(stringValue(payload["error"])), "upstream stream error")
	case "response.failed":
		if resp, ok := payload["response"].(map[string]any); ok {
			if errMap, ok := resp["error"].(map[string]any); ok {
				if msg := formatAPIErrorMessage(errMap); msg != "" {
					return msg
				}
			}
		}
		return "response failed"
	case "response.incomplete":
		resp, _ := payload["response"].(map[string]any)
		details, _ := resp["incomplete_details"].(map[string]any)
		reason := strings.TrimSpace(stringValue(details["reason"]))
		switch reason {
		case "max_output_tokens", "content_filter":
			return ""
		case "":
			return "response incomplete"
		default:
			return "response incomplete: " + reason
		}
	case "":
		if payload["error"] != nil && payload["choices"] == nil && payload["output"] == nil && payload["delta"] == nil {
			if errMap, ok := payload["error"].(map[string]any); ok {
				return formatAPIErrorMessage(errMap)
			}
			return strings.TrimSpace(stringValue(payload["error"]))
		}
	}
	return ""
}
