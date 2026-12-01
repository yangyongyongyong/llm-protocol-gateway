"""只用回环 HTTP，覆盖内置 CloudBase adapter 的 Codex 工具续轮。"""
import importlib.util
import json
import re
import sys
import threading
from collections import deque
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.error import HTTPError
from urllib.request import Request, urlopen

spec = importlib.util.spec_from_file_location("adapter", sys.argv[1])
adapter = importlib.util.module_from_spec(spec)
spec.loader.exec_module(adapter)

REQUESTS = deque()
REPLIES = deque()
USAGE = {"prompt_tokens": 500, "completion_tokens": 7, "prompt_cache_hit_tokens": 400, "cache_creation_input_tokens": 20}
RAW_INPUT = "  *** Begin Patch\n+雪\n  "
NAMESPACE = "例子/" + "some_namespace_" * 5


class AiProxy(BaseHTTPRequestHandler):
    """记录 adapter 发出的 Chat / Image 请求并返回预置的云函数结果。"""

    def do_GET(self):
        """给 response_format=b64_json 提供回环图片下载。"""
        if self.path == "/generated/sample.png":
            self.send_response(200)
            self.send_header("Content-Type", "image/png")
            self.end_headers()
            self.wfile.write(b"PNGDATA")
            return
        self.send_response(404)
        self.end_headers()

    def do_POST(self):
        """只消费一条固定响应，不调用任何模型。"""
        REQUESTS.append(json.loads(self.rfile.read(int(self.headers["Content-Length"]))))
        reply = REPLIES.popleft() if REPLIES else {"error": {"message": "unexpected upstream request"}}
        self.send_response(200)
        self.end_headers()
        self.wfile.write(json.dumps(reply).encode())

    def log_message(self, *_):
        """抑制测试服务器默认日志。"""
        pass


@contextmanager
def serve(handler):
    """让每个测试服务用操作系统分配端口；离开作用域时关闭。"""
    with ThreadingHTTPServer(("127.0.0.1", 0), handler) as server:
        worker = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True)
        worker.start()
        try:
            yield f"http://127.0.0.1:{server.server_port}"
        finally:
            server.shutdown()
            worker.join(timeout=5)


def post(base, path="responses", **payload):
    """发送真实的本地 HTTP 请求，解析 JSON 或已解码的 SSE。"""
    req = Request(f"{base}/v1/{path}", json.dumps({"model": "hy3", **payload}).encode(), {"Content-Type": "application/json"})
    try:
        response = urlopen(req, timeout=5)
    except HTTPError as exc:
        with exc:
            return exc.code, json.load(exc)
    with response:
        if response.headers.get_content_type() != "text/event-stream":
            return response.status, json.load(response)
        frames = []
        for frame in response.read().decode().strip().split("\n\n"):
            event, data = frame.splitlines()
            body = json.loads(data.removeprefix("data: "))
            assert body["type"] == event.removeprefix("event: "), body
            frames.append(body)
        return response.status, frames


def reply(text=None, calls=None, reason="stop"):
    """构造带可控结束原因和缓存数据的 Chat completion。"""
    message = {"role": "assistant", "content": text}
    if calls is not None:
        message["tool_calls"] = calls
    REPLIES.append({"choices": [{"message": message, "finish_reason": reason}], "usage": USAGE})


def assert_responses_stream(events, terminal):
    """断言 SSE 索引、终态和最终 output 引用同一批 item。"""
    types = [event["type"] for event in events]
    assert types[:2] == ["response.created", "response.in_progress"], types
    assert types[-1] == terminal and sum(kind in ("response.completed", "response.incomplete") for kind in types) == 1, types
    assert [event["sequence_number"] for event in events] == list(range(len(events)))
    output = events[-1]["response"]["output"]
    added = [event for event in events if event["type"] == "response.output_item.added"]
    done = [event for event in events if event["type"] == "response.output_item.done"]
    assert [event["item"] for event in done] == output
    for index, (begin, end) in enumerate(zip(added, done)):
        assert begin["sequence_number"] < end["sequence_number"]
        assert begin["output_index"] == end["output_index"] == index
        assert begin["item"]["id"] == end["item"]["id"]
        assert begin["item"].get("phase") == end["item"].get("phase")
    assert len(added) == len(done) == len(output)
    return events[-1]["response"]


def tool_round_trip(base):
    """用完整历史和 previous_response_id 两种方式回传多个工具结果。"""
    user = {"role": "user", "content": "检查后继续"}
    tools = [
        {"type": "namespace", "name": NAMESPACE, "tools": [{"type": "function", "name": "lookup", "parameters": {"type": "object", "properties": {"id": {"type": "integer"}}}}]},
        {"type": "namespace", "name": "x", "tools": [{"type": "function", "name": "lookup"}]},
        {"type": "function", "name": "x__lookup", "description": "top-level collision"},
        {"type": "custom", "name": "patch"},
        {"type": "tool_search", "execution": "client"},
    ]
    declared_later = {"type": "additional_tools", "role": "developer", "tools": [{"type": "function", "name": "added_tool"}]}
    loaded = {"type": "tool_search_output", "tools": [{"type": "function", "name": "found_tool"}]}
    # 先从实际提供给模型的 schema 发现别名，随后模拟模型生成这批工具调用。
    reply("ready")
    assert post(base, input=[user, declared_later, loaded], tools=tools)[0] == 200
    sent = REQUESTS.popleft()
    assert sent["messages"] == [user], sent
    declarations = [tool["function"] for tool in sent["tools"]]
    names = [tool["name"] for tool in declarations]
    assert len(names) == len(set(names)) == 7, names
    assert all(re.fullmatch(r"[A-Za-z0-9_-]{1,64}", name) for name in names), names
    assert names[2:] == ["x__lookup", "patch", "tool_search", "added_tool", "found_tool"], names
    assert "id" in declarations[0]["parameters"]["properties"]
    calls = [
        {"type": "function", "function": {"name": names[0], "arguments": '{"id":1}'}},
        {"id": "call_native", "type": "function", "function": {"name": "patch", "arguments": json.dumps({"input": RAW_INPUT})}},
    ]
    reply("先并行检查", calls, reason="stop")  # 上游误标 stop 时仍须发送两条工具调用。
    status, events = post(base, input=[user, declared_later, loaded], tools=tools, stream=True)
    assert status == 200, events
    assert REQUESTS.popleft() == sent
    response = assert_responses_stream(events, "response.completed")
    preamble, lookup, patch = response["output"]
    assert preamble["phase"] == "commentary", preamble
    assert (lookup["type"], lookup["name"], lookup["namespace"]) == ("function_call", "lookup", NAMESPACE), lookup
    assert lookup["call_id"].startswith("call_") and lookup["id"] != lookup["call_id"], lookup
    assert (patch["type"], patch["call_id"], patch["input"]) == ("custom_tool_call", "call_native", RAW_INPUT), patch
    assert "".join(event["delta"] for event in events if event["type"] == "response.custom_tool_call_input.delta") == RAW_INPUT
    assert response["usage"]["input_tokens_details"]["cached_tokens"] == 400
    results = [
        {"type": "function_call_output", "call_id": lookup["call_id"], "output": "lookup result"},
        {"type": "custom_tool_call_output", "call_id": patch["call_id"], "output": "patch result"},
    ]
    for history in ({"input": [user, declared_later, loaded, preamble, {"type": "reasoning"}, lookup, patch, *results]},
                    {"input": results, "previous_response_id": response["id"]}):
        reply("已完成")
        status, events = post(base, tools=tools, stream=True, **history)
        assert status == 200, events
        final = assert_responses_stream(events, "response.completed")["output"]
        assert len(final) == 1 and final[0]["phase"] == "final_answer" and final[0]["content"][0]["text"] == "已完成", final
        original, assistant, *outputs = REQUESTS.popleft()["messages"]
        assert original == user and assistant["content"] == "先并行检查"
        assert [call["id"] for call in assistant["tool_calls"]] == [lookup["call_id"], patch["call_id"]]
        assert assistant["tool_calls"][0]["function"]["name"] == names[0]
        assert json.loads(assistant["tool_calls"][1]["function"]["arguments"])["input"] == RAW_INPUT
        assert [message["tool_call_id"] for message in outputs] == [result["call_id"] for result in results]


def search_and_errors(base):
    """验证工具搜索配对、截断和坏包不被伪装成最终答复。"""
    search = {"type": "tool_search", "execution": "client"}
    reply(calls=[{"id": "search_1", "function": {"name": "tool_search", "arguments": {"query": "tools"}}}], reason="tool_calls")
    status, events = post(base, input="search", tools=[search], stream=True)
    assert status == 200, events
    item, = assert_responses_stream(events, "response.completed")["output"]
    assert item["type"] == "tool_search_call" and item["arguments"] == {"query": "tools"}, item
    REQUESTS.popleft()
    found = {"type": "function", "name": "found"}
    reply("loaded")
    assert post(base, tools=[search], input=[{"role": "user", "content": "search"}, item, {"type": "tool_search_output", "call_id": item["call_id"], "tools": [found]}])[0] == 200
    sent = REQUESTS.popleft()
    assert sent["tools"][1]["function"]["name"] == "found", sent
    assert sent["messages"][-1] == {"role": "tool", "tool_call_id": item["call_id"], "content": json.dumps([found], separators=(",", ":"))}
    for reason, expected in (("length", "max_output_tokens"), ("content_filter", "content_filter")):
        for stream in (True, False):
            reply("未生成完", [{"function": {"name": "read", "arguments": '{"abc":'}}], reason)
            status, body = post(base, input="go", stream=stream)
            assert status == 200, body
            response = assert_responses_stream(body, "response.incomplete") if stream else body
            assert response["status"] == "incomplete" and response["incomplete_details"] == {"reason": expected}, response
            assert len(response["output"]) == 1 and response["output"][0]["phase"] == "commentary", response
            REQUESTS.popleft()
    for calls in ([], "invalid", [{"function": {"name": "read"}}, {"broken": True}]):
        reply("not a final response", calls, "tool_calls")
        status, body = post(base, input="go", stream=True)
        assert status == 502 and body["error"]["code"] == "UPSTREAM_ERROR", (status, body)
        REQUESTS.popleft()
    reply(calls=[{"function": {"name": "patch", "arguments": "{}"}}], reason="tool_calls")
    assert post(base, input="go", tools=[{"type": "custom", "name": "patch"}], stream=True)[0] == 502
    REQUESTS.popleft()


def other_protocols(base):
    """检查同一归一层没有破坏 Chat 工具 ID 和 Claude 流式缓存计数。"""
    reply(calls=[{"function": {"name": "lookup", "arguments": {"id": 7}}}], reason="tool_calls")
    status, chat = post(base, path="chat/completions", messages=[{"role": "user", "content": "go"}])
    assert status == 200 and chat["choices"][0]["message"]["tool_calls"][0]["id"].startswith("call_"), chat
    REQUESTS.popleft()
    reply("ok")
    status, claude = post(base, path="messages", messages=[{"role": "user", "content": "go"}], stream=True)
    assert status == 200 and claude[0]["type"] == "message_start", claude
    assert claude[0]["message"]["usage"] == {"input_tokens": 80, "output_tokens": 0, "cache_read_input_tokens": 400, "cache_creation_input_tokens": 20}, claude[0]
    REQUESTS.popleft()


def image_generation_flows(base, upstream):
    """覆盖 hy-image-v3.5-preview 的 /v1/images/generations 与三协议直调。"""
    image_url = f"{upstream}/generated/sample.png"
    def enqueue_img():
        REPLIES.append({
            "id": "img_1",
            "object": "image.chat.completion",
            "created": 1700000000,
            "model": "hy-image-v3.5-preview",
            "image": {"url": image_url, "width": 1024, "height": 1024, "source": "hunyuan", "tool_call_id": "tc_1"},
            "usage": {"prompt_tokens": 10, "completion_tokens": 0, "total_tokens": 10},
            "assembled_history": [{"role": "assistant", "content": "done"}],
            "request_id": "req_img_1",
        })

    # 1) /v1/images/generations: url 模式 + 参考图 + 扩展参数
    enqueue_img()
    status, body = post(base, path="images/generations", model="hy-image-v3.5-preview", prompt="橘猫", image="https://ref/a.png", size="2048x2048", seed=7, footnote="CB")
    assert status == 200 and body["data"][0]["url"] == image_url and body["data"][0]["width"] == 1024, (status, body)
    sent = REQUESTS.popleft()
    assert sent["action"] == "image" and sent["size"] == "2048x2048" and sent["seed"] == 7 and sent["footnote"] == "CB", sent
    assert sent["messages"][0]["content"][1] == {"type": "image_url", "image_url": {"url": "https://ref/a.png"}}, sent

    # 2) /v1/images/generations: b64_json 模式
    enqueue_img()
    status, body = post(base, path="images/generations", model="hy-image-v3.5-preview", prompt="夜景", response_format="b64_json")
    assert status == 200 and body["data"][0]["b64_json"] == "UE5HREFUQQ==", (status, body)
    REQUESTS.popleft()

    # 3) Chat / Responses / Claude 三协议下直接请求 hy-image-v3.5-preview（含多模态图片输入）
    enqueue_img()
    status, chat = post(base, path="chat/completions", model="hy-image-v3.5-preview", messages=[{"role": "system", "content": "sys"}, {"role": "user", "content": [{"type": "text", "text": "画猫"}, {"type": "image_url", "image_url": {"url": "https://ref/chat.png"}}]}])
    assert status == 200 and image_url in chat["choices"][0]["message"]["content"], (status, chat)
    sent = REQUESTS.popleft()
    assert len(sent["messages"]) == 1 and sent["messages"][0]["role"] == "user" and sent["messages"][0]["content"][1]["image_url"]["url"] == "https://ref/chat.png", sent

    enqueue_img()
    status, claude = post(base, path="messages", model="hy-image-v3.5-preview", messages=[{"role": "user", "content": [{"type": "text", "text": "改图"}, {"type": "image", "source": {"type": "base64", "media_type": "image/jpeg", "data": "QUJD"}}]}], stream=True)
    assert status == 200 and any(image_url in (ev.get("delta", {}).get("text", "")) for ev in claude), (status, claude)
    sent = REQUESTS.popleft()
    assert sent["messages"][0]["content"][1]["image_url"]["url"] == "data:image/jpeg;base64,QUJD", sent

    enqueue_img()
    status, resp = post(base, path="responses", model="hy-image-v3.5-preview", input=[{"role": "user", "content": [{"type": "input_text", "text": "生成海报"}]}], stream=True)
    assert status == 200 and image_url in resp[-1]["response"]["output_text"], (status, resp)
    REQUESTS.popleft()


with serve(AiProxy) as upstream, serve(adapter.CloudBaseHandler) as base:
    adapter.UPSTREAM_BASE = upstream
    tool_round_trip(base)
    search_and_errors(base)
    other_protocols(base)
    image_generation_flows(base, upstream)

    # 4) 独立 generateImage-* 函数形状（UPSTREAM_IMAGE_URL 注入）
    adapter.UPSTREAM_IMAGE_URL = f"{upstream}/v1/functions/generateImage-N9pKF6"
    try:
        REPLIES.append({
            "success": True,
            "imageUrl": f"{upstream}/generated/sample.png",
            "width": 1024,
            "height": 1024,
            "requestId": "req_gen_1",
            "usage": {"total_tokens": 15000},
            "assembledHistory": [{"role": "assistant", "content": [{"type": "text", "text": "done"}]}],
        })
        status, body = post(base, path="images/generations", model="hy-image-v3.5-preview", prompt="简笔画猫", size="1024x1024")
        assert status == 200 and body["data"][0]["url"] == f"{upstream}/generated/sample.png" and body["request_id"] == "req_gen_1", (status, body)
        sent = REQUESTS.popleft()
        assert "action" not in sent and "providerHints" not in sent and sent["prompt"] == "简笔画猫", sent

        REPLIES.append({"code": "invalid_param", "message": "缺少 prompt 参数"})
        status, err_body = post(base, path="images/generations", model="hy-image-v3.5-preview", prompt="retry")
        assert status == 400 and err_body["error"]["code"] == "invalid_param", (status, err_body)
        REQUESTS.popleft()

        REPLIES.append({"code": "request_error", "message": "AI+ 请求出错，错误码：EXCEED_CONCURRENT_REQUEST_LIMIT"})
        status, rl_body = post(base, path="images/generations", model="hy-image-v3.5-preview", prompt="rate")
        assert status == 429 and rl_body["error"]["code"] == "EXCEED_CONCURRENT_REQUEST_LIMIT", (status, rl_body)
        REQUESTS.popleft()
    finally:
        adapter.UPSTREAM_IMAGE_URL = ""

    # 5) Codex 多轮改图接力：过滤 AGENTS.md 前导、自动回灌 assembledHistory 与 session，以及缓存未命中时回退 image_url
    adapter.UPSTREAM_IMAGE_URL = f"{upstream}/v1/functions/generateImage-N9pKF6"
    try:
        img1_url = f"{upstream}/generated/dog1.png"
        img2_url = f"{upstream}/generated/dog2.png"
        img3_url = f"{upstream}/generated/dog3.png"
        hist1 = [
            {"role": "assistant", "tool_calls": [{"id": "tc1", "type": "function", "function": {"name": "generate", "arguments": "{}"}}]},
            {"role": "tool", "tool_call_id": "tc1", "content": [{"type": "image_url", "image_url": {"url": "http://internal/dog1.png"}}]},
            {"role": "assistant", "content": [{"type": "text", "text": "你请求的图片已完成。"}]},
        ]
        hist2 = [{"role": "assistant", "content": [{"type": "text", "text": "已完成改色。"}]}]

        # Turn 1: 带 AGENTS.md 前导 + 真实 prompt
        REPLIES.append({"success": True, "imageUrl": img1_url, "width": 1024, "height": 1024, "assembledHistory": hist1})
        status, r1 = post(
            base,
            path="responses",
            model="hy-image-v3.5-preview",
            client_metadata={"session_id": "codex-img-sess-1"},
            input=[
                {"role": "user", "content": [{"type": "input_text", "text": "# AGENTS.md instructions\n\nrules..."}]},
                {"role": "user", "content": [{"type": "input_text", "text": "给我一张小狗图"}]},
            ],
        )
        assert status == 200 and img1_url in r1["output_text"], (status, r1)
        sent1 = REQUESTS.popleft()
        assert sent1["session"] == "codex-img-sess-1", sent1
        assert len(sent1["messages"]) == 1 and sent1["messages"][0]["content"] == [{"type": "text", "text": "给我一张小狗图"}], sent1

        # Turn 2: Codex 把 Turn 1 助手回复的 Markdown 传回 + 新修改指令 -> 自动回灌 hist1 与同一 session
        REPLIES.append({"success": True, "imageUrl": img2_url, "width": 1024, "height": 1024, "assembledHistory": hist2})
        status, r2 = post(
            base,
            path="responses",
            model="hy-image-v3.5-preview",
            client_metadata={"session_id": "codex-img-sess-1"},
            input=[
                {"role": "user", "content": [{"type": "input_text", "text": "# AGENTS.md instructions\n\nrules..."}]},
                {"role": "user", "content": [{"type": "input_text", "text": "给我一张小狗图"}]},
                {"role": "assistant", "content": [{"type": "output_text", "text": r1["output_text"]}]},
                {"role": "user", "content": [{"type": "input_text", "text": "狗耳朵修改为红色"}]},
            ],
        )
        assert status == 200 and img2_url in r2["output_text"], (status, r2)
        sent2 = REQUESTS.popleft()
        assert sent2["session"] == "codex-img-sess-1" and sent2["prompt"] == "狗耳朵修改为红色", sent2
        assert sent2["messages"] == sent1["messages"] + hist1 + [{"role": "user", "content": [{"type": "text", "text": "狗耳朵修改为红色"}]}], sent2

        # Turn 3: 模拟内存缓存失效（重启后）-> 自动把助手回复中的 img2_url 提取成 image_url 参考图附入当前消息
        adapter.IMAGE_HISTORY_STORE.clear()
        REPLIES.append({"success": True, "imageUrl": img3_url, "width": 1024, "height": 1024})
        status, r3 = post(
            base,
            path="chat/completions",
            model="hy-image-v3.5-preview",
            messages=[
                {"role": "user", "content": "给我一张小狗图"},
                {"role": "assistant", "content": r2["output_text"]},
                {"role": "user", "content": "再加个蓝色项圈"},
            ],
        )
        assert status == 200 and img3_url in r3["choices"][0]["message"]["content"], (status, r3)
        sent3 = REQUESTS.popleft()
        assert sent3["messages"] == [{
            "role": "user",
            "content": [
                {"type": "text", "text": "再加个蓝色项圈"},
                {"type": "image_url", "image_url": {"url": img2_url}},
            ],
        }], sent3
    finally:
        adapter.UPSTREAM_IMAGE_URL = ""

    assert not REQUESTS and not REPLIES
