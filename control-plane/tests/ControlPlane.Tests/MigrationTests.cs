using Microsoft.EntityFrameworkCore;
using Microsoft.EntityFrameworkCore.Infrastructure;
using Microsoft.EntityFrameworkCore.Migrations;
using Tollgate.ControlPlane.Data;
using Tollgate.ControlPlane.Snapshots;

namespace Tollgate.ControlPlane.Tests;

/// <summary>Migrations on a database that is already in use.</summary>
public sealed class MigrationTests(PostgresServer server)
{
    private static ControlPlaneDb Open(string connection) => new(new DbContextOptionsBuilder<ControlPlaneDb>().UseNpgsql(connection).Options);

    private static async Task MigrateAsync(string owner, string target)
    {
        await using var db = Open(owner);
        await db.GetService<IMigrator>().MigrateAsync(target);
    }

    private static Task<int> AddOldDataAsync(string owner) =>
        Sql.RunAsync(owner, $"""
            SELECT set_config('app.tenant_id', 't_old', false);
            INSERT INTO tenants (id, name, status, allowed_regions, allowed_retention, created_at, row_version)
                VALUES ('t_old', 'Old', 'active', ARRAY['eu'], ARRAY['zero'], now(), 1);
            INSERT INTO projects (id, tenant_id, name, status, created_at, row_version) VALUES ('p_old', 't_old', 'Old', 'active', now(), 1);
            INSERT INTO api_keys (id, tenant_id, project_id, name, secret_sha256, created_at, expires_at)
                VALUES ('k_old', 't_old', 'p_old', 'Old', '{new string('a', 64)}', now(), now() + interval '1 day');
            """);

    [Fact]
    public async Task Data_from_phase_4_survives_and_nothing_is_limited()
    {
        var owner = await server.CreateDatabaseAsync("upgrade_limits");
        await MigrateAsync(owner, "Policy");
        await AddOldDataAsync(owner);
        async Task<Snapshot> Compile()
        {
            await using var db = Open(owner.Replace("tollgate_owner", "tollgate_app", StringComparison.Ordinal));
            return SnapshotCompiler.Compile(await SnapshotReader.ReadAsync(db, CancellationToken.None), DateTimeOffset.UtcNow);
        }

        await MigrateAsync(owner, "Ledger");
        var upgraded = await Compile();
        Assert.Equal("k_old", Assert.Single(upgraded.Keys).Id);
        Assert.Empty(upgraded.Limits);
        await Sql.RunAsync(owner, """
            SELECT set_config('app.tenant_id', 't_old', false);
            INSERT INTO limits (tenant_id, scope_type, scope_id, rpm, row_version) VALUES ('t_old', 'tenant', 't_old', 5, 1);
            """);
        Assert.Equal(5, Assert.Single((await Compile()).Limits).Rpm);

        await MigrateAsync(owner, "Policy");
        await MigrateAsync(owner, "Ledger");
        var again = await Compile();
        Assert.Equal("k_old", Assert.Single(again.Keys).Id);
        Assert.Empty(again.Limits);
        Assert.True(again.Version > upgraded.Version); // the limits disappeared, so gateways must notice
    }

    [Fact]
    public async Task Limits_from_phase_5a_survive_and_a_used_ledger_is_never_dropped()
    {
        var owner = await server.CreateDatabaseAsync("upgrade_ledger");
        await MigrateAsync(owner, "Limits");
        await AddOldDataAsync(owner);
        await Sql.RunAsync(owner, """
            SELECT set_config('app.tenant_id', 't_old', false);
            INSERT INTO limits (tenant_id, scope_type, scope_id, rpm, row_version) VALUES ('t_old', 'tenant', 't_old', 5, 1);
            """);
        Task<List<string>> Limits(string columns) =>
            Sql.ReadAsync(owner, $"SELECT {columns} FROM set_config('app.tenant_id', 't_old', false) s CROSS JOIN limits WHERE s IS NOT NULL");
        Task<List<string>> Version() => Sql.ReadAsync(owner, "SELECT version FROM policy_counter");

        await MigrateAsync(owner, "Ledger");
        Assert.Equal(["5 none"], await Limits("rpm || ' ' || coalesce(monthly_budget_micro_usd::text, 'none')"));
        var before = await Version();
        await MigrateAsync(owner, "Limits");
        Assert.Equal(["5"], await Limits("rpm"));
        Assert.NotEqual(before, await Version()); // the budgets disappeared, so gateways must notice
        await MigrateAsync(owner, "Ledger");

        await Sql.RunAsync(owner, """
            SELECT set_config('app.ledger', 'on', false);
            INSERT INTO usage_rejects (stream_id, fields, reason, recorded_at) VALUES ('1-1', '[]', 'x', now());
            """);
        var refused = await Assert.ThrowsAsync<Npgsql.PostgresException>(() => MigrateAsync(owner, "Limits"));
        Assert.Contains("ledger", refused.MessageText, StringComparison.Ordinal);
        Assert.Equal(["1"], await Sql.ReadAsync(owner, "SELECT count(*) FROM set_config('app.ledger', 'on', false) s CROSS JOIN usage_rejects WHERE s IS NOT NULL"));
    }

    [Fact]
    public async Task Data_from_phase_4a_survives_and_old_keys_can_use_no_model()
    {
        var owner = await server.CreateDatabaseAsync("upgrade");
        await MigrateAsync(owner, "Identity");
        await AddOldDataAsync(owner);
        await MigrateAsync(owner, "Ledger");

        await using (var db = Open(owner.Replace("tollgate_owner", "tollgate_app", StringComparison.Ordinal)))
        {
            var snapshot = SnapshotCompiler.Compile(await SnapshotReader.ReadAsync(db, CancellationToken.None), DateTimeOffset.UtcNow);
            Assert.Equal(1, snapshot.Version);
            Assert.Equal("k_old", Assert.Single(snapshot.Keys).Id);
            Assert.Empty(snapshot.Keys[0].Aliases);
        }

        await MigrateAsync(owner, "Identity");
        await MigrateAsync(owner, "Ledger");
        await Sql.RunAsync(owner, """
            SELECT set_config('app.platform', 'on', false);
            INSERT INTO audit_events (id, tenant_id, actor_issuer, actor_subject, action, target, changes, occurred_at)
                VALUES ('e_1', NULL, 'i', 's', 'routing.published', '2', '{}', now());
            """);
        var refused = await Assert.ThrowsAsync<Npgsql.PostgresException>(() => MigrateAsync(owner, "Identity"));
        Assert.Contains("audit events", refused.MessageText, StringComparison.Ordinal);
    }
}
