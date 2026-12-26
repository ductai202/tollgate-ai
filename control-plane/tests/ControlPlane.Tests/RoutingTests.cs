using System.Data.Common;
using System.Net;
using System.Text.Json;
using System.Text.Json.Nodes;
using Microsoft.EntityFrameworkCore;
using Microsoft.EntityFrameworkCore.Diagnostics;
using Microsoft.Extensions.DependencyInjection;
using Tollgate.ControlPlane.Access;
using Tollgate.ControlPlane.Data;
using Tollgate.ControlPlane.Routing;
using Tollgate.ControlPlane.Snapshots;

namespace Tollgate.ControlPlane.Tests;

/// <summary>A database of its own for a class of tests, because the routing and the policy version are shared by all tenants.</summary>
public sealed class RoutingDatabase(PostgresServer server) : IAsyncLifetime
{
    public ControlPlaneApi Api { get; private set; } = null!;
    public string AdminConnection { get; private set; } = "";
    public string AppConnection { get; private set; } = "";

    public async ValueTask InitializeAsync()
    {
        (AppConnection, AdminConnection) = await server.NewDatabaseAsync($"routing_{Guid.NewGuid():N}");
        Api = new ControlPlaneApi(AppConnection);
    }

    /// <summary>What a gateway would get now.</summary>
    public async Task<Snapshot> Compile()
    {
        await using var scope = Api.Services.CreateAsyncScope();
        var db = scope.ServiceProvider.GetRequiredService<ControlPlaneDb>();
        return SnapshotCompiler.Compile(await SnapshotReader.ReadAsync(db, CancellationToken.None), DateTimeOffset.UtcNow);
    }

    public ValueTask DisposeAsync() => Api.DisposeAsync();
}

/// <summary>Drafts, publishing, rollback, and what a gateway would get.</summary>
public sealed class RoutingTests(RoutingDatabase database) : IClassFixture<RoutingDatabase>
{
    private Client Platform => database.Api.As(ControlPlaneApi.Platform);

    private static object Deployment(string id, long price = 1_000_000) => new
    {
        id,
        provider = "openai",
        region = "eu",
        base_url = "https://api.openai.com",
        upstream_model = "model-1",
        credential_ref = "openai-eu",
        retention = "zero",
        context_tokens = 128_000,
        capabilities = new[] { "tools" },
        price = new { input_micro_usd_per_mtok = price, output_micro_usd_per_mtok = 4_000_000 },
    };

    private static object Alias(string name, string deployment = "d_1") => new
    {
        name,
        strategy = "static",
        default_max_output_tokens = 1024,
        retry_uncertain = false,
        deployments = new[] { new { id = deployment, priority = 1 } },
    };

    /// <summary>One deployment, d_1, with the given aliases. A random model name makes it differ from all others.</summary>
    private static object Routing(params string[] aliases) => new
    {
        deployments = new[] { Deployment("d_1"), Deployment("d_" + Guid.NewGuid().ToString("N")) },
        aliases = aliases.Select(a => Alias(a)).ToArray(),
    };

    private async Task SaveDraft(object routing)
    {
        var saved = await Platform.SendAsync("PUT", "/routing/draft", routing, (await Platform.GetAsync("/routing/draft")).ETag);
        Assert.True(saved.Status == HttpStatusCode.OK, saved.Text);
    }

    private async Task<long?> CurrentVersion() =>
        (await Platform.GetAsync("/routing/draft/changes")).Json.GetProperty("current_version") is { ValueKind: JsonValueKind.Number } v ? v.GetInt64() : null;

    private async Task<long> Publish(object routing)
    {
        await SaveDraft(routing);
        var draft = await Platform.GetAsync("/routing/draft/changes");
        var reply = await Platform.SendAsync("POST", "/routing/draft/publish", new { current_version = await CurrentVersion() }, draft.ETag);
        Assert.True(reply.Status == HttpStatusCode.Created, reply.Text);
        return reply.Json.GetProperty("version").GetInt64();
    }

    private Task<Snapshot> Compile() => database.Compile();

    private async Task<(World World, Client Admin)> WorldWith(params string[] aliases)
    {
        var world = await World.CreateAsync(database.Api);
        var tenant = await Platform.GetAsync(world.TenantPath);
        Assert.Equal(HttpStatusCode.OK, (await Platform.PatchAsync(world.TenantPath, new { allowed_aliases = aliases }, tenant.ETag)).Status);
        var admin = database.Api.As(world.Admin);
        var patched = await admin.PatchAsync(world.KeyPath, new { aliases }, "\"1\"");
        Assert.True(patched.Status == HttpStatusCode.OK, patched.Text);
        return (world, admin);
    }

    private async Task<IReadOnlyList<string>?> AliasesOf(string key) => (await Compile()).Keys.SingleOrDefault(k => k.Id == key)?.Aliases;

    [Fact]
    public async Task A_draft_changes_nothing_until_it_is_published()
    {
        await Publish(Routing("chat"));
        var before = await Compile();
        await SaveDraft(Routing("chat", "extra"));
        Assert.Equal(before.ToJson(), (await Compile()).ToJson());

        var changes = await Platform.GetAsync("/routing/draft/changes");
        var added = changes.Json.GetProperty("changes").EnumerateArray().Single(c => c.GetProperty("id").GetString() == "extra");
        Assert.Equal("alias", added.GetProperty("kind").GetString());
        Assert.Equal(JsonValueKind.Null, added.GetProperty("from").ValueKind);

        var published = await Platform.SendAsync("POST", "/routing/draft/publish", new { current_version = await CurrentVersion() }, changes.ETag);
        Assert.Equal(HttpStatusCode.Created, published.Status);
        var after = await Compile();
        Assert.Equal(published.Json.GetProperty("version").GetInt64(), after.Version);
        Assert.True(after.Version > before.Version);
        Assert.Contains(after.Aliases, a => a.Name == "extra");
        Assert.Empty((await Platform.GetAsync("/routing/draft/changes")).Json.GetProperty("changes").EnumerateArray());
    }

    [Fact]
    public async Task Publishing_needs_the_versions_the_administrator_looked_at()
    {
        await Publish(Routing("chat"));
        await SaveDraft(Routing("chat", "new"));
        var seen = await Platform.GetAsync("/routing/draft/changes");
        var version = seen.Json.GetProperty("current_version").GetInt64();
        Task<Reply> Send(long? current, string? etag) => Platform.SendAsync("POST", "/routing/draft/publish", new { current_version = current }, etag);

        Assert.Equal(HttpStatusCode.PreconditionRequired, (await Send(version, null)).Status);
        Assert.Equal(HttpStatusCode.PreconditionFailed, (await Send(version, "\"0\"")).Status);
        Assert.Equal(HttpStatusCode.Conflict, (await Send(version - 1, seen.ETag)).Status);
        Assert.Equal(HttpStatusCode.Conflict, (await Send(null, seen.ETag)).Status);
        Assert.Equal(version, await CurrentVersion());

        var together = await Task.WhenAll(Enumerable.Range(0, 5).Select(_ => Send(version, seen.ETag)));
        Assert.Single(together, r => r.Status == HttpStatusCode.Created);
        Assert.Equal(4, together.Count(r => r.Status == HttpStatusCode.Conflict));
        Assert.Equal(HttpStatusCode.Conflict, (await Send(await CurrentVersion(), seen.ETag)).Status); // nothing left to publish
    }

    [Fact]
    public async Task A_rollback_restores_routing_but_no_key_and_no_tenant_rule()
    {
        var old = await Publish(Routing("chat", "legacy"));
        var (world, admin) = await WorldWith("chat");
        await Publish(Routing("chat"));
        await admin.PostAsync(world.KeyPath + "/revoke");
        var tenant = await Platform.GetAsync(world.TenantPath);
        await Platform.PatchAsync(world.TenantPath, new { allowed_regions = new[] { "us" } }, tenant.ETag);

        var preview = await Platform.GetAsync($"/routing/versions/{old}/changes");
        Assert.Contains(preview.Json.GetProperty("changes").EnumerateArray(), c => c.GetProperty("id").GetString() == "legacy");
        var before = await Compile();
        var reply = await Platform.PostAsync($"/routing/versions/{old}/rollback", new { current_version = preview.Json.GetProperty("current_version").GetInt64() });
        Assert.Equal(HttpStatusCode.Created, reply.Status);
        Assert.Equal(old.ToString(System.Globalization.CultureInfo.InvariantCulture), reply["rolled_back_from"]);

        var after = await Compile();
        Assert.True(after.Version > before.Version);
        Assert.Contains(after.Aliases, a => a.Name == "legacy");
        Assert.DoesNotContain(after.Keys, k => k.Id == world.Key);
        Assert.Equal(["us"], after.Tenants.Single(t => t.Id == world.Tenant).AllowedRegions);
        Assert.Equal(HttpStatusCode.Conflict, (await Platform.PostAsync($"/routing/versions/{old}/rollback", new { current_version = old })).Status);
    }

    [Fact]
    public async Task A_price_keeps_its_version_until_it_changes()
    {
        async Task<Dictionary<string, long>> Versions() => (await Compile()).Deployments.ToDictionary(d => d.Id, d => d.Price.Version!.Value);
        object With(long price, string alias) => new { deployments = new[] { Deployment("d_1", price), Deployment("d_2") }, aliases = new[] { Alias(alias) } };
        await Publish(With(1_000_001, World.Unique("a")));
        var first = await Versions();
        await Publish(With(1_000_001, World.Unique("b")));
        Assert.Equal(first, await Versions());
        var changed = await Publish(With(2_000_000, World.Unique("c")));
        var last = await Versions();
        Assert.Equal(changed, last["d_1"]);
        Assert.Equal(first["d_2"], last["d_2"]);
        Assert.Equal(HttpStatusCode.BadRequest, (await Platform.SendAsync("PUT", "/routing/draft",
            JsonSerializer.Serialize(new { deployments = (await Compile()).Deployments, aliases = Array.Empty<object>() }, RoutingDocument.Json), "\"1\"")).Status);
    }

    [Fact]
    public async Task A_key_gets_only_what_key_tenant_and_routing_all_allow()
    {
        await Publish(Routing("chat", "large"));
        var (world, admin) = await WorldWith("chat", "large");
        Assert.Equal(["chat", "large"], await AliasesOf(world.Key));

        Assert.Equal(HttpStatusCode.BadRequest, (await admin.PatchAsync(world.KeyPath, new { aliases = new[] { "secret-model" } }, "\"2\"")).Status);
        Assert.Equal(HttpStatusCode.BadRequest, (await admin.PostAsync(world.ProjectPath + "/keys", new { name = "x", aliases = new[] { "secret-model" } })).Status);
        var tenant = await Platform.GetAsync(world.TenantPath);
        Assert.Equal(HttpStatusCode.BadRequest, (await Platform.PatchAsync(world.TenantPath, new { allowed_aliases = new[] { "secret-model" } }, tenant.ETag)).Status);

        tenant = await Platform.PatchAsync(world.TenantPath, new { allowed_aliases = new[] { "large" } }, tenant.ETag);
        Assert.Equal(["large"], await AliasesOf(world.Key));
        await Publish(Routing("chat"));
        Assert.Equal([], await AliasesOf(world.Key));

        // A name that left the routing does not block other edits, and works again when it returns.
        Assert.Equal(HttpStatusCode.OK, (await Platform.PatchAsync(world.TenantPath, new { allowed_aliases = new[] { "large", "chat" } }, tenant.ETag)).Status);
        Assert.Equal(["chat"], await AliasesOf(world.Key));
        await Publish(Routing("chat", "large"));
        Assert.Equal(["chat", "large"], await AliasesOf(world.Key));

        var successor = await admin.PostAsync(world.KeyPath + "/rotate", new { });
        Assert.Equal(["chat", "large"], await AliasesOf(successor["id"]));
        var bare = await admin.PostAsync(world.ProjectPath + "/keys", new { name = "bare" });
        Assert.Equal([], await AliasesOf(bare["id"]));
    }

    [Fact]
    public async Task Pausing_and_revoking_take_effect_without_publishing()
    {
        await Publish(Routing("chat"));
        var (world, admin) = await WorldWith("chat");
        async Task Expect(bool works, Func<Task<Reply>> change)
        {
            var before = (await Compile()).Version;
            var reply = await change();
            Assert.True(reply.Status == HttpStatusCode.OK, reply.Text);
            var after = await Compile();
            Assert.Equal(works, after.Keys.Any(k => k.Id == world.Key));
            Assert.True(after.Version > before);
        }
        async Task<Reply> Set(string path, string status) => await Platform.PatchAsync(path, new { status }, (await Platform.GetAsync(path)).ETag);

        await Expect(false, () => Set(world.ProjectPath, "disabled"));
        await Expect(true, () => Set(world.ProjectPath, "active"));
        await Expect(false, () => Set(world.TenantPath, "disabled"));
        Assert.DoesNotContain((await Compile()).Tenants, t => t.Id == world.Tenant);
        await Expect(true, () => Set(world.TenantPath, "active"));
        await Expect(false, () => admin.PostAsync(world.KeyPath + "/revoke"));
        Assert.Equal(HttpStatusCode.Conflict, (await admin.PatchAsync(world.KeyPath, new { aliases = Array.Empty<string>() }, "\"3\"")).Status);
    }

    [Fact]
    public async Task A_version_number_always_belongs_to_its_content()
    {
        await Publish(Routing("chat"));
        var world = await World.CreateAsync(database.Api);
        var admin = database.Api.As(world.Admin);
        using var stop = new CancellationTokenSource();
        var writers = Enumerable.Range(0, 4).Select(async n =>
        {
            for (var i = 0; !stop.IsCancellationRequested; i++)
            {
                var key = await admin.PostAsync(world.ProjectPath + "/keys", new { name = $"k-{n}-{i}" });
                await admin.PostAsync($"{world.ProjectPath}/keys/{key["id"]}/revoke");
            }
        }).ToList();
        var seen = new Dictionary<long, string>();
        for (var i = 0; i < 150; i++)
        {
            var snapshot = await Compile();
            var json = snapshot.ToJson();
            Assert.Equal(seen.GetValueOrDefault(snapshot.Version, json), json);
            seen[snapshot.Version] = json;
        }
        await stop.CancelAsync();
        await Task.WhenAll(writers);
        Assert.True(seen.Count > 5, $"only {seen.Count} versions were seen");
    }

    [Fact]
    public async Task Every_change_of_content_raises_the_version()
    {
        await Publish(Routing("chat", "large"));
        var (world, admin) = await WorldWith("chat");
        async Task Change(string what, Func<Task<Reply>> change)
        {
            var before = await Compile();
            var reply = await change();
            Assert.True((int)reply.Status is 200 or 201, $"{what}: {reply.Text}");
            var after = await Compile();
            Assert.True(after.Version > before.Version, what);
            Assert.True(after.IssuedAt >= before.IssuedAt, what);
            Assert.True((after with { Version = 0, IssuedAt = default }).ToJson() != (before with { Version = 0, IssuedAt = default }).ToJson(), what + " changed nothing");
        }
        async Task<Reply> Edit(Client client, string path, object body) => await client.PatchAsync(path, body, (await client.GetAsync(path)).ETag);

        // Allowed for the tenant first. The key does not have it yet, so the content stays the same.
        Assert.Equal(HttpStatusCode.OK, (await Edit(Platform, world.TenantPath, new { allowed_aliases = new[] { "chat", "large" } })).Status);
        await Change("key aliases", () => admin.PatchAsync(world.KeyPath, new { aliases = new[] { "chat", "large" } }, "\"2\""));
        await Change("tenant aliases", () => Edit(Platform, world.TenantPath, new { allowed_aliases = new[] { "chat" } }));
        await Change("regions", () => Edit(Platform, world.TenantPath, new { allowed_regions = new[] { "us" } }));
        await Change("retention", () => Edit(Platform, world.TenantPath, new { allowed_retention = new[] { "30d" } }));
        await Change("tenant limits", () => Platform.SendAsync("PUT", world.TenantPath + "/limits", new { rpm = 9 }, "\"0\""));
        await Change("project limits", () => admin.SendAsync("PUT", world.ProjectPath + "/limits", new { rpm = 8 }, "\"0\""));
        await Change("key limits", () => admin.SendAsync("PUT", world.KeyPath + "/limits", new { rpm = 7 }, "\"0\""));
        await Change("other key limits", () => admin.SendAsync("PUT", world.KeyPath + "/limits", new { tpm = 7 }, "\"1\""));
        await Change("new key", () => admin.PostAsync(world.ProjectPath + "/keys", new { name = "second" }));
        await Change("rotation", () => admin.PostAsync(world.KeyPath + "/rotate", new { }));
        await Change("new tenant", () => Platform.PostAsync("/tenants", new { name = World.Unique("T"), allowed_regions = new[] { "eu" }, allowed_retention = new[] { "zero" } }));
        await Change("project", () => Edit(admin, world.ProjectPath, new { status = "disabled" }));
    }

    /// <summary>Commits a revocation after the version was read and before the keys are.</summary>
    [Fact]
    public async Task A_change_during_the_read_belongs_to_the_next_version()
    {
        await Publish(Routing("chat"));
        var (world, admin) = await WorldWith("chat");
        var before = await Compile();
        var revoke = new BeforeQuery("FROM api_keys", async () => Assert.Equal(HttpStatusCode.OK, (await admin.PostAsync(world.KeyPath + "/revoke")).Status));
        await using var db = new ControlPlaneDb(new DbContextOptionsBuilder<ControlPlaneDb>().UseNpgsql(database.AppConnection).AddInterceptors(revoke).Options);
        var during = SnapshotCompiler.Compile(await SnapshotReader.ReadAsync(db, CancellationToken.None), DateTimeOffset.UtcNow);
        Assert.True(revoke.Ran);
        Assert.Equal(before.ToJson(), during.ToJson());
        var after = await Compile();
        Assert.True(after.Version > during.Version);
        Assert.DoesNotContain(after.Keys, k => k.Id == world.Key);
    }

    private sealed class BeforeQuery(string text, Func<Task> action) : DbCommandInterceptor
    {
        public bool Ran { get; private set; }

        public override async ValueTask<InterceptionResult<DbDataReader>> ReaderExecutingAsync(DbCommand command, CommandEventData eventData,
            InterceptionResult<DbDataReader> result, CancellationToken cancellationToken = default)
        {
            if (!Ran && command.CommandText.Contains(text, StringComparison.Ordinal))
            {
                Ran = true;
                await action();
            }
            return result;
        }
    }

    [Fact]
    public async Task Two_publishers_who_both_wait_cannot_both_publish()
    {
        await Publish(Routing("chat"));
        await SaveDraft(Routing("chat"));
        var seen = await Platform.GetAsync("/routing/draft/changes");
        var version = await CurrentVersion();
        await using var other = await OpenTransaction.StartAsync(database.AdminConnection, "UPDATE policy_counter SET version = version");
        var both = Task.WhenAll(Enumerable.Range(0, 2).Select(_ =>
            Platform.SendAsync("POST", "/routing/draft/publish", new { current_version = version }, seen.ETag)));
        await other.CommitAfterAsync(both);
        Assert.Equal([HttpStatusCode.Created, HttpStatusCode.Conflict], (await both).Select(r => r.Status).Order());
    }

    [Fact]
    public async Task Routing_that_newer_rules_refuse_cannot_be_put_in_force()
    {
        var old = await Publish(Routing("chat"));
        await Publish(Routing("chat"));
        const string outdated = """'{"deployments": [], "aliases": [{"name": "x", "strategy": "old", "default_max_output_tokens": 1, "retry_uncertain": false, "deployments": []}]}'""";
        await Sql.RunAsync(database.AdminConnection, $"UPDATE policy_versions SET content = {outdated} WHERE version = {old}; UPDATE routing_draft SET content = {outdated}");
        var body = new { current_version = await CurrentVersion() };
        var draft = await Platform.GetAsync("/routing/draft");
        Assert.Equal(HttpStatusCode.BadRequest, (await Platform.PostAsync($"/routing/versions/{old}/rollback", body)).Status);
        Assert.Equal(HttpStatusCode.BadRequest, (await Platform.SendAsync("POST", "/routing/draft/publish", body, draft.ETag)).Status);
    }

    [Fact]
    public async Task Versions_are_listed_newest_first_and_never_change()
    {
        long first = await Publish(Routing("a1")), second = await Publish(Routing("a2"));
        var page = await Platform.GetAsync("/routing/versions?limit=1");
        Assert.Equal(second, page.Json.GetProperty("items")[0].GetProperty("version").GetInt64());
        page = await Platform.GetAsync($"/routing/versions?limit=1&cursor={page["next_cursor"]}");
        Assert.Equal(first, page.Json.GetProperty("items")[0].GetProperty("version").GetInt64());
        Assert.Equal(ControlPlaneApi.Platform, page.Json.GetProperty("items")[0].GetProperty("publisher_subject").GetString());

        var one = await Platform.GetAsync($"/routing/versions/{first}");
        Assert.Equal("a1", one.Json.GetProperty("routing").GetProperty("aliases")[0].GetProperty("name").GetString());
        foreach (var missing in new[] { "0", "999999999", "abc", "99999999999999999999999" })
        {
            Assert.Equal(HttpStatusCode.NotFound, (await Platform.GetAsync("/routing/versions/" + missing)).Status);
        }
        foreach (var sql in new[] { "UPDATE policy_versions SET content = '{}'", "DELETE FROM policy_versions", "DELETE FROM policy_counter", "DELETE FROM routing_draft" })
        {
            var error = await Assert.ThrowsAsync<Npgsql.PostgresException>(() => Sql.RunAsync(database.AppConnection, sql));
            Assert.Equal(Npgsql.PostgresErrorCodes.InsufficientPrivilege, error.SqlState);
        }
    }

    [Fact]
    public async Task Platform_events_are_recorded_and_belong_to_no_tenant()
    {
        await Publish(Routing("audited"));
        var world = await World.CreateAsync(database.Api);
        var events = (await Platform.GetAsync("/audit-events")).Json.GetProperty("items").EnumerateArray().ToList();
        Assert.Equal(["routing.published", "routing.draft_saved"], events.Take(2).Select(e => e.GetProperty("action").GetString()));
        Assert.True(events[0].GetProperty("changes").TryGetProperty("alias.audited", out _));
        Assert.All(events, e => Assert.StartsWith("routing.", e.GetProperty("action").GetString(), StringComparison.Ordinal));
        Assert.DoesNotContain("routing.", (await Platform.GetAsync(world.TenantPath + "/audit-events")).Text, StringComparison.Ordinal);
    }

    [Fact]
    public async Task Routing_and_other_tenants_stay_hidden_from_a_tenant()
    {
        await Publish(Routing("hidden"));
        var world = await World.CreateAsync(database.Api);
        await using var connection = new Npgsql.NpgsqlConnection(database.AppConnection);
        await connection.OpenAsync();
        await using var transaction = await connection.BeginTransactionAsync();
        foreach (var (sql, rows) in new[]
        {
            ($"SELECT count(*) FROM set_config('app.tenant_id', '{world.Tenant}', true)", 1L),
            ("SELECT count(*) FROM routing_draft", 0L), ("SELECT count(*) FROM policy_versions", 0L),
            ("SELECT count(*) FROM audit_events WHERE tenant_id IS NULL", 0L),
            // The compiler setting reads, and only what a snapshot needs.
            ("SELECT count(*) FROM set_config('app.compiler', 'on', true) a, set_config('app.tenant_id', '', true) b", 1L),
            ("SELECT count(*) FROM routing_draft", 0L), ("SELECT count(*) FROM memberships", 0L), ("SELECT count(*) FROM audit_events", 0L),
            ("WITH changed AS (UPDATE limits SET rpm = 1 RETURNING 1) SELECT count(*) FROM changed", 0L),
            ("WITH changed AS (UPDATE projects SET name = 'x' RETURNING 1) SELECT count(*) FROM changed", 0L),
            ("WITH changed AS (UPDATE api_keys SET revoked_at = now() RETURNING 1) SELECT count(*) FROM changed", 0L),
        })
        {
            await using var command = new Npgsql.NpgsqlCommand(sql, connection, transaction);
            Assert.True(rows == (long)(await command.ExecuteScalarAsync())!, sql);
        }
    }

    // From here on without a database.

    public static TheoryData<string> InvalidCases => new(InvalidRouting(Shared("invalid-routing.json")).Select(c => (string)c!["name"]!));

    private static IEnumerable<JsonNode?> InvalidRouting(JsonObject file) => file["cases"]!.AsArray().Concat(file["stricter_in_dotnet"]!.AsArray());

    private static JsonObject Shared(string file) => JsonNode.Parse(File.ReadAllText(Repository.PathTo("contracts/snapshot/" + file)))!.AsObject();

    [Fact]
    public void The_shared_base_is_valid() =>
        Assert.Null(RoutingRules.Check(RoutingDocument.From(Shared("invalid-routing.json")["base"]!.ToJsonString())).Problem);

    [Theory, MemberData(nameof(InvalidCases))]
    public void The_shared_invalid_routing_is_refused(string name)
    {
        var file = Shared("invalid-routing.json");
        var test = InvalidRouting(file).Single(c => (string)c!["name"]! == name)!;
        var path = ((string)test["path"]!).Split('/');
        JsonNode node = file["base"]!;
        foreach (var step in path[..^1])
        {
            node = (int.TryParse(step, out var i) ? node[i] : node[step])!;
        }
        if (int.TryParse(path[^1], out var last))
        {
            node[last] = test["value"]?.DeepClone();
        }
        else
        {
            node[path[^1]] = test["value"]?.DeepClone();
        }
        Assert.NotNull(RoutingRules.Check(RoutingDocument.From(file["base"]!.ToJsonString())).Problem);
    }

    /// <summary>An alias over some of the deployments d_1 to d_11, with priorities 1, 2, and so on.</summary>
    private static Input CheckTargets(string strategy, int targets)
    {
        var file = Shared("invalid-routing.json")["base"]!.ToJsonString();
        var routing = RoutingDocument.From(file);
        var deployments = Enumerable.Range(1, 11).Select(n => routing.Deployments[0] with { Id = $"d_{n}" }).ToList();
        var alias = routing.Aliases[0] with { Strategy = strategy, Deployments = [.. Enumerable.Range(1, targets).Select(n => new AliasTarget($"d_{n}", n))] };
        return RoutingRules.Check(new RoutingDocument(deployments, [alias]));
    }

    [Theory]
    [InlineData("priority")]
    [InlineData("cost")]
    [InlineData("latency")]
    public void A_strategy_that_chooses_takes_1_to_10_deployments(string strategy)
    {
        foreach (var targets in new[] { 1, 2, 10 })
        {
            Assert.Null(CheckTargets(strategy, targets).Problem);
        }
        Assert.NotNull(CheckTargets(strategy, 0).Problem);
        Assert.NotNull(CheckTargets(strategy, 11).Problem);
    }

    [Fact]
    public void Go_and_dotnet_agree_on_capabilities()
    {
        var shared = Shared("capabilities.json");
        Assert.Equal(shared.Select(p => p.Key), RoutingRules.Capabilities.Keys.Order(StringComparer.Ordinal));
        Assert.All(shared, p => Assert.Equal(p.Value!.AsArray().Select(c => (string)c!), RoutingRules.Capabilities[p.Key]));
    }

    [Fact]
    public async Task The_shared_compiled_example_is_current()
    {
        var hash = (string)JsonNode.Parse(await File.ReadAllTextAsync(Repository.PathTo("contracts/api-key/example.json")))!["secret_sha256"]!;
        var id = (string)JsonNode.Parse(await File.ReadAllTextAsync(Repository.PathTo("contracts/api-key/example.json")))!["key_id"]!;
        var time = new DateTimeOffset(2026, 12, 25, 0, 0, 0, TimeSpan.Zero);
        Tenant Tenant(string name, Status status = Status.Active) => new()
        {
            Id = name,
            Name = name,
            Status = status,
            AllowedRegions = ["eu"],
            AllowedRetention = ["zero"],
            CreatedAt = time,
            AllowedAliases = ["chat-default", "chat-large", "chat-fallback", "left-the-routing"],
        };
        Project Project(string name, string tenant, Status status = Status.Active) => new() { Id = name, TenantId = tenant, Name = name, Status = status, CreatedAt = time };
        ApiKey Key(string name, string tenant, string project, DateTimeOffset? revoked = null, int days = 365) => new()
        {
            Id = name,
            TenantId = tenant,
            ProjectId = project,
            Name = name,
            SecretSha256 = hash,
            CreatedAt = time,
            ExpiresAt = time.AddDays(days),
            RevokedAt = revoked,
            Aliases = ["chat-default", "chat-large", "chat-fallback", "left-the-routing", "not-for-this-tenant"],
        };
        Limit Limit(Scope scope, string of, string tenant, long? rpm = null, long? burst = null, long? tpm = null, long? concurrency = null, long? budget = null) => new()
        {
            TenantId = tenant,
            ScopeType = scope,
            ScopeId = of,
            Rpm = rpm,
            Burst = burst,
            Tpm = tpm,
            Concurrency = concurrency,
            MonthlyBudgetMicroUsd = budget,
        };
        Deployment Model(string name, string provider, string url, string credential) => new(name, provider, "eu", url, "model-1", credential, "zero", 128_000,
            RoutingRules.Capabilities[provider], new Price(1_000_000, 4_000_000) { Version = 7 });
        ModelAlias Alias(string name, string target) => new(name, "static", 1024, false, [new AliasTarget(target, 1)]);
        var routing = new RoutingDocument(
            [Model("d_openai", "openai", "https://api.openai.com", "openai-eu"), Model("d_anthropic", "anthropic", "https://api.anthropic.com", "anthropic-eu"),
                Model("d_fake", "fake", "http://127.0.0.1:9090", "none")],
            [Alias("chat-default", "d_openai"), Alias("chat-large", "d_anthropic"),
                new("chat-fallback", "priority", 1024, false, [new AliasTarget("d_openai", 1), new AliasTarget("d_anthropic", 2)]),
                Alias("not-for-this-tenant", "d_fake")]);
        Assert.Null(RoutingRules.Check(routing with { Deployments = [.. routing.Deployments.Select(RoutingDiff.WithoutPriceVersion)] }).Problem);

        var snapshot = SnapshotCompiler.Compile(new SnapshotInput(12, time, routing,
            [Tenant("t_acme"), Tenant("t_paused", Status.Disabled)],
            [Project("p_app", "t_acme"), Project("p_empty", "t_acme"), Project("p_paused", "t_acme", Status.Disabled), Project("p_other", "t_paused")],
            [Key(id, "t_acme", "p_app"), Key("k_revoked", "t_acme", "p_app", time), Key("k_expired", "t_acme", "p_app", days: 0),
                Key("k_paused_project", "t_acme", "p_paused"), Key("k_paused_tenant", "t_paused", "p_other")],
            // In the wrong order, and with limits of everything that is left out.
            [Limit(Scope.Key, id, "t_acme", concurrency: 0), Limit(Scope.Key, "k_revoked", "t_acme", 1), Limit(Scope.Key, "k_expired", "t_acme", 1),
                Limit(Scope.Key, "k_paused_project", "t_acme", 1), Limit(Scope.Key, "k_paused_tenant", "t_paused", 1),
                Limit(Scope.Project, "p_empty", "t_acme"), Limit(Scope.Project, "p_app", "t_acme", rpm: 300, tpm: 100_000, budget: 100_000_000),
                Limit(Scope.Project, "p_paused", "t_acme", 1), Limit(Scope.Project, "p_other", "t_paused", 1),
                Limit(Scope.Tenant, "t_paused", "t_paused", 1), Limit(Scope.Tenant, "t_acme", "t_acme", 600, 1000, 200_000, 50, 500_000_000)]), time);
        var actual = JsonNode.Parse(snapshot.ToJson())!;

        var file = Repository.PathTo("contracts/snapshot/examples/compiled.json");
        if (Environment.GetEnvironmentVariable("UPDATE_CONTRACT") == "1")
        {
            await File.WriteAllTextAsync(file, actual.ToJsonString(new() { WriteIndented = true, NewLine = "\n" }) + "\n");
        }
        Assert.True(JsonNode.DeepEquals(JsonNode.Parse(await File.ReadAllTextAsync(file)), actual),
            "The compiled example changed. Review it, then run the tests with UPDATE_CONTRACT=1.");
    }
}
