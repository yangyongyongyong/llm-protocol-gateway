package domain

// ProviderScriptQuotaWindow 是自定义连接器返回的单个额度窗口。
// 所有数值字段均为可选指针：缺省表示上游没有提供该项，0 表示真实的零值，
// 二者不能混为一谈。货币与重置时间同样按“知道才下发”的原则省略。
type ProviderScriptQuotaWindow struct {
	ID               string   `json:"id,omitempty"`
	Label            string   `json:"label,omitempty"`
	Currency         string   `json:"currency,omitempty"`
	Total            *float64 `json:"total,omitempty"`
	Used             *float64 `json:"used,omitempty"`
	Remaining        *float64 `json:"remaining,omitempty"`
	UsedPercent      *float64 `json:"usedPercent,omitempty"`
	RemainingPercent *float64 `json:"remainingPercent,omitempty"`
	ResetsAt         string   `json:"resetsAt,omitempty"`
}

// ProviderScriptQuotaReport 是 GET <providerScript.quotaPath> 的标准额度响应，
// 也是网关 /__providers/{id}/script/quota 对控制台返回的统一形状。网关只校验、
// 补全可推导的百分比并补充 fetchedAt；厂商私有字段与密钥始终留在连接器内。
type ProviderScriptQuotaReport struct {
	Available        bool                        `json:"available"`
	Error            string                      `json:"error,omitempty"`
	FetchedAt        string                      `json:"fetchedAt,omitempty"`
	Title            string                      `json:"title,omitempty"`
	Plan             string                      `json:"plan,omitempty"`
	Message          string                      `json:"message,omitempty"`
	Currency         string                      `json:"currency,omitempty"`
	Total            *float64                    `json:"total,omitempty"`
	Used             *float64                    `json:"used,omitempty"`
	Remaining        *float64                    `json:"remaining,omitempty"`
	UsedPercent      *float64                    `json:"usedPercent,omitempty"`
	RemainingPercent *float64                    `json:"remainingPercent,omitempty"`
	ResetsAt         string                      `json:"resetsAt,omitempty"`
	Windows          []ProviderScriptQuotaWindow `json:"windows,omitempty"`
}
