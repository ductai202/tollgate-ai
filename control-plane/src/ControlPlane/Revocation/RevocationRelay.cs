using System.Diagnostics;
using Microsoft.EntityFrameworkCore;
using Npgsql;
using StackExchange.Redis;
using Tollgate.ControlPlane.Data;

namespace Tollgate.ControlPlane.Revocation;

/// <summary>
/// Copies the outbox to Redis, where gateways see a revocation with their next request (ADR-0002).
/// It may fail for as long as it wants: the messages wait, and snapshots remove the key as well.
/// </summary>
public sealed partial class RevocationRelay(IConfiguration configuration, ILogger<RevocationRelay> log) : BackgroundService
{
    private const long LockId = 7_655_001; // any number that nothing else in this database uses
    private const int BatchSize = 100;

    /// <summary>Longer than the 15 minutes that a gateway may use an old snapshot, which still has the key.</summary>
    private static readonly TimeSpan MarkerLife = TimeSpan.FromHours(24);
    private static readonly TimeSpan Pause = TimeSpan.FromMilliseconds(500), LogPause = TimeSpan.FromMinutes(1),
        CleanUpPause = TimeSpan.FromHours(1), KeepSent = TimeSpan.FromDays(30);

    // Without the application's logger, because EF Core would log every failed attempt, twice a second.
    private readonly DbContextOptions<ControlPlaneDb> database = new DbContextOptionsBuilder<ControlPlaneDb>()
        .UseNpgsql(configuration.GetConnectionString("ControlPlane")).Options;

    /// <summary>Well below the time after which PostgreSQL ends the transaction, and with it the lock (UseRelayAsync).</summary>
    private static readonly TimeSpan SendTime = TimeSpan.FromSeconds(10);
    private DateTimeOffset nextCleanUp;

    protected override async Task ExecuteAsync(CancellationToken stoppingToken)
    {
        if (configuration.GetConnectionString(RedisSettings.Name) is not { Length: > 0 } text)
        {
            LogOff(log); // only in Development, see StartupChecks
            return;
        }

        ConnectionMultiplexer? redis = null;
        DateTimeOffset nextLog = default;
        var failing = false;
        try
        {
            while (!stoppingToken.IsCancellationRequested)
            {
                var sent = 0;
                try
                {
                    redis ??= await ConnectionMultiplexer.ConnectAsync(RedisSettings.TryParse(text)
                        ?? throw new InvalidOperationException("ConnectionStrings:Redis is not valid."));
                    if (await SendAsync(redis.GetDatabase(), stoppingToken) is { } count)
                    {
                        sent = count;
                        if (failing)
                        {
                            failing = false;
                            LogWorking(log);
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
                        LogFailing(log, Describe(error));
                    }
                }
                if (sent < BatchSize)
                {
                    await Task.Delay(Pause, stoppingToken);
                }
            }
        }
        catch (OperationCanceledException) when (stoppingToken.IsCancellationRequested)
        {
            // The control plane is stopping.
        }
        finally
        {
            if (redis is not null)
            {
                await redis.DisposeAsync();
            }
        }
    }

    /// <summary>
    /// Sends one batch, and returns its size, or null if another control plane is sending. A crash after Redis was
    /// written and before the commit sends the same rows again. That is harmless: SET and DEL give the same result a
    /// second time, and the rows come in the same order, so the newest change of each target is still the last one.
    /// </summary>
    private async Task<int?> SendAsync(IDatabase redis, CancellationToken cancel)
    {
        await using var db = new ControlPlaneDb(database);
        await using var transaction = await db.Database.BeginTransactionAsync(cancel);
        // One sender at a time, or a slow one could overwrite a newer change. The lock ends with the transaction.
        if (!(await db.Database.SqlQuery<bool>($"SELECT pg_try_advisory_xact_lock({LockId}) AS \"Value\"").ToListAsync(cancel)).Single())
        {
            return null;
        }
        await db.UseRelayAsync(cancel);
        var rows = await db.Outbox.FromSql($"SELECT * FROM outbox WHERE sent_at IS NULL ORDER BY id LIMIT {BatchSize} FOR UPDATE")
            .AsNoTracking().ToListAsync(cancel);
        var ids = new List<long>();
        var started = Stopwatch.GetTimestamp();
        foreach (var row in rows.OrderBy(r => r.Id))
        {
            if (Stopwatch.GetElapsedTime(started) > SendTime)
            {
                break; // the rest is in the next batch
            }
            // Written out, because the library would choose SETEX and UNLINK, which a restricted user may lack.
            var key = Marker.From(row.Payload).RedisKey;
            await (row.Topic == OutboxMessage.Revoked
                ? redis.ExecuteAsync("SET", key, "1", "EX", (long)MarkerLife.TotalSeconds)
                : redis.ExecuteAsync("DEL", key));
            ids.Add(row.Id);
        }
        if (rows.Count > 0)
        {
            await db.Outbox.Where(r => ids.Contains(r.Id)).ExecuteUpdateAsync(r => r.SetProperty(x => x.SentAt, Clock.Now), cancel);
        }
        var now = Clock.Now;
        if (now >= nextCleanUp)
        {
            await db.Outbox.Where(r => r.SentAt < now - KeepSent).ExecuteDeleteAsync(cancel);
            nextCleanUp = now + CleanUpPause;
        }
        await transaction.CommitAsync(cancel);
        return rows.Count;
    }

    /// <summary>The kind of error only. The message of a library can hold addresses and names.</summary>
    private static string Describe(Exception error) => error switch
    {
        RedisException or RedisTimeoutException => $"Redis, {error.GetType().Name}",
        NpgsqlException or InvalidOperationException { InnerException: NpgsqlException } => $"PostgreSQL, {(error as PostgresException)?.SqlState ?? error.GetType().Name}",
        _ => error.GetType().Name,
    };

    [LoggerMessage(Level = LogLevel.Warning, Message = "ConnectionStrings:Redis is not set. Revocations reach gateways only with the next snapshot")]
    private static partial void LogOff(ILogger logger);

    [LoggerMessage(Level = LogLevel.Error, Message = "Revocations do not reach Redis, and wait: {Problem}")]
    private static partial void LogFailing(ILogger logger, string problem);

    [LoggerMessage(Level = LogLevel.Information, Message = "Revocations reach Redis again")]
    private static partial void LogWorking(ILogger logger);
}
