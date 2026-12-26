"""Runs the whole system and follows a key from its creation to its revocation.

Usage: python tests/e2e/policy.py [--keep]. Needs only Docker and Python.
"""

import base64, hashlib, hmac, json, os, pathlib, secrets, subprocess, sys, tempfile, time
import concurrent.futures, contextlib, urllib.error, urllib.request

ROOT = pathlib.Path(__file__).resolve().parents[2]
ADMIN, GATEWAY, OPS = "http://127.0.0.1:18090/admin/v1", "http://127.0.0.1:18080/v1", "http://127.0.0.1:18081"
SIGNING_KEY = secrets.token_bytes(64)


def part(data):
    raw = data if isinstance(data, bytes) else json.dumps(data).encode()
    return base64.urlsafe_b64encode(raw).rstrip(b"=")


def admin_token():
    claims = {"iss": "dotnet-user-jwts", "aud": "tollgate-admin", "sub": "platform-admin", "exp": int(time.time()) + 900}
    text = part({"alg": "HS256", "typ": "JWT"}) + b"." + part(claims)
    return (text + b"." + part(hmac.new(SIGNING_KEY, text, hashlib.sha256).digest())).decode()


def call(method, url, token=None, body=None, etag=None, timeout=10):
    headers = {"Content-Type": "application/json"}
    if token:
        headers["Authorization"] = "Bearer " + token
    if etag:
        headers["If-Match"] = etag
    request = urllib.request.Request(url, None if body is None else json.dumps(body).encode(), headers, method=method)
    try:
        with urllib.request.urlopen(request, timeout=timeout) as answer:
            status, headers, raw = answer.status, answer.headers, answer.read()
    except urllib.error.HTTPError as error:
        status, headers, raw = error.code, error.headers, error.read()
    except OSError:
        return 0, {}, None
    try:
        return status, headers, json.loads(raw)
    except ValueError:
        return status, headers, None


def admin(method, path, body=None, etag=None, want=(200, 201)):
    status, headers, answer = call(method, ADMIN + path, admin_token(), body, etag)
    assert status in want, f"{method} {path}: {status} {answer}"
    return answer, headers.get("ETag")


def chat(key, model="chat", text="hi"):
    return call("POST", GATEWAY + "/chat/completions", key, {"model": model, "messages": [{"role": "user", "content": text}]})


def wait(what, check, seconds=30):
    started = time.time()
    while not check():
        assert time.time() - started < seconds, f"timeout: {what}"
        time.sleep(0.25)
    print(f"ok   {what} ({time.time() - started:.1f} s)")


def edit(path, body):
    _, etag = admin("GET", path)
    admin("PATCH", path, body, etag)


def publish(*models, routed=None):
    deployments = [{
        "id": f"d_{name}", "provider": provider, "region": "eu", "base_url": address, "upstream_model": "fake-1", "credential_ref": "none",
        "retention": "zero", "context_tokens": 128000, "capabilities": [], "price": {"input_micro_usd_per_mtok": 1_000_000, "output_micro_usd_per_mtok": 1_000_000},
    } for name, provider, address in models]
    aliases = [{"name": name, "strategy": "static", "default_max_output_tokens": 100, "retry_uncertain": False,
                "deployments": [{"id": f"d_{name}", "priority": 1}]} for name, _, _ in models]
    if routed:  # one alias with several deployments, which are copies of the first one
        name, strategy, copies = routed
        deployments += [deployments[0] | {"id": f"d_{name}_{i}"} | changes for i, changes in enumerate(copies)]
        aliases.append(aliases[0] | {"name": name, "strategy": strategy, "deployments": [{"id": f"d_{name}_{i}", "priority": i + 1} for i in range(len(copies))]})
    _, etag = admin("GET", "/routing/draft")
    admin("PUT", "/routing/draft", {"deployments": deployments, "aliases": aliases}, etag)
    changes, etag = admin("GET", "/routing/draft/changes")
    return admin("POST", "/routing/draft/publish", {"current_version": changes["current_version"]}, etag)[0]["version"]


def code(answer):
    status, _, body = answer
    return status, ((body or {}).get("error") or {}).get("code")


def put_limits(owner, **values):
    _, etag = admin("GET", owner + "/limits")
    admin("PUT", owner + "/limits", dict.fromkeys(("rpm", "burst", "tpm", "concurrency", "monthly_budget_micro_usd")) | values, etag)


def uncertain(tenant, outcome):
    """Attempts that are charged with their estimate, because nobody knows what they really cost."""
    return [entry for entry in admin("GET", tenant + "/usage/uncertain")[0]["items"] if entry["outcome"] == outcome]


def spending(compose, tenant, project, key):
    """One micro-USD is one token here. Every call to the provider must be in the ledger, once."""
    issued, _ = admin("POST", project + "/keys", {"name": "spender", "aliases": ["chat"]})
    budget = 600  # one request reserves about 150
    put_limits(f"{project}/keys/{issued['id']}", monthly_budget_micro_usd=budget)
    wait("a key with a small budget calls a model", lambda: chat(issued["token"])[0] == 200)
    with concurrent.futures.ThreadPoolExecutor(8) as pool:
        answers = [code(a) for a in pool.map(lambda _: chat(issued["token"]), range(200))]
    assert set(answers) <= {(200, None), (429, "budget_exceeded")} and answers[-1][0] == 429, set(answers)

    def called():
        return compose("logs", "--no-color", "fake-provider", capture=True).count("provider call")

    def report(group):
        return admin("GET", f"{tenant}/usage?group_by={group}")[0]

    wait("every call to the provider is in the ledger", lambda: report("api_key")["total"]["attempts"] == called())
    [spent] = [g["cost_micro_usd"] for g in report("api_key")["groups"] if g["key"] == issued["id"]]
    assert 0 < spent <= budget, spent
    print(f"ok   a key spent {spent} of {budget}, with {answers.count((200, None)) + 1} requests, and was then refused")

    compose("stop", "control-plane")
    before = called()
    for _ in range(3):
        assert chat(key)[0] == 200
    compose("start", "control-plane")
    wait("the control plane answers", lambda: call("GET", ADMIN + "/tenants", admin_token())[0] == 200, 60)
    assert called() == before + 3
    wait("events waited for the control plane", lambda: report("day")["total"]["attempts"] == called())
    for group in ("day", "project", "api_key", "alias", "deployment"):
        answer = report(group)
        assert sum(g["cost_micro_usd"] for g in answer["groups"]) == answer["total"]["cost_micro_usd"] > 0, answer
    print("ok   every report has the same sum")
    return issued["token"]


def failures(compose, tenant, project, key, poor):
    """Kills or stops one part at a time. `poor` is a key that has used up its budget."""
    def redis(*command):
        script = 'REDISCLI_AUTH="$(cat /run/secrets/redis-password)" exec redis-cli "$@"'
        return compose("exec", "-T", "redis", "sh", "-c", script, "sh", *command, capture=True).split()

    def total():
        return admin("GET", tenant + "/usage")[0]["total"]

    wait("no event waits", lambda: redis("XLEN", "usage-events") == ["0"])
    before = total()["attempts"]
    compose("pause", "postgres")
    try:
        for _ in range(3):
            assert chat(key)[0] == 200
        assert redis("XLEN", "usage-events") == ["3"]
        started = time.time()
        status, _, answer = call("POST", ADMIN + "/tenants", admin_token(), {"name": "Too early", "allowed_regions": ["eu"], "allowed_retention": ["zero"]}, timeout=90)
        assert status == 503, (status, answer)
        print(f"ok   a change is refused while PostgreSQL stands still, after {time.time() - started:.0f} s")
    finally:
        compose("unpause", "postgres")
    wait("events waited for PostgreSQL", lambda: total()["attempts"] == before + 3)

    with concurrent.futures.ThreadPoolExecutor(1) as pool:
        lost = pool.submit(chat, key, text='fake:{"text":"late","first_delay_ms":9000}')
        wait("a slow request is running", lambda: redis("ZCARD", "reservations:expiry") == ["1"])
        compose("kill", "gateway")
        assert lost.result()[0] == 0
    [name] = redis("ZRANGE", "reservations:expiry", "0", "-1")
    redis("ZADD", "reservations:expiry", "XX", "1", name)  # instead of waiting for 11 minutes
    compose("up", "--detach", "--force-recreate", "--no-deps", "gateway", "fake-provider")
    wait("another gateway charges the lost request", lambda: len(uncertain(tenant, "gateway_lost")) == 1, 60)
    [entry] = uncertain(tenant, "gateway_lost")
    assert entry["cost_micro_usd"] > 100, entry
    correction = {"request_id": entry["request_id"], "attempt_no": 1, "cost_micro_usd": 1, "reason": "Checked the invoice"}
    admin("POST", tenant + "/usage/corrections", correction, want=(409,))  # the gateway could still come back
    print("ok   a lost request cannot be corrected on the first day")

    another, _ = admin("POST", project + "/keys", {"name": "revoked-before-the-loss", "aliases": ["chat"]})
    wait("another key calls a model", lambda: chat(another["token"])[0] == 200)
    admin("POST", f"{project}/keys/{another['id']}/revoke")
    wait("it is revoked", lambda: chat(another["token"])[0] == 401)
    spent = total()["cost_micro_usd"]
    compose("stop", "redis")
    wait("without Redis nobody is admitted", lambda: code(chat(key)) == (503, "admission_unavailable"))
    compose("stop", "control-plane")  # so that nobody can rebuild the counters yet
    compose("start", "redis")
    wait("Redis is back, and empty", lambda: redis("DBSIZE") == ["0"])
    for _ in range(20):
        assert code(chat(key)) == (503, "admission_unavailable")
        time.sleep(0.1)
    print("ok   nobody is admitted before the counters are rebuilt")
    compose("start", "control-plane")
    answers = []

    def back():
        assert chat(another["token"])[0] in (0, 401, 503)
        answers.append(code(chat(poor)))
        return chat(key)[0] == 200

    wait("requests pass again", back)
    assert set(answers) <= {(503, "admission_unavailable"), (429, "budget_exceeded")}, set(answers)
    assert code(chat(poor)) == (429, "budget_exceeded") and chat(another["token"])[0] == 401
    tenant_id = tenant.rsplit("/", 1)[1]
    month = time.strftime("%Y%m", time.gmtime())
    wait("the counter is the sum of the ledger", lambda: redis("HGET", f"budget:tenant:{tenant_id}:{month}", "spent") == [str(total()["cost_micro_usd"])])
    assert total()["cost_micro_usd"] > spent
    print("ok   a budget that was used up is still used up after Redis lost everything")


def routing(compose, fake, tenant, project, issued, key):
    def cost(price):
        return {"price": {"input_micro_usd_per_mtok": price, "output_micro_usd_per_mtok": price}}

    publish(fake, routed=("routed", "cost", [cost(2_000_000), cost(1_000_000), cost(0) | {"region": "us"}]))
    edit(tenant, {"allowed_aliases": ["chat", "routed"]})
    [listed] = admin("GET", project + "/keys")[0]["items"]
    admin("PATCH", f"{project}/keys/{issued['id']}", {"aliases": ["chat", "routed"]}, listed["etag"])
    wait("an alias with three deployments answers", lambda: chat(key, "routed")[0] == 200)

    def completed():
        lines = [json.loads(line[line.index("{"):]) for line in compose("logs", "--no-color", "gateway", capture=True).splitlines() if '"alias":"routed"' in line]
        return [line for line in lines if line["outcome"] == "completed"]

    chosen = completed()
    assert chosen and all(line["deployment"] == "d_routed_1" for line in chosen), chosen
    assert chosen[0]["route"][-1] == {"deployment": "d_routed_2", "refused": "region"}, chosen[0]
    print("ok   the cheapest deployment that the tenant allows was used")

    version = publish(fake, routed=("routed", "cost", [cost(2_000_000), cost(1_000_000) | {"upstream_model": 'fake:{"status":500}'}]))
    wait("the gateway has the new routing", lambda: policy().get("version", 0) >= version)
    status, _, body = chat(key, "routed")
    assert status == 200, body
    tried = [(a["deployment"], a["provider_status"]) for a in completed()[-1]["attempts"]]
    assert tried == [("d_routed_1", 500), ("d_routed_0", 200)], tried
    wait("the failed call is charged too, because a 5xx may have been billed", lambda: [e["cost_micro_usd"] > 0 for e in uncertain(tenant, "provider_error")] == [True])
    print("ok   when a deployment failed, the next one answered")


def circuit(compose, fake, key):
    """The first deployment refuses the credential, so nothing but the first call goes there."""
    price = {"price": {"input_micro_usd_per_mtok": 0, "output_micro_usd_per_mtok": 0}}
    version = publish(fake, routed=("routed", "priority", [price | {"upstream_model": 'fake:{"status":401}'}, price]))
    wait("the gateway has a deployment that refuses it", lambda: policy().get("version", 0) >= version)
    for _ in range(20):
        status, _, body = chat(key, "routed")
        assert status == 200, body
    lines = [json.loads(line[line.index("{"):]) for line in compose("logs", "--no-color", "gateway", capture=True).splitlines() if '"d_routed_0"' in line]
    last = [line for line in lines if line.get("alias") == "routed"][-20:]
    assert [len(line["attempts"]) for line in last] == [2] + [1] * 19, last
    assert last[-1]["route"][-1] == {"deployment": "d_routed_0", "refused": "circuit"}, last[-1]
    assert [line["account_refused"] for line in lines if line["msg"] == "circuit opened"] == [True]
    print("ok   a deployment that refused the credential was called once in 20 requests")


def limits(project, issued, key):
    def put(**values):
        put_limits(f"{project}/keys/{issued['id']}", **values)

    put(rpm=1, burst=3)
    wait("a request limit applies", lambda: code(chat(key)) == (429, "rate_limited"))
    put(tpm=1)
    wait("a token limit applies", lambda: code(chat(key)) == (429, "token_rate_limited"))
    assert chat(key)[1]["x-should-retry"] == "false"
    put(concurrency=0)
    wait("a concurrency limit applies", lambda: code(chat(key)) == (429, "concurrency_limited"))
    put()
    wait("without limits requests pass", lambda: chat(key)[0] == 200)


def policy():
    return call("GET", OPS + "/policy")[2] or {}


def scenario(compose, private):
    wait("the control plane answers", lambda: call("GET", ADMIN + "/tenants", admin_token())[0] == 200, 60)
    wait("the gateway is ready", lambda: call("GET", OPS + "/readyz")[0] == 200)

    # The test server of ASP.NET Core does not apply these limits. Kestrel does.
    for path, size, want in (("/routing/draft", 1_100_000, 413), ("/routing/draft", 900_000, 400), ("/tenants", 70_000, 413)):
        body = {"name": "x" * size}
        assert call("PUT" if "draft" in path else "POST", ADMIN + path, admin_token(), body)[0] == want, (path, size)
    print("ok   requests that are too large are refused")

    fake = ("chat", "fake", "http://127.0.0.1:9090")
    first = publish(fake)
    tenant = "/tenants/" + admin("POST", "/tenants", {"name": "Acme", "allowed_regions": ["eu"], "allowed_retention": ["zero"]})[0]["id"]
    edit(tenant, {"allowed_aliases": ["chat"]})
    project = tenant + "/projects/" + admin("POST", tenant + "/projects", {"name": "App"})[0]["id"]
    issued, _ = admin("POST", project + "/keys", {"name": "backend", "aliases": ["chat"]})
    key = issued["token"]
    wait("a tenant without a budget is blocked", lambda: code(chat(key)) == (429, "budget_exceeded"))
    put_limits(tenant, monthly_budget_micro_usd=1_000_000)
    wait("a new key calls a model", lambda: chat(key)[0] == 200)

    second = publish(fake, ("elsewhere", "openai", "https://not-allowed.example"))
    edit(tenant, {"allowed_aliases": ["chat", "elsewhere"]})
    [listed] = admin("GET", project + "/keys")[0]["items"]
    admin("PATCH", f"{project}/keys/{issued['id']}", {"aliases": ["chat", "elsewhere"]}, listed["etag"])
    wait("a model on a host that is not allowed is switched off", lambda: chat(key, "elsewhere")[0] == 503)
    assert chat(key)[0] == 200 and [u["deployment"] for u in policy()["unusable"]] == ["d_elsewhere"], policy()

    third = admin("POST", f"/routing/versions/{first}/rollback", {"current_version": second})[0]["version"]
    wait("a rollback removes the model", lambda: chat(key, "elsewhere")[0] == 403)
    assert third > second and policy()["unusable"] == []

    routing(compose, fake, tenant, project, issued, key)

    compose("stop", "control-plane")
    wait("without the control plane, policy becomes stale", lambda: policy().get("freshness") == "stale", 60)
    assert chat(key)[0] == 200 and call("GET", OPS + "/readyz")[0] == 200 and policy()["problem"]
    compose("start", "control-plane")
    wait("policy is fresh again", lambda: policy().get("freshness") == "fresh")

    limits(project, issued, key)
    poor = spending(compose, tenant, project, key)
    failures(compose, tenant, project, key, poor)
    circuit(compose, fake, key)
    for number in range(3):  # polling alone could be lucky once, but not three times
        another, _ = admin("POST", project + "/keys", {"name": f"short-{number}", "aliases": ["chat"]})
        wait("another key calls a model", lambda: chat(another["token"])[0] == 200)
        admin("POST", f"{project}/keys/{another['id']}/revoke")
        wait("a revoked key stops within 2 s", lambda: chat(another["token"])[0] == 401, 2)

    edit(tenant, {"status": "disabled"})
    wait("a disabled tenant stops within 2 s", lambda: chat(key)[0] == 401, 2)
    edit(tenant, {"status": "active"})
    wait("an enabled tenant works again", lambda: chat(key)[0] == 200)

    admin("POST", f"{project}/keys/{issued['id']}/revoke")
    wait("the first key stops within 2 s", lambda: chat(key)[0] == 401, 2)

    logs = compose("logs", "--no-color", capture=True)
    secret = key.rsplit("_", 1)[1]
    private += [secret, hashlib.sha256(secret.encode()).hexdigest(), "eyJ"]  # every signed token starts with eyJ
    assert not any(value in logs for value in private), "a secret is in a log"


@contextlib.contextmanager
def system(*more_files):
    """Starts everything, and gives a function for Docker Compose and the values that must stay secret."""
    keep = "--keep" in sys.argv  # the running containers still read these files
    with tempfile.TemporaryDirectory(prefix="tollgate-", delete=not keep) as folder:
        token = pathlib.Path(folder) / "gateway-token"
        token.write_text(secrets.token_hex(32))
        password = pathlib.Path(folder) / "redis-password"
        password.write_text(secrets.token_hex(32))
        for file in (token, password):
            file.chmod(0o644)  # the container's user must read it
        env = dict(os.environ, TOLLGATE_OWNER_PASSWORD=secrets.token_hex(16), TOLLGATE_APP_PASSWORD=secrets.token_hex(16),
                   TOLLGATE_SIGNING_KEY=base64.b64encode(SIGNING_KEY).decode(), TOLLGATE_TOKEN_FILE=str(token),
                   TOLLGATE_REDIS_PASSWORD_FILE=str(password), TOLLGATE_REDIS_PASSWORD=password.read_text())
        files = [part for name in ("full.yaml", *more_files) for part in ("-f", str(ROOT / "deploy/compose" / name))]

        def compose(*arguments, capture=False, **settings):
            env.update(settings)  # they stay for the next calls
            command = ["docker", "compose", *files, *arguments]
            return subprocess.run(command, env=env, check=True, text=True, encoding="utf-8", stdout=subprocess.PIPE if capture else None).stdout

        try:
            compose("up", "--build", "--detach", "--quiet-pull")
            yield compose, [token.read_text(), password.read_text(), env["TOLLGATE_OWNER_PASSWORD"], env["TOLLGATE_APP_PASSWORD"], env["TOLLGATE_SIGNING_KEY"]]
        except BaseException:
            compose("logs", "--no-color", "--tail", "40")
            raise
        finally:
            if not keep:
                compose("down", "--volumes", "--timeout", "5")


if __name__ == "__main__":
    with system() as (compose, private):
        scenario(compose, private)
        print("policy test passed")
