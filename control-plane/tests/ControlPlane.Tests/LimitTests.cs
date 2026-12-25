using System.Net;
using System.Text.Json;

namespace Tollgate.ControlPlane.Tests;

/// <summary>Who may use how much. A database of its own, because these tests look at the policy version.</summary>
public sealed class LimitTests(RoutingDatabase database) : IClassFixture<RoutingDatabase>
{
    private Client Platform => database.Api.As(ControlPlaneApi.Platform);

    private static string PathOf(World world, string scope) => (scope switch
    {
        "tenant" => world.TenantPath,
        "project" => world.ProjectPath,
        _ => world.KeyPath,
    }) + "/limits";

    private static string Values(Reply reply) => string.Join(' ', reply.Json.EnumerateObject().Select(p => $"{p.Name}={p.Value.GetRawText()}"));

    private async Task<Reply> Put(string path, object body) => await Platform.SendAsync("PUT", path, body, (await Platform.GetAsync(path)).ETag);

    private async Task<Reply> Saved(string path, object body)
    {
        var reply = await Put(path, body);
        Assert.True(reply.Status == HttpStatusCode.OK, reply.Text);
        return reply;
    }

    private async Task<string> PolicyVersion() => (await Sql.ReadAsync(database.AdminConnection, "SELECT version FROM policy_counter")).Single();

    private Task<List<string>> Events(string target) => Sql.ReadAsync(database.AdminConnection,
        $"SELECT changes::text FROM audit_events WHERE action = 'limits.updated' AND target = '{target}' ORDER BY id");

    [Theory]
    [InlineData("tenant")]
    [InlineData("project")]
    [InlineData("key")]
    public async Task Limits_are_replaced_as_a_whole(string scope)
    {
        var world = await World.CreateAsync(database.Api);
        var path = PathOf(world, scope);
        var empty = await Platform.GetAsync(path);
        Assert.Equal((HttpStatusCode.OK, "\"0\"", "rpm=null burst=null tpm=null concurrency=null monthly_budget_micro_usd=null"), (empty.Status, empty.ETag, Values(empty)));

        Assert.Equal(HttpStatusCode.PreconditionRequired, (await Platform.SendAsync("PUT", path, new { rpm = 1 })).Status);
        var first = await Platform.SendAsync("PUT", path, new { rpm = 60, burst = 100, concurrency = 0, monthly_budget_micro_usd = 1_000_000_000_000_000 }, empty.ETag);
        Assert.Equal((HttpStatusCode.OK, "\"1\"", "rpm=60 burst=100 tpm=null concurrency=0 monthly_budget_micro_usd=1000000000000000"), (first.Status, first.ETag, Values(first)));
        Assert.Equal(HttpStatusCode.PreconditionFailed, (await Platform.SendAsync("PUT", path, new { rpm = 1 }, empty.ETag)).Status);

        var second = await Platform.SendAsync("PUT", path, new { tpm = 1_000_000_000, monthly_budget_micro_usd = 0 }, first.ETag);
        Assert.Equal(("\"2\"", "rpm=null burst=null tpm=1000000000 concurrency=null monthly_budget_micro_usd=0"), (second.ETag, Values(second)));
        var read = await Platform.GetAsync(path);
        Assert.Equal((second.ETag, Values(second)), (read.ETag, Values(read)));

        var events = await Events(scope switch { "tenant" => world.Tenant, "project" => world.Project, _ => world.Key });
        Assert.Equal(2, events.Count);
        Assert.Equal("""{"rpm": {"to": 60, "from": null}, "burst": {"to": 100, "from": null}, "concurrency": {"to": 0, "from": null}, "monthly_budget_micro_usd": {"to": 1000000000000000, "from": null}}""", events[0]);
        Assert.Contains("""{"to": 0, "from": 1000000000000000}""", events[1], StringComparison.Ordinal);
    }

    [Fact]
    public async Task Only_a_real_change_is_recorded_and_raises_the_policy_version()
    {
        var world = await World.CreateAsync(database.Api);
        var path = PathOf(world, "project");
        async Task Expect(bool change, object body)
        {
            var (version, events, etag) = (await PolicyVersion(), (await Events(world.Project)).Count, (await Platform.GetAsync(path)).ETag);
            await Saved(path, body);
            Assert.Equal(change, version != await PolicyVersion());
            Assert.Equal(change, events != (await Events(world.Project)).Count);
            Assert.Equal(change, etag != (await Platform.GetAsync(path)).ETag);
        }
        await Expect(false, new { });
        await Expect(true, new { rpm = 5 });
        await Expect(false, new { rpm = 5 });
        await Expect(true, new { });
        await Expect(true, new { monthly_budget_micro_usd = 5 });
        await Expect(true, new { monthly_budget_micro_usd = 6 });
        await Expect(false, new { monthly_budget_micro_usd = 6 });
        await Expect(true, new { });
        await Expect(false, new { });
    }

    [Theory]
    [InlineData("rpm", """{"rpm":-1}""")]
    [InlineData("rpm", """{"rpm":1000000001}""")]
    [InlineData("tpm", """{"tpm":-1}""")]
    [InlineData("concurrency", """{"concurrency":1000000001}""")]
    [InlineData("burst", """{"rpm":1,"burst":1000000001}""")]
    [InlineData("burst", """{"burst":5}""")]
    [InlineData("burst", """{"rpm":5,"burst":0}""")]
    [InlineData(null, """{"rpm":"5"}""")]
    [InlineData(null, """{"rpm":1.5}""")]
    [InlineData(null, """{"rpm":99999999999999999999}""")]
    [InlineData("monthly_budget_micro_usd", """{"monthly_budget_micro_usd":-1}""")]
    [InlineData("monthly_budget_micro_usd", """{"monthly_budget_micro_usd":1000000000000001}""")]
    [InlineData(null, """{"monthly_budget_micro_usd":0.5}""")]
    [InlineData(null, """{"monthly_budget_usd":5}""")]
    public async Task Bad_values_are_refused_with_the_name_of_the_field(string? field, string body)
    {
        var world = await World.CreateAsync(database.Api);
        foreach (var scope in new[] { "tenant", "project", "key" })
        {
            var reply = await Put(PathOf(world, scope), body);
            Assert.Equal(HttpStatusCode.BadRequest, reply.Status);
            if (field is not null)
            {
                Assert.Equal([field], Fields(reply));
            }
            Assert.Equal("\"0\"", (await Platform.GetAsync(PathOf(world, scope))).ETag);
        }
        await Saved(PathOf(world, "key"), new { rpm = 0, burst = 0 });
        await Saved(PathOf(world, "key"), new { rpm = 0, burst = 5 }); // pauses the key. The gateway must accept it too, see its TestLimits
    }

    private static string[] Fields(Reply reply) => [.. reply.Json.GetProperty("errors").EnumerateObject().Select(e => e.Name)];

    [Fact]
    public async Task Nothing_may_be_above_what_contains_it()
    {
        var world = await World.CreateAsync(database.Api);
        string tenant = PathOf(world, "tenant"), project = PathOf(world, "project"), key = PathOf(world, "key");
        async Task Refused(string path, object body, params string[] fields)
        {
            var reply = await Put(path, body);
            Assert.Equal(HttpStatusCode.BadRequest, reply.Status);
            Assert.Equal(fields.Order(), Fields(reply).Order());
        }

        await Saved(tenant, new { rpm = 100, burst = 20, tpm = 1000 });
        await Refused(project, new { rpm = 101, burst = 20, tpm = 1001 }, "rpm", "tpm");
        await Refused(project, new { rpm = 10, burst = 21 }, "burst");
        await Refused(project, new { rpm = 50 }, "burst"); // its bucket would be as large as rpm
        await Refused(key, new { tpm = 1001 }, "tpm"); // the project has no limit, but the tenant has
        await Saved(project, new { rpm = 100, burst = 20, tpm = 1000, concurrency = 7 }); // the tenant has no limit for concurrency
        await Saved(project, new { rpm = 50, burst = 10, concurrency = 7 });
        await Refused(key, new { rpm = 51, burst = 11, tpm = 1001, concurrency = 8 }, "rpm", "burst", "tpm", "concurrency");
        await Saved(key, new { rpm = 50, burst = 10, tpm = 1000, concurrency = 7 });
        await Saved(key, new { });

        // Without a burst, the parent's bucket is as large as its rpm.
        await Saved(tenant, new { rpm = 60 });
        await Refused(project, new { rpm = 50, burst = 61 }, "burst");
        await Saved(project, new { rpm = 50, burst = 60 });
    }

    [Fact]
    public async Task No_budget_may_be_above_what_contains_it()
    {
        var world = await World.CreateAsync(database.Api);
        string tenant = PathOf(world, "tenant"), project = PathOf(world, "project"), key = PathOf(world, "key");
        async Task Expect(string path, long budget, string? refusal)
        {
            var reply = await Put(path, new { monthly_budget_micro_usd = budget });
            Assert.True(refusal is null == (reply.Status == HttpStatusCode.OK), reply.Text);
            if (refusal is not null)
            {
                Assert.Equal(["monthly_budget_micro_usd"], Fields(reply));
                Assert.Contains(refusal, reply.Text, StringComparison.Ordinal);
            }
        }
        await Expect(project, 5000, null); // the tenant has no budget yet
        await Expect(tenant, 1000, null);
        await Expect(project, 1001, "tenant");
        await Saved(project, new { });
        await Expect(key, 1001, "tenant");
        await Expect(project, 600, null);
        await Expect(key, 601, "project");
        await Expect(key, 600, null);
        await Expect(project, 1000, null);
    }

    [Fact]
    public async Task A_parent_can_be_lowered_below_its_children()
    {
        var world = await World.CreateAsync(database.Api);
        await Saved(PathOf(world, "tenant"), new { rpm = 100 });
        var project = await Saved(PathOf(world, "project"), new { rpm = 100 });
        await Saved(PathOf(world, "tenant"), new { rpm = 10 });
        Assert.Equal(project.Text, (await Platform.GetAsync(PathOf(world, "project"))).Text);
        await Saved(PathOf(world, "project"), new { rpm = 100 }); // the same values are not a change
    }

    [Theory]
    [InlineData("tenant")]
    [InlineData("project")]
    [InlineData("key")]
    public async Task Of_many_first_changes_at_once_one_wins(string scope)
    {
        var world = await World.CreateAsync(database.Api);
        var path = PathOf(world, scope);
        var replies = await Task.WhenAll(Enumerable.Range(1, 8).Select(i => Platform.SendAsync("PUT", path, new { rpm = i }, "\"0\"")));
        var winner = Assert.Single(replies, r => r.Status == HttpStatusCode.OK);
        Assert.Equal(7, replies.Count(r => r.Status == HttpStatusCode.PreconditionFailed));
        Assert.Equal(winner.Text, (await Platform.GetAsync(path)).Text);
    }

    [Fact]
    public async Task A_revoked_or_expired_key_gets_no_new_limits()
    {
        World revoked = await World.CreateAsync(database.Api), expired = await World.CreateAsync(database.Api), late = await World.CreateAsync(database.Api);
        await Platform.PostAsync(revoked.KeyPath + "/revoke");
        await Sql.RunAsync(database.AdminConnection, $"UPDATE api_keys SET expires_at = now() WHERE id = '{expired.Key}'");
        foreach (var world in new[] { revoked, expired })
        {
            Assert.Equal(HttpStatusCode.Conflict, (await Put(PathOf(world, "key"), new { rpm = 1 })).Status);
        }

        await using var revoking = await OpenTransaction.StartAsync(database.AdminConnection, $"UPDATE api_keys SET revoked_at = now() WHERE id = '{late.Key}'");
        var call = Platform.SendAsync("PUT", PathOf(late, "key"), new { rpm = 1 }, "\"0\"");
        await revoking.CommitAfterAsync(call);
        Assert.Equal(HttpStatusCode.Conflict, (await call).Status);
    }

    [Fact]
    public async Task A_rotated_key_gives_its_limits_to_its_successor()
    {
        var world = await World.CreateAsync(database.Api);
        await Saved(PathOf(world, "key"), new { rpm = 5, concurrency = 0, monthly_budget_micro_usd = 7 });
        var next = await Platform.PostAsync(world.KeyPath + "/rotate", new { });
        var limits = await Platform.GetAsync($"{world.ProjectPath}/keys/{next["id"]}/limits");
        Assert.Equal(("\"1\"", "rpm=5 burst=null tpm=null concurrency=0 monthly_budget_micro_usd=7"), (limits.ETag, Values(limits)));
        Assert.Contains("\"monthly_budget_micro_usd\": {\"to\": 7, \"from\": null}", Assert.Single(await Events(next["id"])), StringComparison.Ordinal);
    }

    [Fact]
    public async Task A_snapshot_has_the_limits_of_everything_that_works()
    {
        var world = await World.CreateAsync(database.Api);
        await Saved(PathOf(world, "tenant"), new { rpm = 100, burst = 200, monthly_budget_micro_usd = 9 });
        await Saved(PathOf(world, "project"), new { monthly_budget_micro_usd = 0 });
        await Saved(PathOf(world, "key"), new { concurrency = 3 });
        string[] ids = [world.Tenant, world.Project, world.Key];
        async Task<string[]> Compiled()
        {
            var json = JsonDocument.Parse((await database.Compile()).ToJson()).RootElement;
            return [.. json.GetProperty("limits").EnumerateArray().Where(l => ids.Contains(l.GetProperty("id").GetString())).Select(l => l.GetRawText())];
        }
        string tenant = $$"""{"scope":"tenant","id":"{{world.Tenant}}","rpm":100,"burst":200,"monthly_budget_micro_usd":9}""",
            project = $$"""{"scope":"project","id":"{{world.Project}}","monthly_budget_micro_usd":0}""", key = $$"""{"scope":"key","id":"{{world.Key}}","concurrency":3}""";
        Assert.Equal([tenant, project, key], await Compiled());

        await Platform.PatchAsync(world.ProjectPath, new { status = "disabled" }, "\"1\"");
        Assert.Equal([tenant], await Compiled());
        await Platform.PatchAsync(world.ProjectPath, new { status = "active" }, "\"2\"");
        await Platform.PatchAsync(world.TenantPath, new { status = "disabled" }, "\"1\"");
        Assert.Empty(await Compiled());
        await Platform.PatchAsync(world.TenantPath, new { status = "active" }, "\"2\"");
        await Platform.PostAsync(world.KeyPath + "/revoke");
        await Saved(PathOf(world, "project"), new { });
        Assert.Equal([tenant], await Compiled());
    }
}
