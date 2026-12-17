package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/luca/llm-protocol-gateway/internal/domain"
	"github.com/luca/llm-protocol-gateway/internal/monitoring"
)

const (
	providerScriptQuotaFetchTimeout = 15 * time.Second
	providerScriptQuotaBodyLimit    = 256 * 1024
	providerScriptQuotaMaxWindows   = 24
)

// providerScriptQuotaHTTPClient 只访问本机连接器，禁用环境代理，避免公司内网
// HTTP_PROXY 把 127.0.0.1 的额度请求接走。每次查询独立限时，不能拖住页面刷新。
var providerScriptQuotaHTTPClient = &http.Client{
	Timeout: providerScriptQuotaFetchTimeout,
	Transport: &http.Transport{
		Proxy:               nil,
		MaxIdleConns:        8,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     90 * time.Second,
	},
}

var providerScriptQuotaBearerPattern = regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._~+/=-]{8,}`)

// providerScriptQuotaPayload 单独保留 available 的“未提供”状态：2xx JSON 如果
// 没写 available，按可用处理；显式 false 或携带 error 时按不可用处理。这样旧脚本
// 与手写的标准额度响应都能被宽容解析，同时不会把错误伪装成可用。
type providerScriptQuotaPayload struct {
	Available        *bool                              `json:"available"`
	Error            string                             `json:"error,omitempty"`
	Title            string                             `json:"title,omitempty"`
	Plan             string                             `json:"plan,omitempty"`
	Message          string                             `json:"message,omitempty"`
	Currency         string                             `json:"currency,omitempty"`
	Total            *float64                           `json:"total,omitempty"`
	Used             *float64                           `json:"used,omitempty"`
	Remaining        *float64                           `json:"remaining,omitempty"`
	UsedPercent      *float64                           `json:"usedPercent,omitempty"`
	RemainingPercent *float64                           `json:"remainingPercent,omitempty"`
	ResetsAt         string                             `json:"resetsAt,omitempty"`
	Windows          []domain.ProviderScriptQuotaWindow `json:"windows,omitempty"`
}

// providerScriptHasQuota 判断连接器是否声明了可选额度接口。没有 quotaPath 的
// 旧连接器保持原行为：不做探测、不显示 UI、监控也不会把它当成额度提供方。
func providerScriptHasQuota(provider domain.Provider) bool {
	return provider.ProviderScript != nil && strings.TrimSpace(provider.ProviderScript.QuotaPath) != ""
}

// providerScriptQuotaCacheKey 把 Provider、连接器类型和 quotaPath 合成为缓存键。
// quotaPath 进入哈希，连接器换了额度路径后不会继续返回上一条路径的旧报表；账号
// 轮换由 oauthUsageCache.bindAccount 按 API Key 指纹自动淘汰。
func providerScriptQuotaCacheKey(provider domain.Provider) string {
	quotaPath := ""
	if provider.ProviderScript != nil {
		quotaPath = strings.TrimSpace(provider.ProviderScript.QuotaPath)
	}
	digest := sha256.Sum256([]byte(quotaPath))
	return oauthUsageCacheKey("provider-script-quota", provider.ID) + ":" + hex.EncodeToString(digest[:4])
}

// handleProviderScriptQuota 返回自定义连接器的只读额度报表。没有声明 quotaPath
// 的 Provider 明确返回 404；连接器已声明但暂时读不到额度时返回 available=false
// 的 200 报表，UI 因此能保留能力面板并展示具体错误，而不是伪装成无此功能。
func (s *Server) handleProviderScriptQuota(w http.ResponseWriter, r *http.Request) {
	providerID := strings.TrimSpace(r.PathValue("id"))
	if providerID == "" {
		writeOpenAIError(w, http.StatusNotFound, "provider not found")
		return
	}
	if !s.requireProviderAccessForUser(w, r, providerID) {
		return
	}
	provider, err := s.router.ProviderByID(providerID)
	if err != nil || provider.Deleted {
		if err == nil {
			err = errors.New("provider deleted")
		}
		writeOpenAIError(w, http.StatusNotFound, err.Error())
		return
	}
	if !providerScriptHasQuota(provider) {
		writeOpenAIError(w, http.StatusNotFound, "provider has no script quota endpoint")
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if provider.Disabled {
		writeJSON(w, http.StatusOK, domain.ProviderScriptQuotaReport{
			Available: false,
			Error:     "provider disabled",
			FetchedAt: now,
		})
		return
	}
	refresh := strings.EqualFold(r.URL.Query().Get("refresh"), "1") ||
		strings.EqualFold(r.URL.Query().Get("refresh"), "true")
	writeJSON(w, http.StatusOK, s.readProviderScriptQuota(r.Context(), provider, refresh))
}

// readProviderScriptQuota 复用统一额度缓存与按 key 串行取数，避免多个标签页或
// 监控采集同时打到自定义连接器。缓存只保存成功报表；失败报表立即返回并按正常
// 前端轮询/监控周期重试，不会把失败缓存成长期不可用。
func (s *Server) readProviderScriptQuota(ctx context.Context, provider domain.Provider, force bool) domain.ProviderScriptQuotaReport {
	cacheKey := providerScriptQuotaCacheKey(provider)
	accountID := oauthUsageAccountID(provider)
	if s.oauthUsageCache != nil {
		s.oauthUsageCache.bindAccount(cacheKey, accountID)
		if force {
			s.oauthUsageCache.invalidate(cacheKey)
		} else if cached, ok := s.oauthUsageCache.get(cacheKey); ok {
			if report, ok := cached.(domain.ProviderScriptQuotaReport); ok {
				return report
			}
		}
	}
	unlock := s.lockOAuthUsageFetch(cacheKey)
	defer unlock()
	if !force && s.oauthUsageCache != nil {
		if cached, ok := s.oauthUsageCache.get(cacheKey); ok {
			if report, ok := cached.(domain.ProviderScriptQuotaReport); ok {
				return report
			}
		}
	}
	report, err := s.fetchProviderScriptQuota(ctx, provider)
	if err == nil && report.Available && s.oauthUsageCache != nil {
		s.oauthUsageCache.setForAccount(cacheKey, accountID, report)
	}
	return report
}

// fetchProviderScriptQuota 请求脚本声明的额度路径并归一化成标准报表。返回的
// error 供监控/测试判断失败原因；HTTP 接口仍把同一份 available=false 报表返回
// 给浏览器，避免加载面板时抛出未处理错误。
func (s *Server) fetchProviderScriptQuota(ctx context.Context, provider domain.Provider) (domain.ProviderScriptQuotaReport, error) {
	secret := strings.TrimSpace(resolveProviderAuth(provider))
	now := time.Now().UTC().Format(time.RFC3339)
	fail := func(err error) (domain.ProviderScriptQuotaReport, error) {
		msg := sanitizeProviderScriptQuotaText(err.Error(), 320, secret)
		if msg == "" {
			msg = "quota unavailable"
		}
		return domain.ProviderScriptQuotaReport{
			Available: false,
			Error:     msg,
			FetchedAt: now,
		}, err
	}

	target, err := providerScriptQuotaURL(provider)
	if err != nil {
		return fail(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return fail(err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "llm-protocol-gateway-quota/1.0")
	response, err := providerScriptQuotaHTTPClient.Do(request)
	if err != nil {
		return fail(fmt.Errorf("quota endpoint request failed: %w", err))
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, providerScriptQuotaBodyLimit+1))
	if err != nil {
		return fail(fmt.Errorf("read quota endpoint response: %w", err))
	}
	if len(raw) > providerScriptQuotaBodyLimit {
		return fail(errors.New("quota endpoint response is too large"))
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		msg := fmt.Sprintf("quota endpoint returned HTTP %d", response.StatusCode)
		if detail := providerScriptQuotaErrorDetail(raw, secret); detail != "" {
			msg += ": " + detail
		}
		return fail(errors.New(msg))
	}

	var payload providerScriptQuotaPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return fail(fmt.Errorf("quota endpoint returned invalid JSON: %w", err))
	}
	report := normalizeProviderScriptQuotaPayload(payload, secret)
	report.FetchedAt = now
	if !report.Available {
		return report, errors.New(firstNonEmpty(report.Error, report.Message, "quota unavailable"))
	}
	return report, nil
}

// providerScriptQuotaURL 将 quotaPath 拼到脚本的 loopback 根地址。路径必须是
// 脚本内绝对路径，禁止借配置指向其他主机，避免额度读取变成 SSRF 入口。
func providerScriptQuotaURL(provider domain.Provider) (string, error) {
	if provider.ProviderScript == nil {
		return "", errors.New("provider has no providerScript")
	}
	quotaPath := strings.TrimSpace(provider.ProviderScript.QuotaPath)
	if quotaPath == "" {
		return "", errors.New("providerScript.quotaPath is empty")
	}
	ref, err := url.Parse(quotaPath)
	if err != nil || ref.IsAbs() || ref.Host != "" || ref.Fragment != "" ||
		!strings.HasPrefix(quotaPath, "/") || strings.HasPrefix(quotaPath, "//") || strings.ContainsAny(quotaPath, " \t\r\n") {
		return "", fmt.Errorf("invalid providerScript.quotaPath %q", quotaPath)
	}
	root, err := url.Parse(providerScriptRuntimes.baseURL(provider))
	if err != nil || root.Scheme != "http" || root.Host == "" {
		return "", errors.New("provider script runtime URL is unavailable")
	}
	target := *root
	target.Path = ref.Path
	target.RawPath = ref.RawPath
	target.RawQuery = ref.RawQuery
	target.Fragment = ""
	return target.String(), nil
}

// normalizeProviderScriptQuotaPayload 校验并归一化连接器返回的公开额度字段。
// 缺省的百分比可由金额推导；明确为 0 的金额保留指针，UI 不会把“0”误当成
// “未提供”。未知字段静默忽略，给未来连接器扩展留出兼容空间。
func normalizeProviderScriptQuotaPayload(payload providerScriptQuotaPayload, secret string) domain.ProviderScriptQuotaReport {
	available := true
	if payload.Available != nil {
		available = *payload.Available
	}
	errorText := sanitizeProviderScriptQuotaText(payload.Error, 320, secret)
	if errorText != "" {
		available = false
	}
	total, used, remaining, usedPercent, remainingPercent := normalizeProviderScriptQuotaNumbers(
		payload.Total, payload.Used, payload.Remaining, payload.UsedPercent, payload.RemainingPercent,
	)
	report := domain.ProviderScriptQuotaReport{
		Available:        available,
		Error:            errorText,
		Title:            sanitizeProviderScriptQuotaText(payload.Title, 120, secret),
		Plan:             sanitizeProviderScriptQuotaText(payload.Plan, 120, secret),
		Message:          sanitizeProviderScriptQuotaText(payload.Message, 500, secret),
		Currency:         sanitizeProviderScriptQuotaText(payload.Currency, 16, secret),
		Total:            total,
		Used:             used,
		Remaining:        remaining,
		UsedPercent:      usedPercent,
		RemainingPercent: remainingPercent,
		ResetsAt:         sanitizeProviderScriptQuotaText(payload.ResetsAt, 64, secret),
	}
	limit := min(len(payload.Windows), providerScriptQuotaMaxWindows)
	for _, item := range payload.Windows[:limit] {
		wTotal, wUsed, wRemaining, wUsedPercent, wRemainingPercent := normalizeProviderScriptQuotaNumbers(
			item.Total, item.Used, item.Remaining, item.UsedPercent, item.RemainingPercent,
		)
		window := domain.ProviderScriptQuotaWindow{
			ID:               sanitizeProviderScriptQuotaText(item.ID, 80, secret),
			Label:            sanitizeProviderScriptQuotaText(item.Label, 120, secret),
			Currency:         sanitizeProviderScriptQuotaText(item.Currency, 16, secret),
			Total:            wTotal,
			Used:             wUsed,
			Remaining:        wRemaining,
			UsedPercent:      wUsedPercent,
			RemainingPercent: wRemainingPercent,
			ResetsAt:         sanitizeProviderScriptQuotaText(item.ResetsAt, 64, secret),
		}
		if !providerScriptQuotaWindowHasData(window) {
			continue
		}
		report.Windows = append(report.Windows, window)
	}
	return report
}

// normalizeProviderScriptQuotaNumbers 保留显式值并仅推导可由已给数值唯一确定的
// 缺项：剩余/已用之和等于总额，百分比与金额按总额换算。总额为 0 或缺失时不做除法。
func normalizeProviderScriptQuotaNumbers(total, used, remaining, usedPercent, remainingPercent *float64) (*float64, *float64, *float64, *float64, *float64) {
	t, u, r := cloneQuotaNumber(total), cloneQuotaNumber(used), cloneQuotaNumber(remaining)
	up, rp := cloneQuotaNumber(usedPercent), cloneQuotaNumber(remainingPercent)
	if t != nil {
		if u == nil && r != nil {
			v := *t - *r
			u = &v
		}
		if r == nil && u != nil {
			v := *t - *u
			r = &v
		}
		if *t > 0 {
			if up == nil && u != nil {
				v := *u / *t * 100
				up = &v
			}
			if rp == nil && r != nil {
				v := *r / *t * 100
				rp = &v
			}
		}
	}
	if up == nil && rp != nil {
		v := 100 - *rp
		up = &v
	}
	if rp == nil && up != nil {
		v := 100 - *up
		rp = &v
	}
	return t, u, r, up, rp
}

// cloneQuotaNumber 复制一个有限数值；JSON 解码不会产生 NaN/Inf，但这里仍防御
// 直接构造的 Go 值，避免把非有限数写进标准 JSON 响应。
func cloneQuotaNumber(value *float64) *float64 {
	if value == nil || math.IsNaN(*value) || math.IsInf(*value, 0) {
		return nil
	}
	copy := *value
	return &copy
}

// providerScriptQuotaWindowHasData 只保留真正带额度信息的窗口，避免连接器返回
// 空壳对象时 UI 画出没有标题也没有数字的空格。
func providerScriptQuotaWindowHasData(window domain.ProviderScriptQuotaWindow) bool {
	return window.Total != nil || window.Used != nil || window.Remaining != nil ||
		window.UsedPercent != nil || window.RemainingPercent != nil
}

// providerScriptQuotaErrorDetail 只从结构化错误体提取可读 message，绝不把整段
// HTML/厂商响应原样回传或写日志；返回前统一脱敏并截断。
func providerScriptQuotaErrorDetail(body []byte, secret string) string {
	var envelope struct {
		Error    json.RawMessage `json:"error"`
		Message  string          `json:"message"`
		Messages string          `json:"messages"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return ""
	}
	if text := strings.TrimSpace(firstNonEmpty(envelope.Message, envelope.Messages)); text != "" {
		return sanitizeProviderScriptQuotaText(text, 240, secret)
	}
	if len(envelope.Error) == 0 {
		return ""
	}
	var text string
	if json.Unmarshal(envelope.Error, &text) == nil {
		return sanitizeProviderScriptQuotaText(text, 240, secret)
	}
	var nested struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(envelope.Error, &nested) == nil && strings.TrimSpace(nested.Message) != "" {
		return sanitizeProviderScriptQuotaText(nested.Message, 240, secret)
	}
	return ""
}

// sanitizeProviderScriptQuotaText 去掉换行/多余空白、脱敏已知密钥和 Bearer 令牌，
// 最后按 rune 截断，保证浏览器只看到短而可控的公开额度文本。
func sanitizeProviderScriptQuotaText(raw string, maxRunes int, secret string) string {
	text := strings.TrimSpace(raw)
	if text == "" {
		return ""
	}
	if secret = strings.TrimSpace(secret); secret != "" {
		text = strings.ReplaceAll(text, secret, "<redacted>")
		if len(secret) > len("Bearer ") && strings.EqualFold(secret[:len("Bearer ")], "Bearer ") {
			if token := strings.TrimSpace(secret[len("Bearer "):]); token != "" {
				text = strings.ReplaceAll(text, token, "<redacted>")
			}
		}
	}
	text = strings.Join(strings.Fields(text), " ")
	text = providerScriptQuotaBearerPattern.ReplaceAllString(text, "Bearer <redacted>")
	if maxRunes <= 0 {
		return text
	}
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return text
	}
	return string(runes[:maxRunes]) + "…"
}

// providerScriptQuotaSnapshot 把通用额度报表折叠成监控中心使用的快照：多窗口
// 取已用比例最高的一项，单总额度直接换算剩余比例；无可用数字时保持 Ratio=-1，
// 让 quota_low 规则把该 Provider 当成“未观测到额度”而不是误报为耗尽。
func providerScriptQuotaSnapshot(report domain.ProviderScriptQuotaReport, source string, now time.Time) *monitoring.QuotaSnapshot {
	snapshot := &monitoring.QuotaSnapshot{
		Source:     firstNonEmpty(strings.TrimSpace(source), "provider-script"),
		Ratio:      -1,
		ObservedAt: now,
	}
	if !report.Available {
		return snapshot
	}
	type candidate struct {
		key         string
		total       *float64
		used        *float64
		remaining   *float64
		usedPercent *float64
		remPercent  *float64
		resetsAt    string
	}
	candidates := make([]candidate, 0, max(len(report.Windows), 1))
	if len(report.Windows) > 0 {
		for index, window := range report.Windows {
			key := strings.TrimSpace(window.ID)
			if key == "" {
				key = strings.TrimSpace(window.Label)
			}
			if key == "" {
				key = fmt.Sprintf("window_%d", index+1)
			}
			candidates = append(candidates, candidate{
				key: key, total: window.Total, used: window.Used, remaining: window.Remaining,
				usedPercent: window.UsedPercent, remPercent: window.RemainingPercent, resetsAt: window.ResetsAt,
			})
		}
	} else {
		candidates = append(candidates, candidate{
			key: "current", total: report.Total, used: report.Used, remaining: report.Remaining,
			usedPercent: report.UsedPercent, remPercent: report.RemainingPercent, resetsAt: report.ResetsAt,
		})
	}
	worst := -1.0
	var chosen candidate
	for _, item := range candidates {
		used, ok := providerScriptQuotaUsedPercent(item.total, item.used, item.remaining, item.usedPercent, item.remPercent)
		if !ok {
			continue
		}
		used = math.Min(100, math.Max(0, used))
		snapshot.Windows = append(snapshot.Windows, monitoring.QuotaWindow{
			Key:         item.key,
			UsedPercent: used,
			ResetsAt:    parseQuotaTime(item.resetsAt),
		})
		if used > worst {
			worst = used
			chosen = item
		}
	}
	if worst < 0 {
		return snapshot
	}
	ratio := 1 - worst/100
	limit := 100.0
	if chosen.total != nil && *chosen.total > 0 {
		limit = *chosen.total
	}
	snapshot.Ratio = ratio
	snapshot.Limit = limit
	snapshot.Remaining = ratio * limit
	snapshot.ExpiresAt = parseQuotaTime(chosen.resetsAt)
	return snapshot
}

// providerScriptQuotaUsedPercent 取一个额度窗口的已用百分比；显式字段优先，
// 缺少时按金额或剩余百分比推导，保证旧连接器/新连接器都能进入监控规则。
func providerScriptQuotaUsedPercent(total, used, remaining, usedPercent, remainingPercent *float64) (float64, bool) {
	if usedPercent != nil && !math.IsNaN(*usedPercent) && !math.IsInf(*usedPercent, 0) {
		return *usedPercent, true
	}
	if remainingPercent != nil && !math.IsNaN(*remainingPercent) && !math.IsInf(*remainingPercent, 0) {
		return 100 - *remainingPercent, true
	}
	if total != nil && *total > 0 {
		if used != nil {
			return *used / *total * 100, true
		}
		if remaining != nil {
			return 100 - *remaining / *total * 100, true
		}
	}
	return 0, false
}
