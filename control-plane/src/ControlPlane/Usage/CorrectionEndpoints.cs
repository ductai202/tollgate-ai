using System.Globalization;
using Microsoft.EntityFrameworkCore;
using Npgsql;
using Tollgate.ControlPlane.Access;
using Tollgate.ControlPlane.Audit;
using Tollgate.ControlPlane.Data;

namespace Tollgate.ControlPlane.Usage;

/// <summary>An attempt that is charged with its estimate, because nobody knows what the provider did.</summary>
public sealed record UncertainAttempt(string RequestId, int AttemptNo, string ProjectId, string ApiKeyId, string Alias, string DeploymentId,
    string Outcome, long InputTokens, long OutputTokens, long CostMicroUsd, string Month, DateTimeOffset OccurredAt);

/// <summary>The cost is the right total of the attempt, not a difference.</summary>
public sealed record NewCorrection(string RequestId, int AttemptNo, long CostMicroUsd, string Reason);

public sealed record AttemptCost(string RequestId, int AttemptNo, long CostMicroUsd);

public static class CorrectionEndpoints
{
    private const long MostCost = 1_000_000_000_000_000;

    /// <summary>As long as a gateway can still replace the estimate of a lost attempt. See close.lua.</summary>
    private static readonly TimeSpan GatewayMayReturn = TimeSpan.FromHours(24);

    public static void MapCorrections(this IEndpointRouteBuilder admin)
    {
        admin.MapGet("/tenants/{tenant}/usage/uncertain", ListAsync).RequirePlatform()
            .Produces<Page<UncertainAttempt>>().ProducesValidationProblem().Refuses(404)
            .WithSummary("List the attempts with an unknown outcome that nobody has corrected, newest first");
        admin.MapPost("/tenants/{tenant}/usage/corrections", CorrectAsync).RequirePlatform()
            .Produces<AttemptCost>().ProducesValidationProblem().Refuses(404, 409)
            .WithSummary("Set the right total cost of an attempt. The ledger gets one more entry with the difference");
    }

    private static Task<IResult> ListAsync(string tenant, [AsParameters] PageRequest page, ControlPlaneDb db, CancellationToken cancel)
    {
        var rows = db.UsageEntries.AsNoTracking().Where(e => e.TenantId == tenant && e.Kind == UsageEntry.UncertainHold &&
            !db.UsageEntries.Any(a => a.RequestId == e.RequestId && a.AttemptNo == e.AttemptNo && a.Kind == UsageEntry.Adjustment));
        if (page.Cursor is not null)
        {
            // A cursor that is not a number finds nothing.
            var before = long.TryParse(page.Cursor, NumberStyles.None, CultureInfo.InvariantCulture, out var id) ? id : 0;
            rows = rows.Where(e => e.Id < before);
        }
        return page.ReadAsync(rows.OrderByDescending(e => e.Id), e => e.Id.ToString(CultureInfo.InvariantCulture),
            e => new UncertainAttempt(e.RequestId, e.AttemptNo, e.ProjectId, e.ApiKeyId, e.Alias, e.DeploymentId, e.Outcome,
                e.InputTokens, e.OutputTokens, e.CostMicroUsd, e.Month, e.OccurredAt), cancel);
    }

    private static async Task<IResult> CorrectAsync(string tenant, NewCorrection body, ControlPlaneDb db, AuditLog audit, Telemetry telemetry,
        CancellationToken cancel)
    {
        var input = new Input()
            .Check("request_id", Ids.IsValid(body.RequestId), "Use the ID of a request.")
            .Check("attempt_no", body.AttemptNo >= 1, "Use 1 or more.")
            .Check("cost_micro_usd", body.CostMicroUsd is >= 0 and <= MostCost, $"Use 0 to {MostCost}.")
            .Text("reason", body.Reason, 500);
        if (input.Problem is { } problem)
        {
            return problem;
        }

        // One query, so the total and the last number belong together.
        var entries = await db.UsageEntries.AsNoTracking()
            .Where(e => e.TenantId == tenant && e.RequestId == body.RequestId && e.AttemptNo == body.AttemptNo).ToListAsync(cancel);
        if (entries.Find(e => e.Kind != UsageEntry.Adjustment) is not { } charge)
        {
            return Answers.NotFound();
        }
        var now = Clock.Now;
        if (charge.Outcome == UsageEntry.GatewayLost && charge.RecordedAt > now - GatewayMayReturn && !entries.Exists(e => e.Sequence == 1))
        {
            return Answers.Conflict("The gateway of this attempt may still come back with the real cost. Correct it 24 hours after it was recorded.");
        }
        var total = entries.Sum(e => e.CostMicroUsd);
        var answer = new AttemptCost(body.RequestId, body.AttemptNo, body.CostMicroUsd);
        // An estimate that turns out to be right is still an answer, and takes the attempt off the list of uncertain ones.
        var confirms = charge.Kind == UsageEntry.UncertainHold && !entries.Exists(e => e.Kind == UsageEntry.Adjustment);
        if (total == body.CostMicroUsd && !confirms)
        {
            return TypedResults.Ok(answer);
        }

        db.UsageEntries.Add(new UsageEntry
        {
            TenantId = tenant,
            ProjectId = charge.ProjectId,
            ApiKeyId = charge.ApiKeyId,
            RequestId = charge.RequestId,
            AttemptNo = charge.AttemptNo,
            Kind = UsageEntry.Adjustment,
            Sequence = Math.Max(1, entries.Max(e => e.Sequence)) + 1, // 1 is for a gateway that comes back
            Basis = UsageEntry.Reconciled,
            Outcome = charge.Outcome,
            Alias = charge.Alias,
            DeploymentId = charge.DeploymentId,
            PriceVersion = charge.PriceVersion,
            PolicyVersion = charge.PolicyVersion,
            EstimatedInputTokens = 0,
            EstimatedOutputTokens = 0,
            InputTokens = 0,
            OutputTokens = 0,
            CostMicroUsd = body.CostMicroUsd - total,
            Month = charge.Month,
            OccurredAt = now,
            RecordedAt = now,
        });
        audit.Record(tenant, "usage.corrected", charge.RequestId, new Changes().Set("attempt_no", charge.AttemptNo)
            .Set("cost_micro_usd", body.CostMicroUsd, total).Set("reason", body.Reason));
        try
        {
            await db.SaveToLedgerAsync(cancel);
        }
        catch (DbUpdateException error) when (error.InnerException is PostgresException { SqlState: PostgresErrorCodes.UniqueViolation })
        {
            // Someone else took the same number, so the total above may be old.
            return Answers.Conflict("Someone else corrected this attempt at the same time. Yours changed nothing. Repeat it if it is still right.");
        }
        db.Committed = telemetry.Corrected;
        return TypedResults.Ok(answer);
    }
}
