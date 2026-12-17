#!/usr/bin/env python3
"""从 adapter.py 生成可直接导入网关的公司月度 API connector JSON。"""
from __future__ import annotations

import json
from pathlib import Path

ROOT = Path(__file__).resolve().parent
ADAPTER = ROOT / "adapter.py"
OUTPUT = ROOT / "company-monthly-api.custom-connector.json"

connector = {
    "kind": "llm-protocol-gateway/custom-connector",
    "version": 1,
    "customProvider": {
        "id": "company-monthly-api",
        "name": "公司月度 API",
        "description": "公司月度 API 的 Responses + Claude 兼容连接器；Responses 内部使用上游非流式响应合成 SSE，Claude 原样透传，并提供只读额度查询。",
        "protocol": "openai_responses",
        "authHeader": "Authorization",
        "defaultModel": "deepseek-v4.1-flash",
        "script": {
            "language": "python",
            "entrypoint": "adapter.py",
            "source": ADAPTER.read_text(encoding="utf-8"),
            "healthPath": "/health",
            "quotaPath": "/v1/quota",
            "maxConcurrentRequests": 4,
            "requestTimeoutSec": 300,
        },
    },
}

OUTPUT.write_text(json.dumps(connector, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
print(OUTPUT)
