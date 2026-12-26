using System.Net;

namespace Tollgate.ControlPlane.Tests;

/// <summary>T-12: every change is recorded, together with the change, and never with a secret.</summary>
public sealed class AuditTests(PostgresServer server)
{
    [Fact]
    public async Task Every_change_is_recorded_newest_first()
    {
        var world = await World.CreateAsync(server.Api);
        var admin = server.Api.As(world.Admin);
        await admin.PatchAsync(world.ProjectPath, new { name = "Renamed" }, "\"1\"");
        await admin.PatchAsync($"{world.TenantPath}/members/{world.Member}", new { role = "tenant_admin" }, "\"1\"");
        await admin.SendAsync("DELETE", $"{world.TenantPath}/members/{world.Member}");
        await admin.PostAsync(world.KeyPath + "/rotate", new { });
        await admin.PostAsync(world.KeyPath + "/revoke");
        await server.Api.As(ControlPlaneApi.Platform).PatchAsync(world.TenantPath, new { status = "disabled" }, "\"1\"");

        var events = (await admin.GetAsync(world.TenantPath + "/audit-events")).Json.GetProperty("items").EnumerateArray().ToList();
        Assert.Equal(
        [
            "tenant.updated", "api_key.revoked", "api_key.created", "api_key.rotated", "member.removed", "member.updated",
            "project.updated", "api_key.created", "project.created", "member.added", "member.added", "tenant.created",
        ], events.Select(e => e.GetProperty("action").GetString()));

        var rename = events.Single(e => e.GetProperty("action").GetString() == "project.updated");
        Assert.Equal(world.Project, rename.GetProperty("target").GetString());
        Assert.Equal(world.Admin, rename.GetProperty("actor_subject").GetString());
        Assert.Equal(ControlPlaneApi.Issuer, rename.GetProperty("actor_issuer").GetString());
        Assert.Equal("""{"name":{"to":"Renamed","from":"Search"}}""", rename.GetProperty("changes").GetRawText().Replace(" ", "", StringComparison.Ordinal));
        Assert.False(string.IsNullOrEmpty(rename.GetProperty("trace_id").GetString()));
    }

    [Fact]
    public async Task Reading_and_refused_calls_change_nothing()
    {
        var world = await World.CreateAsync(server.Api);
        var admin = server.Api.As(world.Admin);
        var before = (await admin.GetAsync(world.TenantPath + "/audit-events")).Text;
        await admin.GetAsync(world.ProjectPath);
        await admin.PostAsync(world.TenantPath + "/projects", new { name = "Search" });
        await admin.PatchAsync(world.ProjectPath, new { name = "X" }, "\"9\"");
        Assert.Equal(before, (await admin.GetAsync(world.TenantPath + "/audit-events")).Text);
    }

    [Fact]
    public async Task If_the_event_cannot_be_written_the_change_is_undone()
    {
        var (app, adminConnection) = await server.NewDatabaseAsync("no_audit");
        await using var api = new ControlPlaneApi(app);
        var world = await World.CreateAsync(api);
        await Ledger.AddAsync(adminConnection, world.Tenant, "req_1", 5);
        await Sql.RunAsync(adminConnection, "REVOKE INSERT ON audit_events FROM tollgate_app");
        async Task<string> Everything()
        {
            var rows = new List<string>();
            foreach (var table in new[] { "tenants", "memberships", "projects", "api_keys", "limits", "outbox", "usage_entries", "audit_events" })
            {
                rows.AddRange(await Sql.ReadAsync(adminConnection, $"SELECT row_to_json(t)::text FROM {table} t ORDER BY t::text"));
            }
            return string.Join('\n', rows);
        }

        var before = await Everything();
        var platform = api.As(ControlPlaneApi.Platform);
        var writes = new (string Method, string Path, object? Body)[]
        {
            ("POST", "/tenants", new { name = "New", allowed_regions = new[] { "eu" }, allowed_retention = new[] { "zero" } }),
            ("PATCH", world.TenantPath, new { status = "disabled" }),
            ("POST", world.TenantPath + "/members", new { issuer = "https://x.test", subject = "x", role = "tenant_admin" }),
            ("PATCH", $"{world.TenantPath}/members/{world.Member}", new { role = "tenant_admin" }),
            ("DELETE", $"{world.TenantPath}/members/{world.Member}", null),
            ("POST", world.TenantPath + "/projects", new { name = "New" }),
            ("PATCH", world.ProjectPath, new { name = "New" }),
            ("POST", world.ProjectPath + "/keys", new { name = "new" }),
            ("PUT", world.TenantPath + "/limits", new { rpm = 1 }),
            ("PUT", world.ProjectPath + "/limits", new { rpm = 1 }),
            ("PUT", world.KeyPath + "/limits", new { rpm = 1 }),
            ("POST", world.TenantPath + "/usage/corrections", new { request_id = "req_1", attempt_no = 1, cost_micro_usd = 4, reason = "Invoice" }),
            ("POST", world.KeyPath + "/rotate", new { }),
            ("POST", world.KeyPath + "/revoke", null),
        };
        foreach (var (method, path, body) in writes)
        {
            var reply = await platform.SendAsync(method, path, body, method switch { "PATCH" => "\"1\"", "PUT" => "\"0\"", _ => null });
            Assert.Equal(HttpStatusCode.InternalServerError, reply.Status);
            Assert.DoesNotContain("audit_events", reply.Text, StringComparison.Ordinal);
        }
        Assert.Equal(before, await Everything());
    }

    [Fact]
    public async Task Secrets_and_tokens_never_reach_logs_or_audit()
    {
        await using var api = new ControlPlaneApi(server.AppConnection, captureLogs: true);
        var world = await World.CreateAsync(api);
        var bearer = ControlPlaneApi.Token(world.Admin);
        var client = api.WithToken(bearer);
        var rotated = await client.PostAsync(world.KeyPath + "/rotate", new { });
        await client.PostAsync(world.ProjectPath + "/keys", new { name = "backend" });
        await api.WithToken(bearer + "x").GetAsync("/tenants");

        var audit = (await client.GetAsync(world.TenantPath + "/audit-events?limit=200")).Text;
        var logs = string.Join('\n', api.Logs);
        Assert.Contains("api_keys", logs, StringComparison.Ordinal); // proves that the capture works
        foreach (var token in new[] { world.KeyToken, rotated["token"] })
        {
            var secret = token[(token.LastIndexOf('_') + 1)..];
            foreach (var canary in new[] { secret, Keys.KeySecret.Hash(secret) })
            {
                Assert.DoesNotContain(canary, logs, StringComparison.Ordinal);
                Assert.DoesNotContain(canary, audit, StringComparison.Ordinal);
            }
        }
        Assert.DoesNotContain(bearer.Split('.')[2], logs, StringComparison.Ordinal);
    }
}
