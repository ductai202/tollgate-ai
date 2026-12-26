using System.Collections.Concurrent;
using System.Diagnostics;
using System.Diagnostics.Metrics;
using System.Net;
using System.Text;
using System.Text.Json.Nodes;
using Microsoft.AspNetCore.Hosting;
using Microsoft.Extensions.DependencyInjection;
using Npgsql;
using OpenTelemetry.Metrics;
using OpenTelemetry.Trace;
using StackExchange.Redis;
using Tollgate.ControlPlane.Revocation;
using Tollgate.ControlPlane.Usage;
using static Tollgate.ControlPlane.Tests.Waiting;

namespace Tollgate.ControlPlane.Tests;

/// <summary>What the control plane tells about itself (ADR-0016). A PostgreSQL and a Redis database of its own.</summary>
public sealed class TelemetryTests(PostgresServer server, RoutingDatabase database) : IClassFixture<RoutingDatabase>, IAsyncLifetime
{
    private const string Stream = "usage-events";
    private const string TraceId = "4bf92f3577b34da6a3ce929d0e0e4736", SpanId = "00f067aa0ba902b7";
    private const string Sampled = $"00-{TraceId}-{SpanId}-01";
    private ConnectionMultiplexer redis = null!;

    private string RedisConnection => server.RedisConnection + ",defaultDatabase=3";

    public async ValueTask InitializeAsync()
    {
        redis = await ConnectionMultiplexer.ConnectAsync(RedisConnection + ",allowAdmin=true");
        await redis.GetDatabase().ExecuteAsync("FLUSHDB");
        await Sql.RunAsync(database.AdminConnection, "TRUNCATE usage_entries, usage_rejects, outbox");
    }

    public ValueTask DisposeAsync() => redis.DisposeAsync();

    private sealed class Recorder(string database, string? redis, Telemetry telemetry)
        : RunningWorker<UsageRecorder>(database, redis, (settings, log) => new(settings, log, telemetry) { ComparePause = TimeSpan.Zero });

    private sealed class Relay(string database, string? redis, Telemetry telemetry)
        : RunningWorker<RevocationRelay>(database, redis, (settings, log) => new(settings, log, telemetry));

    /// <summary>Reads the instruments of one instance, so that other tests in this process do not count.</summary>
    private sealed class Instruments : IDisposable
    {
        private readonly MeterListener listener = new();
        private readonly ConcurrentDictionary<string, long> counted = new();
        private readonly ConcurrentDictionary<string, double> seen = new();

        public Instruments(Telemetry telemetry)
        {
            listener.InstrumentPublished = (instrument, l) =>
            {
                if (instrument.Meter == telemetry.Meter)
                {
                    l.EnableMeasurementEvents(instrument);
                }
            };
            listener.SetMeasurementEventCallback<long>((instrument, value, _, _) =>
            {
                if (instrument.IsObservable)
                {
                    seen[instrument.Name] = value;
                }
                else
                {
                    counted.AddOrUpdate(instrument.Name, value, (_, before) => before + value);
                }
            });
            listener.SetMeasurementEventCallback<double>((instrument, value, _, _) => seen[instrument.Name] = value);
            listener.Start();
        }

        public long Total(string name) => counted.GetValueOrDefault("tollgate." + name);

        /// <summary>The value of a gauge now, or null if it reports none.</summary>
        public double? Now(string name)
        {
            lock (seen)
            {
                seen.TryRemove("tollgate." + name, out _);
                listener.RecordObservableInstruments();
                return seen.TryGetValue("tollgate." + name, out var value) ? value : null;
            }
        }

        public void Dispose() => listener.Dispose();
    }

    private sealed class Spans : IDisposable
    {
        private readonly ActivityListener listener;

        public ConcurrentQueue<Activity> Ended { get; } = [];

        public Spans(Telemetry telemetry)
        {
            listener = new ActivityListener
            {
                ShouldListenTo = source => source == telemetry.Source,
                Sample = (ref ActivityCreationOptions<ActivityContext> _) => ActivitySamplingResult.AllDataAndRecorded,
                ActivityStopped = Ended.Enqueue,
            };
            ActivitySource.AddActivityListener(listener);
        }

        public void Dispose() => listener.Dispose();
    }

    private static string Request() => "req_" + Guid.NewGuid().ToString("N");

    /// <summary>The example of the contract, with another request and another trace. <c>null</c> means none.</summary>
    private static NameValueEntry[] Event(string request, JsonNode? trace = null, string? cost = null, bool jsonNull = false)
    {
        var json = JsonNode.Parse(File.ReadAllText(Repository.PathTo("contracts/usage/examples/settled.json")))!.AsObject();
        var attempt = JsonNode.Parse((string)json["attempt"]!)!.AsObject();
        attempt["request_id"] = request;
        attempt.Remove("trace_parent");
        if (trace is not null || jsonNull)
        {
            attempt["trace_parent"] = trace;
        }
        json["attempt"] = attempt.ToJsonString();
        if (cost is not null)
        {
            json["cost_micro_usd"] = cost;
        }
        return [.. json.Select(p => new NameValueEntry(p.Key, (string)p.Value!))];
    }

    private Task<RedisValue> Add(params NameValueEntry[] fields) => redis.GetDatabase().StreamAddAsync(Stream, fields);

    private Task Drained() => Until(async () => await redis.GetDatabase().StreamLengthAsync(Stream) == 0, "an empty stream", 30);

    private Task<List<string>> Read(string sql) => Sql.ReadAsync(database.AdminConnection, sql);

    private async Task<int> Charged(string request) => (await Read($"SELECT id FROM usage_entries WHERE request_id = '{request}'")).Count;

    /// <summary>A PostgreSQL that cannot be reached.</summary>
    private string CutOff(Cable cable)
    {
        var target = new NpgsqlConnectionStringBuilder(database.AppConnection) { Host = "127.0.0.1", Timeout = 2 };
        target.Port = int.Parse(cable.Address.Split(':')[1], null);
        return target.ConnectionString;
    }

    [Fact]
    public async Task Waiting_events_and_their_age_are_known_while_the_ledger_is_away()
    {
        using var telemetry = new Telemetry();
        using var instruments = new Instruments(telemetry);
        Assert.Null(instruments.Now("usage.waiting")); // nothing was looked at yet
        var old = DateTimeOffset.UtcNow.AddSeconds(-100).ToUnixTimeMilliseconds();
        await redis.GetDatabase().StreamAddAsync(Stream, Event(Request()), messageId: $"{old}-0");
        await Add(Event(Request()));

        var port = new NpgsqlConnectionStringBuilder(database.AppConnection).Port;
        using var cable = new Cable($"127.0.0.1:{port}").Reserve();
        await using var recorder = new Recorder(CutOff(cable), RedisConnection, telemetry);
        await Until(() => Task.FromResult(instruments.Now("usage.waiting") == 2), "two waiting events");
        var age = instruments.Now("usage.waiting.age")!.Value;
        Assert.InRange(age, 99, 130);
        await Task.Delay(1500, TestContext.Current.CancellationToken);
        Assert.True(instruments.Now("usage.waiting.age") > age + 1);
        Assert.Equal(0, instruments.Total("usage.recorded"));

        cable.Connect();
        await Until(() => Task.FromResult(instruments.Now("usage.waiting") == 0), "none waiting");
        Assert.Equal(0, instruments.Now("usage.waiting.age"));
        Assert.Equal(2, instruments.Total("usage.recorded"));
    }

    [Fact]
    public async Task Recorded_and_refused_events_count_once_each()
    {
        using var telemetry = new Telemetry();
        using var instruments = new Instruments(telemetry);
        var request = Request();
        await Add(Event(request));
        await Add(Event(request));
        await Add(Event(request, cost: "9")); // a second charge
        await Add(Event(Request()));
        await Add(new NameValueEntry("v", "2"));
        var user = World.Unique("recorder");
        var acl = redis.GetDatabase();
        await acl.ExecuteAsync("ACL", "SETUSER", user, "on", ">test-only", "~" + Stream, "~hydrated", "~budget:*",
            "+eval", "+exists", "+time", "+xinfo", "+hget", "+hset", "+hincrby", "+expire", "+set", "+xrange", "+ping", "+echo", "+hello", "+select");
        await using var recorder = new Recorder(database.AppConnection, $"{RedisConnection},user={user},password=test-only", telemetry);
        await Until(() => Task.FromResult(instruments.Total("usage.refused") >= 2), "the refused");
        await Task.Delay(2000, TestContext.Current.CancellationToken); // the same batch again, because nothing can be deleted
        Assert.Equal((2, 2), (instruments.Total("usage.recorded"), instruments.Total("usage.refused")));
        await acl.ExecuteAsync("ACL", "SETUSER", user, "+xdel");
        await Drained();
        Assert.Equal((2, 2), (instruments.Total("usage.recorded"), instruments.Total("usage.refused")));
    }

    [Fact]
    public async Task Nothing_counts_and_no_span_is_made_without_a_commit()
    {
        using var telemetry = new Telemetry();
        using var instruments = new Instruments(telemetry);
        using var spans = new Spans(telemetry);
        var request = Request();
        await Sql.RunAsync(database.AdminConnection, $"""
            CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RAISE EXCEPTION USING ERRCODE = ''53100''; END';
            CREATE CONSTRAINT TRIGGER refuse AFTER INSERT ON usage_entries DEFERRABLE INITIALLY DEFERRED
                FOR EACH ROW WHEN (NEW.request_id = '{request}') EXECUTE FUNCTION refuse();
            """);
        try
        {
            await Add(Event(request, Sampled));
            await Add(new NameValueEntry("v", "2"));
            await using var recorder = new Recorder(database.AppConnection, RedisConnection, telemetry);
            await Until(() => Task.FromResult(recorder.Problems > 0), "the failed commit");
            Assert.Equal((0, 0), (instruments.Total("usage.recorded"), instruments.Total("usage.refused")));
            Assert.Empty(spans.Ended);
        }
        finally
        {
            await Sql.RunAsync(database.AdminConnection, "DROP TRIGGER refuse ON usage_entries; DROP FUNCTION refuse()");
        }
    }

    [Fact]
    public async Task A_counter_that_did_not_match_the_ledger_counts()
    {
        using var telemetry = new Telemetry();
        using var instruments = new Instruments(telemetry);
        var db = redis.GetDatabase();
        var month = DateTime.UtcNow.ToString("yyyyMM", System.Globalization.CultureInfo.InvariantCulture);
        await Ledger.AddAsync(database.AdminConnection, "t_wrong", Request(), 500, month: month);
        await db.StringSetAsync("hydrated", "1");
        await db.HashSetAsync($"budget:tenant:t_wrong:{month}", "spent", "1");
        await using var recorder = new Recorder(database.AppConnection, RedisConnection, telemetry);
        await Until(() => Task.FromResult(instruments.Total("budget.repaired") > 0), "the repair");
        await Task.Delay(1500, TestContext.Current.CancellationToken);
        Assert.Equal(1, instruments.Total("budget.repaired"));
    }

    [Fact]
    public async Task Counters_that_were_lost_count_as_lost_and_not_as_repaired()
    {
        using var telemetry = new Telemetry();
        using var instruments = new Instruments(telemetry);
        var db = redis.GetDatabase();
        var month = DateTime.UtcNow.ToString("yyyyMM", System.Globalization.CultureInfo.InvariantCulture);
        await using var recorder = new Recorder(database.AppConnection, RedisConnection, telemetry);
        await Until(async () => await db.KeyExistsAsync("hydrated"), "the first start");
        Assert.Equal(0, instruments.Total("budget.lost")); // an empty ledger has nothing to lose
        Assert.Empty(recorder.Logs);

        await Ledger.AddAsync(database.AdminConnection, "t_lost", Request(), 500, month: month);
        await Until(async () => await db.HashGetAsync($"budget:tenant:t_lost:{month}", "spent") == "500", "the counter");
        var repaired = instruments.Total("budget.repaired");
        await db.ExecuteAsync("FLUSHDB");
        await Until(() => Task.FromResult(instruments.Total("budget.lost") > 0), "the loss");
        await Task.Delay(1500, TestContext.Current.CancellationToken);
        Assert.Equal((1, repaired), (instruments.Total("budget.lost"), instruments.Total("budget.repaired")));
        Assert.Contains("Redis had lost", Assert.Single(recorder.Logs).Text);
    }

    [Fact]
    public async Task Only_a_correction_that_was_saved_counts()
    {
        await using var api = new ControlPlaneApi(database.AppConnection);
        var telemetry = api.Services.GetRequiredService<Telemetry>();
        using var instruments = new Instruments(telemetry);
        var world = await World.CreateAsync(api);
        var request = Request();
        await Ledger.AddAsync(database.AdminConnection, world.Tenant, request, 500);
        Task<Reply> Correct(long cost, int attempt = 1) => api.As(ControlPlaneApi.Platform).PostAsync(world.TenantPath + "/usage/corrections",
            new { request_id = request, attempt_no = attempt, cost_micro_usd = cost, reason = "Invoice 7" });

        Assert.Equal(HttpStatusCode.OK, (await Correct(500)).Status); // nothing to change
        Assert.Equal(HttpStatusCode.NotFound, (await Correct(1, attempt: 2)).Status);
        await Sql.RunAsync(database.AdminConnection, $"""
            CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RAISE EXCEPTION USING ERRCODE = ''53100''; END';
            CREATE CONSTRAINT TRIGGER refuse AFTER INSERT ON usage_entries DEFERRABLE INITIALLY DEFERRED
                FOR EACH ROW WHEN (NEW.request_id = '{request}') EXECUTE FUNCTION refuse();
            """);
        try
        {
            Assert.NotEqual(HttpStatusCode.OK, (await Correct(300)).Status);
            Assert.Equal(0, instruments.Total("corrections"));
        }
        finally
        {
            await Sql.RunAsync(database.AdminConnection, "DROP TRIGGER refuse ON usage_entries; DROP FUNCTION refuse()");
        }
        Assert.Equal(HttpStatusCode.OK, (await Correct(300)).Status);
        Assert.Equal(1, instruments.Total("corrections"));
    }

    [Fact]
    public async Task The_age_of_a_waiting_revocation_grows_while_redis_is_away()
    {
        using var telemetry = new Telemetry();
        using var instruments = new Instruments(telemetry);
        await using var api = new ControlPlaneApi(database.AppConnection);
        var world = await World.CreateAsync(api);
        using var cable = new Cable(server.RedisConnection).Reserve();
        await using var relay = new Relay(database.AppConnection, $"{cable.Address},connectTimeout=1000", telemetry);
        await Until(() => Task.FromResult(instruments.Now("revocations.waiting") == 0), "none waiting");
        Assert.Equal(0, instruments.Now("revocations.waiting.age"));

        Assert.Equal(HttpStatusCode.OK, (await api.As(ControlPlaneApi.Platform).PostAsync(world.KeyPath + "/revoke")).Status);
        await Until(() => Task.FromResult(instruments.Now("revocations.waiting") == 1), "one waiting");
        var age = instruments.Now("revocations.waiting.age")!.Value;
        await Task.Delay(2500, TestContext.Current.CancellationToken);
        Assert.True(instruments.Now("revocations.waiting.age") > age + 2);

        cable.Connect();
        await Until(() => Task.FromResult(instruments.Now("revocations.waiting") == 0), "sent");
        Assert.Equal(0, instruments.Now("revocations.waiting.age"));
    }

    [Fact]
    public async Task The_ledger_entry_joins_the_trace_of_its_attempt_once()
    {
        using var telemetry = new Telemetry();
        using var spans = new Spans(telemetry);
        var request = Request();
        var before = DateTime.UtcNow;
        await Add(Event(request, Sampled));
        await Add(Event(request, Sampled));
        await using var recorder = new Recorder(database.AppConnection, RedisConnection, telemetry);
        await Drained();
        await Add(Event(request, Sampled)); // again, in a later batch
        await Drained();

        var span = Assert.Single(spans.Ended);
        Assert.Equal(("ledger.record", ActivityKind.Consumer), (span.OperationName, span.Kind));
        Assert.Equal((TraceId, SpanId), (span.TraceId.ToString(), span.ParentSpanId.ToString()));
        Assert.True(span.HasRemoteParent);
        Assert.InRange(span.StartTimeUtc, before.AddSeconds(-1), DateTime.UtcNow);
        Assert.True(span.Duration > TimeSpan.Zero);
        Assert.Equal(
            [("tollgate.attempt", (object)1), ("tollgate.request_id", request), ("tollgate.usage.kind", "settlement")],
            span.TagObjects.Select(t => (t.Key, t.Value!)).OrderBy(t => t.Key, StringComparer.Ordinal));
    }

    [Fact]
    public async Task A_trace_that_is_broken_or_not_sampled_gives_no_span_and_still_a_charge()
    {
        using var telemetry = new Telemetry();
        using var spans = new Spans(telemetry);
        var events = new Dictionary<string, NameValueEntry[]>();
        void With(JsonNode? trace, bool jsonNull = false)
        {
            var request = Request();
            events.Add(request, Event(request, trace, jsonNull: jsonNull));
        }
        With(null); // absent
        With(null, jsonNull: true);
        With(7);
        With(new JsonObject { ["a"] = 1 });
        With("");
        With("canary");
        With(Sampled + "\n");
        With(Sampled.ToUpperInvariant());
        With($"00-{new string('0', 32)}-{SpanId}-01");
        With($"00-{TraceId}-{new string('0', 16)}-01");
        With($"01-{TraceId}-{SpanId}-01");
        With($"00-{TraceId}-{SpanId}-00"); // not sampled
        // Text that cannot become a string. It must not stop the batch.
        var lone = Request();
        events.Add(lone, [.. Event(lone, "x").Select(f => f.Name == "attempt"
            ? new NameValueEntry(f.Name, ((string)f.Value!).Replace("\"x\"", "\"\\ud800\"", StringComparison.Ordinal))
            : f)]);
        foreach (var fields in events.Values)
        {
            await Add(fields);
        }
        await using var recorder = new Recorder(database.AppConnection, RedisConnection, telemetry);
        await Drained();
        foreach (var request in events.Keys)
        {
            Assert.Equal(1, await Charged(request));
        }
        Assert.Empty(spans.Ended);
        Assert.Empty(await Read("SELECT reason FROM usage_rejects"));
    }

    /// <summary>Takes what is sent over OTLP, as Prometheus and Jaeger would.</summary>
    private sealed class Collector : IDisposable
    {
        private readonly HttpListener listener = new();

        public string Address { get; }
        public ConcurrentQueue<(string Path, string? Type, string Body)> Received { get; } = [];

        public Collector()
        {
            var free = new System.Net.Sockets.TcpListener(IPAddress.Loopback, 0);
            free.Start();
            Address = $"http://127.0.0.1:{((IPEndPoint)free.LocalEndpoint).Port}";
            free.Stop();
            listener.Prefixes.Add(Address + "/");
            listener.Start();
            _ = ServeAsync();
        }

        private async Task ServeAsync()
        {
            try
            {
                while (true)
                {
                    var call = await listener.GetContextAsync();
                    using var body = new MemoryStream();
                    await call.Request.InputStream.CopyToAsync(body);
                    // Text in protobuf is plain UTF-8, so it can be searched.
                    Received.Enqueue((call.Request.Url!.AbsolutePath, call.Request.ContentType, Encoding.UTF8.GetString(body.ToArray())));
                    call.Response.Close();
                }
            }
            catch (Exception error) when (error is HttpListenerException or ObjectDisposedException or InvalidOperationException)
            {
                // Closed.
            }
        }

        public bool Got(string path, string text) => Received.Any(r => r.Path == path && r.Body.Contains(text, StringComparison.Ordinal));

        public void Dispose() => listener.Close();
    }

    private sealed class Exporting(string database, Dictionary<string, string> settings) : IAsyncDisposable
    {
        private readonly ControlPlaneApi inner = new(database);
        private Microsoft.AspNetCore.Mvc.Testing.WebApplicationFactory<Program>? api;

        public Microsoft.AspNetCore.Mvc.Testing.WebApplicationFactory<Program> Api => api ??= inner.WithWebHostBuilder(host =>
        {
            foreach (var (name, value) in settings)
            {
                host.UseSetting(name, value);
            }
        });

        public async ValueTask DisposeAsync()
        {
            await Api.DisposeAsync();
            await inner.DisposeAsync();
        }
    }

    private Exporting Start(params (string Name, string Value)[] settings) =>
        new(database.AppConnection, settings.ToDictionary(s => s.Name, s => s.Value));

    [Fact]
    public async Task Without_an_endpoint_nothing_is_set_up()
    {
        await using var app = Start();
        using var http = app.Api.CreateClient();
        Assert.Equal(HttpStatusCode.OK, (await http.GetAsync("/livez")).StatusCode);
        Assert.Null(app.Api.Services.GetService<MeterProvider>());
        Assert.Null(app.Api.Services.GetService<TracerProvider>());
    }

    [Fact]
    public async Task With_an_endpoint_metrics_and_traces_arrive_without_secrets()
    {
        using var collector = new Collector();
        await using var app = Start(("OTEL_EXPORTER_OTLP_ENDPOINT", collector.Address), ("OTEL_METRIC_EXPORT_INTERVAL", "200"),
            ("OTEL_BSP_SCHEDULE_DELAY", "100"), ("OTEL_TRACES_SAMPLER", "always_on"), ("ConnectionStrings:Redis", RedisConnection));
        using var http = app.Api.CreateClient();
        using var request = new HttpRequestMessage(HttpMethod.Get, "/admin/v1/tenants/canary-path?secret=canary-query");
        request.Headers.TryAddWithoutValidation("Authorization", "Bearer canary-token");
        request.Headers.TryAddWithoutValidation("Cookie", "session=canary-cookie");
        request.Headers.TryAddWithoutValidation("User-Agent", "canary-agent");
        request.Headers.TryAddWithoutValidation("traceparent", Sampled);
        request.Headers.TryAddWithoutValidation("tracestate", "canary=state");
        await http.SendAsync(request);
        await http.GetAsync("/livez");
        await Until(() => Task.FromResult(collector.Got("/v1/metrics", "tollgate-control-plane") && collector.Got("/v1/traces", "Microsoft.AspNetCore")), "both");
        await Task.Delay(500, TestContext.Current.CancellationToken);
        foreach (var meter in new[] { "Microsoft.AspNetCore.Hosting", "Npgsql", "System.Runtime", Telemetry.Name })
        {
            await Until(() => Task.FromResult(collector.Got("/v1/metrics", meter)), meter);
        }
        Assert.All(collector.Received, r => Assert.Equal("application/x-protobuf", r.Type));
        // Other tests in this process have connections without a name, so this cannot ask that no address is there.
        Assert.True(collector.Got("/v1/metrics", "tollgate-db"), "the connections have no name");
        Assert.True(collector.Got("/v1/traces", "/admin/v1/tenants/{tenant}"), "no span has its route");
        foreach (var canary in new[] { "canary-query", "canary-token", "canary-cookie", "canary-agent", "canary=state" })
        {
            Assert.DoesNotContain(collector.Received, r => r.Body.Contains(canary, StringComparison.Ordinal));
        }
    }

    [Fact]
    public async Task An_endpoint_for_metrics_only_is_used_as_given()
    {
        using var collector = new Collector();
        await using var app = Start(("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", collector.Address + "/own/path"), ("OTEL_METRIC_EXPORT_INTERVAL", "200"));
        using var http = app.Api.CreateClient();
        await http.GetAsync("/livez");
        await Until(() => Task.FromResult(collector.Got("/own/path", "tollgate-control-plane")), "metrics");
        Assert.Null(app.Api.Services.GetService<TracerProvider>());
    }

    [Fact]
    public async Task Only_a_part_of_the_requests_is_traced()
    {
        using var collector = new Collector();
        await using var app = Start(("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", collector.Address + "/v1/traces"), ("OTEL_BSP_SCHEDULE_DELAY", "100"));
        using var http = app.Api.CreateClient();
        Assert.Null(app.Api.Services.GetService<MeterProvider>());
        for (var i = 0; i < 400; i++)
        {
            using var request = new HttpRequestMessage(HttpMethod.Get, "/livez");
            if (i % 2 == 0) // anybody can send this header, so it must not decide
            {
                request.Headers.Add("traceparent", $"00-{ActivityTraceId.CreateRandom()}-{SpanId}-01");
            }
            await http.SendAsync(request);
        }
        await Task.Delay(1500, TestContext.Current.CancellationToken);
        var traced = collector.Received.Sum(r => r.Body.Split("url.path").Length - 1);
        Assert.InRange(traced, 10, 90); // about 40
    }

    [Fact]
    public async Task An_entry_follows_the_decision_of_the_gateway()
    {
        using var collector = new Collector();
        await using var app = Start(("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", collector.Address + "/v1/traces"), ("OTEL_BSP_SCHEDULE_DELAY", "100"),
            ("ConnectionStrings:Redis", RedisConnection));
        using var http = app.Api.CreateClient();
        var requests = Enumerable.Range(0, 40).Select(_ => Request()).ToList();
        foreach (var request in requests)
        {
            await Add(Event(request, $"00-{ActivityTraceId.CreateRandom()}-{SpanId}-01"));
        }
        await Drained();
        await Until(() => Task.FromResult(requests.All(r => collector.Got("/v1/traces", r))), "every entry");
    }

    [Fact]
    public async Task A_collector_that_is_away_stops_nothing()
    {
        await using var app = Start(("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1"), ("OTEL_METRIC_EXPORT_INTERVAL", "100"),
            ("OTEL_BSP_SCHEDULE_DELAY", "100"), ("OTEL_TRACES_SAMPLER", "always_on"));
        using var http = app.Api.CreateClient();
        for (var i = 0; i < 5; i++)
        {
            Assert.Equal(HttpStatusCode.OK, (await http.GetAsync("/readyz")).StatusCode);
            await Task.Delay(100, TestContext.Current.CancellationToken);
        }
    }
}
