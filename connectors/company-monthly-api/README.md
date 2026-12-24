# 公司月度 API connector

用于 `https://ocean-code-cn.tuya-inc.com:7799/v1` 的公司月度 API，对外提供 **OpenAI Responses + Claude Messages** 两种入口。

## 为什么需要 connector

该上游的 `/v1/responses` 原生 SSE 在长工具调用或大输出时会在约 0.9–1.5 MB
处直接断开，没有 `response.completed`。相同上下文改用非流式请求可正常返回完整
JSON，因此 connector 采用：

```text
客户端 → 网关 → 本地 connector → 上游非流式 /v1/responses
                                      ↓
                          本地按 Responses 协议合成 SSE → 网关 → 客户端
```

这是对上游 SSE 缺陷的适配，不修改网关通用流式处理，也不修改上游服务。

## 协议与行为

- 对外暴露 `POST /v1/responses`，返回标准 Responses SSE。
- 对外暴露 `POST /v1/messages` 与 `POST /v1/messages/count_tokens`，原样透传上游 Claude Messages（流式按完整 SSE 事件帧即时转发，避免 16KB 阻塞攒包或把 JSON 拆成半帧）。
- 上游请求强制 `stream:false`，等完整 JSON 后本地分帧输出。
- `response.completed` / `response.incomplete` 使用紧凑 response 对象，不重复整份
  `output`，避免终态事件本身再次超过网关的流式判断窗口。
- `GET /v1/models` 直接代理上游模型目录。
- `GET /v1/quota`（或 `/quota`）代理上游 `GET /v1/quota`，返回网关标准额度报表。
- `GET /health` 返回本地 connector 健康状态。
- 支持文本、reasoning item、function call、custom tool call 和并行 tool args。
- 非流式请求原样返回上游完整 JSON。
- usage、工具调用参数和 reasoning 内容不写入日志。
- 并发槽位支持短暂排队（默认最多 15 秒，可用 `COMPANY_MONTHLY_QUEUE_WAIT_SEC` 调整），超时返回 `429` + `Retry-After: 2`；客户端/网关取消在飞请求时会主动断开上游连接并立即释放槽位，避免取消请求把槽位占满到 300 秒超时。

## 额度接口

连接器通过 `ProviderScript.quotaPath: "/v1/quota"` 声明只读额度能力，网关会据此
在 Provider 卡片和编辑弹窗显示额度；未声明 `quotaPath` 的其它连接器不显示、也不会
被探测。

```http
GET /v1/quota
```

返回标准字段（缺省表示上游未提供，0 表示真实零值）：

```json
{
  "available": true,
  "title": "公司月度 API 额度",
  "currency": "USD",
  "total": 100.0,
  "used": 89.849036,
  "remaining": 10.150964,
  "usedPercent": 89.849036,
  "remainingPercent": 10.150964
}
```

上游失败时保留对应 HTTP 状态，并返回 `available: false` 与结构化 `error`；密钥和
上游原始错误体不写入日志或响应。网关以 15 秒超时读取该接口，并对成功报表做 3 分钟
内存缓存；UI 的“刷新”按钮会强制刷新。

## 导入和实例配置

先生成 bundle：

```bash
/Users/luca/miniforge3/envs/py311/bin/python connectors/company-monthly-api/build_connector.py
```

在网关控制台导入：

```text
connectors/company-monthly-api/company-monthly-api.custom-connector.json
```

创建实例时填写：

| 字段 | 值 |
| --- | --- |
| 名称 | 公司月度api |
| Upstream Base URL | `https://ocean-code-cn.tuya-inc.com:7799/v1` |
| API Key | 公司月度 API Key |
| Default Model | `deepseek-v4.1-flash` |

实例保存后，Provider 对外 Base URL 会变成本机 connector 地址；上游地址和 Key
通过 `UPSTREAM_BASE_URL` / `UPSTREAM_API_KEY` 注入。

## 验证

```bash
/Users/luca/miniforge3/envs/py311/bin/python -m unittest discover \
  -s connectors/company-monthly-api -p 'test_adapter.py' -v
```

离线测试会检查：

- connector 发给 fake upstream 的请求必须是 `stream:false`；
- 1.2 MB 的最终文本仍能通过 `response.output_text.delta` 完整输出；
- `response.completed` 终态帧保持紧凑；
- 非流式 JSON 和 `/v1/models` 代理正常。

## 边界

- 客户端首字节延迟等于上游完整生成时间；这是为了避免上游 SSE 截断。
- 该 connector 同时实现 `openai_responses` 与 `claude` 数据面；Provider 保存后协议探测会把 `claude` 记为支持。
- 上游非流式请求仍受 `PROVIDER_SCRIPT_REQUEST_TIMEOUT_SEC` 约束，默认 300 秒。
- 不要在 connector 日志中记录请求体、响应体、API Key 或工具参数。
- 更新 connector 会重启实例进程；有活跃请求时可能出现一次瞬时 `EOF`，建议在无活跃会话时执行。
