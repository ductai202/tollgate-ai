using System.Net;

namespace Tollgate.ControlPlane.Tests;

/// <summary>Tenants, members, and projects.</summary>
public sealed class ResourceTests(PostgresServer server)
{
    private Client Platform => server.Api.As(ControlPlaneApi.Platform);

    [Fact]
    public async Task An_update_needs_the_current_version()
    {
        var world = await World.CreateAsync(server.Api);
        var admin = server.Api.As(world.Admin);
        var read = await admin.GetAsync(world.ProjectPath);
        Assert.Equal("\"1\"", read.ETag);

        Assert.Equal(HttpStatusCode.PreconditionRequired, (await admin.PatchAsync(world.ProjectPath, new { name = "New" }, null)).Status);
        var updated = await admin.PatchAsync(world.ProjectPath, new { name = "New" }, read.ETag);
        Assert.Equal((HttpStatusCode.OK, "New", "\"2\""), (updated.Status, updated["name"], updated.ETag));
        Assert.Equal(HttpStatusCode.PreconditionFailed, (await admin.PatchAsync(world.ProjectPath, new { name = "Late" }, read.ETag)).Status);
        Assert.Equal("New", (await admin.GetAsync(world.ProjectPath))["name"]);
    }

    [Fact]
    public async Task Of_two_updates_at_once_one_wins()
    {
        var world = await World.CreateAsync(server.Api);
        var admin = server.Api.As(world.Admin);
        var replies = await Task.WhenAll(Enumerable.Range(0, 8).Select(i =>
            admin.PatchAsync(world.ProjectPath, new { name = $"Name {i}" }, "\"1\"")));
        Assert.Single(replies, r => r.Status == HttpStatusCode.OK);
        Assert.Equal(7, replies.Count(r => r.Status == HttpStatusCode.PreconditionFailed));
        Assert.Equal("\"2\"", (await admin.GetAsync(world.ProjectPath)).ETag);
    }

    [Fact]
    public async Task Names_are_unique_where_the_design_says()
    {
        World a = await World.CreateAsync(server.Api), b = await World.CreateAsync(server.Api);
        var name = (await Platform.GetAsync(a.TenantPath))["name"];
        Assert.Equal(HttpStatusCode.Conflict, (await Platform.PostAsync("/tenants",
            new { name, allowed_regions = new[] { "eu" }, allowed_retention = new[] { "zero" } })).Status);
        Assert.Equal(HttpStatusCode.Conflict, (await Platform.PatchAsync(b.TenantPath, new { name }, "\"1\"")).Status);
        // Both tenants already have a project named Search, so another tenant's names do not matter.
        Assert.Equal(HttpStatusCode.Conflict, (await Platform.PostAsync(a.TenantPath + "/projects", new { name = "Search" })).Status);
        Assert.Equal(HttpStatusCode.Conflict, (await Platform.PostAsync(a.TenantPath + "/members",
            new { issuer = ControlPlaneApi.Issuer, subject = a.Viewer, role = "tenant_admin" })).Status);
    }

    [Theory]
    [InlineData("/tenants", """{"name":"","allowed_regions":["eu"],"allowed_retention":["zero"]}""")]
    [InlineData("/tenants", """{"name":" padded ","allowed_regions":["eu"],"allowed_retention":["zero"]}""")]
    [InlineData("/tenants", """{"name":"nul\u0000","allowed_regions":["eu"],"allowed_retention":["zero"]}""")]
    [InlineData("/tenants", """{"name":"x","allowed_regions":["eu","eu"],"allowed_retention":["zero"]}""")]
    [InlineData("/tenants", """{"name":"x","allowed_regions":["EU west"],"allowed_retention":["zero"]}""")]
    [InlineData("/tenants", """{"name":"x","allowed_regions":[null],"allowed_retention":["zero"]}""")]
    [InlineData("/tenants", """{"name":"x","allowed_regions":["eu"],"allowed_retention":["7d"]}""")]
    [InlineData("/tenants", """{"name":"x","allowed_regions":["eu"]}""")]
    [InlineData("/tenants", """{"name":"x","allowed_regions":["eu"],"allowed_retention":["zero"],"surprise":1}""")]
    [InlineData("/tenants", "{")]
    [InlineData("{tenant}/members", """{"issuer":"https://idp.test","subject":"x","role":"platform_admin"}""")]
    [InlineData("{tenant}/members", """{"issuer":"https://idp.test","subject":"x","role":1}""")]
    [InlineData("{tenant}/members", """{"issuer":"https://idp.test","subject":"","role":"tenant_admin"}""")]
    [InlineData("{tenant}/projects", """{"name":null}""")]
    public async Task Bad_input_gets_400_and_problem_details(string path, string body)
    {
        var world = await World.CreateAsync(server.Api);
        var reply = await Platform.PostAsync(path.Replace("{tenant}", world.TenantPath, StringComparison.Ordinal), body);
        Assert.Equal(HttpStatusCode.BadRequest, reply.Status);
        Assert.Equal("400", reply["status"]);
    }

    [Fact]
    public async Task Tenant_rules_can_be_changed_by_the_platform()
    {
        var world = await World.CreateAsync(server.Api);
        var reply = await Platform.PatchAsync(world.TenantPath, new { allowed_regions = new[] { "us", "eu" }, allowed_retention = new[] { "30d" } }, "\"1\"");
        Assert.Equal("""["us","eu"]""", reply["allowed_regions"]);
        Assert.Equal("""["30d"]""", reply["allowed_retention"]);
        Assert.Equal("active", reply["status"]);
    }

    [Fact]
    public async Task An_update_that_changes_nothing_keeps_the_version_and_the_history()
    {
        var world = await World.CreateAsync(server.Api);
        var events = (await Platform.GetAsync(world.TenantPath + "/audit-events")).Json.GetProperty("items").GetArrayLength();
        Assert.Equal("\"1\"", (await Platform.PatchAsync(world.ProjectPath, new { name = "Search" }, "\"1\"")).ETag);
        Assert.Equal(events, (await Platform.GetAsync(world.TenantPath + "/audit-events")).Json.GetProperty("items").GetArrayLength());
    }

    [Fact]
    public async Task The_last_administrator_can_leave_and_the_platform_can_help()
    {
        var world = await World.CreateAsync(server.Api);
        var admin = server.Api.As(world.Admin);
        var members = (await admin.GetAsync(world.TenantPath + "/members")).Json.GetProperty("items").EnumerateArray();
        var self = members.Single(m => m.GetProperty("subject").GetString() == world.Admin).GetProperty("id").GetString();
        Assert.Equal(HttpStatusCode.NoContent, (await admin.SendAsync("DELETE", $"{world.TenantPath}/members/{self}")).Status);
        Assert.Equal(HttpStatusCode.NotFound, (await admin.GetAsync(world.TenantPath)).Status);
        Assert.Equal(HttpStatusCode.Created, (await Platform.PostAsync(world.TenantPath + "/members",
            new { issuer = ControlPlaneApi.Issuer, subject = world.Admin, role = "tenant_admin" })).Status);
        Assert.Equal(HttpStatusCode.OK, (await admin.GetAsync(world.TenantPath)).Status);
    }

    [Fact]
    public async Task A_role_can_be_changed_with_the_version_from_the_list()
    {
        var world = await World.CreateAsync(server.Api);
        var admin = server.Api.As(world.Admin);
        async Task<string> Listed() => (await admin.GetAsync(world.TenantPath + "/members")).Json.GetProperty("items").EnumerateArray()
            .Single(m => m.GetProperty("id").GetString() == world.Member).GetProperty("etag").GetString()!;
        var path = $"{world.TenantPath}/members/{world.Member}";
        var first = await Listed();
        Assert.Equal(HttpStatusCode.OK, (await admin.PatchAsync(path, new { role = "tenant_admin" }, first)).Status);
        Assert.Equal(HttpStatusCode.PreconditionFailed, (await admin.PatchAsync(path, new { role = "tenant_viewer" }, first)).Status);
        Assert.Equal(HttpStatusCode.OK, (await admin.PatchAsync(path, new { role = "tenant_viewer" }, await Listed())).Status);
    }

    [Fact]
    public async Task A_member_who_is_being_removed_is_not_found()
    {
        var world = await World.CreateAsync(server.Api);
        await using var removing = await OpenTransaction.StartAsync(server.AdminConnection,
            $"DELETE FROM memberships WHERE id = '{world.Member}'");
        var call = server.Api.As(world.Admin).SendAsync("DELETE", $"{world.TenantPath}/members/{world.Member}");
        await removing.CommitAfterAsync(call);
        Assert.Equal(HttpStatusCode.NotFound, (await call).Status);
    }

    [Fact]
    public async Task Of_many_removals_of_one_member_one_wins()
    {
        var world = await World.CreateAsync(server.Api);
        var admin = server.Api.As(world.Admin);
        var replies = await Task.WhenAll(Enumerable.Range(0, 6).Select(_ =>
            admin.SendAsync("DELETE", $"{world.TenantPath}/members/{world.Member}")));
        Assert.Single(replies, r => r.Status == HttpStatusCode.NoContent);
        Assert.Equal(5, replies.Count(r => r.Status == HttpStatusCode.NotFound));
    }

    [Fact]
    public async Task A_list_is_read_page_by_page()
    {
        var world = await World.CreateAsync(server.Api);
        var admin = server.Api.As(world.Admin);
        for (var i = 0; i < 4; i++)
        {
            await admin.PostAsync(world.TenantPath + "/projects", new { name = $"P{i}" });
        }
        var seen = new List<string>();
        string? cursor = null;
        do
        {
            var page = await admin.GetAsync($"{world.TenantPath}/projects?limit=2" + (cursor is null ? "" : "&cursor=" + cursor));
            var items = page.Json.GetProperty("items").EnumerateArray().Select(p => p.GetProperty("name").GetString()!).ToList();
            Assert.InRange(items.Count, 1, 2);
            seen.AddRange(items);
            cursor = page.Json.GetProperty("next_cursor").GetString();
        }
        while (cursor is not null);
        Assert.Equal(["P0", "P1", "P2", "P3", "Search"], seen.Order());

        foreach (var bad in new[] { "limit=0", "limit=201", "limit=x", "cursor=%00", "cursor=A'B" })
        {
            Assert.Equal(HttpStatusCode.BadRequest, (await admin.GetAsync($"{world.TenantPath}/projects?{bad}")).Status);
        }
        Assert.Equal(HttpStatusCode.NotFound, (await admin.GetAsync("/tenants/A'B")).Status);
    }
}
