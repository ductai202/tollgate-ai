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

    [Fact]
    public async Task Data_from_phase_4a_survives_and_old_keys_can_use_no_model()
    {
        var owner = await server.CreateDatabaseAsync("upgrade");
        await MigrateAsync(owner, "Identity");
        await Sql.RunAsync(owner, $"""
            SELECT set_config('app.tenant_id', 't_old', false);
            INSERT INTO tenants (id, name, status, allowed_regions, allowed_retention, created_at, row_version)
                VALUES ('t_old', 'Old', 'active', ARRAY['eu'], ARRAY['zero'], now(), 1);
            INSERT INTO projects (id, tenant_id, name, status, created_at, row_version) VALUES ('p_old', 't_old', 'Old', 'active', now(), 1);
            INSERT INTO api_keys (id, tenant_id, project_id, name, secret_sha256, created_at, expires_at)
                VALUES ('k_old', 't_old', 'p_old', 'Old', '{new string('a', 64)}', now(), now() + interval '1 day');
            """);
        await MigrateAsync(owner, "Policy");

        await using (var db = Open(owner.Replace("tollgate_owner", "tollgate_app", StringComparison.Ordinal)))
        {
            var snapshot = SnapshotCompiler.Compile(await SnapshotReader.ReadAsync(db, CancellationToken.None), DateTimeOffset.UtcNow);
            Assert.Equal(1, snapshot.Version);
            Assert.Equal("k_old", Assert.Single(snapshot.Keys).Id);
            Assert.Empty(snapshot.Keys[0].Aliases);
        }

        await MigrateAsync(owner, "Identity");
        await MigrateAsync(owner, "Policy");
        await Sql.RunAsync(owner, """
            SELECT set_config('app.platform', 'on', false);
            INSERT INTO audit_events (id, tenant_id, actor_issuer, actor_subject, action, target, changes, occurred_at)
                VALUES ('e_1', NULL, 'i', 's', 'routing.published', '2', '{}', now());
            """);
        var refused = await Assert.ThrowsAsync<Npgsql.PostgresException>(() => MigrateAsync(owner, "Identity"));
        Assert.Contains("audit events", refused.MessageText, StringComparison.Ordinal);
    }
}
