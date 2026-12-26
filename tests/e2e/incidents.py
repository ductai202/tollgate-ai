"""Plays one real incident under steady traffic, and records what happened, second by second.

Usage: python tests/e2e/incidents.py provider|redis|control-plane [--keep]. It takes 12 to 30 minutes.
The record goes to docs/incidents/data. The reports next to it are written by hand, from the record.
"""

import collections, concurrent.futures, itertools, json, statistics, subprocess, sys, threading, time

from faults import FILES, PORTS, redis, request, start, take_over
from policy import ROOT, admin, call, system, wait
from telemetry import PROMETHEUS, ask, get


class Record:
    def __init__(self, compose, accounts, rate=10):
        self.compose, self.accounts, self.rate = compose, accounts, rate
        self.began, self.events, self.results, self.stopping = time.time(), [], [], threading.Event()

    def now(self):
        return round(time.time() - self.began, 1)

    def note(self, text):
        self.events.append({"at": self.now(), "what": text})
        print(f"{self.now():7.1f}  {text}", flush=True)

    def traffic(self):
        """Clients that do not wait for each other: the same number of requests each second, whatever happens."""
        def one(turn):
            started = self.now()
            result = request(PORTS[turn % 2], self.accounts.key, "hi", turn % 4 < 2, "routed")
            self.results.append((started, self.now() - started, result))

        with concurrent.futures.ThreadPoolExecutor(900) as pool:
            for turn in itertools.count():
                if self.stopping.wait(max(0, self.began + turn / self.rate - time.time())):
                    return
                pool.submit(one, turn)

    def alerts(self):
        answer = get(PROMETHEUS + "/api/v1/query_range", query='ALERTS{alertstate="firing"}', start=self.began, end=time.time(), step=5)
        return sorted(({"alert": r["metric"]["alertname"], "from": round(r["values"][0][0] - self.began), "to": round(r["values"][-1][0] - self.began)} for r in answer["data"]["result"]), key=lambda a: a["from"])

    def save(self, name, **facts):
        seconds = collections.defaultdict(list)
        for started, took, result in self.results:
            seconds[int(started // 10) * 10].append((took, result))
        rows = [{"from": at, "results": collections.Counter(r for _, r in rows), "median_s": round(statistics.median(t for t, _ in rows), 3), "slowest_s": round(max(t for t, _ in rows), 3)}
                for at, rows in sorted(seconds.items())]
        ledger = self.accounts.ledger()
        body = {"began": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(self.began)), "requests_per_second": self.rate, "events": self.events, "alerts": self.alerts(),
                "requests": collections.Counter(r for _, _, r in self.results), "provider_calls": self.accounts.called(), "ledger": ledger,
                "ledger_by_kind": [{**{k: v for k, v in labels.items() if k in ("kind", "basis", "outcome")}, "count": value} for labels, value in ask("sum by (kind, basis, outcome) (tollgate_usage_recorded_total)")],
                **facts, "ten_seconds": rows}
        path = ROOT / "docs/incidents/data" / f"{name}.json"
        path.parent.mkdir(parents=True, exist_ok=True)
        text = json.dumps(body, indent=1)
        path.write_text(text[:text.index('"ten_seconds"')] + '"ten_seconds": [\n  ' + ",\n  ".join(json.dumps(r) for r in rows) + "\n ]\n}\n", encoding="utf-8")
        print(f"saved {path}", flush=True)
        for alert in body["alerts"]:
            print("  alert", alert)
        print("  requests", dict(body["requests"]), flush=True)


def provider(compose, accounts, record):
    """The first provider accepts connections and never answers, for 8 minutes."""
    time.sleep(120)
    record.note("the first provider stands still: it accepts connections, and never answers")
    compose("pause", "fake-provider", "fake-provider-2")
    time.sleep(480)
    compose("unpause", "fake-provider", "fake-provider-2")
    record.note("the first provider answers again")
    wait("the circuits are closed", lambda: ask("tollgate_circuit_state > 0") == [], 400)
    record.note("all circuits are closed")
    time.sleep(240)
    return {"calls": [{**{k: v for k, v in labels.items() if k in ("deployment", "kind", "outcome")}, "count": value}
                      for labels, value in ask("sum by (deployment, kind, outcome) (tollgate_provider_calls_total)")]}


def redis_failover(compose, accounts, record):
    """The copy of Redis falls 30 seconds behind, and then has to take over."""
    wait("the copy of Redis is complete", lambda: "master_link_status:up" in redis(compose, "INFO", "replication", service="redis-replica"))
    revoked, token = accounts.issue("revoked-in-the-gap")
    wait("another key calls a model", lambda: request(PORTS[0], token, "hi", False) == "ok")
    time.sleep(120)
    redis(compose, "REPLICAOF", "NO", "ONE", service="redis-replica")
    record.note("the copy of Redis stops copying")
    admin("POST", f"{accounts.project}/keys/{revoked}/revoke")
    record.note("a key is revoked")
    time.sleep(30)
    compose("kill", "redis")
    record.note("Redis dies")
    take_over(compose)
    record.note("the copy takes over")
    died = time.time()
    missing = 0
    for _ in range(300):
        try:
            missing = max(missing, accounts.ledger()["cost_micro_usd"] - accounts.counter("redis-replica"))
            if missing and accounts.counter("redis-replica") >= accounts.ledger()["cost_micro_usd"] - 500:
                break
        except (AssertionError, IndexError):
            pass
        time.sleep(0.5)
    record.note(f"the counter is repaired, {time.time() - died:.0f} s after the takeover. It had missed up to {missing} micro-USD")
    answers = {request(port, token, "hi", False) for port in PORTS}
    record.note(f"the key that was revoked in the gap gets {answers}")
    time.sleep(780)
    return {"most_missing_micro_usd": missing}


def control_plane(compose, accounts, record):
    """The control plane and PostgreSQL are away for 20 minutes."""
    time.sleep(120)
    compose("pause", "postgres")
    compose("stop", "control-plane")
    record.note("PostgreSQL stands still, and the control plane is stopped")
    seen, ends = None, time.time() + 1200
    while time.time() < ends:
        policy = call("GET", f"http://127.0.0.1:{PORTS[0] + 1}/policy")[2] or {}
        if policy.get("freshness") != seen:
            seen = policy.get("freshness")
            record.note(f"the first gateway calls its policy {seen}, after {policy.get('age_seconds')} s. {redis(compose, 'XLEN', 'usage-events')[0]} usage events wait")
        time.sleep(1)
    record.note(f"{redis(compose, 'XLEN', 'usage-events')[0]} usage events wait")
    compose("unpause", "postgres")
    # As in the runbook. Compose would refuse: it still calls PostgreSQL unhealthy for some seconds.
    subprocess.run(["docker", "start", "tollgate-full-control-plane-1"], check=True)
    record.note("PostgreSQL and the control plane are back")
    wait("the policy is fresh", lambda: all((call("GET", f"http://127.0.0.1:{p + 1}/policy")[2] or {}).get("freshness") == "fresh" for p in PORTS), 120)
    record.note("the policy of both gateways is fresh")
    wait("no event is old", lambda: int(redis(compose, "XLEN", "usage-events")[0]) < 20, 300)
    record.note("the waiting events are in the ledger")
    time.sleep(360)
    return {}


INCIDENTS = {"provider": provider, "redis": redis_failover, "control-plane": control_plane}

if __name__ == "__main__":
    [name] = [name for name in INCIDENTS if name in sys.argv]
    with system(*FILES) as (compose, _):
        free = {"price": {"input_micro_usd_per_mtok": 1_000_000, "output_micro_usd_per_mtok": 1_000_000}}
        accounts = start(compose, routed=("routed", "priority", [free, free | {"base_url": "http://127.0.0.1:9091"}]))
        record = Record(compose, accounts)
        sender = threading.Thread(target=record.traffic)
        record.note("the traffic starts")
        sender.start()
        try:
            facts = INCIDENTS[name](compose, accounts, record)
        finally:
            record.stopping.set()
            sender.join()
        time.sleep(10)
        record.save(name, **facts)
