"""Runs the whole system with Prometheus, Jaeger, and Grafana, and checks what they receive.

Usage: python tests/e2e/telemetry.py [--keep]. Needs only Docker and Python.
"""

import hashlib, json, re, time, urllib.parse

from policy import ADMIN, GATEWAY, OPS, ROOT, admin, admin_token, call, chat, code, edit, publish, put_limits, system, wait

PROMETHEUS, JAEGER, GRAFANA = "http://127.0.0.1:19090", "http://127.0.0.1:16686", "http://127.0.0.1:13000"
CANARY = "CANARY7f3a9"


def get(url, **query):
    status, _, body = call("GET", url + ("?" + urllib.parse.urlencode(query) if query else ""))
    assert status == 200, f"{url} {query}: {status} {body}"
    return body


def ask(expression):
    """The series of a query, as a list of labels and value."""
    return [(r["metric"], float(r["value"][1])) for r in get(PROMETHEUS + "/api/v1/query", query=expression)["data"]["result"]]


def total(expression):
    return sum(value for _, value in ask(expression))


def last_request(compose):
    lines = [line for line in compose("logs", "--no-color", "gateway", capture=True).splitlines() if '"msg":"request"' in line]
    return json.loads(lines[-1][lines[-1].index("{"):])


def spans(trace):
    status, _, body = call("GET", f"{JAEGER}/api/traces/{trace}")
    if status != 200 or not body.get("data"):
        return set()
    [found] = body["data"]
    return {(found["processes"][s["processID"]]["serviceName"], s["operationName"]) for s in found["spans"]}


def panels(items):
    for panel in items:
        yield panel
        yield from panels(panel.get("panels", []))


def dashboard():
    """Every query of the dashboard must be valid. Returns the titles of the panels without data."""
    text = (ROOT / "deploy/observability/grafana/dashboards/tollgate.json").read_text(encoding="utf-8")
    empty = []
    for panel in panels(json.loads(text)["panels"]):
        queries = [t["expr"] for t in panel.get("targets", []) if "expr" in t]
        for name, value in {"$__rate_interval": "1m", "$__range": "5m", "$__interval": "15s"}.items():
            queries = [q.replace(name, value) for q in queries]
        queries = [re.sub(r"\$\{?(alias|deployment)(:\w+)?\}?", ".*", q) for q in queries]
        if queries and not any([ask(q) for q in queries]):
            empty.append(panel["title"])
    return empty


def scenario(compose, private):
    wait("the control plane answers", lambda: call("GET", ADMIN + "/tenants", admin_token())[0] == 200, 60)
    wait("the gateway is ready", lambda: call("GET", OPS + "/readyz")[0] == 200)
    wait("Prometheus is ready", lambda: call("GET", PROMETHEUS + "/-/ready")[0] == 200)

    free = {"price": {"input_micro_usd_per_mtok": 1_000_000, "output_micro_usd_per_mtok": 1_000_000}}
    publish(("chat", "fake", "http://127.0.0.1:9090"), routed=("routed", "priority", [free | {"upstream_model": 'fake:{"status":500}'}, free]))
    tenant = "/tenants/" + admin("POST", "/tenants", {"name": "Acme", "allowed_regions": ["eu"], "allowed_retention": ["zero"]})[0]["id"]
    edit(tenant, {"allowed_aliases": ["chat", "routed"]})
    put_limits(tenant, monthly_budget_micro_usd=100_000_000)
    project = tenant + "/projects/" + admin("POST", tenant + "/projects", {"name": "App"})[0]["id"]
    issued, _ = admin("POST", project + "/keys", {"name": "backend", "aliases": ["chat", "routed"]})
    key = issued["token"]
    wait("a new key calls a model", lambda: chat(key, text=CANARY)[0] == 200)

    trace = last_request(compose)["trace_id"]
    steps = {("tollgate-gateway", name) for name in ("chat.completions", "routing", "admission", "provider.call", "settlement")}
    wait("one trace shows the request, up to its entry in the ledger", lambda: spans(trace) >= steps | {("tollgate-control-plane", "ledger.record")}, 60)

    call("GET", f"{ADMIN}/tenants?search={CANARY}", admin_token())  # a query must not reach a trace
    for _ in range(20):
        assert chat(key, text=CANARY)[0] == 200
        assert chat(key, "routed")[0] == 200
        chat(key, text='fake:{"status":400}')
        call("POST", GATEWAY + "/chat/completions", key, {"model": "chat", "stream": True, "messages": [{"role": "user", "content": "hi"}]})
    # The first deployment fails, so its circuit opens after 10 calls, and the other requests go straight to the second.
    first, second = ('tollgate_provider_calls_total{deployment="d_routed_%d"}' % i for i in (0, 1))
    wait("Prometheus has every request with a fallback", lambda: total(second) == 20 and total(first) >= 10)
    assert total('tollgate_provider_calls_total{kind="fallback"}') == total(first), ask("tollgate_provider_calls_total")
    assert total('tollgate_circuit_state{deployment="d_routed_0"}') > 0, "the circuit is closed"
    charged = 41 + total(second) + total(first)  # a refused request, 400, costs nothing
    wait(f"all {charged:.0f} charges are in the ledger", lambda: total("tollgate_usage_recorded_total") == charged)
    assert total('tollgate_cost_micro_usd_total') > 0 and total("tollgate_usage_refused_total") == 0

    def series():
        return get(PROMETHEUS + "/api/v1/series", **{"match[]": '{__name__=~"tollgate_.+"}'})["data"]

    assert code(chat(key, "first-unknown-model"))[1] == "model_not_allowed"
    wait("the unknown model is counted", lambda: total('tollgate_requests_total{alias="none",error_code="model_not_allowed"}') == 1)
    before = len(series())
    for number in range(100):
        chat(key, f"{CANARY}-{number}")
    wait("unknown models are counted together", lambda: total('tollgate_requests_total{alias="none",error_code="model_not_allowed"}') == 101)
    assert len(series()) == before, f"{before} series became {len(series())}"
    print(f"ok   {before} series, and a client could not add one")

    rules = [r for g in get(PROMETHEUS + "/api/v1/rules")["data"]["groups"] for r in g["rules"]]
    assert sum(r["type"] == "alerting" for r in rules) == 11 and all(r["health"] == "ok" for r in rules), rules
    print("ok   Prometheus runs all alert rules")
    print("ok   every query of the dashboard is valid. No data yet in:", ", ".join(dashboard()) or "none")
    wait("Grafana shows the dashboard", lambda: call("GET", GRAFANA + "/api/search?query=Tollgate")[2], 60)

    # Every value that could identify somebody, in everything that was stored.
    def day(offset):
        return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(time.time() + offset))

    traces = json.dumps([get(JAEGER + "/api/v3/traces", **{
        "query.service_name": name, "query.start_time_min": day(-3600), "query.start_time_max": day(60), "query.num_traces": 500,
    }) for name in ("tollgate-gateway", "tollgate-control-plane")])
    labels = json.dumps(get(PROMETHEUS + "/api/v1/series", **{"match[]": '{__name__=~".+"}'}))
    secret = key.rsplit("_", 1)[1]
    private += [secret, hashlib.sha256(secret.encode()).hexdigest(), "eyJ", CANARY, "scripted provider detail", "Username="]
    everything = {"logs": compose("logs", "--no-color", capture=True), "traces": traces, "metrics": labels}
    for place, text in everything.items():
        assert not [value for value in private if value in text], f"something private is in the {place}"
    assert "/admin/v1/tenants/{tenant}" in traces, "the spans of the control plane have no route"
    ids = [tenant.split("/")[2], project.split("/")[4], issued["id"]]
    assert ids[2] in traces and not [i for i in ids if i in labels], "a metric names a tenant, project, or key"
    print("ok   no secret and no prompt is in logs, traces, or metrics, and no metric names a tenant")

    compose("stop", "prometheus", "jaeger")
    slowest = 0.0
    for _ in range(60):  # longer than several exports
        started = time.time()
        assert chat(key)[0] == 200
        slowest = max(slowest, time.time() - started)
        time.sleep(0.25)
    lost = compose("logs", "--no-color", "--since", "20s", "gateway", capture=True).count("telemetry may be lost")
    assert slowest < 2 and lost <= 1, (slowest, lost)
    print(f"ok   without Prometheus and Jaeger requests go on, the slowest took {slowest * 1000:.0f} ms, and the log has {lost} line about it")
    compose("start", "prometheus", "jaeger")
    wait("metrics arrive again", lambda: call("GET", PROMETHEUS + "/-/ready")[0] == 200 and total("tollgate_requests_total") > 200, 60)


if __name__ == "__main__":
    with system("telemetry.yaml") as (compose, private):
        scenario(compose, private)
        print("telemetry test passed")
