using Microsoft.EntityFrameworkCore;
using Npgsql;
using StackExchange.Redis;
using Tollgate.ControlPlane.Data;
using Tollgate.ControlPlane.Revocation;

namespace Tollgate.ControlPlane;

/// <summary>
/// Moves batches between PostgreSQL and Redis until the control plane stops. While one of them is away it keeps
/// trying, and logs that at most once a minute.
/// </summary>
public abstract class RedisWorker(IConfiguration configuration) : BackgroundService
{
    private static readonly TimeSpan Pause = TimeSpan.FromMilliseconds(500), LogPause = TimeSpan.FromMinutes(1);

    // Without the application's logger, because EF Core would log every failed attempt, twice a second.
    private readonly DbContextOptions<ControlPlaneDb> database = (DbContextOptions<ControlPlaneDb>)new DbContextOptionsBuilder<ControlPlaneDb>()
        .UseTollgate(configuration.GetConnectionString("ControlPlane")).Options;

    /// <summary>After a full batch the next one follows at once.</summary>
    protected abstract int BatchSize { get; }

    /// <summary>Handles one batch, and returns its size, or null if another control plane is doing it.</summary>
    protected abstract Task<int?> RunBatchAsync(IDatabase redis, CancellationToken cancel);

    /// <summary>Runs before each round, also while Redis is away, to look at what only needs PostgreSQL.</summary>
    protected virtual Task ObserveAsync(CancellationToken cancel) => Task.CompletedTask;

    protected abstract void ReportOff();
    protected abstract void ReportFailing(string problem);
    protected abstract void ReportWorking();

    protected ControlPlaneDb OpenDatabase() => new(database);

    protected override async Task ExecuteAsync(CancellationToken stoppingToken)
    {
        if (configuration.GetConnectionString(RedisSettings.Name) is not { Length: > 0 } text)
        {
            ReportOff(); // only in Development, see StartupChecks
            return;
        }

        ConnectionMultiplexer? redis = null;
        DateTimeOffset nextLog = default;
        var failing = false;
        try
        {
            while (!stoppingToken.IsCancellationRequested)
            {
                var done = 0;
                try
                {
                    await ObserveAsync(stoppingToken);
                }
                catch (Exception) when (!stoppingToken.IsCancellationRequested)
                {
                    // Only telemetry. The batch needs the same database, and reports the problem.
                }
                try
                {
                    redis ??= await ConnectionMultiplexer.ConnectAsync(RedisSettings.TryParse(text)
                        ?? throw new InvalidOperationException("ConnectionStrings:Redis is not valid."));
                    if (await RunBatchAsync(redis.GetDatabase(), stoppingToken) is { } count)
                    {
                        done = count;
                        if (failing)
                        {
                            failing = false;
                            ReportWorking();
                        }
                    }
                }
                catch (Exception error) when (!stoppingToken.IsCancellationRequested)
                {
                    // Every kind of error, because one that leaves this method would stop the whole control plane.
                    if (DateTimeOffset.UtcNow >= nextLog)
                    {
                        nextLog = DateTimeOffset.UtcNow + LogPause;
                        failing = true;
                        ReportFailing(Describe(error));
                    }
                }
                if (done < BatchSize)
                {
                    await Task.Delay(Pause, stoppingToken);
                }
            }
        }
        catch (Exception) when (stoppingToken.IsCancellationRequested)
        {
            // The control plane is stopping. A command to Redis cannot be cancelled, and can end with an error of its own.
        }
        finally
        {
            if (redis is not null)
            {
                await redis.DisposeAsync();
            }
        }
    }

    /// <summary>The kind of error only. The message of a library can hold addresses and names.</summary>
    private static string Describe(Exception error) => error switch
    {
        RedisException or RedisTimeoutException => $"Redis, {error.GetType().Name}",
        NpgsqlException or InvalidOperationException { InnerException: NpgsqlException } => $"PostgreSQL, {(error as PostgresException)?.SqlState ?? error.GetType().Name}",
        _ => error.GetType().Name,
    };
}
