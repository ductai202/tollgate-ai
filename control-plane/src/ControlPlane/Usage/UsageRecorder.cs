using System.Text.Json;
using Microsoft.EntityFrameworkCore;
using Microsoft.EntityFrameworkCore.Storage;
using Npgsql;
using StackExchange.Redis;
using Tollgate.ControlPlane.Data;
using IDatabase = StackExchange.Redis.IDatabase;

namespace Tollgate.ControlPlane.Usage;

/// <summary>
/// Moves usage events from Redis to the ledger. An event leaves Redis only after its row is committed, and the
/// database allows one charge per attempt, so events may come twice and in any order (ADR-0003).
/// </summary>
public sealed partial class UsageRecorder(IConfiguration configuration, ILogger<UsageRecorder> log) : RedisWorker(configuration)
{
    private const string Stream = "usage-events";
    private const long LockId = 7_655_002; // the relay has the one before

    private const string Columns = """
        tenant_id, project_id, api_key_id, request_id, attempt_no, kind, sequence, basis, outcome, alias, deployment_id, price_version,
        policy_version, estimated_input_tokens, estimated_output_tokens, input_tokens, output_tokens, cost_micro_usd, month, occurred_at, recorded_at
        """;

    private static readonly JsonSerializerOptions Json = new() { PropertyNamingPolicy = JsonNamingPolicy.SnakeCaseLower };

    /// <summary>What was logged about events that are still in Redis, so that a batch that is repeated does not log it again.</summary>
    private readonly HashSet<string> logged = [];

    private sealed record Event(StreamEntry Source, UsageEntry Entry);

    private sealed record Reject(StreamEntry Source, string Reason);

    protected override int BatchSize => 500;

    /// <summary>
    /// The lock ends with the commit, so another recorder can read the same events before they are deleted here.
    /// That is harmless. It finds every row already there and adds nothing, and each recorder deletes only the IDs that
    /// it has seen committed itself. Redis never gives an ID to a second event. A crash before the deletion is the same case.
    /// The lock only saves the work of doing everything twice.
    /// </summary>
    protected override async Task<int?> RunBatchAsync(IDatabase redis, CancellationToken cancel)
    {
        await using var db = OpenDatabase();
        await using var transaction = await db.Database.BeginTransactionAsync(cancel);
        if (!await db.TryLockAsync(LockId, cancel))
        {
            return null;
        }
        await db.UseLedgerAsync(cancel);
        var batch = await redis.StreamRangeAsync(Stream, "-", "+", BatchSize);
        var events = new List<Event>();
        var rejects = new List<Reject>();
        foreach (var source in batch)
        {
            if (UsageEvent.Read(source.Values, Clock.Now, out var reason) is { } entry)
            {
                events.Add(new(source, entry));
            }
            else
            {
                rejects.Add(new(source, reason));
            }
        }
        var added = await AddAsync(db, transaction, events, rejects, cancel);
        var conflicts = added < events.Count ? await FindConflictsAsync(db, events, cancel) : [];
        // The amount of a second charge must not get lost, even if it does not count.
        foreach (var (source, reason) in rejects.Concat(conflicts.Select(c => new Reject(c.Source, "Its attempt already has a different charge."))))
        {
            await db.Database.ExecuteSqlAsync($"""
                INSERT INTO usage_rejects (stream_id, fields, reason, recorded_at)
                VALUES ({source.Id.ToString()}, {UsageEvent.RawFields(source.Values)}::json, {reason}, {Clock.Now}) ON CONFLICT DO NOTHING
                """, cancel);
        }
        await transaction.CommitAsync(cancel);

        foreach (var (source, _) in rejects.Where(r => logged.Add(r.Source.Id.ToString())))
        {
            LogRejected(log, source.Id.ToString());
        }
        foreach (var (_, entry) in conflicts.Where(c => logged.Add(c.Source.Id.ToString())))
        {
            LogConflict(log, entry.RequestId);
        }
        if (batch.Length > 0)
        {
            await redis.StreamDeleteAsync(Stream, [.. batch.Select(e => e.Id)]);
        }
        logged.Clear();
        return batch.Length;
    }

    /// <summary>
    /// Adds the entries that are not there yet, and returns their number. If the database refuses the values of one,
    /// it halves the list until that one is alone, and moves it to the rejects.
    /// </summary>
    private static async Task<int> AddAsync(ControlPlaneDb db, IDbContextTransaction transaction, List<Event> events, List<Reject> rejects,
        CancellationToken cancel)
    {
        if (events.Count == 0)
        {
            return 0;
        }
        const string savepoint = "entries";
        await transaction.CreateSavepointAsync(savepoint, cancel);
        try
        {
            // No column is named after ON CONFLICT, so a duplicate in either unique index is skipped.
            return await db.Database.ExecuteSqlRawAsync($$"""
                INSERT INTO usage_entries ({{Columns}})
                SELECT {{Columns}} FROM jsonb_populate_recordset(NULL::usage_entries, {0}::jsonb) ON CONFLICT DO NOTHING
                """, [JsonSerializer.Serialize(events.Select(e => e.Entry), Json)], cancel);
        }
        catch (PostgresException error) when (IsAboutValues(error))
        {
            await transaction.RollbackToSavepointAsync(savepoint, cancel);
            if (events.Count == 1)
            {
                rejects.Add(new(events[0].Source, $"PostgreSQL refused it, {error.SqlState}."));
                return 0;
            }
        }
        var half = events.Count / 2;
        return await AddAsync(db, transaction, events[..half], rejects, cancel) + await AddAsync(db, transaction, events[half..], rejects, cancel);
    }

    /// <summary>The classes "data exception" and "integrity constraint violation". Anything else is not the fault of an event.</summary>
    private static bool IsAboutValues(PostgresException error) =>
        error.SqlState.StartsWith("22", StringComparison.Ordinal) || error.SqlState.StartsWith("23", StringComparison.Ordinal);

    /// <summary>Events whose attempt has another charge in the ledger. The first one stays.</summary>
    private static async Task<List<Event>> FindConflictsAsync(ControlPlaneDb db, List<Event> events, CancellationToken cancel)
    {
        var requests = events.Select(e => e.Entry.RequestId).Distinct().ToList();
        var stored = await db.UsageEntries.IgnoreQueryFilters().AsNoTracking()
            .Where(e => requests.Contains(e.RequestId) && e.Kind != UsageEntry.Adjustment)
            .ToDictionaryAsync(e => (e.RequestId, e.AttemptNo), Charge, cancel);
        return events.FindAll(e => stored.TryGetValue((e.Entry.RequestId, e.Entry.AttemptNo), out var first) && first != Charge(e.Entry));

        static (string, string, string, string, string, string, long, long, long) Charge(UsageEntry e) =>
            (e.TenantId, e.ProjectId, e.ApiKeyId, e.Month, e.Kind, e.Basis, e.InputTokens, e.OutputTokens, e.CostMicroUsd);
    }

    protected override void ReportOff() => LogOff(log);
    protected override void ReportFailing(string problem) => LogFailing(log, problem);
    protected override void ReportWorking() => LogWorking(log);

    [LoggerMessage(Level = LogLevel.Warning, Message = "ConnectionStrings:Redis is not set. No usage reaches the ledger")]
    private static partial void LogOff(ILogger logger);

    [LoggerMessage(Level = LogLevel.Error, Message = "Usage events do not reach the ledger, and wait: {Problem}")]
    private static partial void LogFailing(ILogger logger, string problem);

    [LoggerMessage(Level = LogLevel.Information, Message = "Usage events reach the ledger again")]
    private static partial void LogWorking(ILogger logger);

    [LoggerMessage(Level = LogLevel.Error, Message = "The usage event {StreamId} is not valid, and is now in usage_rejects")]
    private static partial void LogRejected(ILogger logger, string streamId);

    [LoggerMessage(Level = LogLevel.Error, Message = "A second and different charge arrived for an attempt of request {RequestId}. The first one stays")]
    private static partial void LogConflict(ILogger logger, string requestId);
}
