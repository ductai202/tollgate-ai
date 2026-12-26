using System.Globalization;
using System.Text.Json;
using Microsoft.Extensions.Logging;
using Npgsql;
using StackExchange.Redis;
using Tollgate.ControlPlane.Revocation;
using Tollgate.ControlPlane.Usage;
using static Tollgate.ControlPlane.Tests.Waiting;

namespace Tollgate.ControlPlane.Tests;

/// <summary>
/// The spent money in Redis is the ledger plus the events that wait, also after Redis lost its data (FS-15, FS-16). The
/// attempts are closed by the gateway's own script. A PostgreSQL and a Redis database of its own, which every test empties.
/// </summary>
public sealed class BudgetCounterTests(PostgresServer server, RoutingDatabase database) : IClassFixture<RoutingDatabase>, IAsyncLifetime
{
    private const string Stream = "usage-events", Mark = "hydrated";
    private static readonly string CloseScript = string.Concat(new[] { "month.lua", "close.lua" }
        .Select(f => File.ReadAllText(Repository.PathTo("gateway/internal/admission/" + f))));
    private static readonly string Month = DateTime.UtcNow.ToString("yyyyMM", CultureInfo.InvariantCulture);

    private ConnectionMultiplexer connection = null!;
    private IDatabase redis = null!;

    private string RedisConnection => server.RedisConnection + ",defaultDatabase=2";

    public async ValueTask InitializeAsync()
    {
        connection = await ConnectionMultiplexer.ConnectAsync(RedisConnection + ",allowAdmin=true");
        redis = connection.GetDatabase();
        await Lose();
        await Sql.RunAsync(database.AdminConnection, "TRUNCATE usage_entries, usage_rejects, outbox");
    }

    public ValueTask DisposeAsync() => connection.DisposeAsync();

    /// <summary>What was logged, without the loss itself: these tests empty Redis on purpose.</summary>
    private static IEnumerable<string> Problems(Recorder recorder) =>
        recorder.Logs.Select(l => l.Text).Where(text => !text.StartsWith("Redis had lost", StringComparison.Ordinal));

    private Task<RedisResult> Lose() => redis.ExecuteAsync("FLUSHDB");

    private sealed class Recorder(string database, string redis, TimeSpan pause)
        : RunningWorker<UsageRecorder>(database, redis, (settings, log) => new(settings, log, new()) { ComparePause = pause });

    private sealed class Relay(string database, string? redis) : RunningWorker<RevocationRelay>(database, redis, (settings, log) => new(settings, log, new()));

    private Recorder Start(double seconds = 60) => new(database.AppConnection, RedisConnection, TimeSpan.FromSeconds(seconds));

    private sealed record Attempt(string Request, string Tenant = "t1", string Project = "p1", string Key = "k1")
    {
        public string[] Scopes => [$"tenant:{Tenant}", $"project:{Project}", $"key:{Key}"];
        public string ToJson() => JsonSerializer.Serialize(new
        {
            request_id = Request,
            attempt_no = 1,
            tenant_id = Tenant,
            project_id = Project,
            api_key_id = Key,
            alias = "chat",
            deployment_id = "d",
            price_version = 1,
            policy_version = 1,
            estimated_input_tokens = 40,
            estimated_output_tokens = 1024,
        });
    }

    private static Attempt New(string tenant = "t1", string project = "p1", string key = "k1") => new("req_" + Guid.NewGuid().ToString("N"), tenant, project, key);

    /// <summary>Closes an attempt as a gateway does. <paramref name="lost"/>: as the sweeper does.</summary>
    private async Task Close(Attempt attempt, long cost, bool lost = false)
    {
        var name = attempt.Request + ":1";
        var result = lost
            ? """{"kind":"uncertain_hold","basis":"estimated","outcome":"gateway_lost","input_tokens":40,"output_tokens":1024}"""
            : """{"kind":"settlement","basis":"provider_reported","outcome":"completed","input_tokens":25,"output_tokens":110}""";
        await redis.ScriptEvaluateAsync(CloseScript,
            [$"reservation:{name}", "reservations:expiry", $"closed:{name}", Stream, .. attempt.Scopes.SelectMany(s => new RedisKey[] { $"inflight:{s}", $"tokens:{s}", $"budget:{s}" })],
            [name, 135, cost, attempt.ToJson(), result, lost ? 1 : 0, 1, -1, -1, -1]);
    }

    private Task<string> Add(params NameValueEntry[] fields) => redis.StreamAddAsync(Stream, fields).ContinueWith(t => t.Result.ToString(), TaskScheduler.Default);

    private async Task<string?> Spent(string scope, string? month = null) => await redis.HashGetAsync($"budget:{scope}:{month ?? Month}", "spent");

    private async Task<string> Three(string tenant = "t1", string project = "p1", string key = "k1") =>
        $"{await Spent("tenant:" + tenant)} {await Spent("project:" + project)} {await Spent("key:" + key)}";

    private Task Drained() => Until(async () => await redis.StreamLengthAsync(Stream) == 0, "an empty stream", 30);

    private Task Rebuilt() => Until(() => redis.KeyExistsAsync(Mark), "the mark", 30);

    private Task InLedger(Attempt attempt, long cost, string? month = null) =>
        Ledger.AddAsync(database.AdminConnection, attempt.Tenant, attempt.Request, cost, month: month ?? Month, project: attempt.Project, key: attempt.Key);

    /// <summary>Nothing waits, so every counter must be the sum of the ledger, and every sum must have a counter.</summary>
    private async Task CountersMatchTheLedger()
    {
        var ledger = new List<string>();
        foreach (var (scope, column) in new[] { ("tenant", "tenant_id"), ("project", "project_id"), ("key", "api_key_id") })
        {
            ledger.AddRange(await Sql.ReadAsync(database.AdminConnection,
                $"SELECT 'budget:{scope}:' || {column} || ':{Month} ' || sum(cost_micro_usd) FROM usage_entries WHERE month = '{Month}' GROUP BY {column}"));
        }
        var counters = new List<string>();
        foreach (var key in (RedisKey[])(await redis.ExecuteAsync("KEYS", $"budget:*:{Month}"))!)
        {
            counters.Add($"{key} {await redis.HashGetAsync(key, "spent")}");
        }
        Assert.NotEmpty(ledger);
        Assert.Equal(ledger.Order(StringComparer.Ordinal), counters.Order(StringComparer.Ordinal));
    }

    /// <summary>Stops a recorder in the middle of a round, until it is opened.</summary>
    private sealed class Barrier(string to) : IAsyncDisposable
    {
        private readonly NpgsqlConnection connection = new(to);
        private NpgsqlTransaction transaction = null!;

        public async Task RunAsync(string sql)
        {
            await using var command = new NpgsqlCommand(sql, connection, transaction);
            await command.ExecuteNonQueryAsync();
        }

        public async Task<Barrier> CloseAsync(string sql)
        {
            await connection.OpenAsync();
            transaction = await connection.BeginTransactionAsync();
            await RunAsync(sql);
            return this;
        }

        public Task Reached() => Until(async () => (await Sql.ReadAsync(to, """
            SELECT count(*) FROM pg_locks l JOIN pg_database d ON d.oid = l.database WHERE NOT granted AND datname = current_database()
            """))[0] == "1", "a recorder that waits");

        public Task OpenAsync() => transaction.CommitAsync();

        public async ValueTask DisposeAsync()
        {
            await transaction.DisposeAsync();
            await connection.DisposeAsync();
        }
    }

    /// <summary>After the events are read, and before they are in the ledger or in the sums.</summary>
    private Task<Barrier> BeforeTheSums() => new Barrier(database.AdminConnection).CloseAsync("LOCK TABLE usage_entries IN ACCESS EXCLUSIVE MODE");

    /// <summary>Only without the mark, because then the recorder waits for the relay.</summary>
    private Task<Barrier> AfterTheSums() => new Barrier(database.AdminConnection).CloseAsync($"SELECT pg_advisory_xact_lock({RevocationRelay.LockId})");

    [Fact]
    public async Task After_a_loss_the_counters_are_rebuilt_at_every_scope_and_then_marked()
    {
        const long exact = 9_007_199_254_740_993; // not a whole number for Lua
        await InLedger(New(), 100);
        await InLedger(New(key: "k2"), 20);
        await InLedger(New(project: "p2", key: "k3"), 3);
        await InLedger(New("t2", "p4", "k4"), exact);
        await InLedger(New(), 5000, "202001");
        await using var barrier = await AfterTheSums();
        await using var recorder = Start();
        await barrier.Reached();
        await Task.Delay(700, TestContext.Current.CancellationToken);
        Assert.False(await redis.KeyExistsAsync(Mark)); // nobody is admitted yet
        await barrier.OpenAsync();
        await Rebuilt();

        Assert.Equal("123 120 100", await Three());
        Assert.Equal("123 120 20", await Three(key: "k2"));
        Assert.Equal("123 3 3", await Three(project: "p2", key: "k3"));
        Assert.Equal($"{exact} {exact} {exact}", await Three("t2", "p4", "k4"));
        await CountersMatchTheLedger();
        Assert.Null(await Spent("tenant:t1", "202001"));
        Assert.InRange((await redis.KeyTimeToLiveAsync($"budget:tenant:t1:{Month}"))!.Value, TimeSpan.FromDays(99.9), TimeSpan.FromDays(100));
        Assert.Null(await redis.KeyTimeToLiveAsync(Mark));
        Assert.Empty(Problems(recorder)); // nothing was wrong, only empty
    }

    [Fact]
    public async Task Events_that_wait_count_once()
    {
        var late = New();
        await Close(New(), 100);
        await Close(New(key: "k2"), 20);
        await Close(late, 70, lost: true);
        await Close(late, 30); // the gateway came back, so the difference is -40
        Assert.Equal("150 150 130", await Three());
        await using var recorder = Start();
        await Rebuilt();
        await Drained();
        Assert.Equal("150 150 130", await Three());
        await CountersMatchTheLedger();
        Assert.Empty(Problems(recorder));
    }

    [Theory]
    [InlineData(false, false)]
    [InlineData(false, true)]
    [InlineData(true, false)]
    [InlineData(true, true)]
    public async Task An_event_that_arrives_between_reading_and_the_script_counts_once(bool emptyBatch, bool lost)
    {
        await InLedger(New(), 1000);
        await redis.HashSetAsync($"budget:tenant:t1:{Month}", "spent", 1000);
        await redis.HashSetAsync($"budget:project:p1:{Month}", "spent", 1000);
        await redis.HashSetAsync($"budget:key:k1:{Month}", "spent", 1000);
        if (!lost)
        {
            await redis.StringSetAsync(Mark, 1);
        }
        if (!emptyBatch)
        {
            await Close(New(), 100);
        }
        await using var barrier = await BeforeTheSums();
        await using var recorder = Start();
        await barrier.Reached();
        await Close(New(), 20);
        await Close(New("t1", "p2", "k2"), 3); // the ledger has nothing of this project and key
        var held = New();
        await Close(held, 9, lost: true);
        await Close(held, 5);
        await barrier.OpenAsync();
        await Drained();
        await Rebuilt();
        var before = emptyBatch ? 1000 : 1100;
        Assert.Equal($"{before + 28} {before + 25} {before + 25}", await Three());
        Assert.Equal($"{before + 28} 3 3", await Three(project: "p2", key: "k2"));
        await CountersMatchTheLedger();
        Assert.Empty(Problems(recorder)); // the script itself saw no difference
    }

    [Fact]
    public async Task Events_that_nobody_can_read_do_not_stop_the_rebuilding()
    {
        await InLedger(New(), 100);
        await using var barrier = await AfterTheSums();
        await using var recorder = Start();
        await barrier.Reached();
        var good = New().ToJson();
        string[] attempts = ["{", "null", "\"x\"", "7", "[]", "{}", """{"tenant_id":{},"project_id":5,"api_key_id":null}""", """{"tenant_id":"T:1","project_id":"","api_key_id":"k 1"}""",
            new string('[', 5000)];
        foreach (var attempt in attempts)
        {
            await Add(new("attempt", attempt), new("month", Month), new("cost_micro_usd", 1));
        }
        foreach (var cost in new[] { "", "x", "1.5", "1e3", "99999999999999999999" })
        {
            await Add(new("attempt", good), new("month", Month), new("cost_micro_usd", cost));
        }
        await Add(new("attempt", good), new("month", Month));
        await Add(new("month", Month), new("cost_micro_usd", 1));
        await Add(new("attempt", good), new("cost_micro_usd", 1));
        await Add(new NameValueEntry("x", "y"));
        await Add(new("attempt", good), new("month", "202001"), new("cost_micro_usd", 1));
        await Close(New(), 20);
        await barrier.OpenAsync();
        await Rebuilt();
        Assert.Equal("120 120 120", await Three());
        Assert.DoesNotContain(recorder.Logs, l => l.Text.Contains("do not reach the ledger", StringComparison.Ordinal)); // no round failed
        await Drained();
        await CountersMatchTheLedger();
    }

    [Fact]
    public async Task If_another_recorder_deletes_events_meanwhile_nothing_changes_until_the_next_round()
    {
        await InLedger(New(), 100);
        await using var barrier = await AfterTheSums();
        await using var recorder = Start();
        await barrier.Reached();
        var taken = New();
        await Close(taken, 20);
        // What another recorder does: the sums above do not have it, and the stream does not have it any more.
        await barrier.RunAsync(Ledger.Insert($"""
            VALUES ('t1', 'p1', 'k1', '{taken.Request}', 1, 'settlement', 0, 'estimated', 'completed', 'a', 'd', 1, 1, 0, 0, 0, 0, 20, '{Month}', now(), now())
            """));
        await redis.StreamDeleteAsync(Stream, [.. (await redis.StreamRangeAsync(Stream)).Select(e => e.Id)]);
        await barrier.OpenAsync();
        await Rebuilt();
        Assert.Equal("120 120 120", await Three());
        await CountersMatchTheLedger();
    }

    [Fact]
    public async Task A_wrong_counter_is_repaired_and_reported_without_its_name()
    {
        await InLedger(New(), 100);
        await InLedger(New("t2", "p2", "k2"), 50);
        await using (var first = Start())
        {
            await Rebuilt();
            Assert.Empty(Problems(first));
        }
        await redis.HashSetAsync($"budget:tenant:t1:{Month}", "spent", 60); // Redis lost its last writes
        await redis.HashSetAsync($"budget:project:p1:{Month}", "spent", 101);
        await redis.KeyDeleteAsync($"budget:key:k2:{Month}"); // it was empty, so it is not reported
        await redis.HashSetAsync($"budget:tenant:t1:{Month}", "reserved", 33);
        await redis.HashSetAsync($"budget:tenant:t1:202001", [new("spent", 7), new("reserved", 8)]);
        await InLedger(New(), 9, "202001");

        await using var second = Start(1);
        await Until(async () => await Three() == "100 100 100", "repaired counters");
        Assert.Equal("50 50 50", await Three("t2", "p2", "k2"));
        await Until(() => Task.FromResult(!second.Logs.IsEmpty), "the warning");
        // The regular comparison finds it too.
        await redis.HashSetAsync($"budget:key:k1:{Month}", "spent", 0);
        await Until(async () => await Three() == "100 100 100", "a repaired counter");
        await Until(() => Task.FromResult(second.Logs.Count == 2), "the second warning");

        Assert.All(second.Logs, l => Assert.Equal(LogLevel.Warning, l.Level));
        Assert.Equal(["2 budget", "1 budget"], second.Logs.Select(l => l.Text[..8]));
        Assert.All(second.Logs, l => Assert.DoesNotContain("t1", l.Text, StringComparison.Ordinal));
        Assert.Equal(33, (long)await redis.HashGetAsync($"budget:tenant:t1:{Month}", "reserved"));
        Assert.Equal("7", await Spent("tenant:t1", "202001"));
        Assert.Equal(8, (long)await redis.HashGetAsync("budget:tenant:t1:202001", "reserved"));
    }

    [Fact]
    public async Task Counters_are_compared_once_a_minute_and_at_once_without_the_mark()
    {
        await InLedger(New(), 100);
        await using var recorder = Start();
        await Rebuilt();
        await redis.HashSetAsync($"budget:tenant:t1:{Month}", "spent", 60);
        await Task.Delay(2500, TestContext.Current.CancellationToken);
        Assert.Equal("60", await Spent("tenant:t1"));
        await redis.KeyDeleteAsync(Mark);
        await Rebuilt();
        Assert.Equal("100", await Spent("tenant:t1"));
    }

    [Fact]
    public async Task With_traffic_from_many_gateways_no_event_is_lost_counted_twice_or_reported()
    {
        await using var one = Start(0);
        await using var two = Start(0);
        var end = DateTime.UtcNow.AddSeconds(8);
        await Task.WhenAll(Enumerable.Range(0, 6).Select(async writer =>
        {
            var random = new Random(writer);
            for (var i = 0; DateTime.UtcNow < end; i++)
            {
                // Every tenth has a key that nobody used before.
                var (tenant, key) = (random.Next(3), random.Next(10) == 0 ? $"n{writer}_{i}" : $"k{random.Next(4)}");
                var attempt = New($"t{tenant}", $"p{tenant}_{random.Next(2)}", key);
                var lost = random.Next(4) == 0;
                await Close(attempt, random.Next(1000), lost);
                if (lost || random.Next(5) == 0)
                {
                    await Close(attempt, random.Next(1000)); // a late gateway, or a repeated close, which does nothing
                }
                await Task.Delay(random.Next(20));
            }
        }));
        await Drained();
        await CountersMatchTheLedger();
        Assert.Empty(Problems(one).Concat(Problems(two))); // also no comparison in between found a difference
        Assert.True(int.Parse((await Sql.ReadAsync(database.AdminConnection, "SELECT count(*) FROM usage_entries"))[0], null) > 500);
    }

    [Fact]
    public async Task When_redis_is_emptied_under_traffic_the_counters_are_right_again()
    {
        await using var one = Start();
        await using var two = Start();
        var end = DateTime.UtcNow.AddSeconds(8);
        await Task.WhenAll(Enumerable.Range(0, 5).Select(async writer =>
        {
            for (var i = 0; DateTime.UtcNow < end; i++)
            {
                if (writer == 0)
                {
                    await Task.Delay(1500);
                    await Lose();
                    continue;
                }
                await Close(New($"t{i % 3}", $"p{i % 3}", $"k{i % 7}"), i);
                await Task.Delay(5);
            }
        }));
        await Rebuilt();
        await Drained();
        await CountersMatchTheLedger();
    }

    [Fact]
    public async Task A_full_batch_postpones_the_rebuilding_and_a_crash_at_any_point_is_harmless()
    {
        var user = World.Unique("recorder");
        Task Allow(params string[] rules) => redis.ExecuteAsync("ACL", ["SETUSER", user, .. rules]);
        // Everything in the README, but it cannot change a counter or delete an event yet.
        await Allow("on", ">test-only", "~usage-events", "~hydrated", "~budget:*", "+ping", "+echo", "+hello", "+select",
            "+eval", "+exists", "+time", "+xinfo|stream", "+xrange", "+hget", "+hincrby", "+expire", "+set");
        for (var i = 0; i < 600; i++)
        {
            await Close(New(), 1);
        }
        await using var recorder = new Recorder(database.AppConnection, $"{RedisConnection},user={user},password=test-only", TimeSpan.Zero);
        Task Stored(int events) => Until(async () => (await Sql.ReadAsync(database.AdminConnection, "SELECT count(*) FROM usage_entries"))[0] == $"{events}", "the ledger");
        await Stored(500);
        await Allow("+hset");
        await Task.Delay(1500, TestContext.Current.CancellationToken); // it reads the same full batch again and again
        Assert.False(await redis.KeyExistsAsync(Mark));

        await Allow("-hset", "+xdel");
        await Until(async () => await redis.StreamLengthAsync(Stream) == 100, "the second batch");
        await Task.Delay(1500, TestContext.Current.CancellationToken); // the script fails, so its batch waits too
        await Stored(500);
        Assert.False(await redis.KeyExistsAsync(Mark));
        Assert.Equal(100, await redis.StreamLengthAsync(Stream));

        await Allow("+hset", "-xdel");
        await Rebuilt();
        await Stored(600);
        await Close(New(), 1);
        await Stored(601);
        await Task.Delay(1500, TestContext.Current.CancellationToken); // stopped between the script and the deletion
        Assert.Equal("601 601 601", await Three());
        Assert.Equal(101, await redis.StreamLengthAsync(Stream));

        await Allow("+xdel");
        await Drained();
        await CountersMatchTheLedger();
        Assert.DoesNotContain(recorder.Logs, l => l.Text.Contains("did not match", StringComparison.Ordinal));
    }

    [Fact]
    public async Task Counters_are_right_even_if_the_ledger_then_fails_to_commit()
    {
        await InLedger(New(), 100);
        await Sql.RunAsync(database.AdminConnection, """
            CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no commit'; END $$;
            CREATE CONSTRAINT TRIGGER refuse AFTER INSERT ON usage_entries DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION refuse()
            """);
        await using var recorder = Start();
        try
        {
            await Close(New(), 20);
            await Lose();
            await Close(New(), 7);
            await Rebuilt();
            await Until(() => Task.FromResult(recorder.Problems > 0), "the refused commit");
            await Close(New(), 3);
            Assert.Equal("110 110 110", await Three());
            Assert.Equal(2, await redis.StreamLengthAsync(Stream));
        }
        finally
        {
            await Sql.RunAsync(database.AdminConnection, "DROP TRIGGER refuse ON usage_entries; DROP FUNCTION refuse");
        }
        await Drained();
        Assert.Equal("110 110 110", await Three());
        await CountersMatchTheLedger();
    }

    [Fact]
    public async Task Too_many_waiting_events_are_reported_also_without_postgresql()
    {
        const string add = "for _ = 1, tonumber(ARGV[1]) do redis.call('XADD', KEYS[1], '*', 'x', 'y') end";
        await redis.ScriptEvaluateAsync(add, [Stream], [10_000]);
        await using var recorder = new Recorder("Host=127.0.0.1;Port=1;Username=x;Password=x;Timeout=2", RedisConnection, TimeSpan.Zero);
        await Until(() => Task.FromResult(!recorder.Logs.IsEmpty), "the first problem");
        Assert.DoesNotContain(recorder.Logs, l => l.Text.Contains("wait in Redis", StringComparison.Ordinal));
        await redis.ScriptEvaluateAsync(add, [Stream], [1]);
        await Until(() => Task.FromResult(recorder.Logs.Any(l => l.Text.StartsWith("10001 usage events wait in Redis", StringComparison.Ordinal))), "the warning");
        await Task.Delay(8000, TestContext.Current.CancellationToken); // several rounds, each waits for a database that is not there
        Assert.Equal(LogLevel.Warning, Assert.Single(recorder.Logs, l => l.Text.Contains("wait in Redis", StringComparison.Ordinal)).Level);
    }

    // The other half of a loss: the markers of what must not be used.

    private Task<int> Message(string id, string topic = "revoked", string age = "0", string sent = "now()") => Sql.RunAsync(database.AdminConnection,
        $$"""INSERT INTO outbox (topic, payload, created_at, sent_at) VALUES ('{{topic}}', '{"scope": "key", "id": "{{id}}"}', now() - interval '{{age}}', {{sent}})""");

    private Task<bool> Marked(string id) => redis.KeyExistsAsync("revoked:key:" + id);

    /// <summary>
    /// No relay runs here. A gateway can still have an old snapshot with these keys, so the markers must be there at the
    /// moment when it admits requests again.
    /// </summary>
    [Fact]
    public async Task After_a_loss_nobody_is_admitted_before_the_markers_of_the_last_day_are_back()
    {
        await Message("gone", age: "23 hours");
        await Message("back");
        await Message("back", "restored");
        await Message("twice");
        await Message("twice", "restored");
        await Message("twice");
        await Message("waits", sent: "NULL");
        await Message("old", age: "25 hours");
        await redis.StringSetAsync("revoked:key:back", 1); // only the mark is lost, not this
        await using var recorder = Start();
        for (var round = 0; round < 2; round++)
        {
            // Asked in one step, so nothing can be added in between.
            const string look = "return redis.call('EXISTS', 'hydrated') .. redis.call('EXISTS', 'revoked:key:gone', 'revoked:key:twice', 'revoked:key:waits') .. redis.call('EXISTS', 'revoked:key:back', 'revoked:key:old')";
            var seen = "";
            await Until(async () => (seen = (string)(await redis.ScriptEvaluateAsync(look))!)[0] == '1', "the mark");
            Assert.Equal("130", seen);
            Assert.InRange((await redis.KeyTimeToLiveAsync("revoked:key:gone"))!.Value, TimeSpan.FromHours(23.9), TimeSpan.FromHours(24));
            await Lose();
        }
        Assert.Equal(0, recorder.Problems);
    }

    [Fact]
    public async Task A_marker_that_was_sent_just_before_the_loss_comes_back()
    {
        await Message("busy", sent: "NULL");
        // A relay has sent the marker, but has not committed. Then Redis loses it.
        await using var barrier = await AfterTheSums();
        await barrier.RunAsync("UPDATE outbox SET sent_at = now()");
        await using var recorder = Start();
        await barrier.Reached();
        await barrier.OpenAsync();
        await Rebuilt();
        Assert.True(await Marked("busy"));
    }

    [Fact]
    public async Task A_loss_in_the_middle_of_a_comparison_also_brings_the_markers_back()
    {
        await Message("middle");
        await redis.StringSetAsync(Mark, 1);
        await using var barrier = await BeforeTheSums();
        await using var recorder = Start();
        await barrier.Reached();
        await Lose();
        await barrier.OpenAsync();
        await Rebuilt();
        Assert.True(await Marked("middle"));
    }

    [Fact]
    public async Task While_the_mark_is_there_the_comparison_leaves_the_markers_alone()
    {
        await Message("quiet");
        await redis.StringSetAsync(Mark, 1);
        await InLedger(New(), 100);
        await using var recorder = Start();
        await Until(async () => await Spent("tenant:t1") == "100", "the comparison");
        Assert.False(await Marked("quiet"));
    }
}
