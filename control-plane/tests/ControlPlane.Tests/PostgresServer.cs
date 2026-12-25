using DotNet.Testcontainers.Builders;
using DotNet.Testcontainers.Containers;
using Npgsql;
using Testcontainers.PostgreSql;
using Tollgate.ControlPlane.Data;

[assembly: AssemblyFixture(typeof(Tollgate.ControlPlane.Tests.PostgresServer))]

namespace Tollgate.ControlPlane.Tests;

/// <summary>
/// A real PostgreSQL, with the same roles as a deployment. The API under test always
/// connects as <c>tollgate_app</c>, because a superuser would bypass row-level security.
/// A real Redis starts next to it. Its keys hold random IDs, so all tests can share it.
/// </summary>
public sealed class PostgresServer : IAsyncLifetime
{
    private const string Password = "test-only";
    private readonly PostgreSqlContainer container = new PostgreSqlBuilder("postgres:18-alpine")
        .WithEnvironment("TOLLGATE_OWNER_PASSWORD", Password)
        .WithEnvironment("TOLLGATE_APP_PASSWORD", Password)
        .WithResourceMapping(File.ReadAllBytes(Repository.PathTo("deploy/postgres/10-roles.sh")), FilePath.Of("/docker-entrypoint-initdb.d/10-roles.sh"))
        .WithCommand("-c", "max_connections=300", "-c", "fsync=off")
        .Build();

    private readonly IContainer redis = new ContainerBuilder("redis:8-alpine")
        .WithPortBinding(6379, assignRandomHostPort: true)
        .WithCommand("redis-server", "--save", "")
        .WithWaitStrategy(Wait.ForUnixContainer().UntilCommandIsCompleted("redis-cli", "ping"))
        .Build();

    public string AppConnection { get; private set; } = "";
    public string AdminConnection { get; private set; } = "";
    public string RedisConnection { get; private set; } = "";
    public ControlPlaneApi Api { get; private set; } = null!;

    public async ValueTask InitializeAsync()
    {
        await Task.WhenAll(container.StartAsync(), redis.StartAsync());
        RedisConnection = $"127.0.0.1:{redis.GetMappedPublicPort(6379)}";
        (AppConnection, AdminConnection) = await MigrateAsync("tollgate");
        Api = new ControlPlaneApi(AppConnection);
    }

    /// <summary>A second database, for a test that breaks permissions.</summary>
    public async Task<(string App, string Admin)> NewDatabaseAsync(string name)
    {
        await CreateDatabaseAsync(name);
        return await MigrateAsync(name);
    }

    /// <summary>An empty database, for a test that migrates it step by step. Returns the owner's connection.</summary>
    public async Task<string> CreateDatabaseAsync(string name)
    {
        await Sql.RunAsync(container.GetConnectionString(), $"CREATE DATABASE {name} OWNER tollgate_owner");
        return As("tollgate_owner", name);
    }

    private async Task<(string App, string Admin)> MigrateAsync(string database)
    {
        await Migrator.RunAsync(As("tollgate_owner", database), CancellationToken.None);
        var admin = new NpgsqlConnectionStringBuilder(container.GetConnectionString()) { Database = database };
        return (As("tollgate_app", database), admin.ConnectionString);
    }

    private string As(string user, string database) =>
        new NpgsqlConnectionStringBuilder(container.GetConnectionString()) { Database = database, Username = user, Password = Password }.ConnectionString;

    public async ValueTask DisposeAsync()
    {
        await Api.DisposeAsync();
        await container.DisposeAsync();
        await redis.DisposeAsync();
    }
}

public static class Repository
{
    public static string PathTo(string relative)
    {
        for (var folder = new DirectoryInfo(AppContext.BaseDirectory); folder is not null; folder = folder.Parent)
        {
            if (Directory.Exists(Path.Combine(folder.FullName, "contracts")))
            {
                return Path.Combine(folder.FullName, relative);
            }
        }
        throw new DirectoryNotFoundException("The repository root was not found.");
    }
}

/// <summary>A change by someone else that has started but not committed.</summary>
public sealed class OpenTransaction : IAsyncDisposable
{
    private readonly NpgsqlConnection connection;
    private readonly NpgsqlTransaction transaction;

    private OpenTransaction(NpgsqlConnection connection, NpgsqlTransaction transaction) =>
        (this.connection, this.transaction) = (connection, transaction);

    public static async Task<OpenTransaction> StartAsync(string connectionString, string sql)
    {
        var connection = new NpgsqlConnection(connectionString);
        await connection.OpenAsync();
        var transaction = await connection.BeginTransactionAsync();
        await using var command = new NpgsqlCommand(sql, connection, transaction);
        Assert.Equal(1, await command.ExecuteNonQueryAsync());
        return new OpenTransaction(connection, transaction);
    }

    /// <summary>Gives the call time to reach the changed row, then commits.</summary>
    public async Task CommitAfterAsync(Task call)
    {
        await Task.WhenAny(call, Task.Delay(700));
        await transaction.CommitAsync();
    }

    public async ValueTask DisposeAsync()
    {
        await transaction.DisposeAsync();
        await connection.DisposeAsync();
    }
}

public static class Sql
{
    public static async Task<int> RunAsync(string connection, string sql)
    {
        await using var source = NpgsqlDataSource.Create(connection);
        await using var command = source.CreateCommand(sql);
        return await command.ExecuteNonQueryAsync();
    }

    public static async Task<List<string>> ReadAsync(string connection, string sql)
    {
        await using var source = NpgsqlDataSource.Create(connection);
        await using var command = source.CreateCommand(sql);
        await using var reader = await command.ExecuteReaderAsync();
        var rows = new List<string>();
        while (await reader.ReadAsync())
        {
            rows.Add(reader.GetValue(0).ToString()!);
        }
        return rows;
    }
}
