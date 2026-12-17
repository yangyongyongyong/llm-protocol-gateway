package domain

// ProviderScript 是自定义协议 Provider 的转换脚本。脚本由用户提供，网关只
// 负责落盘、启动、健康检查、停止和测试；它不进入网关协议转换器，也不新增
// 第五种 Protocol。脚本可对网关暴露 openai_chat / openai_responses / claude /
// gemini 任意标准协议，其余客户端协议由网关的标准转换器完成互转。
type ProviderScript struct {
	// Language 目前支持 python；保留字段方便以后增加 node 等运行时。
	Language string `json:"language,omitempty"`
	// Entrypoint 是脚本入口文件名，例如 adapter.py。
	Entrypoint string `json:"entrypoint,omitempty"`
	// Source 是用户提交的脚本正文。脚本不得把私有上游 Key 写死在正文里；
	// Key 由 Provider.APIKeySource 通过 UPSTREAM_API_KEY 环境变量注入。
	Source string `json:"source,omitempty"`
	// UpstreamBaseURL 是私有厂商协议的根地址，由网关作为 UPSTREAM_BASE_URL
	// 注入脚本；Provider.BaseURL 则指向脚本自己的标准协议 HTTP 服务。
	UpstreamBaseURL string `json:"upstreamBaseUrl,omitempty"`
	// UpstreamImageURL 可选，用于独立生图云函数（如 CloudBase generateImage-*）；
	// 注入脚本环境变量 UPSTREAM_IMAGE_URL，缺省时仍复用 UpstreamBaseURL。
	UpstreamImageURL string `json:"upstreamImageUrl,omitempty"`
	// Requirements 可选，python 场景下写入 requirements.txt。
	Requirements string `json:"requirements,omitempty"`
	// ListenPort 是脚本应监听的回环端口。0 表示由网关分配。
	ListenPort int `json:"listenPort,omitempty"`
	// StartCommand 可选；为空时根据 Language/Entrypoint 推导。
	StartCommand string `json:"startCommand,omitempty"`
	// HealthPath 是脚本健康检查路径，默认 /health。
	HealthPath string `json:"healthPath,omitempty"`
	// QuotaPath 可选：脚本提供只读额度查询的路径，必须是以 / 开头的进程内路径
	// （例如 /v1/quota）。为空表示不提供额度能力；网关与 UI 都不发额度请求，
	// 旧连接器因此保持完全兼容。响应格式见 ProviderScriptQuotaReport。
	QuotaPath string `json:"quotaPath,omitempty"`
	// MaxConcurrentRequests 是脚本自身声明的并发上限；网关也会用 Provider
	// 的并发旋钮做第二层准入，二者取小。
	MaxConcurrentRequests int `json:"maxConcurrentRequests,omitempty"`
	// RequestTimeoutSec 是单次上游转换允许的最长等待；0 使用网关默认。
	RequestTimeoutSec int `json:"requestTimeoutSec,omitempty"`
}
