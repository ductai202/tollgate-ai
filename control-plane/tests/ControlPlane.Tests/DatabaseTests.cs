using System.Net;
using System.Security.Claims;
using Microsoft.AspNetCore.Http;
using Microsoft.EntityFrameworkCore;
using Microsoft.Extensions.DependencyInjection;
using Npgsql;
using Tollgate.ControlPlane.Access;
using Tollgate.ControlPlane.Audit;
using Tollgate.ControlPlane.Data;

namespace Tollgate.ControlPlane.Tests;

/// <summary>The second layer of INV-01. These tests skip the API and talk to PostgreSQL as the application's role.</summary>
public sealed class DatabaseTests(PostgresServer server)
{
    private static readonly string[] TenantTables = ["api_keys", "audit_events", "limits", "memberships", "projects", "usage_entries"];

    /// <summary>A world with a row in every table.</summary>
    private async Task<World> FullWorld()
    {
        var world = await World.CreateAsync(server.Api);
        var limited = await server.Api.As(world.Admin).SendAsync("PUT", world.ProjectPath + "/limits", new { rpm = 10 }, "\"0\"");
        Assert.Equal(HttpStatusCode.OK, limited.Status);
        await Ledger.AddAsync(server.AdminConnection, world.Tenant, World.Unique("req"), 5);
        await Sql.RunAsync(server.AdminConnection, $"INSERT INTO usage_rejects (stream_id, fields, reason, recorded_at) VALUES ('{World.Unique("1")}', '[]', 'x', now())");
        return world;
    }

    private async Task<T> AsApp<T>(string? tenant, Func<NpgsqlConnection, Task<T>> work)
    {
        await using var connection = new NpgsqlConnection(server.AppConnection);
        await connection.OpenAsync();
        await using var transaction = await connection.BeginTransactionAsync();
        if (tenant is not null)
        {
            await using var set = new NpgsqlCommand("SELECT set_config('app.tenant_id', $1, true)", connection) { Parameters = { new() { Value = tenant } } };
            await set.ExecuteNonQueryAsync();
        }
        var result = await work(connection);
        await transaction.CommitAsync();
        return result;
    }

    private static async Task<long> Count(NpgsqlConnection connection, string table)
    {
        await using var command = new NpgsqlCommand($"SELECT count(*) FROM {table}", connection);
        return (long)(await command.ExecuteScalarAsync())!;
    }

    private static async Task<int> Execute(NpgsqlConnection connection, string sql)
    {
        await using var command = new NpgsqlCommand(sql, connection);
        return await command.ExecuteNonQueryAsync();
    }

    [Fact]
    public async Task The_application_role_owns_nothing_and_cannot_bypass_security()
    {
        Assert.Equal(["tollgate_app"], await Sql.ReadAsync(server.AppConnection, "SELECT current_user"));
        Assert.Empty(await Sql.ReadAsync(server.AdminConnection,
            "SELECT rolname FROM pg_roles WHERE rolname IN ('tollgate_app', 'tollgate_owner') AND (rolsuper OR rolbypassrls OR rolcreaterole OR rolcreatedb)"));
        Assert.Empty(await Sql.ReadAsync(server.AdminConnection, "SELECT tablename FROM pg_tables WHERE tableowner = 'tollgate_app'"));
        Assert.Empty(await Sql.ReadAsync(server.AdminConnection,
            "SELECT 1 FROM pg_auth_members m JOIN pg_roles r ON r.oid = m.member WHERE r.rolname = 'tollgate_app'"));
    }

    [Fact]
    public async Task Every_table_has_row_level_security()
    {
        // A new table without it fails here. The migration history holds no tenant data.
        var open = await Sql.ReadAsync(server.AdminConnection, """
            SELECT relname FROM pg_class
            WHERE relnamespace = 'public'::regnamespace AND relkind = 'r'
              AND NOT (relrowsecurity AND relforcerowsecurity)
            """);
        Assert.Equal(["__EFMigrationsHistory"], open);
    }

    [Fact]
    public async Task Without_a_tenant_there_are_no_rows()
    {
        await FullWorld();
        foreach (var table in TenantTables.Append("tenants"))
        {
            Assert.Equal(0, await AsApp(null, c => Count(c, table)));
            Assert.Equal(0, await AsApp("", c => Count(c, table)));
        }
    }

    [Fact]
    public async Task A_query_without_a_filter_sees_only_its_tenant()
    {
        World a = await FullWorld(), b = await FullWorld();
        foreach (var table in TenantTables)
        {
            Assert.True(await AsApp(a.Tenant, c => Count(c, table)) > 0);
            Assert.Equal(0, await AsApp(a.Tenant, c => Count(c, $"{table} WHERE tenant_id = '{b.Tenant}'")));
        }
        Assert.Equal(1, await AsApp(a.Tenant, c => Count(c, "tenants")));
        Assert.Equal(0, await AsApp(a.Tenant, c => Execute(c, $"UPDATE projects SET name = 'stolen' WHERE id = '{b.Project}'")));
        Assert.Equal(0, await AsApp(a.Tenant, c => Execute(c, $"UPDATE limits SET rpm = NULL WHERE scope_id = '{b.Project}'")));
        Assert.Equal(0, await AsApp(a.Tenant, c => Execute(c, $"DELETE FROM memberships WHERE id = '{b.Member}'")));
    }

    [Fact]
    public async Task A_row_cannot_be_written_into_another_tenant()
    {
        World a = await World.CreateAsync(server.Api), b = await World.CreateAsync(server.Api);
        var policy = await Assert.ThrowsAsync<PostgresException>(() => AsApp(a.Tenant, c => Execute(c,
            $"INSERT INTO projects (id, tenant_id, name, status, created_at, row_version) VALUES ('prj_x', '{b.Tenant}', 'x', 'active', now(), 1)")));
        Assert.Equal(PostgresErrorCodes.InsufficientPrivilege, policy.SqlState);
        var limit = await Assert.ThrowsAsync<PostgresException>(() => AsApp(a.Tenant, c => Execute(c,
            $"INSERT INTO limits (tenant_id, scope_type, scope_id, rpm, row_version) VALUES ('{b.Tenant}', 'project', '{b.Project}', 0, 1)")));
        Assert.Equal(PostgresErrorCodes.InsufficientPrivilege, limit.SqlState);
        var wrong = await Assert.ThrowsAsync<PostgresException>(() => AsApp(a.Tenant, c => Execute(c,
            $"INSERT INTO limits (tenant_id, scope_type, scope_id, rpm, row_version) VALUES ('{a.Tenant}', 'tenant', '{b.Tenant}', 0, 1)")));
        Assert.Equal(PostgresErrorCodes.CheckViolation, wrong.SqlState);

        // The tenant is right but the project is not. Foreign keys ignore row-level security, so the key itself must hold the tenant.
        var foreign = await Assert.ThrowsAsync<PostgresException>(() => AsApp(a.Tenant, c => Execute(c, $"""
            INSERT INTO api_keys (id, tenant_id, project_id, name, secret_sha256, created_at, expires_at)
            VALUES ('key_x', '{a.Tenant}', '{b.Project}', 'x', '{new string('0', 64)}', now(), now())
            """)));
        Assert.Equal(PostgresErrorCodes.ForeignKeyViolation, foreign.SqlState);
    }

    [Fact]
    public async Task The_platform_setting_opens_only_the_tenant_list()
    {
        await World.CreateAsync(server.Api);
        await AsApp(null, async c =>
        {
            await Execute(c, "SELECT set_config('app.platform', 'on', true)");
            Assert.True(await Count(c, "tenants") > 0);
            Assert.Equal(0, await Execute(c, "UPDATE tenants SET name = name"));
            foreach (var table in TenantTables)
            {
                Assert.Equal(0, await Count(c, $"{table} WHERE tenant_id IS NOT NULL"));
            }
            return 0;
        });
    }

    [Fact]
    public async Task Only_the_relay_can_read_or_mark_messages()
    {
        var world = await World.CreateAsync(server.Api);
        await server.Api.As(world.Admin).PostAsync(world.KeyPath + "/revoke");
        await AsApp(world.Tenant, async c =>
        {
            await Execute(c, "SELECT set_config('app.platform', 'on', true), set_config('app.compiler', 'on', true)");
            Assert.Equal(0, await Count(c, "outbox"));
            Assert.Equal(0, await Execute(c, "UPDATE outbox SET sent_at = now()"));
            Assert.Equal(0, await Execute(c, "DELETE FROM outbox"));
            return 0;
        });
        await using var db = NewDb();
        await using var transaction = await db.Database.BeginTransactionAsync();
        await db.UseRelayAsync(CancellationToken.None);
        Assert.True(await db.Outbox.AnyAsync(m => m.SentAt == null));
        // If the relay's machine disappears, its lock must not stay.
        Assert.Equal("30s", (await db.Database.SqlQuery<string>($"SELECT current_setting('idle_in_transaction_session_timeout') AS \"Value\"").ToListAsync()).Single());
    }

    [Fact]
    public async Task Only_the_recorder_adds_to_the_ledger_or_sees_rejects()
    {
        World a = await FullWorld(), b = await FullWorld();
        string Entry(string tenant) => Ledger.Insert(
            $"VALUES ('{tenant}', 'p', 'k', '{World.Unique("req")}', 1, 'settlement', 0, 'estimated', 'completed', 'a', 'd', 1, 1, 0, 0, 0, 0, 0, '202612', now(), now())");
        string Reject() => $"INSERT INTO usage_rejects (stream_id, fields, reason, recorded_at) VALUES ('{World.Unique("1")}', '[]', 'x', now())";
        const string others = "SELECT set_config('app.platform', 'on', true), set_config('app.compiler', 'on', true), set_config('app.relay', 'on', true)";
        await AsApp(a.Tenant, async c =>
        {
            await Execute(c, others);
            Assert.Equal(0, await Count(c, "usage_rejects"));
            Assert.Equal(1, await Count(c, "usage_entries"));
            return 0;
        });
        foreach (var sql in new[] { Entry(a.Tenant), Entry(b.Tenant), Reject() })
        {
            var error = await Assert.ThrowsAsync<PostgresException>(() => AsApp(a.Tenant, async c => await Execute(c, others) + await Execute(c, sql)));
            Assert.Equal(PostgresErrorCodes.InsufficientPrivilege, error.SqlState);
        }

        await using var db = NewDb();
        await using var transaction = await db.Database.BeginTransactionAsync();
        await db.UseLedgerAsync(CancellationToken.None);
        Assert.Equal(2, await db.UsageEntries.IgnoreQueryFilters().CountAsync(e => e.TenantId == a.Tenant || e.TenantId == b.Tenant));
        Assert.True(await db.UsageRejects.AnyAsync());
        Assert.Equal(1, await db.Database.ExecuteSqlRawAsync(Entry(b.Tenant)));
        Assert.Equal(1, await db.Database.ExecuteSqlRawAsync(Reject()));
        Assert.Equal(0, await db.Tenants.CountAsync());
        // If the recorder's machine disappears, its lock must not stay.
        Assert.Equal("30s", (await db.Database.SqlQuery<string>($"SELECT current_setting('idle_in_transaction_session_timeout') AS \"Value\"").ToListAsync()).Single());
    }

    [Fact]
    public async Task Only_the_save_of_a_correction_may_add_to_the_ledger()
    {
        var world = await World.CreateAsync(server.Api);
        await using var db = NewDb();
        await using var transaction = await db.Database.BeginTransactionAsync();
        await db.UseTenantAsync(world.Tenant, CancellationToken.None);
        await db.SaveToLedgerAsync(CancellationToken.None);
        Assert.Equal(0, await db.UsageEntries.IgnoreQueryFilters().CountAsync(e => e.TenantId != world.Tenant));
        var error = await Assert.ThrowsAsync<PostgresException>(() => db.Database.ExecuteSqlRawAsync(Ledger.Insert(
            $"VALUES ('{world.Tenant}', 'p', 'k', '{World.Unique("req")}', 1, 'settlement', 0, 'estimated', 'completed', 'a', 'd', 1, 1, 0, 0, 0, 0, 0, '202612', now(), now())")));
        Assert.Equal(PostgresErrorCodes.InsufficientPrivilege, error.SqlState);
    }

    [Theory]
    [InlineData("UPDATE usage_entries SET cost_micro_usd = 0")]
    [InlineData("DELETE FROM usage_entries")]
    [InlineData("TRUNCATE usage_entries")]
    [InlineData("UPDATE usage_rejects SET reason = ''")]
    [InlineData("DELETE FROM usage_rejects")]
    [InlineData("TRUNCATE usage_rejects")]
    [InlineData("INSERT INTO outbox (topic, payload, created_at, sent_at) VALUES ('revoked', '{}', now(), now())")]
    [InlineData("UPDATE outbox SET payload = '{}'")]
    [InlineData("DELETE FROM limits")]
    [InlineData("UPDATE limits SET scope_id = scope_id")]
    [InlineData("UPDATE audit_events SET action = 'x'")]
    [InlineData("DELETE FROM audit_events")]
    [InlineData("TRUNCATE audit_events")]
    [InlineData("DELETE FROM api_keys")]
    [InlineData("DELETE FROM projects")]
    [InlineData("DELETE FROM tenants")]
    [InlineData("UPDATE api_keys SET secret_sha256 = secret_sha256")]
    [InlineData("UPDATE projects SET tenant_id = tenant_id")]
    [InlineData("ALTER TABLE projects DISABLE ROW LEVEL SECURITY")]
    [InlineData("CREATE TABLE extra (id int)")]
    public async Task History_and_ownership_cannot_be_changed(string sql)
    {
        var world = await World.CreateAsync(server.Api);
        var error = await Assert.ThrowsAsync<PostgresException>(() => AsApp(world.Tenant, c => Execute(c, sql)));
        Assert.Equal(PostgresErrorCodes.InsufficientPrivilege, error.SqlState);
    }

    [Fact]
    public async Task Two_tenants_share_one_connection_safely()
    {
        var connection = new NpgsqlConnectionStringBuilder(server.AppConnection) { MaxPoolSize = 1, ApplicationName = "pool-of-one" };
        await using var api = new ControlPlaneApi(connection.ConnectionString);
        World a = await World.CreateAsync(api), b = await World.CreateAsync(api);
        for (var i = 0; i < 5; i++)
        {
            Assert.Equal(HttpStatusCode.OK, (await api.As(a.Admin).GetAsync(a.ProjectPath)).Status);
            Assert.Equal(HttpStatusCode.NotFound, (await api.As(b.Admin).GetAsync(a.ProjectPath)).Status);
            Assert.Equal(HttpStatusCode.OK, (await api.As(b.Admin).GetAsync(b.ProjectPath)).Status);
            Assert.Equal(HttpStatusCode.Forbidden, (await api.As(a.Admin).GetAsync("/tenants")).Status);
        }
    }

    [Fact]
    public async Task The_tenant_setting_ends_with_the_transaction()
    {
        // On one connection, so this does not depend on the pool cleaning up.
        var world = await World.CreateAsync(server.Api);
        await using var db = NewDb();
        await db.Database.OpenConnectionAsync();
        await using (var transaction = await db.Database.BeginTransactionAsync())
        {
            await db.UseTenantAsync(world.Tenant, CancellationToken.None);
            await db.UsePlatformAsync(CancellationToken.None);
            Assert.Equal(1, await db.Projects.CountAsync());
            await transaction.CommitAsync();
        }
        Assert.Equal(0, await db.Projects.IgnoreQueryFilters().CountAsync());
        Assert.Equal(0, await db.Tenants.CountAsync());
    }

    [Fact]
    public async Task A_refused_request_saves_nothing_even_if_the_endpoint_already_did()
    {
        var world = await World.CreateAsync(server.Api);
        await using var scope = server.Api.Services.CreateAsyncScope();
        var db = scope.ServiceProvider.GetRequiredService<ControlPlaneDb>();
        var http = new DefaultHttpContext { RequestServices = scope.ServiceProvider };
        http.User = new ClaimsPrincipal(new ClaimsIdentity([new("iss", ControlPlaneApi.Issuer), new("sub", world.Admin)], "test"));
        http.Request.Method = "POST";
        http.Request.RouteValues["tenant"] = world.Tenant;
        http.SetEndpoint(new Endpoint(null, new EndpointMetadataCollection(new AccessRule(TenantRole.TenantAdmin)), null));
        scope.ServiceProvider.GetRequiredService<IHttpContextAccessor>().HttpContext = http;

        var filter = scope.ServiceProvider.GetRequiredService<TenantTransaction>();
        await filter.InvokeAsync(EndpointFilterInvocationContext.Create(http), async _ =>
        {
            (await db.Projects.SingleAsync()).Name = "Half done";
            scope.ServiceProvider.GetRequiredService<AuditLog>().Record(world.Tenant, "test", world.Project, new Changes());
            await db.SaveChangesAsync();
            return Answers.Conflict("refused");
        });
        Assert.Equal(["Search"], await Sql.ReadAsync(server.AdminConnection, $"SELECT name FROM projects WHERE id = '{world.Project}'"));
    }

    [Fact]
    public async Task The_model_and_the_migrations_agree()
    {
        await using var db = NewDb();
        Assert.False(db.Database.HasPendingModelChanges());
    }

    [Fact]
    public async Task A_change_without_an_audit_event_is_refused()
    {
        var world = await World.CreateAsync(server.Api);
        await using var db = NewDb();
        await using var transaction = await db.Database.BeginTransactionAsync();
        await db.UseTenantAsync(world.Tenant, CancellationToken.None);
        (await db.Projects.SingleAsync()).Name = "Silent";
        await Assert.ThrowsAsync<InvalidOperationException>(() => db.SaveChangesAsync());
    }

    [Fact]
    public async Task The_tenant_cannot_be_set_outside_a_transaction()
    {
        await using var db = NewDb();
        await Assert.ThrowsAsync<InvalidOperationException>(() => db.UseTenantAsync("ten_x", CancellationToken.None));
    }

    [Theory]
    [InlineData("settlement", 0, 0, true)]
    [InlineData("settlement", -1, 0, false)]
    [InlineData("settlement", 0, -1, false)]
    [InlineData("uncertain_hold", 0, -1, false)]
    [InlineData("adjustment", -1, -1, true)]
    [InlineData("refund", 1, 1, false)]
    public async Task Only_an_adjustment_may_hold_less_than_nothing(string kind, long tokens, long cost, bool allowed)
    {
        Task Add() => Ledger.AddAsync(server.AdminConnection, "t_amounts", World.Unique("req"), cost, kind, input: tokens);
        if (allowed)
        {
            await Add();
            return;
        }
        Assert.Equal(PostgresErrorCodes.CheckViolation, (await Assert.ThrowsAsync<PostgresException>(Add)).SqlState);
    }

    [Fact]
    public async Task Each_correction_of_an_attempt_has_its_own_number()
    {
        var request = World.Unique("req");
        Task Add(string kind, int sequence) => Ledger.AddAsync(server.AdminConnection, "t_corrected", request, 1, kind, sequence: sequence);
        await Add("settlement", 0);
        await Add("adjustment", 1);
        await Add("adjustment", 2);
        foreach (var (kind, sequence) in new[] { ("adjustment", 2), ("settlement", 1), ("uncertain_hold", 0) })
        {
            var error = await Assert.ThrowsAsync<PostgresException>(() => Add(kind, sequence));
            Assert.Equal(PostgresErrorCodes.UniqueViolation, error.SqlState);
        }
    }

    private ControlPlaneDb NewDb() => new(new DbContextOptionsBuilder<ControlPlaneDb>().UseNpgsql(server.AppConnection).Options);
}
