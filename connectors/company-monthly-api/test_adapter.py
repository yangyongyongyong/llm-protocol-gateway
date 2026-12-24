#!/usr/bin/env python3
"""公司月度 API connector 的离线回归测试。

测试不访问真实公司接口：本地 fake upstream 验证 connector 会把网关的流式
请求改成非流式、合成完整的 Responses SSE，并保证终态帧不被大输出撑大。
"""
from __future__ import annotations

import http.client
import json
import os
import socket
import subprocess
import sys
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path


class FakeUpstream(BaseHTTPRequestHandler):
    """记录请求并返回固定 Responses 的本地 fake upstream。"""

    protocol_version = "HTTP/1.1"
    body = b""
    seen_payload: dict | None = None
    seen_models = False
    seen_quota = False
    quota_status = 200
    seen_paths: list[str] = []
    seen_claude_payload: dict | None = None
    seen_claude_headers: dict[str, str] = {}
    claude_slow_gate: threading.Event | None = None
    claude_half_gate: threading.Event | None = None

    def log_message(self, fmt: str, *args: object) -> None:
        return

    def do_GET(self) -> None:
        """响应模型目录与额度接口，供 connector 的只读代理测试使用。"""
        path = self.path.split("?", 1)[0].rstrip("/")
        if path in ("/v1/quota", "/quota"):
            type(self).seen_quota = True
            if type(self).quota_status != 200:
                body = b'{"error":{"message":"quota token invalid"}}'
                self.send_response(type(self).quota_status)
            else:
                body = b'{"data":{"total":100.0,"usage":89.849036,"remaining":10.150964,"currency":"USD"}}'
                self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        if path.endswith("/models"):
            type(self).seen_models = True
            body = b'{"data":[{"id":"deepseek-v4.1-flash","object":"model"}]}'
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        self.send_error(404)

    def do_POST(self) -> None:
        """按路径模拟 Responses 或 Claude 上游。"""
        length = int(self.headers.get("Content-Length", "0") or 0)
        raw = self.rfile.read(length)
        path = self.path.rstrip("/")
        type(self).seen_paths.append(path)
        if path.endswith("/messages/count_tokens"):
            body = b'{"input_tokens":8}'
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        if path.endswith("/messages"):
            payload = json.loads(raw.decode("utf-8"))
            type(self).seen_claude_payload = payload
            type(self).seen_claude_headers = {key.lower(): value for key, value in self.headers.items()}
            if bool(payload.get("stream")):
                if payload.get("_test_mode") == "incremental_split":
                    # 分块 chunked 流测试：验证小帧立即到达且半行 JSON 不会半截透出。
                    self.send_response(200)
                    self.send_header("Content-Type", "text/event-stream")
                    self.send_header("Transfer-Encoding", "chunked")
                    self.end_headers()

                    def send_chunk(raw_bytes: bytes) -> None:
                        self.wfile.write(f"{len(raw_bytes):X}\r\n".encode("ascii") + raw_bytes + b"\r\n")
                        self.wfile.flush()

                    send_chunk(
                        b'event: message_start\n'
                        b'data: {"type":"message_start","message":{"id":"msg_inc","model":"deepseek-v4.1-flash","usage":{"input_tokens":8,"output_tokens":1}}}\n\n'
                    )
                    if type(self).claude_slow_gate is not None:
                        type(self).claude_slow_gate.wait(timeout=5)
                    send_chunk(b'event: content_block_delta\ndata: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hel')
                    if type(self).claude_half_gate is not None:
                        type(self).claude_half_gate.wait(timeout=5)
                    send_chunk(
                        b'lo"}}\n\n'
                        b'event: message_delta\n'
                        b'data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}\n\n'
                        b'event: message_stop\n'
                        b'data: {"type":"message_stop"}\n\n'
                    )
                    self.wfile.write(b"0\r\n\r\n")
                    self.wfile.flush()
                    return
                body = (b'event: message_start\n'
                        b'data: {"type":"message_start","message":{"id":"msg_fake","model":"deepseek-v4.1-flash","usage":{"input_tokens":8,"output_tokens":1}}}\n\n'
                        b'event: content_block_delta\n'
                        b'data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}\n\n'
                        b'event: message_delta\n'
                        b'data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}\n\n'
                        b'event: message_stop\n'
                        b'data: {"type":"message_stop"}\n\n')
                content_type = "text/event-stream"
            else:
                body = b'{"id":"msg_fake","type":"message","role":"assistant","model":"deepseek-v4.1-flash","content":[{"type":"text","text":"Hello"}],"stop_reason":"end_turn","usage":{"input_tokens":8,"output_tokens":2}}'
                content_type = "application/json"
            self.send_response(200)
            self.send_header("Content-Type", content_type)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        payload = json.loads(raw.decode("utf-8"))
        type(self).seen_payload = payload
        delay_sec = float(payload.get("_test_delay_sec") or 0)
        if delay_sec > 0:
            time.sleep(delay_sec)
        text = "ok" if payload.get("_test_short") else "x" * 1200000
        response = {
            "id": "resp_fake",
            "object": "response",
            "created_at": int(time.time()),
            "model": "deepseek-v4.1-flash",
            "status": "completed",
            "output": [{
                "id": "msg_fake",
                "type": "message",
                "role": "assistant",
                "status": "completed",
                "content": [{"type": "output_text", "text": text, "annotations": []}],
            }],
            "output_text": text,
            "usage": {"input_tokens": 10, "output_tokens": 20, "total_tokens": 30},
        }
        body = json.dumps(response, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


def free_port() -> int:
    """获取一个当前可绑定的本机端口。"""
    sock = socket.socket()
    sock.bind(("127.0.0.1", 0))
    port = sock.getsockname()[1]
    sock.close()
    return port


def wait_ready(port: int, timeout: float = 15.0) -> None:
    """等待 connector 的健康检查接口可用。"""
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            conn = http.client.HTTPConnection("127.0.0.1", port, timeout=1)
            conn.request("GET", "/health")
            if conn.getresponse().status == 200:
                conn.close()
                return
            conn.close()
        except OSError:
            time.sleep(0.1)
    raise RuntimeError("connector did not become ready")


def parse_sse(body: bytes) -> list[dict]:
    """提取 SSE 中的 data JSON，同时保留对终态事件的原始字节大小测量。"""
    events: list[dict] = []
    for line in body.decode("utf-8", "replace").splitlines():
        if not line.startswith("data:"):
            continue
        payload = line[5:].strip()
        if payload:
            events.append(json.loads(payload))
    return events


class ConnectorTest(unittest.TestCase):
    """验证 connector 的请求改写、SSE 终态和模型目录代理。"""

    def setUp(self) -> None:
        """每项测试从成功额度响应开始，避免错误用例影响后续断言。"""
        FakeUpstream.seen_quota = False
        FakeUpstream.quota_status = 200

    @classmethod
    def setUpClass(cls) -> None:
        cls.upstream = ThreadingHTTPServer(("127.0.0.1", 0), FakeUpstream)
        cls.upstream_thread = threading.Thread(target=cls.upstream.serve_forever, daemon=True)
        cls.upstream_thread.start()
        cls.connector_port = free_port()
        root = Path(__file__).resolve().parent
        env = os.environ.copy()
        env.update({
            "PROVIDER_SCRIPT_PORT": str(cls.connector_port),
            "PROVIDER_SCRIPT_MAX_CONCURRENCY": "2",
            "PROVIDER_SCRIPT_REQUEST_TIMEOUT_SEC": "30",
            "UPSTREAM_BASE_URL": f"http://127.0.0.1:{cls.upstream.server_port}/v1",
            "UPSTREAM_CLAUDE_BASE_URL": f"http://127.0.0.1:{cls.upstream.server_port}/v1",
            "UPSTREAM_API_KEY": "fake-key",
            "UPSTREAM_AUTH_HEADER": "Authorization",
        })
        cls.connector = subprocess.Popen(
            [sys.executable, "-B", str(root / "adapter.py")],
            env=env,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            text=True,
        )
        wait_ready(cls.connector_port)

    @classmethod
    def tearDownClass(cls) -> None:
        cls.connector.terminate()
        try:
            cls.connector.wait(timeout=5)
        except subprocess.TimeoutExpired:
            cls.connector.kill()
        cls.upstream.shutdown()
        cls.upstream.server_close()

    def post(self, payload: dict) -> bytes:
        """向本地 connector 发送 Responses 请求。"""
        conn = http.client.HTTPConnection("127.0.0.1", self.connector_port, timeout=30)
        body = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        conn.request("POST", "/v1/responses", body=body, headers={"Content-Type": "application/json"})
        response = conn.getresponse()
        result = response.read()
        conn.close()
        self.assertEqual(response.status, 200)
        return result

    def test_stream_uses_nonstream_upstream_and_keeps_terminal_event_small(self) -> None:
        """流式请求必须绕开上游 SSE，并生成紧凑的 response.completed。"""
        body = self.post({"model": "deepseek-v4.1-flash", "input": "hello", "stream": True})
        self.assertIsNotNone(FakeUpstream.seen_payload)
        assert FakeUpstream.seen_payload is not None
        self.assertFalse(FakeUpstream.seen_payload.get("stream"))
        events = parse_sse(body)
        self.assertTrue(events)
        self.assertEqual(events[0]["type"], "response.created")
        self.assertIn("response.output_text.delta", [event.get("type") for event in events])
        completed = [event for event in events if event.get("type") == "response.completed"]
        self.assertEqual(len(completed), 1)
        self.assertEqual(completed[0]["response"]["usage"]["output_tokens"], 20)
        # 终态帧不能重复携带 1.2MB 文本，否则网关侧的大流终态识别会被放大。
        final_payload = json.dumps(completed[0], ensure_ascii=False, separators=(",", ":")).encode("utf-8")
        self.assertLess(len(final_payload), 100000)
        text = "".join(event.get("delta", "") for event in events if event.get("type") == "response.output_text.delta")
        self.assertEqual(len(text), 1200000)

    def test_claude_messages_passthrough_stream_and_json(self) -> None:
        """Claude Messages 入口：流式按字节转发，非流式保持 JSON。"""
        payload = {"model": "deepseek-v4.1-flash", "max_tokens": 16,
                   "messages": [{"role": "user", "content": "hi"}]}
        conn = http.client.HTTPConnection("127.0.0.1", self.connector_port, timeout=10)
        stream_payload = {**payload, "stream": True}
        conn.request("POST", "/v1/messages", body=json.dumps(stream_payload).encode("utf-8"),
                     headers={"Content-Type": "application/json", "anthropic-version": "2023-06-01",
                              "anthropic-beta": "context-1m-2025-08-07,other-beta"})
        response = conn.getresponse()
        streamed = response.read()
        conn.close()
        self.assertEqual(response.status, 200)
        self.assertIn("text/event-stream", response.getheader("Content-Type", ""))
        self.assertIn(b"message_start", streamed)
        self.assertIn(b"message_stop", streamed)
        self.assertEqual(FakeUpstream.seen_paths[-1], "/v1/messages")
        self.assertTrue(FakeUpstream.seen_claude_payload and FakeUpstream.seen_claude_payload.get("stream"))
        self.assertIn("context-1m-2025-08-07", FakeUpstream.seen_claude_headers.get("anthropic-beta", ""))
        self.assertEqual(FakeUpstream.seen_claude_headers.get("anthropic-version"), "2023-06-01")

        conn = http.client.HTTPConnection("127.0.0.1", self.connector_port, timeout=10)
        conn.request("POST", "/v1/messages", body=json.dumps(payload).encode("utf-8"),
                     headers={"Content-Type": "application/json", "anthropic-version": "2023-06-01"})
        response = conn.getresponse()
        raw = response.read()
        conn.close()
        self.assertEqual(response.status, 200)
        parsed = json.loads(raw)
        self.assertEqual(parsed["type"], "message")
        self.assertEqual(parsed["content"][0]["text"], "Hello")

    def test_claude_count_tokens_passthrough(self) -> None:
        """Claude Code 启动校验用的 count_tokens 必须由上游返回。"""
        conn = http.client.HTTPConnection("127.0.0.1", self.connector_port, timeout=10)
        conn.request("POST", "/v1/messages/count_tokens",
                     body=json.dumps({"model": "deepseek-v4.1-flash", "messages": [{"role": "user", "content": "hi"}]}).encode("utf-8"),
                     headers={"Content-Type": "application/json", "anthropic-version": "2023-06-01"})
        response = conn.getresponse()
        body = json.loads(response.read())
        conn.close()
        self.assertEqual(response.status, 200)
        self.assertEqual(body["input_tokens"], 8)
        self.assertEqual(FakeUpstream.seen_paths[-1], "/v1/messages/count_tokens")

    def test_claude_stream_flushes_complete_frames_without_16kb_buffering(self) -> None:
        """Claude SSE 必须按完整事件帧即时刷新，不攒满 16KB 也不在半行 JSON 处切块。"""
        FakeUpstream.claude_slow_gate = threading.Event()
        FakeUpstream.claude_half_gate = threading.Event()
        try:
            conn = http.client.HTTPConnection("127.0.0.1", self.connector_port, timeout=5)
            conn.request(
                "POST",
                "/v1/messages",
                body=json.dumps({
                    "model": "deepseek-v4.1-flash",
                    "max_tokens": 16,
                    "stream": True,
                    "_test_mode": "incremental_split",
                    "messages": [{"role": "user", "content": "hi"}],
                }).encode("utf-8"),
                headers={"Content-Type": "application/json", "anthropic-version": "2023-06-01"},
            )
            response = conn.getresponse()
            self.assertEqual(response.status, 200)
            # 1) 上游尚未关闭且总字节远小于 16KB，首事件 message_start 必须立刻到达。
            first = response.read1(4096)
            self.assertIn(b"message_start", first)
            self.assertTrue(first.endswith(b"\n\n"), f"expected frame boundary, got {first!r}")

            # 2) 放行半行 JSON 块，再放行后半段，验证两段拼成完整帧后才下发。
            FakeUpstream.claude_slow_gate.set()
            time.sleep(0.08)
            FakeUpstream.claude_half_gate.set()
            rest = response.read()
            conn.close()
            full = first + rest
            self.assertIn(b'"text":"Hello"', full)
            self.assertIn(b"message_stop", full)
        finally:
            if FakeUpstream.claude_slow_gate is not None:
                FakeUpstream.claude_slow_gate.set()
            if FakeUpstream.claude_half_gate is not None:
                FakeUpstream.claude_half_gate.set()
            FakeUpstream.claude_slow_gate = None
            FakeUpstream.claude_half_gate = None

    def test_bundle_matches_adapter_source(self) -> None:
        """导入 bundle 必须与 adapter.py 源码完全一致，防止发布旧脚本。"""
        root = Path(__file__).resolve().parent
        bundle = json.loads((root / "company-monthly-api.custom-connector.json").read_text(encoding="utf-8"))
        self.assertEqual(bundle["customProvider"]["script"]["source"], (root / "adapter.py").read_text(encoding="utf-8"))
        self.assertEqual(bundle["customProvider"]["script"]["quotaPath"], "/v1/quota")

    def test_quota_proxy_returns_standard_report(self) -> None:
        """额度接口必须透传只读上游数据并归一化成网关标准金额字段。"""
        conn = http.client.HTTPConnection("127.0.0.1", self.connector_port, timeout=10)
        conn.request("GET", "/v1/quota")
        response = conn.getresponse()
        report = json.loads(response.read())
        conn.close()
        self.assertEqual(response.status, 200)
        self.assertTrue(FakeUpstream.seen_quota)
        self.assertTrue(report["available"])
        self.assertEqual(report["title"], "公司月度 API 额度")
        self.assertEqual(report["currency"], "USD")
        self.assertAlmostEqual(report["total"], 100.0)
        self.assertAlmostEqual(report["used"], 89.849036)
        self.assertAlmostEqual(report["remaining"], 10.150964)
        self.assertAlmostEqual(report["usedPercent"], 89.849036, places=5)
        self.assertAlmostEqual(report["remainingPercent"], 10.150964, places=5)

    def test_quota_proxy_preserves_upstream_error_as_unavailable(self) -> None:
        """上游额度失败应保留状态并返回 available=false，不泄漏原始响应体。"""
        FakeUpstream.quota_status = 401
        try:
            conn = http.client.HTTPConnection("127.0.0.1", self.connector_port, timeout=10)
            conn.request("GET", "/v1/quota")
            response = conn.getresponse()
            report = json.loads(response.read())
            conn.close()
            self.assertEqual(response.status, 401)
            self.assertFalse(report["available"])
            self.assertIn("quota token invalid", report["error"])
        finally:
            FakeUpstream.quota_status = 200

    def test_nonstream_passthrough_and_models_proxy(self) -> None:
        """非流式请求应保留完整 JSON，模型目录也应能正常代理。"""
        body = self.post({"model": "deepseek-v4.1-flash", "input": "hello", "stream": False})
        parsed = json.loads(body)
        self.assertEqual(parsed["id"], "resp_fake")
        conn = http.client.HTTPConnection("127.0.0.1", self.connector_port, timeout=5)
        conn.request("GET", "/v1/models")
        response = conn.getresponse()
        models = json.loads(response.read())
        conn.close()
        self.assertEqual(response.status, 200)
        self.assertEqual(models["data"][0]["id"], "deepseek-v4.1-flash")
        self.assertTrue(FakeUpstream.seen_models)


    def test_client_disconnect_releases_slot_and_short_queue_absorbs_burst(self) -> None:
        """客户端取消在飞请求必须立即释放并发槽，且短暂排队应吸收并发尖峰而非直接 429。"""
        # 1) 占满 2 个并发槽（模拟 8s 慢上游），随后立刻断开其中一个客户端连接；
        #    剩余槽位必须在 ~1s 内释放，后续新请求不能因泄漏槽位拿到 429。
        c1 = http.client.HTTPConnection("127.0.0.1", self.connector_port, timeout=10)
        c2 = http.client.HTTPConnection("127.0.0.1", self.connector_port, timeout=10)
        slow_body = json.dumps({"model": "deepseek-v4.1-flash", "input": "slow", "stream": False, "_test_delay_sec": 6.0, "_test_short": True}).encode("utf-8")
        c1.request("POST", "/v1/responses", body=slow_body, headers={"Content-Type": "application/json"})
        c2.request("POST", "/v1/responses", body=slow_body, headers={"Content-Type": "application/json"})
        time.sleep(0.25)
        # 模拟 Codex/网关因中途插话取消第 1 个请求。
        c1.close()

        # 立即发起第 3 个短请求：必须等待断开释放槽位并在远低于 6s 内返回 200。
        t0 = time.monotonic()
        c3 = http.client.HTTPConnection("127.0.0.1", self.connector_port, timeout=10)
        fast_body = json.dumps({"model": "deepseek-v4.1-flash", "input": "fast", "stream": False, "_test_short": True}).encode("utf-8")
        c3.request("POST", "/v1/responses", body=fast_body, headers={"Content-Type": "application/json"})
        r3 = c3.getresponse()
        _ = r3.read()
        elapsed = time.monotonic() - t0
        c3.close()
        self.assertEqual(r3.status, 200)
        self.assertLess(elapsed, 2.5, f"canceled request leaked slot for {elapsed:.2f}s")

        r2 = c2.getresponse()
        _ = r2.read()
        c2.close()
        self.assertEqual(r2.status, 200)

        # 2) 短暂排队吸收尖峰：2 个并发槽都占用 0.6s，第 3 个请求排队后应直接拿 200。
        b1 = http.client.HTTPConnection("127.0.0.1", self.connector_port, timeout=10)
        b2 = http.client.HTTPConnection("127.0.0.1", self.connector_port, timeout=10)
        burst_slow = json.dumps({"model": "deepseek-v4.1-flash", "input": "burst", "stream": False, "_test_delay_sec": 0.6, "_test_short": True}).encode("utf-8")
        b1.request("POST", "/v1/responses", body=burst_slow, headers={"Content-Type": "application/json"})
        b2.request("POST", "/v1/responses", body=burst_slow, headers={"Content-Type": "application/json"})
        time.sleep(0.1)

        b3 = http.client.HTTPConnection("127.0.0.1", self.connector_port, timeout=10)
        b3.request("POST", "/v1/responses", body=fast_body, headers={"Content-Type": "application/json"})
        rb3 = b3.getresponse()
        _ = rb3.read()
        b3.close()
        self.assertEqual(rb3.status, 200)
        for conn in (b1, b2):
            rb = conn.getresponse()
            _ = rb.read()
            conn.close()
            self.assertEqual(rb.status, 200)

    def test_queue_timeout_returns_429_with_retry_after(self) -> None:
        """排队超时后必须返回 429 + Retry-After + connector is busy，不能无限堆积。"""
        root = Path(__file__).resolve().parent
        port = free_port()
        env = os.environ.copy()
        env.update({
            "PROVIDER_SCRIPT_PORT": str(port),
            "PROVIDER_SCRIPT_MAX_CONCURRENCY": "1",
            "PROVIDER_SCRIPT_REQUEST_TIMEOUT_SEC": "10",
            "COMPANY_MONTHLY_QUEUE_WAIT_SEC": "1",
            "UPSTREAM_BASE_URL": f"http://127.0.0.1:{type(self).upstream.server_port}/v1",
            "UPSTREAM_CLAUDE_BASE_URL": f"http://127.0.0.1:{type(self).upstream.server_port}/v1",
            "UPSTREAM_API_KEY": "fake-key",
            "UPSTREAM_AUTH_HEADER": "Authorization",
        })
        proc = subprocess.Popen(
            [sys.executable, "-B", str(root / "adapter.py")],
            env=env,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            text=True,
        )
        try:
            wait_ready(port)
            c1 = http.client.HTTPConnection("127.0.0.1", port, timeout=10)
            slow_body = json.dumps({"model": "deepseek-v4.1-flash", "input": "hold", "stream": False, "_test_delay_sec": 2.2, "_test_short": True}).encode("utf-8")
            c1.request("POST", "/v1/responses", body=slow_body, headers={"Content-Type": "application/json"})
            time.sleep(0.15)

            c2 = http.client.HTTPConnection("127.0.0.1", port, timeout=10)
            c2.request("POST", "/v1/responses", body=json.dumps({"model": "deepseek-v4.1-flash", "input": "overflow", "stream": False}).encode("utf-8"), headers={"Content-Type": "application/json"})
            r2 = c2.getresponse()
            err_body = json.loads(r2.read())
            retry_after = r2.getheader("Retry-After")
            c2.close()

            self.assertEqual(r2.status, 429)
            self.assertEqual(retry_after, "2")
            self.assertIn("connector is busy", err_body["error"]["message"])

            r1 = c1.getresponse()
            _ = r1.read()
            c1.close()
            self.assertEqual(r1.status, 200)
        finally:
            proc.terminate()
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                proc.kill()
            if proc.stderr is not None:
                proc.stderr.close()


if __name__ == "__main__":
    unittest.main()
