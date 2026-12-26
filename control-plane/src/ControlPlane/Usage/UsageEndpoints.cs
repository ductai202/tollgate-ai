using System.ComponentModel;
using System.Globalization;
using Microsoft.AspNetCore.Mvc;
using Microsoft.EntityFrameworkCore;
using Tollgate.ControlPlane.Access;
using Tollgate.ControlPlane.Data;

namespace Tollgate.ControlPlane.Usage;

/// <summary>
/// The estimated cost is the part whose basis is <c>estimated</c>. The uncertain cost is what was charged for attempts
/// with an unknown outcome, before any correction. So both can be higher than the total, after a correction to a lower cost.
/// </summary>
public record UsageSum(long Requests, long Attempts, long InputTokens, long OutputTokens, long CostMicroUsd,
    long EstimatedCostMicroUsd, long UncertainCostMicroUsd);

public sealed record UsageGroup(string Key, long Requests, long Attempts, long InputTokens, long OutputTokens, long CostMicroUsd,
    long EstimatedCostMicroUsd, long UncertainCostMicroUsd)
    : UsageSum(Requests, Attempts, InputTokens, OutputTokens, CostMicroUsd, EstimatedCostMicroUsd, UncertainCostMicroUsd);

public sealed record UsageReport(string Month, long? MonthlyBudgetMicroUsd, UsageSum Total, IReadOnlyList<UsageGroup> Groups);

public static class UsageEndpoints
{
    private const int MostGroups = 1000;

    public static void MapUsage(this IEndpointRouteBuilder admin) =>
        admin.MapGet("/tenants/{tenant}/usage", ReportAsync).RequireRole(TenantRole.TenantViewer)
            .Produces<UsageReport>().ProducesValidationProblem().Refuses(404)
            .WithSummary("Sum the usage of one month. The highest cost comes first, and days come in order. At most 1000 groups");

    private static async Task<IResult> ReportAsync(string tenant,
        [FromQuery, Description("A month in UTC, for example 202612. Without it, the current one.")] string? month,
        [FromQuery(Name = "group_by"), Description("day, project, api_key, alias, or deployment. Without it, only the total.")] string? groupBy,
        ControlPlaneDb db, CancellationToken cancel)
    {
        month ??= DateTime.UtcNow.ToString("yyyyMM", CultureInfo.InvariantCulture);
        var input = new Input()
            .Check("month", DateTime.TryParseExact(month, "yyyyMM", CultureInfo.InvariantCulture, DateTimeStyles.None, out _), "Use a year and a month, for example 202612.")
            .Check("group_by", groupBy is null or "day" or "project" or "api_key" or "alias" or "deployment", "Use day, project, api_key, alias, or deployment.");
        if (input.Problem is { } problem)
        {
            return problem;
        }

        var budget = await db.Limits.Where(l => l.ScopeType == Scope.Tenant && l.ScopeId == tenant).Select(l => l.MonthlyBudgetMicroUsd).SingleOrDefaultAsync(cancel);
        var rows = db.UsageEntries.AsNoTracking().Where(e => e.Month == month);
        var total = (await Sum(rows.GroupBy(_ => 1)).SingleOrDefaultAsync(cancel)).Value;
        var groups = groupBy switch
        {
            null => [],
            // By the time of the entry, so the last day can already be in the next month.
            "day" => await ByDayAsync(rows, cancel),
            "project" => await ByCostAsync(rows.GroupBy(e => e.ProjectId), cancel),
            "api_key" => await ByCostAsync(rows.GroupBy(e => e.ApiKeyId), cancel),
            "alias" => await ByCostAsync(rows.GroupBy(e => e.Alias), cancel),
            _ => await ByCostAsync(rows.GroupBy(e => e.DeploymentId), cancel),
        };
        return TypedResults.Ok(new UsageReport(month, budget, total ?? new UsageSum(0, 0, 0, 0, 0, 0, 0), groups));
    }

    private static async Task<List<UsageGroup>> ByDayAsync(IQueryable<UsageEntry> rows, CancellationToken cancel)
    {
        var days = await Sum(rows.GroupBy(e => DateOnly.FromDateTime(e.OccurredAt.UtcDateTime)).OrderBy(g => g.Key).Take(MostGroups)).ToListAsync(cancel);
        return days.ConvertAll(d => Group(d.Key.ToString("yyyy-MM-dd", CultureInfo.InvariantCulture), d.Value));
    }

    private static async Task<List<UsageGroup>> ByCostAsync(IQueryable<IGrouping<string, UsageEntry>> groups, CancellationToken cancel)
    {
        var highest = await Sum(groups.OrderByDescending(g => g.Sum(e => e.CostMicroUsd)).ThenBy(g => g.Key).Take(MostGroups)).ToListAsync(cancel);
        return highest.ConvertAll(g => Group(g.Key, g.Value));
    }

    private static UsageGroup Group(string key, UsageSum s) => new(key, s.Requests, s.Attempts, s.InputTokens, s.OutputTokens, s.CostMicroUsd,
        s.EstimatedCostMicroUsd, s.UncertainCostMicroUsd);

    /// <summary>
    /// An adjustment changes tokens and cost, but it is not one more request or attempt. PostgreSQL sums in numeric,
    /// and refuses a result that does not fit into 64 bits, so a sum is never silently wrong.
    /// </summary>
    private static IQueryable<KeyValuePair<TKey, UsageSum>> Sum<TKey>(IQueryable<IGrouping<TKey, UsageEntry>> groups) =>
        groups.Select(g => new KeyValuePair<TKey, UsageSum>(g.Key, new UsageSum(
            g.Where(e => e.Kind != UsageEntry.Adjustment).Select(e => e.RequestId).Distinct().LongCount(),
            g.LongCount(e => e.Kind != UsageEntry.Adjustment),
            g.Sum(e => e.InputTokens),
            g.Sum(e => e.OutputTokens),
            g.Sum(e => e.CostMicroUsd),
            g.Sum(e => e.Basis == UsageEntry.Estimated ? e.CostMicroUsd : 0),
            g.Sum(e => e.Kind == UsageEntry.UncertainHold ? e.CostMicroUsd : 0))));
}
