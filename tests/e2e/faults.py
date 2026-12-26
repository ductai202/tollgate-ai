"""Breaks the whole system in three ways while requests are running, and checks what is left.

Usage: python tests/e2e/faults.py [rolling] [slow] [failover] [--keep]. Without a name, all three run.
Needs only Docker and Python. What each scenario must show is in docs/architecture/failure-tests.md.
"""

import collections, http.client, itertools, json, subprocess, sys, threading, time

from policy import ADMIN, admin, admin_token, call, edit, publish, put_limits, system, wait
from telemetry import ask, total

FILES = ("telemetry.yaml", "faults.yaml")
PORTS = (18080, 18082)  # of the two gateways


def redis(compose, *command, service="redis"):
    script = 'REDISCLI_AUTH="$(cat /run/secrets/redis-password)" exec redis-cli "$@"'
    return compose("exec", "-T", service, "sh", "-c", script, "sh", *command, capture=True).split()


def request(port, key, text, stream, model="chat"):
    """Sends one request, and tells how it ended: "ok", an error code, "refused" if no gateway took it,
    "gave_up" after 60 seconds, or "cut".

    "cut" is the one that must never happen: an answer that began and then just stopped.
    """
    connection = http.client.HTTPConnection("127.0.0.1", port, timeout=60)
    status = 0
    try:
        connection.request("POST", "/v1/chat/completions", json.dumps({"model": model, "stream": stream, "messages": [{"role": "user", "content": text}]}),
                           {"Content-Type": "application/json", "Authorization": "Bearer " + key})
        answer = connection.getresponse()
        status = answer.status
        body = answer.read().decode()
    except TimeoutError:
        return "gave_up"
    except (OSError, http.client.HTTPException):
        return "cut" if status else "refused"
    finally:
        connection.close()
    if not stream or status != 200:
        return "ok" if status == 200 else json.loads(body)["error"]["code"]
    events = [line[6:] for line in body.splitlines() if line.startswith("data: ")]
    if events and events[-1] == "[DONE]":
        return "ok"
    last = json.loads(events[-1]) if events else {}
    return last["error"]["code"] if "error" in last else "cut"


class Traffic:
    """Clients that send one request after the other. Like behind a load balancer, one that no gateway took goes to the next."""

    def __init__(self, key, ports=PORTS, clients=4, text="hi", stream=False, pause=0.05, model="chat"):
        self.results, self.stopping = [], threading.Event()  # (start, seconds, port, result)
        self.away = set()  # ports that the load balancer does not use now
        self.sent = (key, text, stream, model)
        turns = itertools.count()

        def client():
            while not self.stopping.wait(pause):
                turn = next(turns)
                for port in [p for p in (ports[turn % len(ports)], ports[(turn + 1) % len(ports)]) if p not in self.away]:
                    started = time.time()
                    result = request(port, *self.sent)
                    self.results.append((started, time.time() - started, port, result))
                    if result != "refused":
                        break

        self.threads = [threading.Thread(target=client, daemon=True) for _ in range(clients)]

    def __enter__(self):
        for thread in self.threads:
            thread.start()
        return self

    def __exit__(self, *_):
        self.stopping.set()
        for thread in self.threads:
            thread.join()

    def count(self, since=0.0):
        return collections.Counter(result for started, _, _, result in self.results if started >= since)


class Accounts:
    """One tenant, one key, and what the providers and the ledger know about it."""

    def __init__(self, compose, aliases):
        self.compose, self.aliases = compose, aliases
        self.tenant = "/tenants/" + admin("POST", "/tenants", {"name": "Acme", "allowed_regions": ["eu"], "allowed_retention": ["zero"]})[0]["id"]
        edit(self.tenant, {"allowed_aliases": aliases})
        put_limits(self.tenant, monthly_budget_micro_usd=1_000_000_000)
        self.project = self.tenant + "/projects/" + admin("POST", self.tenant + "/projects", {"name": "App"})[0]["id"]
        self.key = self.issue()[1]
        for port in PORTS:
            wait(f"the gateway at {port} knows the key", lambda: request(port, self.key, "hi", False) == "ok")

    def issue(self, name="backend"):
        issued, _ = admin("POST", self.project + "/keys", {"name": name, "aliases": self.aliases})
        return issued["id"], issued["token"]

    def called(self):
        return self.compose("logs", "--no-color", "fake-provider", "fake-provider-2", "backup-provider", "backup-provider-2", capture=True).count("provider call")

    def ledger(self):
        return admin("GET", self.tenant + "/usage")[0]["total"]

    def counter(self, service="redis"):
        month = time.strftime("%Y%m", time.gmtime())
        return int(redis(self.compose, "HGET", f"budget:tenant:{self.tenant.rsplit('/', 1)[1]}:{month}", "spent", service=service)[0])

    def settled(self, service="redis"):
        """Nothing is open and nothing waits: every call of a provider is in the ledger, once, and Redis agrees."""
        wait("no reservation is left", lambda: redis(self.compose, "ZCARD", "reservations:expiry", service=service) == ["0"], 90)
        wait("every call of a provider is in the ledger, once", lambda: self.ledger()["attempts"] == self.called())
        wait("the counter in Redis is the sum of the ledger", lambda: self.counter(service) == self.ledger()["cost_micro_usd"], 90)


def start(compose, routed=None):
    wait("the control plane answers", lambda: call("GET", ADMIN + "/tenants", admin_token())[0] == 200, 60)
    for port in PORTS:
        wait(f"the gateway at {port} is ready", lambda: call("GET", f"http://127.0.0.1:{port + 1}/readyz")[0] == 200)
    publish(("chat", "fake", "http://127.0.0.1:9090"), routed=routed)
    return Accounts(compose, ["chat"] + ([routed[0]] if routed else []))


def rolling(compose, accounts):
    """FS-21: each gateway is replaced while streams are running. No stream may end silently."""
    text = "x" * 60
    streams = 'fake:{"text":"%s","chunk_runes":1,"chunk_delay_ms":50}' % text  # 3 seconds
    endless = 'fake:{"text":"%s","chunk_runes":1,"chunk_delay_ms":1000}' % text  # longer than a gateway waits
    longest = []
    with Traffic(accounts.key, clients=8, text=streams, stream=True) as traffic:
        for service, provider, port in (("gateway", "fake-provider", PORTS[0]), ("gateway-2", "fake-provider-2", PORTS[1])):
            slow = threading.Thread(target=lambda: longest.append(request(port, accounts.key, endless, True)))
            slow.start()
            time.sleep(3)
            compose("stop", service)
            slow.join()
            traffic.away.add(port)
            compose("start", service)
            compose("restart", provider)  # it lives in the network of its gateway
            wait(f"{service} is back", lambda: call("GET", f"http://127.0.0.1:{port + 1}/readyz")[0] == 200)
            wait(f"{service} answers again", lambda: request(port, accounts.key, "hi", False) == "ok")
            traffic.away.clear()
    seen = traffic.count()
    print(f"     streams: {dict(seen)}, longest: {longest}")
    assert seen["cut"] == 0 and "cut" not in longest, "a stream ended without a word"
    assert set(seen) <= {"ok", "refused"}, seen
    assert longest == ["stream_interrupted"] * 2, longest
    accounts.settled()


def slow(compose, accounts):
    """Redis stands still for short moments. A pause shorter than the patience of the gateway only costs time."""
    with Traffic(accounts.key) as traffic:
        for _ in range(5):
            redis(compose, "CLIENT", "PAUSE", "400", "ALL")
            time.sleep(1.5)
        assert set(traffic.count()) == {"ok"}, traffic.count()
        print(f"ok   five pauses of 0.4 s: {traffic.count()['ok']} requests, no error, the slowest took {max(r[1] for r in traffic.results):.1f} s")
        running = []  # a stream that was admitted before, and ends while Redis is silent
        stream = threading.Thread(target=lambda: running.append(request(PORTS[0], accounts.key, 'fake:{"text":"%s","chunk_runes":1,"chunk_delay_ms":100}' % ("x" * 20), True)))
        stream.start()
        time.sleep(0.5)
        begin = time.time()
        redis(compose, "CLIENT", "PAUSE", "4000", "ALL")
        assert stream.is_alive(), "the stream ended before Redis was silent"
        stream.join()
        assert running == ["ok"] and time.time() - begin < 3.5, (running, time.time() - begin)
        time.sleep(6 - (time.time() - begin))
    after = traffic.count(begin)
    longest = max(r[1] for r in traffic.results)
    print(f"     a pause of 4 s: {dict(after)}, the slowest took {longest:.1f} s")
    assert set(after) == {"ok", "admission_unavailable"}, after
    assert longest < 3, "a request hung"
    assert request(PORTS[0], accounts.key, "hi", False) == "ok"
    accounts.settled()


def docker(*arguments):
    subprocess.run(["docker", *arguments], check=True, capture_output=True)


def take_over(compose):
    """The copy of Redis gets the name of the first one, as a failover would do it."""
    docker("network", "disconnect", "tollgate-full_default", "tollgate-full-redis-replica-1")
    docker("network", "connect", "--alias", "redis", "--alias", "redis-replica", "tollgate-full_default", "tollgate-full-redis-replica-1")


def failover(compose, accounts, copying_ends=5):
    """FS-16: the first Redis dies, and its copy, which is some seconds behind, takes over."""
    wait("the copy of Redis is complete", lambda: "master_link_status:up" in redis(compose, "INFO", "replication", service="redis-replica"))
    revoked, token = accounts.issue("revoked-in-the-gap")
    wait("another key calls a model", lambda: request(PORTS[0], token, "hi", False) == "ok")
    with Traffic(accounts.key) as traffic:
        time.sleep(2)
        redis(compose, "REPLICAOF", "NO", "ONE", service="redis-replica")  # from now on it misses everything
        behind = time.time()
        admin("POST", f"{accounts.project}/keys/{revoked}/revoke")
        time.sleep(copying_ends)
        assert request(PORTS[0], token, "hi", False) == "invalid_api_key"
        compose("kill", "redis")
        died = time.time()
        take_over(compose)
        missing = accounts.ledger()["cost_micro_usd"] - accounts.counter("redis-replica")  # before the repair
        wait("requests pass again", lambda: request(PORTS[0], accounts.key, "hi", False) == "ok")
        back = time.time()
        for port in PORTS:  # its marker is gone, but the snapshot knows it too
            assert request(port, token, "hi", False) == "invalid_api_key", "a revoked key works again"
        time.sleep(3)
    assert set(traffic.count()) <= {"ok", "admission_unavailable"}, traffic.count()
    assert missing > 0, "nothing was lost, so this proves nothing"
    print(f"     the copy missed {died - behind:.1f} s, requests failed for {back - died:.1f} s, and the counter missed {missing} micro-USD: {dict(traffic.count())}")
    wait("no reservation is left", lambda: redis(compose, "ZCARD", "reservations:expiry", service="redis-replica") == ["0"], 90)
    wait("the counter is repaired from the ledger", lambda: accounts.counter("redis-replica") == accounts.ledger()["cost_micro_usd"], 100)
    wait("an alert tells about it", lambda: ask('ALERTS{alertname="BudgetCountersRepaired",alertstate="firing"}') != [], 120)
    called, recorded = accounts.called(), accounts.ledger()["attempts"]
    last_second = sum(died - 1 <= started + took <= died for started, took, _, _ in traffic.results)
    print(f"     {called - recorded} of {called} charges are lost, with {last_second} requests in the last second before the failure")
    # Only events that the recorder had not read yet can be lost. It reads twice a second.
    assert 0 <= called - recorded <= last_second + 4, "more is lost than what was not recorded yet"
    assert total("tollgate_usage_refused_total") == 0


SCENARIOS = {"rolling": rolling, "slow": slow, "failover": failover}  # failover is the last one, because the first Redis stays dead

if __name__ == "__main__":
    names = [name for name in SCENARIOS if name in sys.argv] or list(SCENARIOS)
    with system(*FILES) as (compose, _):
        accounts = start(compose)
        for name in names:
            print(f"---- {name}")
            SCENARIOS[name](compose, accounts)
        print("fault test passed")
