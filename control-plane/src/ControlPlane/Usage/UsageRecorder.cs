using System.Diagnostics;
using System.Text.Json;
using Microsoft.EntityFrameworkCore;
using Microsoft.EntityFrameworkCore.Storage;
using Npgsql;
using StackExchange.Redis;
using Tollgate.ControlPlane.Data;
using Tollgate.ControlPlane.Revocation;
using IDatabase = StackExchange.Redis.IDatabase;

namespace Tollgate.ControlPlane.Usage;

/// <summary>
/// Moves usage events from Redis to the ledger. An event leaves Redis only after its row is committed, and the
/// database allows one charge per attempt, so events may come twice and in any order (ADR-0003).
/// Then it compares the budget counters in Redis with the ledger. See docs/architecture/limits-and-ledger.md, 5c.
/// </summary>
public sealed partial class UsageRecorder(IConfiguration configuration, ILogger<UsageRecorder> log, Telemetry telemetry)
    : RedisWorker(configuration)
{
    public const string Stream = "usage-events";
    private const long LockId = 7_655_002; // the relay has the one before

    private const string Columns = """
        tenant_id, project_id, api_key_id, request_id, attempt_no, kind, sequence, basis, outcome, alias, deployment_id, price_version,
        policy_version, estimated_input_tokens, estimated_output_tokens, input_tokens, output_tokens, cost_micro_usd, month, occurred_at, recorded_at
        """;

    private static readonly JsonSerializerOptions Json = new() { PropertyNamingPolicy = JsonNamingPolicy.SnakeCaseLower };

    /// <summary>What was logged about events that are still in Redis, so that a batch that is repeated does not log it again.</summary>
    private readonly HashSet<string> logged = [];

    private const int ManyWaiting = 10_000; // gateways stop at 100,000
    private long? compared, warned;

    /// <summary>How long a counter can stay wrong.</summary>
    public TimeSpan ComparePause { get; init; } = TimeSpan.FromMinutes(1);

    private sealed record Event(StreamEntry Source, UsageEntry Entry, ActivityContext? Trace);

    /// <summary>What makes an entry of the ledger one of a kind.</summary>
    private sealed record Added(string RequestId, int AttemptNo, int Sequence);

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
        // Before the database, because it may be the reason why events wait. And before the events are read, or a
        // deletion by another recorder could stay unseen.
        var start = DateTimeOffset.UtcNow;
        var state = await BudgetCounters.LookAsync(redis);
        telemetry.SawUsage(state.Waiting, state.Oldest);
        if (state.Waiting > ManyWaiting && IsOver(warned, TimeSpan.FromMinutes(1)))
        {
            warned = Stopwatch.GetTimestamp();
            LogManyWaiting(log, state.Waiting);
        }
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
            if (UsageEvent.Read(source.Values, Clock.Now, out var reason, out var trace) is { } entry)
            {
                events.Add(new(source, entry, trace));
            }
            else
            {
                rejects.Add(new(source, reason));
            }
        }
        // Without the mark Redis is empty. That is a loss only if there was something before. At the first start there was not.
        var month = state.Month;
        var lost = !state.Marked && await db.UsageEntries.IgnoreQueryFilters().AnyAsync(e => e.Month == month, cancel);
        var added = await AddAsync(db, transaction, events, rejects, cancel);
        var conflicts = added.Count < events.Count ? await FindConflictsAsync(db, events, cancel) : [];
        // The amount of a second charge must not get lost, even if it does not count.
        var refused = 0; // rows that are new, so an event that is read again does not count again
        foreach (var (source, reason) in rejects.Concat(conflicts.Select(c => new Reject(c.Source, "Its attempt already has a different charge."))))
        {
            refused += await db.Database.ExecuteSqlAsync($"""
                INSERT INTO usage_rejects (stream_id, fields, reason, recorded_at)
                VALUES ({source.Id.ToString()}, {UsageEvent.RawFields(source.Values)}::json, {reason}, {Clock.Now}) ON CONFLICT DO NOTHING
                """, cancel);
        }
        // After a full batch many more events can wait. The script would have to read them all, and Redis stands still meanwhile.
        int? wrong = null;
        if (batch.Length < BatchSize && (!state.Marked || IsOver(compared, ComparePause)))
        {
            var sums = await BudgetCounters.SumAsync(db, state.Month, cancel);
            var markers = state.Marked ? [] : await Outbox.LastDayAsync(db, cancel); // those of revoked keys are gone too
            // Before the commit, because it needs the locks. If the commit fails, the counters are still right: they have
            // this batch, and it stays in the stream. And before the deletion, which would look like that of another recorder.
            wrong = await BudgetCounters.ReplaceAsync(redis, state, batch.LastOrDefault().Id, markers, sums);
            compared = wrong is null ? compared : Stopwatch.GetTimestamp();
            telemetry.Repaired(wrong ?? 0); // Redis is changed already, whatever happens to the commit
            if (lost && wrong is not null)
            {
                telemetry.Lost();
            }
        }
        await transaction.CommitAsync(cancel);
        telemetry.Recorded(added.Count);
        telemetry.Refused(refused);
        Trace(events, added, start);

        foreach (var (source, _) in rejects.Where(r => logged.Add(r.Source.Id.ToString())))
        {
            LogRejected(log, source.Id.ToString());
        }
        foreach (var (_, entry, _) in conflicts.Where(c => logged.Add(c.Source.Id.ToString())))
        {
            LogConflict(log, entry.RequestId);
        }
        if (lost && wrong is not null)
        {
            LogLost(log);
        }
        if (wrong is > 0)
        {
            LogWrongCounters(log, wrong.Value);
        }
        if (batch.Length > 0)
        {
            await redis.StreamDeleteAsync(Stream, [.. batch.Select(e => e.Id)]);
        }
        logged.Clear();
        return batch.Length;
    }

    /// <summary>One span for each new entry. Of two events for one entry, the first one was stored.</summary>
    private void Trace(List<Event> events, List<Added> added, DateTimeOffset start)
    {
        var first = events.DistinctBy(e => new Added(e.Entry.RequestId, e.Entry.AttemptNo, e.Entry.Sequence))
            .ToDictionary(e => new Added(e.Entry.RequestId, e.Entry.AttemptNo, e.Entry.Sequence));
        foreach (var key in added)
        {
            if (first.GetValueOrDefault(key) is { Trace: { } trace } e)
            {
                telemetry.Entry(trace, start, e.Entry);
            }
        }
    }

    private static bool IsOver(long? since, TimeSpan pause) => since is not { } start || Stopwatch.GetElapsedTime(start) >= pause;

    /// <summary>
    /// Adds the entries that are not there yet, and returns them. If the database refuses the values of one,
    /// it halves the list until that one is alone, and moves it to the rejects.
    /// </summary>
    private static async Task<List<Added>> AddAsync(ControlPlaneDb db, IDbContextTransaction transaction, List<Event> events, List<Reject> rejects,
        CancellationToken cancel)
    {
        if (events.Count == 0)
        {
            return [];
        }
        const string savepoint = "entries";
        await transaction.CreateSavepointAsync(savepoint, cancel);
        try
        {
            // No column is named after ON CONFLICT, so a duplicate in either unique index is skipped.
            return await db.Database.SqlQueryRaw<Added>($$"""
                INSERT INTO usage_entries ({{Columns}})
                SELECT {{Columns}} FROM jsonb_populate_recordset(NULL::usage_entries, {0}::jsonb) ON CONFLICT DO NOTHING
                RETURNING request_id AS "RequestId", attempt_no AS "AttemptNo", sequence AS "Sequence"
                """, JsonSerializer.Serialize(events.Select(e => e.Entry), Json)).ToListAsync(cancel);
        }
        catch (PostgresException error) when (IsAboutValues(error))
        {
            await transaction.RollbackToSavepointAsync(savepoint, cancel);
            if (events.Count == 1)
            {
                rejects.Add(new(events[0].Source, $"PostgreSQL refused it, {error.SqlState}."));
                return [];
            }
        }
        var half = events.Count / 2;
        return [.. await AddAsync(db, transaction, events[..half], rejects, cancel), .. await AddAsync(db, transaction, events[half..], rejects, cancel)];
    }

    /// <summary>The classes "data exception" and "integrity constraint violation". Anything else is not the fault of an event.</summary>
    private static bool IsAboutValues(PostgresException error) =>
        error.SqlState.StartsWith("22", StringComparison.Ordinal) || error.SqlState.StartsWith("23", StringComparison.Ordinal);

    /// <summary>Events whose attempt has another charge in the ledger. The first one stays.</summary>
    private static async Task<List<Event>> FindConflictsAsync(ControlPlaneDb db, List<Event> events, CancellationToken cancel)
    {
        events = events.FindAll(e => e.Entry.Kind != UsageEntry.Adjustment); // one of these is no second charge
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

    [LoggerMessage(Level = LogLevel.Warning, Message = "{Count} usage events wait in Redis. At 100000, gateways admit no more requests")]
    private static partial void LogManyWaiting(ILogger logger, long count);

    [LoggerMessage(Level = LogLevel.Warning, Message = "{Count} budget counters did not match the ledger, and were repaired. This is normal after a correction by hand. Otherwise Redis lost data")]
    private static partial void LogWrongCounters(ILogger logger, int count);

    [LoggerMessage(Level = LogLevel.Warning, Message = "Redis had lost its data. The budget counters are back, from the ledger. Requests were refused until now")]
    private static partial void LogLost(ILogger logger);

    [LoggerMessage(Level = LogLevel.Error, Message = "The usage event {StreamId} is not valid, and is now in usage_rejects")]
    private static partial void LogRejected(ILogger logger, string streamId);

    [LoggerMessage(Level = LogLevel.Error, Message = "A second and different charge arrived for an attempt of request {RequestId}. The first one stays")]
    private static partial void LogConflict(ILogger logger, string requestId);
}
