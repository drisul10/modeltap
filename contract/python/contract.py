"""SDK contract suite for the official Anthropic Python SDK (FR-001.3, NFR-006.1).

The Go test internal/contract starts modeltap with the fake claude and runs this script with
ANTHROPIC_BASE_URL and ANTHROPIC_API_KEY set. The fake picks its fixture by the "case:" text.
"""
import json
import os
import sys

import anthropic

# The model and the reply text of the "case:plain" fixture of the backend under test.
M = os.environ.get("MODELTAP_MODEL", "claude-haiku-5-5")
OK = os.environ.get("MODELTAP_TEXT", "OK")
PNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="
WEATHER = {
    "name": "get_weather",
    "description": "Current weather for a city.",
    "input_schema": {"type": "object", "properties": {"city": {"type": "string"}}, "required": ["city"]},
}
c = anthropic.Anthropic()
failed = []


def user(text):
    return [{"role": "user", "content": text}]


def check(cond, msg):
    if not cond:
        raise AssertionError(msg)


def text_reply():
    r = c.messages.create(model=M, max_tokens=50, messages=user("case:plain Hi"))
    check(r.type == "message" and r.role == "assistant", r)
    check(r.content[0].type == "text" and r.content[0].text == OK, r.content)
    check(r.stop_reason == "end_turn" and r.usage.input_tokens >= 0 and r.usage.output_tokens > 0, r)


def stream_reply():
    with c.messages.stream(model=M, max_tokens=50, messages=user("case:plain Hi")) as s:
        text = "".join(s.text_stream)
        final = s.get_final_message()
    check(text == OK and final.content[0].text == OK and final.stop_reason == "end_turn", (text, final))


def thinking_first_stream():
    with c.messages.stream(model=M, max_tokens=50, messages=user("case:thinking Hi")) as s:
        text = "".join(s.text_stream)
        final = s.get_final_message()
    check(text and all(b.type == "text" for b in final.content), final.content)


def structured_output():
    schema = {"type": "object", "properties": {"answer": {"type": "string"}}, "required": ["answer"], "additionalProperties": False}
    r = c.messages.create(model=M, max_tokens=100, messages=user("case:structured Answer"),
                          output_config={"format": {"type": "json_schema", "schema": schema}})
    check(isinstance(json.loads(r.content[0].text), dict) and r.stop_reason == "end_turn", r.content)


def tool_use():
    r = c.messages.create(model=M, max_tokens=200, tools=[WEATHER], messages=user("case:tool What is the weather in Paris?"))
    tu = [b for b in r.content if b.type == "tool_use"]
    check(r.stop_reason == "tool_use" and len(tu) == 1 and tu[0].name == "get_weather" and tu[0].input == {"city": "Paris"}, r.content)
    check(tu[0].id.startswith("toolu_"), tu[0].id)


def tool_use_stream():
    with c.messages.stream(model=M, max_tokens=200, tools=[WEATHER], messages=user("case:tool What is the weather in Paris?")) as s:
        final = s.get_final_message()
    tu = [b for b in final.content if b.type == "tool_use"]
    check(final.stop_reason == "tool_use" and tu and tu[0].input == {"city": "Paris"}, final.content)


def image_input():
    content = [{"type": "image", "source": {"type": "base64", "media_type": "image/png", "data": PNG}},
               {"type": "text", "text": "case:media What is in the image?"}]
    r = c.messages.create(model=M, max_tokens=100, messages=[{"role": "user", "content": content}])
    check(r.content and r.content[0].type == "text" and r.content[0].text, r.content)


def models_list():
    ids = [m.id for m in c.models.list()]
    check(M in ids and "claude-sonnet-5-5" in ids, ids)
    check(c.models.retrieve("haiku").id == "claude-haiku-5-5", "alias lookup")


def auth_error():
    bad = anthropic.Anthropic(api_key="mt-not-a-key")
    try:
        bad.messages.create(model=M, max_tokens=10, messages=user("case:plain Hi"))
    except anthropic.AuthenticationError as e:
        check(e.status_code == 401, e)
        return
    raise AssertionError("no AuthenticationError")


def not_found():
    try:
        c.messages.create(model="no-such-model", max_tokens=10, messages=user("case:plain Hi"))
    except anthropic.NotFoundError as e:
        check(e.status_code == 404 and e.body["error"]["type"] == "not_found_error", e.body)
        return
    raise AssertionError("no NotFoundError")


def unsupported_endpoint():
    try:
        c.messages.count_tokens(model=M, messages=user("Hi"))
    except anthropic.NotFoundError as e:
        check("Supported endpoints" in str(e), e)
        return
    raise AssertionError("no NotFoundError")


def plan_limit():
    try:
        c.with_options(max_retries=0).messages.create(model=M, max_tokens=10, messages=user("case:planlimit Hi"))
    except anthropic.RateLimitError as e:
        check(e.status_code == 429 and e.response.headers.get("retry-after"), e)
        return
    raise AssertionError("no RateLimitError")


for f in [text_reply, stream_reply, thinking_first_stream, structured_output, tool_use, tool_use_stream, image_input,
          models_list, auth_error, not_found, unsupported_endpoint, plan_limit]:
    try:
        f()
        print("PASS", f.__name__)
    except Exception as e:  # report every case, then fail
        print("FAIL", f.__name__, type(e).__name__, str(e)[:300])
        failed.append(f.__name__)
print("anthropic", anthropic.__version__)
sys.exit(1 if failed else 0)
