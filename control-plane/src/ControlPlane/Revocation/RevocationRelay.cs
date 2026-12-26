using System.Diagnostics;
using Microsoft.EntityFrameworkCore;
using StackExchange.Redis;
using Tollgate.ControlPlane.Data;

namespace Tollgate.ControlPlane.Revocation;

/// <summary>
/// Copies the outbox to Redis, where gateways see a revocation with their next request (ADR-0002).
/// It may fail for as long as it wants: the messages wait, and snapshots remove the key as well.
/// </summary>
public sealed partial class RevocationRelay(IConfiguration configuration, ILogger<RevocationRelay> log, Telemetry telemetry) : RedisWorker(configuration)
{
    public const long LockId = 7_655_001; // any number that nothing else in this database uses. The recorder has the next one

    /// <summary>Longer than the 15 minutes that a gateway may use an old snapshot, which still has the key.</summary>
    public static readonly TimeSpan MarkerLife = TimeSpan.FromHours(24);
    private static readonly TimeSpan CleanUpPause = TimeSpan.FromHours(1), KeepSent = TimeSpan.FromDays(30);

    /// <summary>Well below the time after which PostgreSQL ends the transaction, and with it the lock (UseRelayAsync).</summary>
    private static readonly TimeSpan SendTime = TimeSpan.FromSeconds(10);
    private DateTimeOffset nextCleanUp;

    protected override int BatchSize => 100;

    /// <summary>
    /// Counts what waits, without the lock. So it also works while Redis is away, and each control plane reports
    /// what it sees itself, instead of what it saw when it last held the lock.
    /// </summary>
    protected override async Task ObserveAsync(CancellationToken cancel)
    {
        await using var db = OpenDatabase();
        await using var transaction = await db.Database.BeginTransactionAsync(cancel);
        await db.UseRelayAsync(cancel);
        var waiting = await db.Outbox.Where(r => r.SentAt == null).GroupBy(r => 1)
            .Select(g => new { Count = g.LongCount(), Oldest = g.Min(r => r.CreatedAt) }).SingleOrDefaultAsync(cancel);
        telemetry.SawRevocations(waiting?.Count ?? 0, waiting is null ? TimeSpan.Zero : Clock.Now - waiting.Oldest);
    }

    /// <summary>
    /// Sends one batch, and returns its size, or null if another control plane is sending. A crash after Redis was
    /// written and before the commit sends the same rows again. That is harmless: SET and DEL give the same result a
    /// second time, and the rows come in the same order, so the newest change of each target is still the last one.
    /// </summary>
    protected override async Task<int?> RunBatchAsync(IDatabase redis, CancellationToken cancel)
    {
        await using var db = OpenDatabase();
        await using var transaction = await db.Database.BeginTransactionAsync(cancel);
        // One sender at a time, or a slow one could overwrite a newer change. The lock ends with the transaction.
        if (!await db.TryLockAsync(LockId, cancel))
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

    protected override void ReportOff() => LogOff(log);
    protected override void ReportFailing(string problem) => LogFailing(log, problem);
    protected override void ReportWorking() => LogWorking(log);

    [LoggerMessage(Level = LogLevel.Warning, Message = "ConnectionStrings:Redis is not set. Revocations reach gateways only with the next snapshot")]
    private static partial void LogOff(ILogger logger);

    [LoggerMessage(Level = LogLevel.Error, Message = "Revocations do not reach Redis, and wait: {Problem}")]
    private static partial void LogFailing(ILogger logger, string problem);

    [LoggerMessage(Level = LogLevel.Information, Message = "Revocations reach Redis again")]
    private static partial void LogWorking(ILogger logger);
}
