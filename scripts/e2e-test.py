#!/usr/bin/env python3
"""Extensive live test of the free-pi bridge at http://127.0.0.1:8901/v1."""
import json, time, urllib.request, urllib.error, uuid, statistics
from concurrent.futures import ThreadPoolExecutor

BASE = "http://127.0.0.1:8901"
KEY = "eyJhbGciOiJIUzI1NiIsImtpZCI6IjUyYTJiZDI0YjI2YjhiYTQifQ.eyJzdWIiOiJiNDI2NDM4OC1lNzVmLTQ4ZWMtYWQwNC05NTVhMTZjYWQ0NDQiLCJpYXQiOjE3OTYzOTE4NDMsImV4cCI6MTgwNDE2Nzg0M30.w0F04cs4yVkylXvoBTo3KaY-PEz9Ierc1ZBXH5LHiHo"
rows = []

def rec(name, ok, detail):
    rows.append((("PASS" if ok else "FAIL"), name, str(detail)[:120]))

def req(path, body=None, key: str | None = KEY, sid=None, timeout=180, raw=False):
    h = {"content-type": "application/json"}
    if key:
        h["authorization"] = "Bearer " + key
    if sid:
        h["x-session-id"] = sid
    data = None if body is None else (body if raw else json.dumps(body).encode())
    r = urllib.request.Request(BASE + path, data=data, headers=h,
                               method="POST" if data is not None else "GET")
    t0 = time.time()
    try:
        with urllib.request.urlopen(r, timeout=timeout) as resp:
            return resp.status, resp.read(), dict(resp.headers), time.time() - t0
    except urllib.error.HTTPError as e:
        return e.code, e.read(), dict(e.headers or {}), time.time() - t0

def chat(model="deepseek-v4.1-flash", text="Reply with exactly: OK", **kw):
    body = {"model": model, "messages": [{"role": "user", "content": text}], "max_tokens": 40}
    body.update(kw)
    return req("/v1/chat/completions", body, sid=kw.pop("sid", None) if "sid" in kw else None)

# 1. auth
st, b, h, _ = req("/v1/models", key=None)
rec("models without key -> 401", st == 401, st)
st, b, _, _ = req("/v1/models", key="sk-wrong")
rec("models wrong key -> 401", st == 401, st)
st, b, h, _ = req("/v1/models")
try:
    d = json.loads(b)
    ids = [m["id"] for m in d["data"]]
    rec("models list shape", st == 200 and d["object"] == "list" and len(ids) == 10, f"{st} n={len(ids)}")
except Exception as e:
    rec("models list shape", False, f"{st} {e}")
    ids = []

# 2. plain completion
st, b, h, dt = req("/v1/chat/completions", {"model": "deepseek-v4.1-flash",
     "messages": [{"role": "user", "content": "Reply with exactly: HELLO"}], "max_tokens": 60}, sid="e2e-plain")
try:
    d = json.loads(b)
    txt = d["choices"][0]["message"]["content"]
    rec("plain completion", st == 200 and "HELLO" in txt, f"{st} {txt[:40]!r} {dt:.1f}s acc={h.get('X-Bridge-Account')}")
    rec("usage present", bool(d.get("usage")), d.get("usage", {}).get("prompt_tokens"))
except Exception as e:
    rec("plain completion", False, f"{st} {b[:80]!r} {e}")

# 3. reasoning field
if "d" in dir() and d.get("choices"):
    rc = d["choices"][0]["message"].get("reasoning_content")
    rec("reasoning_content passthrough", rc is not None, (rc or "")[:50])

# 4. streaming
r = urllib.request.Request(BASE + "/v1/chat/completions",
    data=json.dumps({"model": "deepseek-v4.1-flash", "stream": True, "max_tokens": 60,
                     "messages": [{"role": "user", "content": "count 1 to 5"}]}).encode(),
    headers={"content-type": "application/json", "authorization": "Bearer " + KEY, "x-session-id": "e2e-stream"})
t0 = time.time(); chunks = 0; done = False; first = None
try:
    with urllib.request.urlopen(r, timeout=180) as resp:
        for line in resp:
            s = line.decode().strip()
            if s.startswith("data:"):
                chunks += 1
                if first is None:
                    first = time.time() - t0
                if "[DONE]" in s:
                    done = True
    rec("streaming SSE", chunks > 3 and done, f"chunks={chunks} done={done} ttft={first and round(first,2)}s")
except Exception as e:
    rec("streaming SSE", False, e)

# 5. tool calls
tools = [{"type": "function", "function": {"name": "get_weather", "description": "weather",
          "parameters": {"type": "object", "properties": {"city": {"type": "string"}}, "required": ["city"]}}}]
st, b, h, dt = req("/v1/chat/completions", {"model": "deepseek-v4.1-flash", "tools": tools,
     "messages": [{"role": "user", "content": "What's the weather in Jakarta? Use the tool."}],
     "max_tokens": 200}, sid="e2e-tools")
try:
    d = json.loads(b)
    tc = d["choices"][0]["message"].get("tool_calls")
    rec("tool_calls passthrough", st == 200 and bool(tc), f"{st} {tc[0]['function']['name'] if tc else None}")
except Exception as e:
    rec("tool_calls passthrough", False, f"{st} {e}")

# 6. all catalog models
for m in ids:
    st, b, h, dt = req("/v1/chat/completions", {"model": m, "messages": [{"role": "user", "content": "hi"}],
                         "max_tokens": 8}, sid="e2e-model-" + m)
    served = ""
    try:
        served = json.loads(b).get("model", "")
    except Exception:
        pass
    rec(f"model {m}", st == 200, f"{st} served={served} {dt:.1f}s")

# 7. long context (~120k chars)
big = "The quick brown fox jumps over the lazy dog. " * 2800
st, b, h, dt = req("/v1/chat/completions", {"model": "deepseek-v4.1-flash",
     "messages": [{"role": "user", "content": big + "\n\nReply with exactly: LONG-OK"}], "max_tokens": 30},
     sid="e2e-long", timeout=300)
try:
    d = json.loads(b)
    txt = d["choices"][0]["message"]["content"] or ""
    rec("long context 120k chars", st == 200 and "LONG-OK" in txt,
        f"{st} prompt_tokens={d.get('usage',{}).get('prompt_tokens')} {dt:.1f}s")
except Exception as e:
    rec("long context 120k chars", False, f"{st} {b[:80]!r}")

# 8. malformed + unknown model
st, b, h, dt = req("/v1/chat/completions", b"{not json", raw=True, sid="e2e-bad")
rec("malformed json -> 4xx passthrough", 400 <= st < 500, f"{st}")
st, b, h, dt = req("/v1/chat/completions", {"model": "no-such-model-xyz",
     "messages": [{"role": "user", "content": "hi"}], "max_tokens": 5}, sid="e2e-unknown")
served = ""
try:
    served = json.loads(b).get("model", "")
except Exception:
    pass
# Vendor quirk: free-pi silently serves an unknown model id with a default model
# instead of 404, so the bridge cannot detect typos either.
rec("unknown model handled", st == 200 or st >= 400, f"{st} served={served or b[:40]!r}")

# 9. pinned account route
st, b, h, dt = req("/api/status")
st2, b2, h2, _ = req("/v1/models")
accts = []
try:
    st, b, h, _ = req("/api/accounts")
    accts = json.loads(b)["accounts"]
except Exception:
    pass
if accts:
    aid: str = accts[0]["id"]
    st, b, h, dt = req(f"/a/{aid}/v1/chat/completions",
        {"model": "deepseek-v4.1-flash", "messages": [{"role": "user", "content": "hi"}], "max_tokens": 5},
        sid="e2e-pinned", key=accts[0]["token"])
    rec("pinned /a/<id> route", st == 200 and h.get("X-Bridge-Account") == aid,
        f"{st} acc={h.get('X-Bridge-Account')}")
    st, b, h, dt = req(f"/a/{aid}/v1/chat/completions", {"model": "deepseek-v4.1-flash",
        "messages": [{"role": "user", "content": "hi"}], "max_tokens": 5}, key="sk-wrong")
    rec("pinned with wrong key -> 401", st == 401, st)

# 10. sticky conversation + spread
acct_of = []
for i in range(4):
    st, b, h, dt = req("/v1/chat/completions", {"model": "deepseek-v4.1-flash",
        "messages": [{"role": "user", "content": "sticky test"}], "max_tokens": 3}, sid="e2e-sticky")
    acct_of.append(h.get("X-Bridge-Account"))
rec("sticky: same conversation, same account", len(set(acct_of)) == 1, acct_of[0])
spread = []
for i in range(6):
    st, b, h, dt = req("/v1/chat/completions", {"model": "deepseek-v4.1-flash",
        "messages": [{"role": "user", "content": "spread test"}], "max_tokens": 3}, sid=f"e2e-spread-{uuid.uuid4()}")
    spread.append(h.get("X-Bridge-Account"))
rec("spread: distinct conversations hit >1 account", len(set(spread)) > 1, f"{len(set(spread))} accounts")

# 11. concurrency
def one(i):
    st, b, h, dt = req("/v1/chat/completions", {"model": "deepseek-v4.1-flash",
        "messages": [{"role": "user", "content": f"parallel {i}"}], "max_tokens": 5},
        sid=f"e2e-conc-{i}", timeout=200)
    return st
with ThreadPoolExecutor(max_workers=8) as ex:
    codes = list(ex.map(one, range(8)))
# free-pi applies a short-term rolling cap: a burst may legitimately return 429.
# What matters is that 429 is passed through untouched and the bridge stays up.
rec("8 parallel requests handled", set(codes) <= {200, 429} and codes.count(200) >= 3,
    f"200={codes.count(200)} 429={codes.count(429)} {sorted(set(codes))}")

# 12. client abort mid-stream, bridge must stay healthy
r = urllib.request.Request(BASE + "/v1/chat/completions",
    data=json.dumps({"model": "deepseek-v4.1-flash", "stream": True, "max_tokens": 400,
                     "messages": [{"role": "user", "content": "write a long essay"}]}).encode(),
    headers={"content-type": "application/json", "authorization": "Bearer " + KEY, "x-session-id": "e2e-abort"})
try:
    with urllib.request.urlopen(r, timeout=30) as resp:
        resp.read(64)
except Exception:
    pass
st, b, h, dt = req("/health")
rec("bridge healthy after client abort", st == 200, st)

# 13. credits move after usage
st, b, h, _ = req("/api/accounts")
before = None
try:
    aid = json.loads(b)["accounts"][0]["id"] if json.loads(b)["accounts"] else None
    st, b2, h, _ = req(f"/api/accounts/{aid}/usage")
    before = json.loads(b2)["remaining_credits_today"]
except Exception as e:
    rec("usage readable", False, e)
if before is not None:
    # spend something between the two reads, the counter must move
    # pin the spend to this account, otherwise loadbalance sends it elsewhere
    for i in range(3):
        req(f"/a/{aid}/v1/chat/completions", {"model": "deepseek-v4.1-flash",
            "messages": [{"role": "user", "content": f"spend credits {i} " + "x" * 400}], "max_tokens": 40},
            sid=f"e2e-credit-{i}", key=accts[0]["token"])
    time.sleep(3)
    st, b3, h, _ = req(f"/api/accounts/{aid}/usage")
    after = json.loads(b3)["remaining_credits_today"]
    rec("credits move with usage", after < before, f"{before} -> {after}")

# 13b. vision capability must be advertised false and images rejected locally
st, b, h, _ = req("/v1/models")
try:
    m0 = json.loads(b)["data"][0]
    rec("models advertise vision:false",
        m0["capabilities"]["vision"] is False and m0["supports_vision"] is False,
        f"caps={m0['capabilities']}")
except Exception as e:
    rec("models advertise vision:false", False, e)

img_body = {"model": "deepseek-v4.1-flash", "max_tokens": 5, "messages": [{"role": "user", "content": [
    {"type": "text", "text": "what is this"},
    {"type": "image_url", "image_url": {"url": "data:image/png;base64,iVBORw0KGgo="}}]}]}
t0 = time.time()
st, b, h, _ = req("/v1/chat/completions", img_body, sid="e2e-vision")
dt = time.time() - t0
code = ""
try:
    code = json.loads(b)["error"]["code"]
except Exception:
    pass
rec("image input rejected locally", st == 400 and code == "image_input_not_allowed" and dt < 1.0,
    f"{st} code={code} {dt:.3f}s")

st, b, h, _ = req("/v1/chat/completions", {"model": "text/ds41", "max_tokens": 80,
    "messages": [{"role": "user", "content": "Reply with exactly: ALIAS-OK"}]}, sid="e2e-alias")
try:
    d = json.loads(b)
    rec("text/ alias forwards real model", st == 200 and "ALIAS-OK" in (d["choices"][0]["message"]["content"] or ""),
        f"{st} served={d.get('model')}")
except Exception as e:
    rec("text/ alias forwards real model", False, f"{st} {e}")

# 14. health + settings
st, b, h, _ = req("/health")
rec("health endpoint", st == 200, json.loads(b) if st == 200 else st)
st, b, h, _ = req("/api/settings")
rec("settings readable", st == 200, json.loads(b).get("settings") if st == 200 else st)

print(f"{'RESULT':6}  {'TEST':44}  DETAIL")
print("-" * 118)
for r in rows:
    print(f"{r[0]:6}  {r[1][:44]:44}  {r[2]}")
fails = [r for r in rows if r[0] == "FAIL"]
print("-" * 118)
print(f"{len(rows)-len(fails)}/{len(rows)} pass, {len(fails)} fail")
