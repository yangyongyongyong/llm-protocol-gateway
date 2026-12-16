package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Command Code 的额度接口固定在 api.commandcode.ai 的 /alpha 控制面，
// 推理数据面 /provider/v1 与它无关。密钥只在本机后端使用，不下发到前端。
const commandCodeUsageOrigin = "https://api.commandcode.ai"

// CommandCodeUsageBucket 是 Command Code 的一个百分比额度窗口。
type CommandCodeUsageBucket struct {
	Utilization float64 `json:"utilization"`
	ResetsAt    string  `json:"resets_at,omitempty"`
}

// CommandCodeUsageReport 是返回给控制台的 Command Code 套餐额度快照。
type CommandCodeUsageReport struct {
	Available bool                    `json:"available"`
	Error     string                  `json:"error,omitempty"`
	FetchedAt string                  `json:"fetchedAt,omitempty"`
	Plan      string                  `json:"plan,omitempty"`
	FiveHour  *CommandCodeUsageBucket `json:"five_hour,omitempty"`
	Weekly    *CommandCodeUsageBucket `json:"weekly,omitempty"`
	Monthly   *CommandCodeUsageBucket `json:"monthly,omitempty"`
}

// commandCodeUsageNumber 兼容接口里数字或数字字符串两种 JSON 形态。
func commandCodeUsageNumber(raw any) (float64, bool) {
	switch value := raw.(type) {
	case float64:
		return value, true
	case float32:
		return float64(value), true
	case int:
		return float64(value), true
	case int64:
		return float64(value), true
	case json.Number:
		parsed, err := value.Float64()
		return parsed, err == nil
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

// commandCodeUsageMap 安全地把 JSON 值转成对象，避免对未知响应形状做强制断言。
func commandCodeUsageMap(raw any) map[string]any {
	object, _ := raw.(map[string]any)
	return object
}

// commandCodeUsageString 读取 JSON 字符串值，空值统一返回空串。
func commandCodeUsageString(raw any) string {
	value, _ := raw.(string)
	return strings.TrimSpace(value)
}

// commandCodeResetISO 把接口返回的 ISO 时间或秒/毫秒时间戳统一成 RFC3339。
func commandCodeResetISO(raw any) string {
	if raw == nil {
		return ""
	}
	if text, ok := raw.(string); ok {
		text = strings.TrimSpace(text)
		if text == "" {
			return ""
		}
		if number, err := strconv.ParseFloat(text, 64); err == nil {
			return commandCodeUnixISO(number)
		}
		return text
	}
	if number, ok := commandCodeUsageNumber(raw); ok {
		return commandCodeUnixISO(number)
	}
	return ""
}

// commandCodeUnixISO 把秒或毫秒时间戳转换成 RFC3339；非正数表示没有重置时间。
func commandCodeUnixISO(number float64) string {
	if number <= 0 {
		return ""
	}
	seconds := int64(number)
	nanos := int64(math.Mod(number, 1) * float64(time.Second))
	if number >= 1_000_000_000_000 {
		seconds = int64(number / 1000)
		nanos = int64(math.Mod(number, 1000)) * int64(time.Millisecond)
	}
	return time.Unix(seconds, nanos).UTC().Format(time.RFC3339)
}

// commandCodeWindowBucket 把 used/cap/resetAt 窗口换算成已用百分比。
// cap 缺失或小于等于 0 时不生成窗口，避免把未知额度画成 0%。
func commandCodeWindowBucket(raw any) *CommandCodeUsageBucket {
	window := commandCodeUsageMap(raw)
	if window == nil {
		return nil
	}
	used, usedOK := commandCodeUsageNumber(window["used"])
	capacity, capacityOK := commandCodeUsageNumber(window["cap"])
	if !usedOK || !capacityOK || capacity <= 0 {
		return nil
	}
	return &CommandCodeUsageBucket{
		Utilization: used / capacity * 100,
		ResetsAt:    commandCodeResetISO(window["resetAt"]),
	}
}

// commandCodeUsageFromResponses 合并 credits、subscriptions 和 usage summary。
// 月度额度按 cc-switch 的同一口径计算：已花 / (已花 + monthly + purchased + free)。
func commandCodeUsageFromResponses(credits, subscription, summary map[string]any) CommandCodeUsageReport {
	creditRoot := commandCodeUsageMap(credits["credits"])
	if creditRoot == nil {
		return CommandCodeUsageReport{Available: false, Error: "Command Code 响应缺少 credits 字段"}
	}
	report := CommandCodeUsageReport{
		Available: true,
		FetchedAt: time.Now().UTC().Format(time.RFC3339),
	}

	windowLimits := commandCodeUsageMap(credits["windowLimits"])
	if windowLimits == nil {
		windowLimits = commandCodeUsageMap(creditRoot["windowLimits"])
	}
	if windowLimits != nil {
		if limited, _ := windowLimits["limited"].(bool); limited {
			report.FiveHour = commandCodeWindowBucket(windowLimits["fiveHour"])
			report.Weekly = commandCodeWindowBucket(windowLimits["weekly"])
		}
	}

	totalSpent, spentOK := commandCodeUsageNumber(summary["totalCost"])
	if !spentOK {
		return CommandCodeUsageReport{Available: false, Error: "Command Code 响应缺少 totalCost 字段"}
	}
	monthlyCredits, _ := commandCodeUsageNumber(creditRoot["monthlyCredits"])
	purchasedCredits, _ := commandCodeUsageNumber(creditRoot["purchasedCredits"])
	freeCredits, _ := commandCodeUsageNumber(creditRoot["freeCredits"])
	remaining := math.Max(0, monthlyCredits) + math.Max(0, purchasedCredits) + math.Max(0, freeCredits)
	spent := math.Max(0, totalSpent)
	pool := spent + remaining
	monthlyUtilization := 100.0
	if pool > 0 {
		monthlyUtilization = spent / pool * 100
	}

	subscriptionData := commandCodeUsageMap(subscription["data"])
	periodEnd := ""
	if subscriptionData != nil {
		periodEnd = commandCodeResetISO(subscriptionData["currentPeriodEnd"])
		if plan := commandCodeUsageString(subscriptionData["planId"]); plan != "" {
			report.Plan = plan
		}
	}
	if report.Plan == "" {
		report.Plan = commandCodeUsageString(creditRoot["planId"])
	}
	report.Monthly = &CommandCodeUsageBucket{
		Utilization: monthlyUtilization,
		ResetsAt:    periodEnd,
	}
	return report
}

// commandCodeGETJSON 请求一个固定的 Command Code /alpha 接口。
// HTTP 非 2xx 不把响应体回传控制台，避免错误响应回显敏感头或密钥。
func commandCodeGETJSON(ctx context.Context, path string, params url.Values, apiKey string) (map[string]any, int, error) {
	endpoint := commandCodeUsageOrigin + path
	if len(params) > 0 {
		endpoint += "?" + params.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, err
	}
	request.Header.Set("Authorization", "Bearer "+apiKey)
	request.Header.Set("Accept", "application/json")

	client := &http.Client{Timeout: 15 * time.Second, Transport: usageProbeTransport}
	response, err := client.Do(request)
	if err != nil {
		return nil, 0, err
	}
	defer response.Body.Close()

	status := response.StatusCode
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return nil, status, nil
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 128*1024))
	if err != nil {
		return nil, status, err
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices {
		return nil, status, nil
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, status, fmt.Errorf("解析 Command Code 响应失败: %w", err)
	}
	return body, status, nil
}

// commandCodeUsageFailure 把某一步的 HTTP 失败转成用户能看懂的面板错误。
func commandCodeUsageFailure(step string, status int) CommandCodeUsageReport {
	label := step + " 接口失败"
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		label = "鉴权失败"
	}
	return CommandCodeUsageReport{
		Available: false,
		Error:     fmt.Sprintf("Command Code %s（HTTP %d）", label, status),
	}
}

// fetchCommandCodeUsage 读取 Command Code 套餐的三档额度。
// 先取 whoami 拿 orgId，再取 credits/subscriptions，最后按账期取 usage summary。
func fetchCommandCodeUsage(ctx context.Context, apiKey string) (CommandCodeUsageReport, error) {
	apiKey = strings.TrimSpace(apiKey)
	if strings.HasPrefix(strings.ToLower(apiKey), "bearer ") {
		apiKey = strings.TrimSpace(apiKey[len("bearer "):])
	}
	if apiKey == "" {
		return CommandCodeUsageReport{Available: false, Error: "Command Code 未配置 API Key"}, nil
	}

	whoami, status, err := commandCodeGETJSON(ctx, "/alpha/whoami", url.Values{"limits": []string{"1"}}, apiKey)
	if err != nil {
		return CommandCodeUsageReport{}, err
	}
	if whoami == nil {
		return commandCodeUsageFailure("whoami", status), nil
	}
	orgID := commandCodeUsageString(commandCodeUsageMap(whoami["org"])["id"])
	orgParams := url.Values{}
	if orgID != "" {
		orgParams.Set("orgId", orgID)
	}

	credits, status, err := commandCodeGETJSON(ctx, "/alpha/billing/credits", orgParams, apiKey)
	if err != nil {
		return CommandCodeUsageReport{}, err
	}
	if credits == nil {
		return commandCodeUsageFailure("billing/credits", status), nil
	}

	subscription, status, err := commandCodeGETJSON(ctx, "/alpha/billing/subscriptions", orgParams, apiKey)
	if err != nil {
		return CommandCodeUsageReport{}, err
	}
	if subscription == nil {
		return commandCodeUsageFailure("billing/subscriptions", status), nil
	}

	summaryParams := url.Values{}
	if data := commandCodeUsageMap(subscription["data"]); data != nil {
		if since := commandCodeResetISO(data["currentPeriodStart"]); since != "" {
			summaryParams.Set("since", since)
		}
	}
	if orgID != "" {
		summaryParams.Set("orgId", orgID)
	}
	summary, status, err := commandCodeGETJSON(ctx, "/alpha/usage/summary", summaryParams, apiKey)
	if err != nil {
		return CommandCodeUsageReport{}, err
	}
	if summary == nil {
		return commandCodeUsageFailure("usage/summary", status), nil
	}
	return commandCodeUsageFromResponses(credits, subscription, summary), nil
}
