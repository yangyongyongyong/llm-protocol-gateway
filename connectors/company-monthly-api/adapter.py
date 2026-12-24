#!/usr/bin/env python3
"""公司月度 API 自定义连接器。

该 Provider 的原生 `/v1/responses` SSE 在大响应时会丢失
`response.completed` 终态。直连方使用非流式请求通常正常，所以本连接器
对网关暴露标准 OpenAI Responses，但内部改用上游非流式响应，再按协议合成
SSE。网关仍然只看到标准 Responses 事件，不需要知道厂商的 SSE 缺陷。

同时提供 Claude Messages 入口：`/v1/messages` 与
`/v1/messages/count_tokens` 原样透传上游，供下游 Claude Code 直接使用。

鉴权、上游地址和并发限制全部由 ProviderScript 注入，脚本不写入任何密钥。
"""
from __future__ import annotations

import json
import math
import os
import signal
import sys
import threading
import time
import http.client
import select
import socket
import ssl
import urllib.error
import urllib.parse
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any

HOST = "127.0.0.1"
PORT = int(os.environ["PROVIDER_SCRIPT_PORT"])
UPSTREAM_BASE = (os.environ.get("UPSTREAM_BASE_URL", "") or "").strip().rstrip("/")
# Claude Messages may live on a different upstream root than OpenAI Responses.
UPSTREAM_CLAUDE_BASE = (os.environ.get("UPSTREAM_CLAUDE_BASE_URL", "") or "").strip().rstrip("/")
UPSTREAM_API_KEY = (os.environ.get("UPSTREAM_API_KEY", "") or "").strip()
UPSTREAM_AUTH_HEADER = (os.environ.get("UPSTREAM_AUTH_HEADER", "Authorization") or "Authorization").strip()
MAX_CONCURRENCY = max(0, int(os.environ.get("PROVIDER_SCRIPT_MAX_CONCURRENCY", "0") or 0))
REQUEST_TIMEOUT = max(0, int(os.environ.get("PROVIDER_SCRIPT_REQUEST_TIMEOUT_SEC", "0") or 0))
# 网关按 ProviderScript.quotaPath 注入同一路径；缺省 /v1/quota 方便手工探活。
QUOTA_PATH = (os.environ.get("PROVIDER_SCRIPT_QUOTA_PATH", "") or "/v1/quota").strip().rstrip("/") or "/v1/quota"
DEFAULT_TIMEOUT = REQUEST_TIMEOUT or 300
QUEUE_WAIT_SEC = min(
    float(DEFAULT_TIMEOUT),
    float(max(0, int(os.environ.get("COMPANY_MONTHLY_QUEUE_WAIT_SEC", "15") or 15))),
)
SLOTS = threading.BoundedSemaphore(MAX_CONCURRENCY) if MAX_CONCURRENCY > 0 else None
LOG_LOCK = threading.Lock()


def log(message: str) -> None:
    """输出不含正文和密钥的运行日志。"""
    with LOG_LOCK:
        print(message, file=sys.stderr, flush=True)


def auth_value() -> str:
    """按 Provider 配置生成上游鉴权头值。"""
    if UPSTREAM_AUTH_HEADER.lower() == "authorization":
        if UPSTREAM_API_KEY.lower().startswith("bearer "):
            return UPSTREAM_API_KEY
        return "Bearer " + UPSTREAM_API_KEY
    return UPSTREAM_API_KEY


def upstream_headers(accept: str, content_type: str = "", extra: dict[str, str] | None = None) -> dict[str, str]:
    """构造仅发送给公司月度上游的请求头。"""
    headers = {
        "Accept": accept,
        "Accept-Encoding": "identity",
        "User-Agent": "llm-protocol-gateway-company-monthly-adapter/1.0",
    }
    if content_type:
        headers["Content-Type"] = content_type
    for key, value in (extra or {}).items():
        key = key.strip()
        value = (value or "").strip()
        if key and value:
            headers[key] = value
    if UPSTREAM_API_KEY:
        headers[UPSTREAM_AUTH_HEADER] = auth_value()
    return headers


def upstream_url(path: str, base: str = "") -> str:
    """把标准协议路径拼到指定上游根地址。"""
    base = (base or UPSTREAM_BASE).rstrip("/")
    path = path.lstrip("/")
    # 实例可能填 .../v1、.../v1/ 或误填具体端点，统一收敛到根路径。
    for suffix in ("/messages/count_tokens", "/messages", "/responses", "/chat/completions"):
        if base.endswith(suffix):
            base = base[: -len(suffix)]
            break
    return base + "/" + path


def claude_upstream_base() -> str:
    """Claude 端点根：可单独配置，缺省沿用 OpenAI 根。"""
    base = (UPSTREAM_CLAUDE_BASE or UPSTREAM_BASE).rstrip("/")
    # 防自环：若上游根被填成了本连接器自己的地址，回退到真正上游。
    try:
        parsed = urllib.parse.urlparse(base)
        if parsed.hostname in ("127.0.0.1", "localhost") and (parsed.port or 80) == PORT:
            base = UPSTREAM_BASE.rstrip("/")
    except ValueError:
        return UPSTREAM_BASE.rstrip("/")
    return base


def claude_request_url(kind: str) -> str:
    """Claude 根可能只到主机，标准入口是 /v1/messages。"""
    base = claude_upstream_base()
    lower = base.lower()
    if kind == "count_tokens":
        if lower.endswith("/messages"):
            return base + "/count_tokens"
        if lower.endswith("/v1"):
            return base + "/messages/count_tokens"
        return base + "/v1/messages/count_tokens"
    if lower.endswith("/messages"):
        return base
    if lower.endswith("/count_tokens"):
        return base[: -len("/count_tokens")]
    if lower.endswith("/v1"):
        return base + "/messages"
    return base + "/v1/messages"


def client_is_disconnected(sock: socket.socket | None) -> bool:
    """非阻塞探测客户端 TCP 连接是否已关闭（避免取消的请求长期占住并发槽位）。"""
    if sock is None:
        return False
    try:
        readable, _, _ = select.select([sock], [], [], 0)
        if not readable:
            return False
        peek = sock.recv(1, socket.MSG_PEEK)
        return peek == b""
    except (OSError, ValueError):
        return True


class UpstreamAbortController:
    """监听下游连接并在客户端断开时主动打断在飞的上游 HTTP 请求，及时释放并发槽位。"""

    def __init__(self, client_sock: socket.socket | None) -> None:
        self.client_sock = client_sock
        self.aborted = threading.Event()
        self._done = threading.Event()
        self._lock = threading.Lock()
        self._conn: http.client.HTTPConnection | None = None
        self._thread: threading.Thread | None = None

    def attach(self, conn: http.client.HTTPConnection) -> None:
        """绑定当前上游 HTTPConnection；若客户端已提前断开则立即关闭。"""
        with self._lock:
            self._conn = conn
            if self.aborted.is_set():
                self._close_conn_locked()

    def _close_conn_locked(self) -> None:
        conn = self._conn
        if conn is None:
            return
        sock = getattr(conn, "sock", None)
        if sock is not None:
            try:
                sock.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
        try:
            conn.close()
        except OSError:
            pass

    def start(self) -> None:
        """启动后台断开监听线程。"""
        if self.client_sock is None:
            return
        self._thread = threading.Thread(target=self._watch, daemon=True)
        self._thread.start()

    def _watch(self) -> None:
        while not self._done.wait(0.15):
            if not self.aborted.is_set() and client_is_disconnected(self.client_sock):
                self.aborted.set()
            if self.aborted.is_set():
                with self._lock:
                    self._close_conn_locked()

    def stop(self) -> None:
        """停止监听并解除对上游连接的引用。"""
        self._done.set()
        with self._lock:
            self._conn = None


def open_http_connection(parsed: urllib.parse.ParseResult, timeout: int) -> http.client.HTTPConnection:
    """按 URL 协议打开标准 http.client 连接，便于在客户端断开时主动打断。"""
    host = parsed.hostname or ""
    if not host:
        raise ValueError("upstream host is required")
    if parsed.scheme.lower() == "https":
        return http.client.HTTPSConnection(host, parsed.port, timeout=timeout, context=ssl.create_default_context())
    return http.client.HTTPConnection(host, parsed.port, timeout=timeout)


def upstream_request_target(parsed: urllib.parse.ParseResult) -> str:
    """提取 http.client.request 所需的 path + query。"""
    target = parsed.path or "/"
    if parsed.query:
        target += "?" + parsed.query
    return target


def upstream_request_url(
    method: str,
    url: str,
    payload: Any = None,
    accept: str = "application/json",
    abort: UpstreamAbortController | None = None,
    extra_headers: dict[str, str] | None = None,
) -> tuple[int, bytes, str]:
    """发送一次非流式上游请求到完整 URL，返回状态码、正文和内容类型。"""
    if not url:
        return 500, json_bytes({"error": {"message": "UPSTREAM_BASE_URL is required", "type": "provider_connector_error"}}), "application/json"
    data = None
    content_type = ""
    if payload is not None:
        data = json.dumps(payload, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
        content_type = "application/json"
    headers = upstream_headers(accept, content_type, extra_headers)
    parsed = urllib.parse.urlparse(url)
    conn: http.client.HTTPConnection | None = None
    try:
        if abort is not None and abort.aborted.is_set():
            return 499, b"", "application/json"
        conn = open_http_connection(parsed, DEFAULT_TIMEOUT)
        if abort is not None:
            abort.attach(conn)
            if abort.aborted.is_set():
                return 499, b"", "application/json"
        conn.request(method, upstream_request_target(parsed), body=data, headers=headers)
        response = conn.getresponse()
        body = response.read()
        return response.status, body, response.getheader("Content-Type", "application/json")
    except TimeoutError as exc:
        if abort is not None and abort.aborted.is_set():
            return 499, b"", "application/json"
        return 504, json_bytes({"error": {"message": "upstream timeout: " + str(exc), "type": "provider_connector_error"}}), "application/json"
    except (OSError, http.client.HTTPException, ssl.SSLError, ValueError) as exc:
        if abort is not None and abort.aborted.is_set():
            return 499, b"", "application/json"
        return 502, json_bytes({"error": {"message": "upstream request failed: " + str(exc), "type": "provider_connector_error"}}), "application/json"
    finally:
        if conn is not None:
            try:
                conn.close()
            except OSError:
                pass


def upstream_request(
    method: str,
    path: str,
    payload: Any = None,
    accept: str = "application/json",
    base: str = "",
    abort: UpstreamAbortController | None = None,
) -> tuple[int, bytes, str]:
    """发送一次非流式上游请求，路径相对指定根地址。"""
    base = (base or UPSTREAM_BASE).rstrip("/")
    if not base:
        return 500, json_bytes({"error": {"message": "UPSTREAM_BASE_URL is required", "type": "provider_connector_error"}}), "application/json"
    return upstream_request_url(method, upstream_url(path, base), payload, accept, abort=abort)


def json_bytes(value: Any) -> bytes:
    """把对象编码成紧凑 UTF-8 JSON。"""
    return json.dumps(value, ensure_ascii=False, separators=(",", ":")).encode("utf-8")


def last_sse_frame_end(buf: bytearray) -> int:
    """返回缓冲区内最后一个完整 SSE 事件结束后的偏移；没有完整事件时返回 0。"""
    lf = buf.rfind(b"\n\n")
    crlf = buf.rfind(b"\r\n\r\n")
    lf_end = lf + 2 if lf >= 0 else 0
    crlf_end = crlf + 4 if crlf >= 0 else 0
    return max(lf_end, crlf_end)


def claude_stream_read(upstream: Any, size: int = 16384) -> bytes:
    """优先使用单次系统调用读上游流，避免 http.client.read(16384) 攒满 16KB 才返回。"""
    reader = getattr(upstream, "read1", None)
    if callable(reader):
        return reader(size)
    return upstream.read(size)

def chunk_text(value: str, size: int = 512) -> list[str]:
    """按 Unicode 码点切分文本，避免拆开多字节字符。"""
    chars = list(value or "")
    if not chars:
        return [""]
    return ["".join(chars[index:index + size]) for index in range(0, len(chars), size)]


def quota_number(value: Any) -> float | None:
    """把上游额度数字规范成有限 float；布尔、空值和 NaN/Inf 都按未知处理。"""
    if value is None or isinstance(value, bool):
        return None
    if isinstance(value, (int, float)):
        number = float(value)
    elif isinstance(value, str):
        try:
            number = float(value.strip())
        except ValueError:
            return None
    else:
        return None
    return number if math.isfinite(number) else None


def quota_error_text(value: Any) -> str:
    """只从结构化错误值提取单行短文本，不返回原始响应体或密钥。"""
    if isinstance(value, str):
        return " ".join(value.split())[:300]
    if isinstance(value, dict):
        for key in ("message", "error", "detail", "description"):
            text = quota_error_text(value.get(key))
            if text:
                return text
    return ""


def quota_upstream_error(body: bytes, status: int) -> str:
    """优先取上游 JSON 的结构化错误消息，解析失败只保留状态码。"""
    fallback = f"upstream quota endpoint returned HTTP {status}"
    try:
        payload = json.loads(body.decode("utf-8"))
    except Exception:
        return fallback
    if isinstance(payload, dict):
        for key in ("error", "message", "messages", "detail"):
            text = quota_error_text(payload.get(key))
            if text:
                return text
    return fallback


def normalize_quota_payload(payload: Any) -> dict[str, Any]:
    """把公司月度上游的 /v1/quota 响应转成网关标准额度报表。

    上游示例为 {"data":{"total":100.0,"usage":89.849036,"remaining":10.150964,
    "currency":"USD"}}。缺失的数字保持缺省，不把它们伪装成 0；只补数学上唯一
    可推导的剩余金额与百分比，便于网关 UI 与监控复用同一份标准结构。
    """
    if not isinstance(payload, dict):
        return {"available": False, "error": "upstream quota response must be a JSON object"}
    if payload.get("error") is not None:
        message = quota_error_text(payload.get("error")) or "upstream quota endpoint returned an error"
        return {"available": False, "error": message}
    raw = payload.get("data")
    if not isinstance(raw, dict):
        raw = payload if any(key in payload for key in ("total", "limit", "usage", "used", "remaining", "balance")) else {}
    if not raw:
        return {"available": False, "error": "upstream quota response missing data object"}

    def number(*keys: str) -> float | None:
        for key in keys:
            value = quota_number(raw.get(key))
            if value is not None:
                return value
        return None

    total = number("total", "limit")
    used = number("usage", "used", "consumed")
    remaining = number("remaining", "balance", "available")
    used_percent = number("usedPercent", "used_percent", "utilization")
    remaining_percent = number("remainingPercent", "remaining_percent")
    # 某些兼容上游可能把百分比放在顶层，和 data 分开返回。
    if used_percent is None and payload is not raw:
        used_percent = quota_number(payload.get("usedPercent") if "usedPercent" in payload else payload.get("used_percent"))
    if remaining_percent is None and payload is not raw:
        remaining_percent = quota_number(payload.get("remainingPercent") if "remainingPercent" in payload else payload.get("remaining_percent"))
    if total is not None:
        if used is None and remaining is not None:
            used = total - remaining
        elif remaining is None and used is not None:
            remaining = total - used
        if total > 0:
            if used_percent is None and used is not None:
                used_percent = used / total * 100
            if remaining_percent is None and remaining is not None:
                remaining_percent = remaining / total * 100
    if used_percent is None and remaining_percent is not None:
        used_percent = 100 - remaining_percent
    if remaining_percent is None and used_percent is not None:
        remaining_percent = 100 - used_percent
    if all(value is None for value in (total, used, remaining, used_percent, remaining_percent)):
        return {"available": False, "error": "upstream quota response has no numeric quota fields"}

    report: dict[str, Any] = {
        "available": True,
        "title": "公司月度 API 额度",
    }
    for source_key in ("title", "plan", "message", "currency", "currencyCode"):
        value = raw.get(source_key)
        if value is None and payload is not raw:
            value = payload.get(source_key)
        if isinstance(value, str) and value.strip():
            key = "currency" if source_key == "currencyCode" else source_key
            report[key] = " ".join(value.split())[:500 if key == "message" else 120]
    for key, value in (
        ("total", total),
        ("used", used),
        ("remaining", remaining),
        ("usedPercent", used_percent),
        ("remainingPercent", remaining_percent),
    ):
        if value is not None:
            report[key] = value
    return report


def compact_response(response: dict[str, Any], status: str, include_output_text: bool = False) -> dict[str, Any]:
    """生成 lifecycle/终态帧的紧凑 response 对象。

    Connector 已经通过 output_item.done 交付完整输出；终态帧不重复整份
    output，避免 Responses 的终态事件再次膨胀到 1MB 以上。
    """
    compact: dict[str, Any] = {
        "id": response.get("id") or "resp_connector_" + str(int(time.time() * 1000)),
        "object": "response",
        "created_at": response.get("created_at") or int(time.time()),
        "status": status,
        "model": response.get("model") or "",
        "output": [],
    }
    for key in ("error", "incomplete_details", "metadata", "reasoning", "tool_choice", "parallel_tool_calls", "store", "truncation"):
        if key in response:
            compact[key] = response[key]
    if include_output_text:
        text = response.get("output_text")
        if isinstance(text, str) and len(text) <= 16384:
            compact["output_text"] = text
    return compact


def item_status(item: dict[str, Any]) -> dict[str, Any]:
    """复制一个 output item，并把它的状态改成进行中。"""
    added = dict(item)
    added["status"] = "in_progress"
    kind = str(added.get("type") or "")
    if kind == "message":
        added["content"] = []
    elif kind == "custom_tool_call":
        added["input"] = ""
    elif kind in ("function_call", "tool_search_call"):
        added["arguments"] = "" if kind == "function_call" else {}
    return added


def visible_part_text(part: dict[str, Any]) -> str:
    """读取 message content part 的文本，兼容 Responses 的字段差异。"""
    value = part.get("text")
    return value if isinstance(value, str) else ""


def stream_response(handler: BaseHTTPRequestHandler, response: dict[str, Any]) -> None:
    """把一份完整的非流式 Responses 转换成标准 SSE 事件。"""
    sequence = 0

    def emit(event_name: str, payload: dict[str, Any]) -> None:
        """写一个带 event 名称和递增 sequence_number 的 SSE 帧。"""
        nonlocal sequence
        body = {"type": event_name, "sequence_number": sequence, **payload}
        data = f"event: {event_name}\ndata: {json.dumps(body, ensure_ascii=False, separators=(',', ':'))}\n\n".encode("utf-8")
        handler.wfile.write(f"{len(data):X}\r\n".encode("ascii") + data + b"\r\n")
        handler.wfile.flush()
        sequence += 1

    status = str(response.get("status") or "completed")
    created = compact_response(response, "in_progress", include_output_text=False)
    emit("response.created", {"response": created})
    emit("response.in_progress", {"response": created})

    output = response.get("output")
    if not isinstance(output, list):
        output = []
    for output_index, item in enumerate(output):
        if not isinstance(item, dict):
            continue
        item_id = str(item.get("id") or "item_" + str(output_index))
        kind = str(item.get("type") or "")
        fields = {"item_id": item_id, "output_index": output_index}
        emit("response.output_item.added", {"output_index": output_index, "item": item_status(item)})
        if kind == "message":
            content = item.get("content")
            if isinstance(content, list):
                for content_index, part in enumerate(content):
                    if not isinstance(part, dict):
                        continue
                    content_fields = {**fields, "content_index": content_index}
                    part_copy = dict(part)
                    text = visible_part_text(part_copy)
                    part_copy["text"] = ""
                    emit("response.content_part.added", {**content_fields, "part": part_copy})
                    for piece in chunk_text(text):
                        if piece:
                            emit("response.output_text.delta", {**content_fields, "delta": piece, "logprobs": []})
                    emit("response.output_text.done", {**content_fields, "text": text, "logprobs": []})
                    done_part = dict(part)
                    done_part["text"] = text
                    emit("response.content_part.done", {**content_fields, "part": done_part})
        elif kind == "custom_tool_call":
            value = item.get("input")
            value = value if isinstance(value, str) else ""
            for piece in chunk_text(value):
                if piece:
                    emit("response.custom_tool_call_input.delta", {**fields, "delta": piece})
            emit("response.custom_tool_call_input.done", {**fields, "input": value})
        elif kind == "function_call":
            arguments = item.get("arguments")
            arguments = arguments if isinstance(arguments, str) else json.dumps(arguments or {}, ensure_ascii=False, separators=(",", ":"))
            for piece in chunk_text(arguments, 1024):
                if piece:
                    emit("response.function_call_arguments.delta", {**fields, "delta": piece})
            emit("response.function_call_arguments.done", {**fields, "name": item.get("name") or "", "arguments": arguments})
        emit("response.output_item.done", {"output_index": output_index, "item": item})

    if status == "failed":
        terminal_name = "response.failed"
    elif status == "incomplete":
        terminal_name = "response.incomplete"
    else:
        terminal_name = "response.completed"
    terminal = compact_response(response, status, include_output_text=True)
    terminal["usage"] = response.get("usage")
    emit(terminal_name, {"response": terminal})


class Handler(BaseHTTPRequestHandler):
    """本地三协议脚本端点；当前只实现 Responses 数据面。"""

    protocol_version = "HTTP/1.1"

    def log_message(self, fmt: str, *args: Any) -> None:
        """屏蔽 BaseHTTPRequestHandler 默认访问日志。"""
        return

    def read_body(self) -> bytes:
        """读取 Content-Length 或 chunked 请求体，不限制消息数量。"""
        if self.headers.get("Transfer-Encoding", "").lower() == "chunked":
            chunks: list[bytes] = []
            while True:
                size_line = self.rfile.readline(65537).strip()
                if not size_line:
                    continue
                size = int(size_line.split(b";", 1)[0], 16)
                if size == 0:
                    while True:
                        trailer = self.rfile.readline(65537)
                        if trailer in (b"\r\n", b"\n", b""):
                            break
                    return b"".join(chunks)
                chunk = self.rfile.read(size)
                if len(chunk) != size:
                    raise ValueError("incomplete chunked request body")
                if self.rfile.read(2) not in (b"\r\n", b"\n"):
                    raise ValueError("invalid chunked terminator")
                chunks.append(chunk)
        length = int(self.headers.get("Content-Length", "0") or 0)
        return self.rfile.read(length) if length > 0 else b""

    def send_json(self, status: int, value: Any, headers: dict[str, str] | None = None) -> None:
        """发送完整 JSON 响应。"""
        body = json_bytes(value)
        self.send_response(status)
        self.send_header("Content-Type", "application/json; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        for key, header_val in (headers or {}).items():
            if key and header_val:
                self.send_header(key, header_val)
        self.send_header("Connection", "close")
        self.end_headers()
        self.wfile.write(body)
        self.close_connection = True

    def acquire_slot(self) -> tuple[bool, bool]:
        """获取连接器并发槽：短暂排队等待释放，客户端已断开则立即退出。"""
        if SLOTS is None:
            return True, False
        if SLOTS.acquire(blocking=False):
            return True, False
        if QUEUE_WAIT_SEC <= 0:
            return False, client_is_disconnected(getattr(self, "connection", None))
        deadline = time.monotonic() + QUEUE_WAIT_SEC
        while True:
            if client_is_disconnected(getattr(self, "connection", None)):
                return False, True
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                return False, False
            if SLOTS.acquire(timeout=min(0.15, remaining)):
                return True, False

    def begin_sse(self) -> None:
        """发送 SSE 响应头，后续事件使用 chunked 编码。"""
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream; charset=utf-8")
        self.send_header("Cache-Control", "no-cache")
        self.send_header("X-Accel-Buffering", "no")
        self.send_header("Transfer-Encoding", "chunked")
        self.send_header("Connection", "close")
        self.end_headers()
        self.close_connection = True

    def end_chunked(self) -> None:
        """结束 HTTP chunked 响应。"""
        self.wfile.write(b"0\r\n\r\n")
        self.wfile.flush()

    def write_chunk(self, chunk: bytes) -> None:
        """写出单个 HTTP chunked 数据块并立即刷新。"""
        if not chunk:
            return
        self.wfile.write(f"{len(chunk):X}\r\n".encode("ascii") + chunk + b"\r\n")
        self.wfile.flush()

    def do_GET(self) -> None:
        """提供健康检查、模型目录、标准额度接口以及模型目录代理。"""
        request_path = self.path.split("?", 1)[0].rstrip("/") or "/"
        if request_path == "/health":
            self.send_json(200, {"ok": True, "provider": "company-monthly-api", "protocols": ["openai_responses", "claude"]})
            return
        if request_path in {QUOTA_PATH, "/quota", "/v1/quota"}:
            self.handle_quota()
            return
        if request_path in ("/v1/models", "/models"):
            status, body, _ = upstream_request("GET", "models")
            if status < 200 or status >= 300:
                self.send_json(status, {"error": {"message": body.decode("utf-8", "replace"), "type": "provider_connector_error"}})
                return
            self.send_response(200)
            self.send_header("Content-Type", "application/json; charset=utf-8")
            self.send_header("Content-Length", str(len(body)))
            self.send_header("Connection", "close")
            self.end_headers()
            self.wfile.write(body)
            self.close_connection = True
            return
        self.send_json(404, {"error": {"message": "not found", "type": "provider_connector_error"}})

    def handle_quota(self) -> None:
        """代理上游只读额度接口并返回网关标准格式；失败不泄漏响应体或密钥。"""
        status, body, _ = upstream_request("GET", "quota")
        if status < 200 or status >= 300:
            self.send_json(status if 400 <= status < 600 else 502, {
                "available": False,
                "error": quota_upstream_error(body, status),
            })
            return
        try:
            payload = json.loads(body.decode("utf-8"))
        except Exception:
            self.send_json(502, {"available": False, "error": "upstream quota returned invalid JSON"})
            return
        report = normalize_quota_payload(payload)
        if not report.get("available"):
            self.send_json(502, report)
            return
        self.send_json(200, report)

    def write_raw(self, status: int, body: bytes, content_type: str = "") -> None:
        """原样写出上游 JSON/SSE 响应。"""
        self.send_response(status)
        self.send_header("Content-Type", content_type or "application/json; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Connection", "close")
        self.end_headers()
        self.wfile.write(body)
        self.close_connection = True

    def do_POST(self) -> None:
        """处理 OpenAI Responses 与 Claude Messages 入口。"""
        path = self.path.rstrip("/")
        if path not in ("/v1/responses", "/responses", "/v1/messages", "/v1/messages/count_tokens"):
            self.send_json(404, {"error": {"message": "not found", "type": "provider_connector_error"}})
            return
        try:
            payload = json.loads(self.read_body().decode("utf-8"))
            if not isinstance(payload, dict):
                raise ValueError("request body must be a JSON object")
        except Exception as exc:
            self.send_json(400, {"error": {"message": str(exc), "type": "invalid_request_error"}})
            return
        acquired, client_gone = self.acquire_slot()
        if client_gone:
            log("client disconnected while waiting for slot")
            return
        if not acquired:
            self.send_json(
                429,
                {"error": {"message": "connector is busy", "type": "rate_limit_error"}},
                headers={"Retry-After": "2"},
            )
            return
        abort = UpstreamAbortController(getattr(self, "connection", None))
        abort.start()
        try:
            if path in ("/v1/responses", "/responses"):
                self.handle_responses(payload, abort)
            elif path == "/v1/messages":
                self.handle_claude_messages(payload, abort)
            else:
                self.handle_claude_count_tokens(payload, abort)
        except (BrokenPipeError, ConnectionResetError):
            log("client disconnected while writing response")
        finally:
            abort.stop()
            if SLOTS is not None:
                SLOTS.release()

    def handle_responses(self, payload: dict[str, Any], abort: UpstreamAbortController | None = None) -> None:
        """Responses 直通：内部取完整 JSON，再合成标准 SSE。"""
        wants_stream = bool(payload.get("stream"))
        upstream_payload = dict(payload)
        # 核心修复：不读取该 Provider 容易截断的原生 SSE，直接取完整 JSON。
        upstream_payload["stream"] = False
        upstream_payload.pop("stream_options", None)
        status, body, content_type = upstream_request("POST", "responses", upstream_payload, abort=abort)
        if abort is not None and abort.aborted.is_set():
            log("client disconnected while waiting upstream responses")
            return
        if status < 200 or status >= 300:
            text = body.decode("utf-8", "replace")
            self.send_json(status, {"error": {"message": text or "upstream returned an empty error", "type": "provider_connector_error"}})
            return
        if not wants_stream:
            self.write_raw(200, body, content_type)
            return
        try:
            response = json.loads(body.decode("utf-8"))
        except Exception as exc:
            self.send_json(502, {"error": {"message": "upstream returned invalid JSON: " + str(exc), "type": "provider_connector_error"}})
            return
        if not isinstance(response, dict) or response.get("error"):
            self.send_json(502, {"error": {"message": "upstream returned an invalid Responses object", "type": "provider_connector_error"}})
            return
        self.begin_sse()
        stream_response(self, response)
        self.end_chunked()

    def handle_claude_messages(self, payload: dict[str, Any], abort: UpstreamAbortController | None = None) -> None:
        """Claude Messages 直通：流式按完整 SSE 帧即时转发，非流式原样返回 JSON。"""
        wants_stream = bool(payload.get("stream"))
        accept = "text/event-stream" if wants_stream else "application/json"
        data = json.dumps(payload, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
        # Claude Code 的窗口标记（如 context-1m-2025-08-07）必须带到上游；
        # 长上下文请求缺这个 beta 会被上游按小窗口处理，流可能在半途畸形/截断。
        claude_headers = {
            "anthropic-version": self.headers.get("anthropic-version", "2023-06-01"),
            "anthropic-beta": self.headers.get("anthropic-beta", ""),
        }
        parsed = urllib.parse.urlparse(claude_request_url("messages"))
        conn: http.client.HTTPConnection | None = None
        try:
            if abort is not None and abort.aborted.is_set():
                log("client disconnected before upstream claude request")
                return
            conn = open_http_connection(parsed, DEFAULT_TIMEOUT)
            if abort is not None:
                abort.attach(conn)
                if abort.aborted.is_set():
                    log("client disconnected before upstream claude request")
                    return
            conn.request("POST", upstream_request_target(parsed), body=data, headers=upstream_headers(accept, "application/json", claude_headers))
            upstream = conn.getresponse()
        except (TimeoutError, OSError, http.client.HTTPException, ssl.SSLError, ValueError) as exc:
            if conn is not None:
                try:
                    conn.close()
                except OSError:
                    pass
            if abort is not None and abort.aborted.is_set():
                log("client disconnected while waiting upstream claude")
                return
            self.send_json(502, {"type": "error", "error": {"type": "api_error", "message": "upstream request failed: " + str(exc)}})
            return
        try:
            content_type = upstream.getheader("Content-Type", "application/json")
            if upstream.status < 200 or upstream.status >= 300 or not wants_stream or "text/event-stream" not in content_type.lower():
                body = upstream.read()
                if abort is not None and abort.aborted.is_set():
                    log("client disconnected while reading upstream claude body")
                    return
                self.write_raw(upstream.status, body, content_type)
                return
            self.begin_sse()
            buf = bytearray()
            try:
                while True:
                    chunk = claude_stream_read(upstream, 16384)
                    if not chunk:
                        if buf:
                            self.write_chunk(bytes(buf))
                            buf.clear()
                        break
                    buf.extend(chunk)
                    boundary = last_sse_frame_end(buf)
                    if boundary > 0:
                        self.write_chunk(bytes(buf[:boundary]))
                        del buf[:boundary]
                    elif len(buf) >= 65536:
                        # 单个超大 SSE 事件尚未见到空行边界时，按最后一个换行切分以免无限缓冲。
                        nl = buf.rfind(b"\n")
                        cut = nl + 1 if nl >= 0 else len(buf)
                        self.write_chunk(bytes(buf[:cut]))
                        del buf[:cut]
                self.end_chunked()
            except http.client.IncompleteRead as exc:
                # 上游连接在 chunk 中途断开：只刷出已经完整的帧，不再发送终态 0-chunk，
                # 让网关感知到传输中断并按协议补发错误收尾。
                if exc.partial:
                    buf.extend(exc.partial)
                boundary = last_sse_frame_end(buf)
                if boundary > 0:
                    self.write_chunk(bytes(buf[:boundary]))
                log("upstream claude stream incomplete mid-chunk")
            except (TimeoutError, OSError, http.client.HTTPException, ssl.SSLError) as exc:
                log(f"upstream claude stream aborted: {exc}")
        finally:
            try:
                conn.close()
            except OSError:
                pass

    def handle_claude_count_tokens(self, payload: dict[str, Any], abort: UpstreamAbortController | None = None) -> None:
        """Claude count_tokens 直通；上游返回标准 input_tokens。"""
        status, body, content_type = upstream_request_url(
            "POST",
            claude_request_url("count_tokens"),
            payload=payload,
            accept="application/json",
            abort=abort,
            extra_headers={
                "anthropic-version": self.headers.get("anthropic-version", "2023-06-01"),
                "anthropic-beta": self.headers.get("anthropic-beta", ""),
            },
        )
        if abort is not None and abort.aborted.is_set():
            log("client disconnected while waiting upstream count_tokens")
            return
        if status == 502:
            try:
                err_obj = json.loads(body.decode("utf-8"))
                msg = err_obj.get("error", {}).get("message", "")
            except Exception:
                msg = ""
            if msg:
                self.send_json(502, {"type": "error", "error": {"type": "api_error", "message": msg}})
                return
        self.write_raw(status, body, content_type)

def main() -> None:
    """启动本地回环连接器。"""
    if not UPSTREAM_BASE:
        raise SystemExit("UPSTREAM_BASE_URL is required")
    server = ThreadingHTTPServer((HOST, PORT), Handler)
    server.daemon_threads = True

    def shutdown(signum: int, _frame: Any) -> None:
        """收到退出信号后异步关闭 HTTP 服务。"""
        log(f"signal={signum} shutting_down")
        threading.Thread(target=server.shutdown, daemon=True).start()

    signal.signal(signal.SIGINT, shutdown)
    signal.signal(signal.SIGTERM, shutdown)
    log(f"listening={HOST}:{PORT} upstream={UPSTREAM_BASE} claude_upstream={claude_upstream_base()} protocols=openai_responses,claude max_concurrency={MAX_CONCURRENCY} timeout={DEFAULT_TIMEOUT}")
    server.serve_forever(poll_interval=0.25)
    server.server_close()


if __name__ == "__main__":
    main()
