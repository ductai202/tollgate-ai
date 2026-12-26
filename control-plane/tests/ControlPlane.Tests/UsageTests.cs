using System.Text.Json.Nodes;
using Microsoft.Extensions.Logging;
using Npgsql;
using StackExchange.Redis;
using Tollgate.ControlPlane.Usage;
using static Tollgate.ControlPlane.Tests.Waiting;

namespace Tollgate.ControlPlane.Tests;

/// <summary>From the usage events in Redis to the ledger (INV-05). A PostgreSQL and a Redis database of its own.</summary>
public sealed class UsageTests(PostgresServer server, RoutingDatabase database) : IClassFixture<RoutingDatabase>, IAsyncLifetime
{
    private const string Stream = "usage-events";
    private ConnectionMultiplexer redis = null!;

    private string RedisConnection => server.RedisConnection + ",defaultDatabase=1";

    public async ValueTask InitializeAsync()
    {
        redis = await ConnectionMultiplexer.ConnectAsync(RedisConnection + ",allowAdmin=true");
        await redis.GetDatabase().ExecuteAsync("FLUSHDB"); // also the counters, which these tests do not keep
        await redis.GetDatabase().StringSetAsync("hydrated", 1); // so this is not a loss of data, which BudgetCounterTests are about
    }

    public ValueTask DisposeAsync() => redis.DisposeAsync();

    private sealed class Recorder(string database, string? redis) : RunningWorker<UsageRecorder>(database, redis, (settings, log) => new(settings, log, new()));

    private Recorder Start() => new(database.AppConnection, RedisConnection);

    private static JsonObject Example() => JsonNode.Parse(File.ReadAllText(Repository.PathTo("contracts/usage/examples/settled.json")))!.AsObject();

    /// <summary>The example of the contract, with other values. <c>null</c> removes a field.</summary>
    private static JsonObject Event(string request, Action<JsonObject>? attempt = null, Action<JsonObject>? result = null, Action<JsonObject>? fields = null)
    {
        var json = Example();
        foreach (var (field, change) in new[] { ("attempt", a => { a["request_id"] = request; attempt?.Invoke(a); }), ("result", result) })
        {
            var inner = JsonNode.Parse((string)json[field]!)!.AsObject();
            change?.Invoke(inner);
            json[field] = inner.ToJsonString();
        }
        fields?.Invoke(json);
        return json;
    }

    private static JsonObject Uncertain(string request) => Event(request, result: r =>
    {
        (r["kind"], r["basis"], r["outcome"], r["input_tokens"], r["output_tokens"]) = ("uncertain_hold", "estimated", "deadline", 40, 1024);
    }, fields: f => f["cost_micro_usd"] = "9876");

    /// <summary>The gateway of a swept attempt came back. The estimate was 40 and 1024 tokens.</summary>
    private static JsonObject Adjusting(string request, string difference) => Event(request, fields: f => (f["cost_micro_usd"], f["adjusts"]) = (difference, "1"));

    private async Task<string> Add(params NameValueEntry[] fields) => (await redis.GetDatabase().StreamAddAsync(Stream, fields)).ToString();

    private Task<string> Add(JsonObject usage) => Add([.. usage.Select(p => new NameValueEntry(p.Key, (string)p.Value!))]);

    private Task Drained() => Until(async () => await redis.GetDatabase().StreamLengthAsync(Stream) == 0, "an empty stream");

    private Task<List<string>> Read(string sql) => Sql.ReadAsync(database.AdminConnection, sql);

    private Task<List<string>> Charges(string request) =>
        Read($"SELECT attempt_no || ' ' || kind || ' ' || cost_micro_usd FROM usage_entries WHERE request_id = '{request}' ORDER BY id");

    private static string Request() => "req_" + Guid.NewGuid().ToString("N");

    [Fact]
    public async Task The_example_of_the_contract_is_stored_field_by_field()
    {
        await Add(Example());
        await using var recorder = Start();
        await Drained();
        var row = JsonNode.Parse(Assert.Single(await Read("SELECT row_to_json(u)::text FROM usage_entries u WHERE request_id = 'req_example'")))!.AsObject();
        var recorded = DateTimeOffset.Parse((string)row["recorded_at"]!, null);
        Assert.InRange(recorded, DateTimeOffset.UtcNow.AddMinutes(-5), DateTimeOffset.UtcNow.AddMinutes(5));
        Assert.Equal(DateTimeOffset.FromUnixTimeMilliseconds(1_798_243_200_000), DateTimeOffset.Parse((string)row["occurred_at"]!, null));
        foreach (var generated in new[] { "id", "recorded_at", "occurred_at" })
        {
            row.Remove(generated);
        }
        var expected = JsonNode.Parse("""
            {
              "tenant_id": "t_dev", "project_id": "p_dev", "api_key_id": "k_dev", "request_id": "req_example", "attempt_no": 1,
              "kind": "settlement", "sequence": 0, "basis": "provider_reported", "outcome": "completed", "alias": "chat-default",
              "deployment_id": "d_fake", "price_version": 3, "policy_version": 7, "estimated_input_tokens": 40, "estimated_output_tokens": 1024,
              "input_tokens": 25, "output_tokens": 110, "cost_micro_usd": 1250, "month": "202612"
            }
            """);
        Assert.True(JsonNode.DeepEquals(expected, row), row.ToJsonString());
        Assert.Equal(0, recorder.Problems);
    }

    [Fact]
    public async Task The_control_plane_runs_the_recorder()
    {
        var request = Request();
        await Add(Event(request));
        await using var api = new ControlPlaneApi(database.AppConnection, redis: RedisConnection);
        using var http = api.CreateClient(); // starts it
        await Drained();
        Assert.Single(await Charges(request));
    }

    [Fact]
    public async Task Every_attempt_is_charged_once_however_often_and_in_whatever_order_events_arrive()
    {
        string first = Request(), second = Request();
        JsonObject[] events = [Event(first), Event(first, a => a["attempt_no"] = 2), Event(second)];
        await using var recorder = Start();
        for (var round = 0; round < 3; round++)
        {
            // Three times in one batch, and again in later batches, the other way round.
            foreach (var usage in events.Concat(events).Concat(events))
            {
                await Add(usage);
            }
            await Drained();
            Array.Reverse(events);
        }
        Assert.Equal(["1 settlement 1250", "2 settlement 1250"], (await Charges(first)).Order());
        Assert.Equal(["1 settlement 1250"], await Charges(second));
        Assert.Equal(0, recorder.Problems); // the same event again is normal
    }

    [Theory]
    [InlineData(true)]
    [InlineData(false)]
    public async Task Of_two_different_charges_for_one_attempt_the_first_stays(bool sameBatch)
    {
        string settled = Request(), held = Request(), other = Request();
        var recorder = sameBatch ? null : Start();
        foreach (var pair in new[] { new[] { Event(settled), Uncertain(held), Event(other) },
            [Uncertain(settled), Event(held), Event(other, fields: f => f["cost_micro_usd"] = "987654")] })
        {
            foreach (var usage in pair)
            {
                await Add(usage);
            }
            await (sameBatch ? Task.CompletedTask : Drained());
        }
        await using var running = recorder ??= Start();
        await Drained();
        Assert.Equal(["1 settlement 1250"], await Charges(settled));
        Assert.Equal(["1 uncertain_hold 9876"], await Charges(held));
        Assert.Equal(["1 settlement 1250"], await Charges(other));
        await Until(() => Task.FromResult(recorder.Problems == 3), "three errors");
        foreach (var request in new[] { settled, held, other })
        {
            Assert.Single(await Read($"SELECT reason FROM usage_rejects WHERE fields::text LIKE '%{request}%'")); // its amount is not lost
            var text = Assert.Single(recorder.Logs, l => l.Level == LogLevel.Error && l.Text.Contains(request, StringComparison.Ordinal)).Text;
            foreach (var canary in new[] { "1250", "9876", "987654", "chat-default" })
            {
                Assert.DoesNotContain(canary, text.Replace(request, "", StringComparison.Ordinal), StringComparison.Ordinal);
            }
        }
    }

    [Theory]
    [InlineData(false, "-8626")]
    [InlineData(true, "-8626")]
    [InlineData(false, "0")]
    [InlineData(true, "24")]
    public async Task The_difference_of_a_lost_attempt_counts_once_before_or_after_its_charge(bool first, string difference)
    {
        var request = Request();
        var held = Event(request, result: r =>
            (r["kind"], r["basis"], r["outcome"], r["input_tokens"], r["output_tokens"]) = ("uncertain_hold", "estimated", "gateway_lost", 40, 1024),
            fields: f => f["cost_micro_usd"] = "9876");
        JsonObject[] events = first ? [Adjusting(request, difference), held] : [held, Adjusting(request, difference)];
        await using var recorder = Start();
        for (var round = 0; round < 2; round++)
        {
            foreach (var usage in events)
            {
                await Add(usage);
                await Add(usage);
                await Drained();
            }
        }
        // Kind, number, basis, outcome, estimated tokens, tokens, and cost.
        Assert.Equal(
            [$"adjustment 1 provider_reported completed 0 0 -15 -914 {difference} 202612", "uncertain_hold 0 estimated gateway_lost 40 1024 40 1024 9876 202612"],
            await Read($"""
                SELECT concat_ws(' ', kind, sequence, basis, outcome, estimated_input_tokens, estimated_output_tokens, input_tokens, output_tokens, cost_micro_usd, month)
                FROM usage_entries WHERE request_id = '{request}' ORDER BY kind
                """));
        Assert.Equal(0, recorder.Problems);
    }

    [Fact]
    public async Task A_second_charge_is_still_reported_next_to_an_adjustment()
    {
        var request = Request();
        await Add(Uncertain(request));
        await Add(Adjusting(request, "-1"));
        await Add(Adjusting(request, "-1"));
        await Add(Event(request));
        await using var recorder = Start();
        await Drained();
        Assert.Equal(["1 uncertain_hold 9876", "1 adjustment -1"], await Charges(request));
        await Until(() => Task.FromResult(recorder.Problems > 0), "the error");
        Assert.Contains(request, Assert.Single(recorder.Logs, l => l.Level == LogLevel.Error).Text, StringComparison.Ordinal);
    }

    [Fact]
    public async Task A_crash_after_the_commit_repeats_harmlessly()
    {
        string request = Request(), user = World.Unique("recorder");
        var acl = redis.GetDatabase();
        await acl.ExecuteAsync("ACL", "SETUSER", user, "on", ">test-only", "~" + Stream, "~hydrated", "~budget:*",
            "+eval", "+exists", "+time", "+xinfo", "+hget", "+hset", "+hincrby", "+expire", "+set", "+xrange", "+ping", "+echo", "+hello", "+select");
        await using (var stuck = new Recorder(database.AppConnection, $"{RedisConnection},user={user},password=test-only"))
        {
            await Add(Event(request));
            var broken = await Add(new NameValueEntry("v", "2"));
            await Until(async () => (await Charges(request)).Count > 0, "the charge");
            await Task.Delay(2000, TestContext.Current.CancellationToken); // it commits again and again, but can never delete
            Assert.Single(await Charges(request));
            Assert.Equal(2, await acl.StreamLengthAsync(Stream));
            Assert.True(stuck.Running);
            Assert.Single(stuck.Logs, l => l.Text.Contains(broken, StringComparison.Ordinal)); // not twice a second
            Assert.Equal(2, stuck.Problems);

            await acl.ExecuteAsync("ACL", "SETUSER", user, "+xdel");
            await Drained();
            await Until(() => Task.FromResult(stuck.Logs.Any(l => l.Level == LogLevel.Information)), "the good news");
        }
        await Add(Event(request)); // what a restored Redis would bring back
        await using var next = Start();
        await Drained();
        Assert.Single(await Charges(request));
        Assert.Equal(0, next.Problems);
    }

    [Fact]
    public async Task An_event_stays_in_redis_until_its_row_is_committed()
    {
        var request = Request();
        await Sql.RunAsync(database.AdminConnection, $"""
            CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RAISE EXCEPTION USING ERRCODE = ''53100''; END';
            CREATE CONSTRAINT TRIGGER refuse AFTER INSERT ON usage_entries DEFERRABLE INITIALLY DEFERRED
                FOR EACH ROW WHEN (NEW.request_id = '{request}') EXECUTE FUNCTION refuse();
            """); // every insert works, and every commit fails, as with a full disk
        await using var recorder = Start();
        await Add(Event(request));
        await Until(() => Task.FromResult(recorder.Problems > 0), "the problem in the log");
        Assert.Contains("53100", recorder.Logs.Single().Text, StringComparison.Ordinal);
        Assert.Empty(await Charges(request));
        Assert.Equal(1, await redis.GetDatabase().StreamLengthAsync(Stream));

        await Sql.RunAsync(database.AdminConnection, "DROP TRIGGER refuse ON usage_entries");
        await Drained();
        Assert.Single(await Charges(request));
    }

    [Fact]
    public async Task Two_recorders_charge_once_and_only_one_works_at_a_time()
    {
        await using var one = Start();
        await using var two = Start();
        var requests = Enumerable.Range(0, 1200).Select(_ => Request()).ToList(); // more than two batches
        await using (await OpenTransaction.StartAsync(database.AdminConnection, """
            INSERT INTO usage_rejects (stream_id, fields, reason, recorded_at) SELECT 'held', '[]', '', now() FROM pg_advisory_xact_lock(7655002)
            """))
        {
            await Task.WhenAll(requests.Concat(requests).Select(r => Add(Event(r))));
            await Task.Delay(1500, TestContext.Current.CancellationToken);
            Assert.Empty(await Charges(requests[0]));
            Assert.Equal(2400, await redis.GetDatabase().StreamLengthAsync(Stream));
        }
        // Events that arrive between reading and deleting must stay.
        var late = Enumerable.Range(0, 1200).Select(_ => Request()).ToList();
        foreach (var some in late.Chunk(20))
        {
            await Task.WhenAll(some.Select(r => Add(Event(r))));
        }
        await Drained();
        var list = string.Join(',', requests.Concat(late).Select(r => $"'{r}'"));
        Assert.Equal(["2400 2400"], await Read($"SELECT count(*) || ' ' || count(DISTINCT request_id) FROM usage_entries WHERE request_id IN ({list})"));
        // These events never went through close.lua, so a comparison rightly finds counters without them.
        Assert.DoesNotContain(one.Logs.Concat(two.Logs), l => l.Level >= LogLevel.Warning && !l.Text.Contains("counters did not match", StringComparison.Ordinal));
    }

    /// <summary>Each of these breaks one rule of the schema.</summary>
    private static Dictionary<string, JsonObject> Broken() => new()
    {
        ["another version"] = Event("canary", fields: f => f["v"] = "2"),
        ["no month"] = Event("canary", fields: f => f.Remove("month")),
        ["one more field"] = Event("canary", fields: f => f["more"] = "1"),
        ["a short month"] = Event("canary", fields: f => f["month"] = "20261"),
        ["a month with a line end"] = Event("canary", fields: f => f["month"] = "202612\n"),
        ["a month that does not exist"] = Event("canary", fields: f => f["month"] = "202613"),
        ["month 0"] = Event("canary", fields: f => f["month"] = "202600"),
        ["other digits"] = Event("canary", fields: f => f["month"] = "20261٢"),
        ["a negative cost"] = Event("canary", fields: f => f["cost_micro_usd"] = "-1"),
        ["a cost of minus nothing"] = Event("canary", fields: f => f["cost_micro_usd"] = "-0"),
        ["another adjusts"] = Event("canary", fields: f => f["adjusts"] = "0"),
        ["an empty adjusts"] = Event("canary", fields: f => f["adjusts"] = ""),
        ["only a minus"] = Adjusting("canary", "-"),
        ["two minuses"] = Adjusting("canary", "--1"),
        ["a plus"] = Adjusting("canary", "+1"),
        ["a difference that is too long"] = Adjusting("canary", "-" + new string('9', 17)),
        ["an adjusting event without a time"] = Event("canary", fields: f => (f["adjusts"], f["at_ms"]) = ("1", "")),
        ["a cost with a fraction"] = Event("canary", fields: f => f["cost_micro_usd"] = "1.5"),
        ["a cost that is too long"] = Event("canary", fields: f => f["cost_micro_usd"] = new string('9', 17)),
        ["no time"] = Event("canary", fields: f => f["at_ms"] = ""),
        ["a time without a date"] = Event("canary", fields: f => f["at_ms"] = new string('9', 15)),
        ["not JSON"] = Event("canary", fields: f => f["attempt"] = "{"),
        ["null"] = Event("canary", fields: f => f["result"] = "null"),
        ["a list"] = Event("canary", fields: f => f["result"] = "[]"),
        ["a repeated property"] = Event("canary", fields: f => f["result"] = ((string)f["result"]!).Replace("{", "{\"input_tokens\":1,", StringComparison.Ordinal)),
        ["one more property"] = Event("canary", a => a["more"] = 1),
        ["one more result"] = Event("canary", result: r => r["more"] = 1),
        ["a property in capitals"] = Event("canary", result: r => { r.Remove("kind"); r["Kind"] = "settlement"; }),
        ["no tenant"] = Event("canary", a => a.Remove("tenant_id")),
        ["a null tenant"] = Event("canary", a => a["tenant_id"] = null),
        ["a tenant with a line end"] = Event("canary", a => a["tenant_id"] = "t_dev\n"),
        ["a zero character"] = Event("canary", a => a["project_id"] = "\0"),
        ["a bad key"] = Event("canary", a => a["api_key_id"] = "K"),
        ["a bad request"] = Event("canary-1"),
        ["a bad deployment"] = Event("canary", a => a["deployment_id"] = ""),
        ["a bad alias"] = Event("canary", a => a["alias"] = "Canary"),
        ["attempt 0"] = Event("canary", a => a["attempt_no"] = 0),
        ["an attempt as text"] = Event("canary", a => a["attempt_no"] = "1"),
        ["a huge attempt"] = Event("canary", a => a["attempt_no"] = 3_000_000_000),
        ["price 0"] = Event("canary", a => a["price_version"] = 0),
        ["policy 0"] = Event("canary", a => a["policy_version"] = 0),
        ["a negative estimate"] = Event("canary", a => a["estimated_input_tokens"] = -1),
        ["another negative estimate"] = Event("canary", a => a["estimated_output_tokens"] = -1),
        ["negative input"] = Event("canary", result: r => r["input_tokens"] = -1),
        ["negative output"] = Event("canary", result: r => r["output_tokens"] = -1),
        ["too many tokens"] = Event("canary", result: r => r["output_tokens"] = 1_000_000_000_001),
        ["half a token"] = Event("canary", result: r => r["output_tokens"] = 0.5),
        ["an adjustment"] = Event("canary", result: r => r["kind"] = "adjustment"),
        ["reconciled"] = Event("canary", result: r => r["basis"] = "reconciled"),
        ["another outcome"] = Event("canary", result: r => r["outcome"] = "canary"),
        // Only the constraint that the test adds refuses this one.
        ["a constraint"] = Event("canary_constraint", a => a["alias"] = "canary-constraint"),
    };

    [Fact]
    public async Task A_broken_event_is_kept_apart_and_blocks_nothing()
    {
        await Sql.RunAsync(database.AdminConnection, "ALTER TABLE usage_entries ADD CONSTRAINT test CHECK (alias <> 'canary-constraint')");
        var good = new List<string>();
        var broken = new Dictionary<string, (string Name, JsonObject Fields)>();
        foreach (var (name, usage) in Broken())
        {
            good.Add(Request());
            await Add(Event(good[^1]));
            broken.Add(await Add(usage), (name, usage));
        }
        await using var recorder = Start();
        await Drained();

        foreach (var request in good)
        {
            Assert.Single(await Charges(request));
        }
        Assert.Empty(await Read("SELECT request_id FROM usage_entries WHERE request_id LIKE 'canary%'"));
        await Until(() => Task.FromResult(recorder.Problems >= broken.Count), "all errors");
        Assert.Equal(broken.Count, recorder.Problems);
        foreach (var (id, (name, usage)) in broken)
        {
            var rows = await Read($"SELECT row_to_json(r)::text FROM usage_rejects r WHERE stream_id = '{id}'");
            Assert.True(rows.Count == 1, name);
            var row = JsonNode.Parse(rows[0])!;
            var fields = row["fields"]!.AsArray().ToDictionary(f => (string)f![0]!, f => (string)f![1]!);
            Assert.Equal(usage.ToDictionary(p => p.Key, p => (string)p.Value!), fields);
            Assert.InRange(((string)row["reason"]!).Length, 1, 100);
            Assert.DoesNotContain("canary", (string)row["reason"]!, StringComparison.OrdinalIgnoreCase);
            var log = Assert.Single(recorder.Logs, l => l.Text.Contains(id, StringComparison.Ordinal));
            Assert.Equal(LogLevel.Error, log.Level);
            Assert.DoesNotContain("canary", log.Text, StringComparison.OrdinalIgnoreCase);
        }
    }

    [Fact]
    public async Task A_field_that_is_repeated_or_not_text_is_kept_as_it_was()
    {
        byte[] bytes = [0xff, 0x00, 0x41];
        var id = await Add(new("v", "1"), new("v", "1"), new("b", bytes));
        await using var recorder = Start();
        await Drained();
        var row = Assert.Single(await Read($"SELECT fields::text FROM usage_rejects WHERE stream_id = '{id}'"));
        Assert.Equal($$"""[["v","1"],["v","1"],["b",{"base64":"{{Convert.ToBase64String(bytes)}}"}]]""", row);
    }

    [Fact]
    public async Task While_postgresql_is_away_events_wait_and_none_is_lost()
    {
        var target = new NpgsqlConnectionStringBuilder(database.AppConnection);
        using var cable = new Cable($"127.0.0.1:{target.Port}").Reserve();
        var port = int.Parse(cable.Address.Split(':')[1], null);
        target.Host = "127.0.0.1";
        target.Port = port;
        target.Timeout = 2;
        await using var recorder = new Recorder(target.ConnectionString, RedisConnection);
        string first = Request(), second = Request(), third = Request();
        await Add(Event(first));
        await Until(() => Task.FromResult(recorder.Problems > 0), "the problem in the log");
        await Task.Delay(1500, TestContext.Current.CancellationToken);
        Assert.Equal(1, await redis.GetDatabase().StreamLengthAsync(Stream));
        var problem = Assert.Single(recorder.Logs).Text;
        Assert.Contains("PostgreSQL", problem, StringComparison.Ordinal);
        Assert.DoesNotContain("127.0.0.1", problem, StringComparison.Ordinal);

        cable.Connect();
        await Drained();
        Assert.Single(await Charges(first));

        cable.Cut();
        await Add(Event(second));
        await Add(Event(third));
        await Task.Delay(1500, TestContext.Current.CancellationToken);
        Assert.Equal(2, await redis.GetDatabase().StreamLengthAsync(Stream));
        cable.Connect();
        await Drained();
        Assert.Single(await Charges(second));
        Assert.Single(await Charges(third));
        Assert.True(recorder.Running);
        Assert.Equal(1, recorder.Problems); // the second outage began within the same minute
    }

    [Fact]
    public async Task Without_a_setting_the_recorder_says_so_once_and_does_not_run()
    {
        await using var recorder = new Recorder(database.AppConnection, "");
        await Until(() => Task.FromResult(!recorder.Running), "the end");
        Assert.Equal(LogLevel.Warning, Assert.Single(recorder.Logs).Level);
    }
}
