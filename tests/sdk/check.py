"""Drive the gateway with the official OpenAI Python SDK and the fake provider.

Usage: python tests/sdk/check.py [base URL]
"""

import json
import sys

import openai

KEY = "tgw_k_dev_" + "de" * 32  # development key, valid only for the fake provider
URL = sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:8080"
client = openai.OpenAI(api_key=KEY, base_url=URL + "/v1", organization=None, project=None, max_retries=0, timeout=20)
TOOLS = [{"type": "function", "function": {"name": "get_weather", "parameters": {"type": "object"}}}]


def ask(script, **options):
    content = "fake:" + json.dumps(script)
    return client.chat.completions.create(model="chat-default", messages=[{"role": "user", "content": content}], **options)


def complete():
    answer = ask({"text": "Xin chào"})
    assert answer.choices[0].message.content == "Xin chào"
    assert answer.choices[0].finish_reason == "stop"
    assert answer.usage.total_tokens > 0


def stream():
    chunks = list(ask({"text": "Xin chào", "chunk_runes": 2}, stream=True, stream_options={"include_usage": True}))
    assert "".join(c.choices[0].delta.content or "" for c in chunks if c.choices) == "Xin chào"
    assert [c.choices[0].finish_reason for c in chunks if c.choices][-1] == "stop"
    assert chunks[-1].usage.total_tokens > 0


def tool_loop():
    call = {"tool_call": {"name": "get_weather", "arguments": '{"city": "Hà Nội"}'}}
    message = ask(call, tools=TOOLS).choices[0].message
    assert json.loads(message.tool_calls[0].function.arguments) == {"city": "Hà Nội"}
    arguments = ""
    for chunk in ask(call, tools=TOOLS, stream=True):
        for part in chunk.choices[0].delta.tool_calls or []:
            arguments += part.function.arguments or ""
    assert json.loads(arguments) == {"city": "Hà Nội"}
    # The SDK's own message object, sent back unchanged apart from null fields.
    answer = client.chat.completions.create(model="chat-default", tools=TOOLS, messages=[
        {"role": "user", "content": "weather?"},
        message.model_dump(exclude_none=True),
        {"role": "tool", "tool_call_id": message.tool_calls[0].id, "content": "31"},
    ])
    assert answer.choices[0].finish_reason == "stop"


def interrupted_stream():
    received = ""
    try:
        for chunk in ask({"text": "abcdef", "chunk_runes": 1, "disconnect_after": 3}, stream=True):
            received += chunk.choices[0].delta.content or ""
    except openai.APIError as error:
        assert error.code == "stream_interrupted", error
        assert received, "no output arrived before the error"
        return
    raise AssertionError("the SDK took an interrupted stream for a complete one")


def refused():
    for script, status, code in [({"status": 503}, 503, "no_healthy_deployment"), ({"status": 400}, 502, "provider_error")]:
        try:
            ask(script)
        except openai.APIStatusError as error:
            assert (error.status_code, error.code) == (status, code), error
        else:
            raise AssertionError("no error was raised")


for check in (complete, stream, tool_loop, interrupted_stream, refused):
    check()
    print("ok", check.__name__)
print("OpenAI Python SDK", openai.__version__, "passed")
