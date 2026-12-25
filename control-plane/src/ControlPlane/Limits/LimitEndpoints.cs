using Microsoft.EntityFrameworkCore;
using Tollgate.ControlPlane.Access;
using Tollgate.ControlPlane.Audit;
using Tollgate.ControlPlane.Data;
using Tollgate.ControlPlane.Keys;

namespace Tollgate.ControlPlane.Limits;

/// <summary>All limits of one tenant, project, or key. Null is no limit of that kind, and 0 blocks.</summary>
public sealed record LimitValues(long? Rpm = null, long? Burst = null, long? Tpm = null, long? Concurrency = null,
    long? MonthlyBudgetMicroUsd = null)
{
    public static LimitValues Of(Limit l) => new(l.Rpm, l.Burst, l.Tpm, l.Concurrency, l.MonthlyBudgetMicroUsd);

    public void CopyTo(Limit l) =>
        (l.Rpm, l.Burst, l.Tpm, l.Concurrency, l.MonthlyBudgetMicroUsd) = (Rpm, Burst, Tpm, Concurrency, MonthlyBudgetMicroUsd);
}

public static class LimitEndpoints
{
    private const long Largest = 1_000_000_000, LargestBudget = 1_000_000_000_000_000;
    private const string Budget = "monthly_budget_micro_usd";

    /// <summary>What a limit belongs to. The IDs above it are part of it, because a key is found only under its own project.</summary>
    private sealed record Target(string Tenant, string? Project = null, string? Key = null)
    {
        public Scope Scope => Key is not null ? Scope.Key : Project is not null ? Scope.Project : Scope.Tenant;
        public string Id => Key ?? Project ?? Tenant;
    }

    public static void MapLimits(this IEndpointRouteBuilder routes)
    {
        var admin = routes.MapGroup("").WithTags(nameof(LimitEndpoints)); // the contract cannot take the name from a lambda
        const string tenants = "/tenants/{tenant}", projects = tenants + "/projects/{project}", keys = projects + "/keys/{key}";
        Describe(admin.MapGet(tenants + "/limits", (string tenant, ControlPlaneDb db, HttpResponse response, CancellationToken cancel) =>
            GetAsync(new(tenant), db, response, cancel)), "Get the limits of a tenant");
        Describe(admin.MapGet(projects + "/limits", (string tenant, string project, ControlPlaneDb db, HttpResponse response, CancellationToken cancel) =>
            GetAsync(new(tenant, project), db, response, cancel)), "Get the limits of a project");
        Describe(admin.MapGet(keys + "/limits", (string tenant, string project, string key, ControlPlaneDb db, HttpResponse response, CancellationToken cancel) =>
            GetAsync(new(tenant, project, key), db, response, cancel)), "Get the limits of a key");

        // The platform decides what a tenant may use, and the tenant divides it.
        admin.MapPut(tenants + "/limits", (string tenant, LimitValues body, ControlPlaneDb db, AuditLog audit, HttpContext http, CancellationToken cancel) =>
                PutAsync(new(tenant), body, db, audit, http, cancel)).RequirePlatform()
            .Produces<LimitValues>().ProducesValidationProblem().Refuses(404, 412, 428)
            .WithSummary("Replace the limits of a tenant. A missing value is no limit, and 0 blocks. Without a monthly budget, the gateway blocks the tenant");
        admin.MapPut(projects + "/limits", (string tenant, string project, LimitValues body, ControlPlaneDb db, AuditLog audit, HttpContext http, CancellationToken cancel) =>
                PutAsync(new(tenant, project), body, db, audit, http, cancel)).RequireRole(TenantRole.TenantAdmin)
            .Produces<LimitValues>().ProducesValidationProblem().Refuses(404, 412, 428)
            .WithSummary("Replace the limits of a project. None may be above the tenant's own");
        admin.MapPut(keys + "/limits", (string tenant, string project, string key, LimitValues body, ControlPlaneDb db, AuditLog audit, HttpContext http, CancellationToken cancel) =>
                PutAsync(new(tenant, project, key), body, db, audit, http, cancel)).RequireRole(TenantRole.TenantAdmin)
            .Produces<LimitValues>().ProducesValidationProblem().Refuses(404, 409, 412, 428)
            .WithSummary("Replace the limits of a key. None may be above those of its project or tenant");
    }

    private static void Describe(RouteHandlerBuilder get, string summary) =>
        get.RequireRole(TenantRole.TenantViewer).Produces<LimitValues>().Refuses(404).WithSummary(summary);

    private static async Task<IResult> GetAsync(Target target, ControlPlaneDb db, HttpResponse response, CancellationToken cancel)
    {
        var exists = target.Scope switch
        {
            Scope.Key => await db.ApiKeys.AnyAsync(k => k.TenantId == target.Tenant && k.ProjectId == target.Project && k.Id == target.Key, cancel),
            Scope.Project => await db.Projects.AnyAsync(p => p.TenantId == target.Tenant && p.Id == target.Project, cancel),
            _ => true, // checked together with the caller's role
        };
        if (!exists)
        {
            return Answers.NotFound();
        }
        var row = await FindAsync(target.Tenant, target.Scope, target.Id, db, cancel) ?? NotStored(target.Tenant, target.Scope, target.Id);
        return Answers.WithVersion(response, row, LimitValues.Of(row));
    }

    private static async Task<IResult> PutAsync(Target target, LimitValues body, ControlPlaneDb db, AuditLog audit, HttpContext http, CancellationToken cancel)
    {
        if (CheckValues(body).Problem is { } problem)
        {
            return problem;
        }
        if (await LockOwnerAsync(target, db, cancel) is { } refusal)
        {
            return refusal;
        }
        var stored = await FindAsync(target.Tenant, target.Scope, target.Id, db, cancel);
        var row = stored ?? NotStored(target.Tenant, target.Scope, target.Id);
        if (Answers.CheckVersion(http.Request, row) is { } changed)
        {
            return changed;
        }
        var changes = Between(LimitValues.Of(row), body);
        if (changes.Any)
        {
            if (await CheckParentsAsync(target, body, db, cancel) is { } tooHigh)
            {
                return tooHigh;
            }
            body.CopyTo(row);
            if (stored is null)
            {
                row.RowVersion = 1;
                db.Limits.Add(row);
            }
            audit.Record(target.Tenant, "limits.updated", target.Id, changes);
            await db.SaveChangesAsync(cancel);
        }
        return Answers.WithVersion(http.Response, row, body);
    }

    /// <summary>Gives a successor the limits of the key it replaces. Without this, a rotation would remove them.</summary>
    public static async Task CopyToSuccessorAsync(string tenant, string from, string to, ControlPlaneDb db, AuditLog audit, CancellationToken cancel)
    {
        if (await FindAsync(tenant, Scope.Key, from, db, cancel) is not { } old || Between(new(), LimitValues.Of(old)) is not { Any: true } changes)
        {
            return;
        }
        var row = NotStored(tenant, Scope.Key, to);
        LimitValues.Of(old).CopyTo(row);
        row.RowVersion = 1;
        db.Limits.Add(row);
        audit.Record(tenant, "limits.updated", to, changes);
    }

    private static Task<Limit?> FindAsync(string tenant, Scope scope, string id, ControlPlaneDb db, CancellationToken cancel) =>
        db.Limits.SingleOrDefaultAsync(l => l.TenantId == tenant && l.ScopeType == scope && l.ScopeId == id, cancel);

    /// <summary>Version 0 stands for "nothing stored yet", so the first change needs an ETag like every other.</summary>
    private static Limit NotStored(string tenant, Scope scope, string id) => new() { TenantId = tenant, ScopeType = scope, ScopeId = id, RowVersion = 0 };

    /// <summary>
    /// Holds the tenant, project, or key until the transaction ends. A row that is not there yet cannot be locked,
    /// so without this two first changes would both find nothing. New keys and audit events do not wait for it.
    /// </summary>
    private static async Task<IResult?> LockOwnerAsync(Target target, ControlPlaneDb db, CancellationToken cancel)
    {
        switch (target.Scope)
        {
            case Scope.Key:
                var key = await KeyEndpoints.LockAsync(target.Tenant, target.Project!, target.Key!, db, cancel);
                return key is null ? Answers.NotFound()
                    : key.RevokedAt is not null || key.ExpiresAt <= Clock.Now ? Answers.Conflict("The key is revoked or expired.")
                    : null;
            case Scope.Project:
                return await db.Projects.FromSql($"SELECT * FROM projects WHERE tenant_id = {target.Tenant} AND id = {target.Project} FOR NO KEY UPDATE")
                    .AsNoTracking().SingleOrDefaultAsync(cancel) is null ? Answers.NotFound() : null;
            default:
                await db.Tenants.FromSql($"SELECT * FROM tenants WHERE id = {target.Tenant} FOR NO KEY UPDATE").AsNoTracking().SingleAsync(cancel);
                return null;
        }
    }

    private static Input CheckValues(LimitValues v)
    {
        var input = new Input();
        foreach (var (field, value, largest) in new[]
        {
            ("rpm", v.Rpm, Largest), ("burst", v.Burst, Largest), ("tpm", v.Tpm, Largest), ("concurrency", v.Concurrency, Largest),
            (Budget, v.MonthlyBudgetMicroUsd, LargestBudget),
        })
        {
            input.Check(field, value is null || (value >= 0 && value <= largest), $"Use 0 to {largest}, or null for no limit.");
        }
        return input
            .Check("burst", v.Burst is null || v.Rpm is not null, "Set rpm too. A burst is a part of it.")
            .Check("burst", v.Burst != 0 || v.Rpm == 0, "Use 1 or more. To block all requests, set rpm to 0.");
    }

    /// <summary>
    /// Refuses a value that could never be reached. It is a help for the person who enters it, not a protection:
    /// a parent can be lowered later, and the gateway checks every scope of a request.
    /// </summary>
    private static async Task<IResult?> CheckParentsAsync(Target target, LimitValues v, ControlPlaneDb db, CancellationToken cancel)
    {
        var input = new Input();
        if (target.Project is not null)
        {
            Compare("tenant", await FindAsync(target.Tenant, Scope.Tenant, target.Tenant, db, cancel));
        }
        if (target.Key is not null)
        {
            Compare("project", await FindAsync(target.Tenant, Scope.Project, target.Project!, db, cancel));
        }
        return input.Problem;

        void Compare(string parent, Limit? most)
        {
            // Without a burst of its own, the bucket is as large as rpm. That can also be above the parent's burst.
            foreach (var (field, value, limit) in new[]
            {
                ("rpm", v.Rpm, most?.Rpm), ("burst", v.Burst ?? v.Rpm, most?.Burst ?? most?.Rpm),
                ("tpm", v.Tpm, most?.Tpm), ("concurrency", v.Concurrency, most?.Concurrency),
                (Budget, v.MonthlyBudgetMicroUsd, most?.MonthlyBudgetMicroUsd),
            })
            {
                input.Check(field, value is null || limit is null || value <= limit, $"Use {limit} or less, the limit of the {parent}.");
            }
        }
    }

    private static Changes Between(LimitValues from, LimitValues to)
    {
        var changes = new Changes();
        foreach (var (field, old, wanted) in new[]
        {
            ("rpm", from.Rpm, to.Rpm), ("burst", from.Burst, to.Burst), ("tpm", from.Tpm, to.Tpm), ("concurrency", from.Concurrency, to.Concurrency),
            (Budget, from.MonthlyBudgetMicroUsd, to.MonthlyBudgetMicroUsd),
        })
        {
            if (old != wanted)
            {
                changes.Set(field, wanted, old);
            }
        }
        return changes;
    }
}
