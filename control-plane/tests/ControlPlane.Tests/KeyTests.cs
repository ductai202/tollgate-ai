using System.Globalization;
using System.Net;
using System.Security.Cryptography;
using System.Text;
using System.Text.Json;
using System.Text.RegularExpressions;
using Tollgate.ControlPlane.Keys;

namespace Tollgate.ControlPlane.Tests;

public sealed class KeyTests(PostgresServer server)
{
    private static DateTimeOffset Time(Reply reply, string property) =>
        DateTimeOffset.Parse(reply[property], CultureInfo.InvariantCulture);

    private static void Near(TimeSpan expected, DateTimeOffset actual) =>
        Assert.InRange(actual - DateTimeOffset.UtcNow, expected - TimeSpan.FromMinutes(2), expected + TimeSpan.FromMinutes(2));

    [Fact]
    public void Go_and_dotnet_hash_a_key_the_same_way()
    {
        var example = JsonDocument.Parse(File.ReadAllText(Repository.PathTo("contracts/api-key/example.json"))).RootElement;
        string Field(string name) => example.GetProperty(name).GetString()!;
        Assert.Equal(Field("secret_sha256"), KeySecret.Hash(Field("secret")));
        Assert.Equal(Field("token"), KeySecret.Token(Field("key_id"), Field("secret")));
    }

    [Fact]
    public async Task The_secret_is_shown_once_and_only_its_hash_is_stored()
    {
        var world = await World.CreateAsync(server.Api);
        var match = Regex.Match(world.KeyToken, "^tgw_(key_[0-9a-f]{32})_([0-9a-f]{64})$");
        Assert.True(match.Success);
        Assert.Equal(world.Key, match.Groups[1].Value);

        var secret = match.Groups[2].Value;
        var hash = Convert.ToHexStringLower(SHA256.HashData(Encoding.ASCII.GetBytes(secret)));
        var stored = await Sql.ReadAsync(server.AdminConnection, $"SELECT row_to_json(k)::text FROM api_keys k WHERE id = '{world.Key}'");
        Assert.Contains(hash, stored.Single(), StringComparison.Ordinal);
        Assert.DoesNotContain(secret, stored.Single(), StringComparison.Ordinal);

        var list = await server.Api.As(world.Admin).GetAsync(world.ProjectPath + "/keys");
        Assert.Contains(world.Key, list.Text, StringComparison.Ordinal);
        Assert.DoesNotContain(secret, list.Text, StringComparison.Ordinal);
        Assert.DoesNotContain(hash, list.Text, StringComparison.Ordinal);
    }

    [Fact]
    public async Task Every_key_expires()
    {
        var world = await World.CreateAsync(server.Api);
        var admin = server.Api.As(world.Admin);
        var keys = world.ProjectPath + "/keys";
        Near(TimeSpan.FromDays(90), Time(await admin.PostAsync(keys, new { name = "default" }), "expires_at"));
        var wanted = DateTimeOffset.UtcNow.AddDays(364);
        Near(TimeSpan.FromDays(364), Time(await admin.PostAsync(keys, new { name = "long", expires_at = wanted.ToOffset(TimeSpan.FromHours(7)) }), "expires_at"));
        Assert.Equal(HttpStatusCode.BadRequest, (await admin.PostAsync(keys, new { name = "too long", expires_at = DateTimeOffset.UtcNow.AddDays(366) })).Status);
        Assert.Equal(HttpStatusCode.BadRequest, (await admin.PostAsync(keys, new { name = "past", expires_at = DateTimeOffset.UtcNow.AddMinutes(-1) })).Status);
    }

    [Fact]
    public async Task A_repeated_create_makes_no_second_key()
    {
        var world = await World.CreateAsync(server.Api);
        var admin = server.Api.As(world.Admin);
        Assert.Equal(HttpStatusCode.Conflict, (await admin.PostAsync(world.ProjectPath + "/keys", new { name = "backend" })).Status);
        await admin.PostAsync(world.KeyPath + "/revoke");
        Assert.Equal(HttpStatusCode.Created, (await admin.PostAsync(world.ProjectPath + "/keys", new { name = "backend" })).Status);
    }

    [Fact]
    public async Task Rotation_makes_a_successor_and_ends_the_old_key_after_the_overlap()
    {
        var world = await World.CreateAsync(server.Api);
        var admin = server.Api.As(world.Admin);
        var next = await admin.PostAsync(world.KeyPath + "/rotate", new { });
        Assert.Equal(HttpStatusCode.Created, next.Status);
        Assert.NotEqual(world.KeyToken, next["token"]);
        Assert.Equal(("backend", world.Key), (next["name"], next["rotated_from"]));
        Near(TimeSpan.FromDays(90), Time(next, "expires_at"));
        Near(TimeSpan.FromHours(24), await StoredExpiry(world.Key));

        Assert.Equal(HttpStatusCode.Conflict, (await admin.PostAsync(world.KeyPath + "/rotate", new { })).Status);
        // During the overlap the old key can still be revoked.
        Assert.Equal(HttpStatusCode.OK, (await admin.PostAsync(world.KeyPath + "/revoke")).Status);
    }

    [Theory]
    [InlineData(0, HttpStatusCode.Created)]
    [InlineData(168, HttpStatusCode.Created)]
    [InlineData(169, HttpStatusCode.BadRequest)]
    [InlineData(-1, HttpStatusCode.BadRequest)]
    public async Task The_overlap_has_limits(int hours, HttpStatusCode expected)
    {
        var world = await World.CreateAsync(server.Api);
        var reply = await server.Api.As(world.Admin).PostAsync(world.KeyPath + "/rotate", new { overlap_hours = hours });
        Assert.Equal(expected, reply.Status);
        if (expected == HttpStatusCode.Created)
        {
            Near(TimeSpan.FromHours(hours), await StoredExpiry(world.Key));
        }
    }

    [Fact]
    public async Task Rotation_never_makes_the_old_key_last_longer()
    {
        var world = await World.CreateAsync(server.Api);
        var admin = server.Api.As(world.Admin);
        var key = await admin.PostAsync(world.ProjectPath + "/keys", new { name = "short", expires_at = DateTimeOffset.UtcNow.AddHours(1) });
        await admin.PostAsync($"{world.ProjectPath}/keys/{key["id"]}/rotate", new { overlap_hours = 24 });
        Near(TimeSpan.FromHours(1), await StoredExpiry(key["id"]));
    }

    [Fact]
    public async Task A_revoked_or_expired_key_cannot_be_rotated_back_to_life()
    {
        World revoked = await World.CreateAsync(server.Api), expired = await World.CreateAsync(server.Api);
        await server.Api.As(revoked.Admin).PostAsync(revoked.KeyPath + "/revoke");
        await Sql.RunAsync(server.AdminConnection, $"UPDATE api_keys SET expires_at = now() - interval '1 second' WHERE id = '{expired.Key}'");
        foreach (var world in new[] { revoked, expired })
        {
            Assert.Equal(HttpStatusCode.Conflict, (await server.Api.As(world.Admin).PostAsync(world.KeyPath + "/rotate", new { })).Status);
        }
    }

    [Fact]
    public async Task Of_many_rotations_at_once_one_wins()
    {
        var world = await World.CreateAsync(server.Api);
        var admin = server.Api.As(world.Admin);
        var replies = await Task.WhenAll(Enumerable.Range(0, 8).Select(_ => admin.PostAsync(world.KeyPath + "/rotate", new { })));
        Assert.Single(replies, r => r.Status == HttpStatusCode.Created);
        Assert.Equal(7, replies.Count(r => r.Status == HttpStatusCode.Conflict));
        Assert.Single(await Sql.ReadAsync(server.AdminConnection, $"SELECT id FROM api_keys WHERE rotated_from = '{world.Key}'"));
    }

    [Fact]
    public async Task A_key_that_is_being_revoked_gets_no_successor()
    {
        var world = await World.CreateAsync(server.Api);
        await using var revoking = await OpenTransaction.StartAsync(server.AdminConnection,
            $"UPDATE api_keys SET revoked_at = now() WHERE id = '{world.Key}'");
        var call = server.Api.As(world.Admin).PostAsync(world.KeyPath + "/rotate", new { });
        await revoking.CommitAfterAsync(call);
        Assert.Equal(HttpStatusCode.Conflict, (await call).Status);
    }

    [Fact]
    public async Task Revoking_twice_keeps_the_first_time()
    {
        var world = await World.CreateAsync(server.Api);
        var admin = server.Api.As(world.Admin);
        var first = await admin.PostAsync(world.KeyPath + "/revoke");
        await Task.Delay(20, TestContext.Current.CancellationToken);
        var second = await admin.PostAsync(world.KeyPath + "/revoke");
        Assert.Equal(HttpStatusCode.OK, second.Status);
        Assert.Equal(first["revoked_at"], second["revoked_at"]);
        Assert.Single(await Sql.ReadAsync(server.AdminConnection, $"SELECT id FROM audit_events WHERE action = 'api_key.revoked' AND target = '{world.Key}'"));
    }

    [Theory]
    [InlineData(true)]
    [InlineData(false)]
    public async Task Disabling_is_a_pause(bool wholeTenant)
    {
        var world = await World.CreateAsync(server.Api);
        var platform = server.Api.As(ControlPlaneApi.Platform);
        var path = wholeTenant ? world.TenantPath : world.ProjectPath;
        await platform.PatchAsync(path, new { status = "disabled" }, "\"1\"");
        Assert.Equal(HttpStatusCode.Conflict, (await platform.PostAsync(world.ProjectPath + "/keys", new { name = "new" })).Status);
        Assert.Equal(HttpStatusCode.Conflict, (await platform.PostAsync(world.KeyPath + "/rotate", new { })).Status);
        Assert.Equal(["True"], await Sql.ReadAsync(server.AdminConnection, $"SELECT revoked_at IS NULL FROM api_keys WHERE id = '{world.Key}'"));

        await platform.PatchAsync(path, new { status = "active" }, "\"2\"");
        Assert.Equal(HttpStatusCode.Created, (await platform.PostAsync(world.ProjectPath + "/keys", new { name = "new" })).Status);

        // A key can always be revoked, also while its project is paused.
        await platform.PatchAsync(path, new { status = "disabled" }, "\"3\"");
        Assert.Equal(HttpStatusCode.OK, (await platform.PostAsync(world.KeyPath + "/revoke")).Status);
    }

    [Theory]
    [InlineData(true, false)]
    [InlineData(false, false)]
    [InlineData(true, true)]
    [InlineData(false, true)]
    public async Task No_key_is_issued_while_the_project_is_being_disabled(bool wholeTenant, bool rotate)
    {
        var world = await World.CreateAsync(server.Api);
        await using var disabling = await OpenTransaction.StartAsync(server.AdminConnection, wholeTenant
            ? $"UPDATE tenants SET status = 'disabled' WHERE id = '{world.Tenant}'"
            : $"UPDATE projects SET status = 'disabled' WHERE id = '{world.Project}'");
        var admin = server.Api.As(world.Admin);
        var call = rotate
            ? admin.PostAsync(world.KeyPath + "/rotate", new { })
            : admin.PostAsync(world.ProjectPath + "/keys", new { name = "late" });
        await disabling.CommitAfterAsync(call);
        Assert.Equal(HttpStatusCode.Conflict, (await call).Status);
    }

    [Fact]
    public async Task An_expired_key_keeps_its_name_and_the_answer_says_what_to_do()
    {
        var world = await World.CreateAsync(server.Api);
        var admin = server.Api.As(world.Admin);
        await Sql.RunAsync(server.AdminConnection, $"UPDATE api_keys SET expires_at = now() WHERE id = '{world.Key}'");
        var reply = await admin.PostAsync(world.ProjectPath + "/keys", new { name = "backend" });
        Assert.Equal(HttpStatusCode.Conflict, reply.Status);
        Assert.Contains("Revoke", reply["detail"], StringComparison.Ordinal);
    }

    private async Task<DateTimeOffset> StoredExpiry(string key) => DateTimeOffset.Parse(
        (await Sql.ReadAsync(server.AdminConnection, $"SELECT to_char(expires_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"') FROM api_keys WHERE id = '{key}'")).Single(),
        CultureInfo.InvariantCulture);
}
