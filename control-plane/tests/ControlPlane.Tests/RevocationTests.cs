using System.Collections.Concurrent;
using System.Net;
using System.Net.Sockets;
using Microsoft.Extensions.Configuration;
using Microsoft.Extensions.Logging;
using StackExchange.Redis;
using Tollgate.ControlPlane.Revocation;

namespace Tollgate.ControlPlane.Tests;

/// <summary>From a change in PostgreSQL to a marker in Redis. A database of its own, because a relay sends what it finds.</summary>
public sealed class RevocationTests(PostgresServer server, RoutingDatabase database) : IClassFixture<RoutingDatabase>, IAsyncLifetime
{
    private ConnectionMultiplexer redis = null!;

    private Client Platform => database.Api.As(ControlPlaneApi.Platform);

    public async ValueTask InitializeAsync() => redis = await ConnectionMultiplexer.ConnectAsync(server.RedisConnection);

    public ValueTask DisposeAsync() => redis.DisposeAsync();

    /// <summary>The relay alone, as one more control plane would run it.</summary>
    private sealed class Relay : IAsyncDisposable, ILogger<RevocationRelay>
    {
        private readonly RevocationRelay relay;

        public Relay(string database, string? redis)
        {
            relay = new RevocationRelay(new ConfigurationBuilder().AddInMemoryCollection(new Dictionary<string, string?>
            {
                ["ConnectionStrings:ControlPlane"] = database,
                ["ConnectionStrings:Redis"] = redis,
            }).Build(), this);
            relay.StartAsync(CancellationToken.None).GetAwaiter().GetResult();
        }

        public ConcurrentQueue<(LogLevel Level, string Text)> Logs { get; } = [];
        public bool Running => !relay.ExecuteTask!.IsCompleted;
        public int Problems => Logs.Count(l => l.Level >= LogLevel.Warning);

        public async ValueTask DisposeAsync()
        {
            await relay.StopAsync(CancellationToken.None);
            relay.Dispose();
        }

        public IDisposable? BeginScope<TState>(TState state) where TState : notnull => null;
        public bool IsEnabled(LogLevel logLevel) => true;
        public void Log<TState>(LogLevel logLevel, EventId eventId, TState state, Exception? exception, Func<TState, Exception?, string> formatter) =>
            Logs.Enqueue((logLevel, $"{formatter(state, exception)} {exception}"));
    }

    /// <summary>A network to Redis that can be cut.</summary>
    private sealed class Cable(string target) : IDisposable
    {
        private readonly ConcurrentBag<TcpClient> open = [];
        private TcpListener? listener;
        private int port;

        public string Address => $"127.0.0.1:{port}";

        /// <summary>Takes a free port. Nothing listens on it before <see cref="Connect"/>.</summary>
        public Cable Reserve()
        {
            Connect();
            Cut();
            return this;
        }

        public void Connect()
        {
            listener = new TcpListener(IPAddress.Loopback, port);
            listener.Start();
            port = ((IPEndPoint)listener.LocalEndpoint).Port;
            _ = AcceptAsync(listener);
        }

        public void Cut()
        {
            listener?.Stop();
            while (open.TryTake(out var client))
            {
                client.Dispose();
            }
        }

        private async Task AcceptAsync(TcpListener from)
        {
            try
            {
                while (true)
                {
                    TcpClient near = await from.AcceptTcpClientAsync(), far = new();
                    open.Add(near);
                    open.Add(far);
                    await far.ConnectAsync(IPEndPoint.Parse(target));
                    _ = CopyAsync(near, far);
                    _ = CopyAsync(far, near);
                }
            }
            catch (Exception error) when (error is SocketException or ObjectDisposedException or InvalidOperationException)
            {
                // Cut.
            }
        }

        private static async Task CopyAsync(TcpClient from, TcpClient to)
        {
            try
            {
                await from.GetStream().CopyToAsync(to.GetStream());
            }
            catch (Exception error) when (error is IOException or ObjectDisposedException or InvalidOperationException)
            {
                // Cut.
            }
            from.Dispose();
            to.Dispose();
        }

        public void Dispose() => Cut();
    }

    private static async Task Until(Func<Task<bool>> condition, string what, int seconds = 15)
    {
        for (var end = DateTime.UtcNow.AddSeconds(seconds); !await condition(); await Task.Delay(50))
        {
            Assert.True(DateTime.UtcNow < end, "Not in time: " + what);
        }
    }

    private Task<bool> Marked(string scope, string id) => redis.GetDatabase().KeyExistsAsync($"revoked:{scope}:{id}");

    private Task<List<string>> Rows(string id, string columns = "topic || ' ' || payload::text") =>
        Sql.ReadAsync(database.AdminConnection, $"SELECT {columns} FROM outbox WHERE payload->>'id' = '{id}' ORDER BY id");

    private Task Sent(string id) => Until(async () => !(await Rows(id, "sent_at IS NULL")).Contains("True"), "sent");

    private async Task SetStatus(string path, string status)
    {
        var reply = await Platform.PatchAsync(path, new { status }, (await Platform.GetAsync(path)).ETag);
        Assert.True(reply.Status == HttpStatusCode.OK, reply.Text);
    }

    [Fact]
    public async Task Only_a_change_that_stops_or_starts_requests_leaves_a_message()
    {
        var world = await World.CreateAsync(database.Api);
        await Platform.PatchAsync(world.ProjectPath, new { name = "Renamed" }, "\"1\"");
        await Platform.PatchAsync(world.TenantPath, new { status = "active" }, "\"1\"");
        await Platform.PostAsync(world.KeyPath + "/rotate", new { });
        foreach (var id in new[] { world.Tenant, world.Project, world.Key })
        {
            Assert.Empty(await Rows(id));
        }

        foreach (var (scope, id, path) in new[] { ("project", world.Project, world.ProjectPath), ("tenant", world.Tenant, world.TenantPath) })
        {
            await SetStatus(path, "disabled");
            await SetStatus(path, "active");
            var payload = $$"""{"id": "{{id}}", "scope": "{{scope}}"}""";
            Assert.Equal([$"revoked {payload}", $"restored {payload}"], await Rows(id));
        }
        await Platform.PostAsync(world.KeyPath + "/revoke");
        await Platform.PostAsync(world.KeyPath + "/revoke");
        Assert.Equal([$$"""revoked {"id": "{{world.Key}}", "scope": "key"}"""], await Rows(world.Key));
    }

    [Theory]
    [InlineData("outbox", "INSERT")]
    [InlineData("policy_counter", "UPDATE")] // used after the message was added
    public async Task The_change_and_its_message_are_saved_together_or_not_at_all(string table, string right)
    {
        var (app, admin) = await server.NewDatabaseAsync("together_" + table);
        await using var api = new ControlPlaneApi(app);
        var world = await World.CreateAsync(api);
        await Sql.RunAsync(admin, $"REVOKE {right} ON {table} FROM tollgate_app");
        Task<List<string>> State() => Sql.ReadAsync(admin, """
            SELECT status FROM tenants UNION ALL SELECT status FROM projects UNION ALL SELECT coalesce(revoked_at::text, 'valid') FROM api_keys
            UNION ALL SELECT topic FROM outbox UNION ALL SELECT action FROM audit_events
            """);
        var before = await State();
        var platform = api.As(ControlPlaneApi.Platform);
        Assert.Equal(HttpStatusCode.InternalServerError, (await platform.PostAsync(world.KeyPath + "/revoke")).Status);
        Assert.Equal(HttpStatusCode.InternalServerError, (await platform.PatchAsync(world.ProjectPath, new { status = "disabled" }, "\"1\"")).Status);
        Assert.Equal(HttpStatusCode.InternalServerError, (await platform.PatchAsync(world.TenantPath, new { status = "disabled" }, "\"1\"")).Status);
        Assert.Equal(before, await State());
    }

    [Fact]
    public async Task The_control_plane_marks_what_must_stop_and_removes_the_mark()
    {
        await using var api = new ControlPlaneApi(database.AppConnection, redis: server.RedisConnection);
        using var http = api.CreateClient(); // starts it
        var world = await World.CreateAsync(database.Api);
        await Platform.PostAsync(world.KeyPath + "/revoke");
        await SetStatus(world.ProjectPath, "disabled");
        await SetStatus(world.TenantPath, "disabled");
        foreach (var (scope, id) in new[] { ("key", world.Key), ("project", world.Project), ("tenant", world.Tenant) })
        {
            await Until(() => Marked(scope, id), scope);
            var life = await redis.GetDatabase().KeyTimeToLiveAsync($"revoked:{scope}:{id}");
            Assert.InRange(life!.Value, TimeSpan.FromHours(23.9), TimeSpan.FromHours(24));
        }
        await SetStatus(world.ProjectPath, "active");
        await SetStatus(world.TenantPath, "active");
        await Until(async () => !await Marked("project", world.Project) && !await Marked("tenant", world.Tenant), "restored");
        Assert.True(await Marked("key", world.Key));
    }

    [Fact]
    public async Task Messages_are_sent_in_order_also_when_they_are_sent_again()
    {
        World back = await World.CreateAsync(database.Api), gone = await World.CreateAsync(database.Api);
        foreach (var status in new[] { "disabled", "active" })
        {
            await SetStatus(back.ProjectPath, status);
            await SetStatus(gone.ProjectPath, status);
        }
        await SetStatus(gone.ProjectPath, "disabled");
        // The later number is stored first, so the order must come from the number and not from the table.
        var swapped = World.Unique("swapped");
        foreach (var (id, topic) in new[] { (9_000_002, "restored"), (9_000_001, "revoked") })
        {
            await Sql.RunAsync(database.AdminConnection, "INSERT INTO outbox (id, topic, payload, created_at) OVERRIDING SYSTEM VALUE " +
                $$"""VALUES ({{id}}, '{{topic}}', '{"scope": "key", "id": "{{swapped}}"}', now())""");
        }

        await using var relay = new Relay(database.AppConnection, server.RedisConnection);
        for (var round = 0; round < 2; round++)
        {
            foreach (var id in new[] { back.Project, gone.Project, swapped })
            {
                await Sent(id);
            }
            Assert.False(await Marked("project", back.Project));
            Assert.True(await Marked("project", gone.Project));
            Assert.False(await Marked("key", swapped));
            // What a crash after Redis and before the commit leaves behind.
            await Sql.RunAsync(database.AdminConnection, "UPDATE outbox SET sent_at = NULL");
        }
        Assert.Equal(0, relay.Problems);
    }

    [Fact]
    public async Task Without_redis_messages_wait_and_nothing_else_stops()
    {
        World first = await World.CreateAsync(database.Api), second = await World.CreateAsync(database.Api);
        using var cable = new Cable(server.RedisConnection).Reserve();
        await using var relay = new Relay(database.AppConnection, $"{cable.Address},password=canary-secret,connectTimeout=1000");
        Assert.Equal(HttpStatusCode.OK, (await Platform.PostAsync(first.KeyPath + "/revoke")).Status);
        await Until(() => Task.FromResult(relay.Problems > 0), "the problem in the log");
        await Task.Delay(2000, TestContext.Current.CancellationToken); // several more attempts
        Assert.Equal(["True"], await Rows(first.Key, "sent_at IS NULL"));
        var problem = Assert.Single(relay.Logs, l => l.Level >= LogLevel.Warning).Text;
        Assert.Contains("Redis", problem, StringComparison.Ordinal);
        Assert.DoesNotContain("canary", problem, StringComparison.Ordinal);
        Assert.DoesNotContain("127.0.0.1", problem, StringComparison.Ordinal);

        cable.Connect();
        await Until(() => Marked("key", first.Key), "the first marker");
        await Sent(first.Key);

        cable.Cut();
        await Platform.PostAsync(second.KeyPath + "/revoke");
        await Task.Delay(1500, TestContext.Current.CancellationToken);
        Assert.Equal(["True"], await Rows(second.Key, "sent_at IS NULL"));
        cable.Connect();
        await Until(() => Marked("key", second.Key), "the second marker");
        Assert.True(relay.Running);
        Assert.Equal(1, relay.Problems); // the second outage began within the same minute
    }

    [Fact]
    public async Task Without_postgresql_the_relay_keeps_trying()
    {
        await using var relay = new Relay("Host=127.0.0.1;Port=1;Username=x;Password=canary-secret;Timeout=2", server.RedisConnection);
        await Until(() => Task.FromResult(relay.Problems > 0), "the problem in the log");
        await Task.Delay(2000, TestContext.Current.CancellationToken);
        Assert.True(relay.Running);
        var problem = Assert.Single(relay.Logs).Text;
        Assert.Contains("PostgreSQL", problem, StringComparison.Ordinal);
        Assert.DoesNotContain("canary", problem, StringComparison.Ordinal);
    }

    [Fact]
    public async Task Without_a_setting_the_relay_says_so_once_and_does_not_run()
    {
        await using var relay = new Relay(database.AppConnection, "");
        await Until(() => Task.FromResult(!relay.Running), "the end");
        Assert.Equal(LogLevel.Warning, Assert.Single(relay.Logs).Level);
    }

    [Fact]
    public async Task Only_one_relay_sends_at_a_time()
    {
        var world = await World.CreateAsync(database.Api);
        await using var one = new Relay(database.AppConnection, server.RedisConnection);
        await using var two = new Relay(database.AppConnection, server.RedisConnection);
        await using (var other = await OpenTransaction.StartAsync(database.AdminConnection, """
            INSERT INTO outbox (topic, payload, created_at, sent_at)
            SELECT 'restored', '{"scope": "key", "id": "held"}', now(), now() FROM pg_advisory_xact_lock(7655001)
            """))
        {
            await Platform.PostAsync(world.KeyPath + "/revoke");
            await Task.Delay(1500, TestContext.Current.CancellationToken);
            Assert.Equal(["True"], await Rows(world.Key, "sent_at IS NULL"));
            Assert.False(await Marked("key", world.Key));
        }
        await Until(() => Marked("key", world.Key), "the marker");

        for (var i = 0; i < 12; i++)
        {
            await SetStatus(world.ProjectPath, i % 2 == 0 ? "disabled" : "active");
        }
        await Sent(world.Project);
        Assert.False(await Marked("project", world.Project));
        Assert.Equal(0, one.Problems + two.Problems);
    }

    [Fact]
    public async Task Old_messages_are_deleted_only_after_they_were_sent()
    {
        var name = World.Unique("old");
        async Task Add(string id, string created, string sent) => await Sql.RunAsync(database.AdminConnection,
            $$"""INSERT INTO outbox (topic, payload, created_at, sent_at) VALUES ('revoked', '{"scope": "key", "id": "{{name}}{{id}}"}', now() - interval '{{created}}', {{sent}})""");
        await Add("a", "40 days", "now() - interval '31 days'");
        await Add("b", "40 days", "now() - interval '29 days'");
        await Add("c", "40 days", "NULL");
        await using var relay = new Relay(database.AppConnection, server.RedisConnection);
        await Until(async () => (await Rows(name + "a")).Count == 0, "the deletion");
        Assert.Single(await Rows(name + "b"));
        await Sent(name + "c");
        Assert.Single(await Rows(name + "c"));
        // Its life starts when it is sent, not when the key was revoked.
        Assert.InRange((await redis.GetDatabase().KeyTimeToLiveAsync($"revoked:key:{name}c"))!.Value, TimeSpan.FromHours(23.9), TimeSpan.FromHours(24));
    }

    [Fact]
    public async Task The_relay_needs_only_a_few_harmless_redis_commands()
    {
        var user = World.Unique("relay");
        await redis.GetDatabase().ExecuteAsync("ACL", "SETUSER", user, "on", ">test-only", "~revoked:*", "+set", "+del", "+ping", "+echo", "+hello");
        await using var relay = new Relay(database.AppConnection, $"{server.RedisConnection},user={user},password=test-only");
        var world = await World.CreateAsync(database.Api);
        await SetStatus(world.ProjectPath, "disabled");
        await Until(() => Marked("project", world.Project), "the marker");
        await SetStatus(world.ProjectPath, "active");
        await Until(async () => !await Marked("project", world.Project), "restored");
        Assert.Equal(0, relay.Problems);
        var entries = (RedisResult[])(await redis.GetDatabase().ExecuteAsync("ACL", "LOG"))!;
        Assert.DoesNotContain(entries, e => ((RedisResult[])e!).Any(v => v.Resp2Type == ResultType.BulkString && (string?)v == user));
    }
}
