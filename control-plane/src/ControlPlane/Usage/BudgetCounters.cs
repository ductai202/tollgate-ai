using System.Globalization;
using Microsoft.EntityFrameworkCore;
using StackExchange.Redis;
using Tollgate.ControlPlane.Data;
using Tollgate.ControlPlane.Revocation;
using IDatabase = StackExchange.Redis.IDatabase;

namespace Tollgate.ControlPlane.Usage;

/// <summary>
/// The spent money of each tenant, project, and key in Redis. It must be the sum of the ledger, plus the events that
/// still wait in the stream. The names of the keys are those of gateway/internal/admission.
/// </summary>
public static class BudgetCounters
{
    private static readonly RedisKey[] Keys = ["hydrated", UsageRecorder.Stream];

    /// <summary>What Redis says at one moment.</summary>
    /// <param name="Marked">False if Redis has lost its data. Gateways admit nobody until the mark is back.</param>
    /// <param name="Month">The current month, by the clock of Redis, as in the scripts of the gateway.</param>
    /// <param name="Deleted">How many events were ever deleted from the stream. If it changes, another recorder was here.</param>
    /// <param name="Oldest">How long the oldest waiting event is in the stream, by the clock of Redis.</param>
    public sealed record State(bool Marked, string Month, long Waiting, long Deleted, TimeSpan Oldest);

    /// <param name="Scope">For example <c>project:prj_1</c>.</param>
    /// <param name="Spent">In whole micro-USD. Text, because Lua would round a large number.</param>
    public sealed record Sum(string Scope, string Spent);

    /// <summary>KEYS: the mark, the stream.</summary>
    private const string Stream = """
        local function stream()
          if redis.call('EXISTS', KEYS[2]) == 0 then return 0, 0, false end
          local info, fields = redis.call('XINFO', 'STREAM', KEYS[2]), {}
          for i = 1, #info, 2 do fields[info[i]] = info[i + 1] end
          local first = fields['first-entry']
          -- An ID starts with the time in ms at which the event was added.
          return fields['length'], fields['entries-added'] - fields['length'], first and tonumber(string.match(first[1], '^%d+'))
        end

        """;

    private const string LookScript = Stream + """
        local waiting, deleted, oldest = stream()
        local now = redis.call('TIME')
        local age = oldest and now[1] * 1000 + math.floor(now[2] / 1000) - oldest or 0
        return { redis.call('EXISTS', KEYS[1]), now[1], waiting, deleted, age }
        """;

    /// <summary>
    /// ARGV: how many events were deleted and if the mark was there, both when the comparison began, the first ID of the events
    /// that are not in the sums, the month, the life of a marker in seconds, the number of markers, then for each marker its key
    /// and 1 if it must be there, then for each scope its name and its sum.
    /// Returns how many counters were wrong, or -1 if it changed nothing, because the sums are too old.
    /// </summary>
    private const string ReplaceScript = Stream + """
        local _, deleted = stream()
        if deleted ~= tonumber(ARGV[1]) then return -1 end
        -- Redis lost its data since then. The revocations must be sent again too, so begin again.
        if ARGV[2] == '1' and redis.call('EXISTS', KEYS[1]) == 0 then return -1 end

        local month, before = ARGV[4], {}
        local function replace(scope, sum)
          local key = 'budget:' .. scope .. ':' .. month
          before[key] = redis.call('HGET', key, 'spent')
          redis.call('HSET', key, 'spent', sum)
          redis.call('EXPIRE', key, 100 * 86400)
        end
        -- Together with the mark, or a gateway with an old snapshot could admit a revoked key in between.
        local first = 7 + 2 * tonumber(ARGV[6])
        for i = 7, first - 1, 2 do
          if ARGV[i + 1] == '1' then redis.call('SET', ARGV[i], 1, 'EX', ARGV[5]) else redis.call('DEL', ARGV[i]) end
        end
        for i = first, #ARGV, 2 do replace(ARGV[i], ARGV[i + 1]) end

        for _, event in ipairs(redis.call('XRANGE', KEYS[2], ARGV[3], '+')) do
          local fields = {}
          for i = 1, #event[2], 2 do fields[event[2][i]] = event[2][i + 1] end
          -- An event that cannot be read goes to usage_rejects soon, and costs nothing.
          local readable, attempt = pcall(cjson.decode, fields.attempt)
          if fields.month == month and readable and type(attempt) == 'table' then
            for scope, id in pairs({ tenant = attempt.tenant_id, project = attempt.project_id, key = attempt.api_key_id }) do
              if type(id) == 'string' and string.find(id, '^[a-z0-9_]+$') then
                local key = 'budget:' .. scope .. ':' .. id .. ':' .. month
                -- Not in the sums, so the ledger has nothing yet. The counter has this event already.
                if before[key] == nil then replace(scope .. ':' .. id, '0') end
                redis.pcall('HINCRBY', key, 'spent', fields.cost_micro_usd or '')
              end
            end
          end
        end

        local wrong = 0
        for key, spent in pairs(before) do
          if spent and spent ~= redis.call('HGET', key, 'spent') then wrong = wrong + 1 end
        end
        redis.call('SET', KEYS[1], 1)
        return wrong
        """;

    public static async Task<State> LookAsync(IDatabase redis)
    {
        var answer = (RedisResult[])(await redis.ScriptEvaluateAsync(LookScript, Keys, flags: CommandFlags.NoScriptCache))!;
        var month = DateTimeOffset.FromUnixTimeSeconds((long)answer[1]).ToString("yyyyMM", CultureInfo.InvariantCulture);
        return new((bool)answer[0], month, (long)answer[2], (long)answer[3], TimeSpan.FromMilliseconds((long)answer[4]));
    }

    /// <summary>
    /// Sums one month of the ledger, once for all tenants, projects, and keys. The caller must hold the lock of the recorder.
    /// Otherwise another one could add events that are still in the stream, and they would count twice.
    /// </summary>
    public static Task<List<Sum>> SumAsync(ControlPlaneDb db, string month, CancellationToken cancel)
    {
        // The default of 30 seconds could keep admission closed for good, because each try would fail in the same way.
        db.Database.SetCommandTimeout(TimeSpan.FromMinutes(5));
        return db.Database.SqlQuery<Sum>($"""
        SELECT CASE WHEN GROUPING(tenant_id) = 0 THEN 'tenant:' || tenant_id WHEN GROUPING(project_id) = 0 THEN 'project:' || project_id
            ELSE 'key:' || api_key_id END AS "Scope", sum(cost_micro_usd)::text AS "Spent"
        FROM usage_entries WHERE month = {month} GROUP BY GROUPING SETS (tenant_id, project_id, api_key_id)
        """).ToListAsync(cancel);
    }

    /// <summary>
    /// Writes the markers and the sums, adds the events after <paramref name="last"/>, and sets the mark, all at once. Returns how many
    /// counters had another value before, or null if it changed nothing, because the sums do not fit any more.
    /// </summary>
    public static async Task<int?> ReplaceAsync(IDatabase redis, State state, RedisValue last, Dictionary<string, bool> markers, List<Sum> sums)
    {
        // Without a last event, every event in the stream arrived after the sums.
        RedisValue[] arguments = [state.Deleted, state.Marked ? 1 : 0, last.IsNull ? "-" : $"({last}", state.Month,
            (long)RevocationRelay.MarkerLife.TotalSeconds, markers.Count, .. markers.SelectMany(m => new RedisValue[] { m.Key, m.Value ? 1 : 0 }),
            .. sums.SelectMany(s => new RedisValue[] { s.Scope, s.Spent })];
        var wrong = (int)await redis.ScriptEvaluateAsync(ReplaceScript, Keys, arguments, CommandFlags.NoScriptCache);
        return wrong < 0 ? null : wrong;
    }
}
