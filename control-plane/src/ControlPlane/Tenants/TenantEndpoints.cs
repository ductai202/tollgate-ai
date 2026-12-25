using Microsoft.EntityFrameworkCore;
using Tollgate.ControlPlane.Access;
using Tollgate.ControlPlane.Audit;
using Tollgate.ControlPlane.Data;
using Tollgate.ControlPlane.Revocation;
using Tollgate.ControlPlane.Routing;

namespace Tollgate.ControlPlane.Tenants;

public sealed record TenantView(string Id, string Name, Status Status, string[] AllowedRegions, string[] AllowedRetention,
    string[] AllowedAliases, DateTimeOffset CreatedAt)
{
    public static TenantView Of(Tenant t) => new(t.Id, t.Name, t.Status, t.AllowedRegions, t.AllowedRetention, t.AllowedAliases, t.CreatedAt);
}

public sealed record CreateTenant(string Name, string[] AllowedRegions, string[] AllowedRetention, string[]? AllowedAliases = null);

public sealed record UpdateTenant(string? Name = null, Status? Status = null, string[]? AllowedRegions = null, string[]? AllowedRetention = null,
    string[]? AllowedAliases = null);

public static class TenantEndpoints
{
    public static void MapTenants(this IEndpointRouteBuilder admin)
    {
        admin.MapGet("/tenants", ListAsync).RequirePlatform()
            .Produces<Page<TenantView>>().ProducesValidationProblem().WithSummary("List all tenants");
        admin.MapPost("/tenants", CreateAsync).RequirePlatform()
            .Produces<TenantView>(201).ProducesValidationProblem().Refuses(409).WithSummary("Create a tenant");
        admin.MapGet("/tenants/{tenant}", GetAsync).RequireRole(TenantRole.TenantViewer)
            .Produces<TenantView>().Refuses(404).WithSummary("Get a tenant");
        admin.MapPatch("/tenants/{tenant}", UpdateAsync).RequirePlatform()
            .Produces<TenantView>().ProducesValidationProblem().Refuses(404, 409, 412, 428)
            .WithSummary("Change a tenant. Disabling it is a pause: its keys work again when it is enabled");
    }

    private static async Task<IResult> ListAsync([AsParameters] PageRequest page, ControlPlaneDb db, CancellationToken cancel)
    {
        var rows = db.Tenants.AsNoTracking();
        if (page.Cursor is { } cursor)
        {
            rows = rows.Where(t => string.Compare(t.Id, cursor) > 0);
        }
        return await page.ReadAsync(rows.OrderBy(t => t.Id), t => t.Id, TenantView.Of, cancel);
    }

    private static async Task<IResult> CreateAsync(CreateTenant body, ControlPlaneDb db, AuditLog audit, HttpResponse response, CancellationToken cancel)
    {
        if (Validate(body.Name, body.AllowedRegions, body.AllowedRetention).Problem is { } problem)
        {
            return problem;
        }
        if (await RefuseAliasesAsync(body.AllowedAliases, [], db, cancel) is { } unknown)
        {
            return unknown;
        }
        var row = new Tenant
        {
            Id = Ids.New("ten"),
            Name = body.Name,
            AllowedRegions = body.AllowedRegions,
            AllowedRetention = body.AllowedRetention,
            AllowedAliases = body.AllowedAliases ?? [],
            CreatedAt = Clock.Now,
        };
        await db.UseTenantAsync(row.Id, cancel);
        db.Tenants.Add(row);
        audit.Record(row.Id, "tenant.created", row.Id, new Changes().Set("name", row.Name)
            .Set("allowed_regions", row.AllowedRegions).Set("allowed_retention", row.AllowedRetention)
            .Set("allowed_aliases", row.AllowedAliases));
        await db.SaveChangesAsync(cancel);
        return Answers.CreatedWithVersion(response, row, TenantView.Of(row));
    }

    private static async Task<IResult> GetAsync(string tenant, ControlPlaneDb db, HttpResponse response, CancellationToken cancel)
    {
        var row = await db.Tenants.AsNoTracking().SingleAsync(t => t.Id == tenant, cancel);
        return Answers.WithVersion(response, row, TenantView.Of(row));
    }

    private static async Task<IResult> UpdateAsync(string tenant, UpdateTenant body, ControlPlaneDb db, AuditLog audit,
        HttpContext http, CancellationToken cancel)
    {
        if (Validate(body.Name, body.AllowedRegions, body.AllowedRetention).Problem is { } problem)
        {
            return problem;
        }
        var row = await db.Tenants.SingleAsync(t => t.Id == tenant, cancel);
        if (Answers.CheckVersion(http.Request, row) is { } refusal)
        {
            return refusal;
        }
        await db.UsePlatformAsync(cancel);
        if (await RefuseAliasesAsync(body.AllowedAliases, row.AllowedAliases, db, cancel) is { } unknown)
        {
            return unknown;
        }
        var before = row.Status;
        var changes = new Changes()
            .Apply("name", body.Name, row.Name, v => row.Name = v)
            .Apply("status", body.Status, row.Status, v => row.Status = v)
            .Apply("allowed_regions", body.AllowedRegions, row.AllowedRegions, v => row.AllowedRegions = v)
            .Apply("allowed_retention", body.AllowedRetention, row.AllowedRetention, v => row.AllowedRetention = v)
            .Apply("allowed_aliases", body.AllowedAliases, row.AllowedAliases, v => row.AllowedAliases = v);
        if (changes.Any)
        {
            audit.Record(tenant, "tenant.updated", tenant, changes);
            await db.SaveChangesAsync(cancel);
            if (row.Status != before)
            {
                await Outbox.AddAsync(db, Scope.Tenant, tenant, revoked: row.Status == Status.Disabled, cancel);
            }
        }
        return Answers.WithVersion(http.Response, row, TenantView.Of(row));
    }

    /// <summary>A new alias must be in force. One that disappeared later may stay, so other fields can still be edited.</summary>
    private static async Task<IResult?> RefuseAliasesAsync(string[]? wanted, string[] current, ControlPlaneDb db, CancellationToken cancel)
    {
        if (wanted is null)
        {
            return null;
        }
        var known = (await PolicyVersions.CurrentRoutingAsync(db, cancel)).Aliases.Select(a => a.Name).Concat(current).ToHashSet();
        return new Input().OneOf("allowed_aliases", wanted, known.Contains, "Use different aliases of the routing version in force.").Problem;
    }

    private static Input Validate(string? name, string[]? regions, string[]? retention) => new Input()
        .Text("name", name)
        .OneOf("allowed_regions", regions, RoutingRules.IsRegion, "Use different regions, such as eu or us-east.")
        .OneOf("allowed_retention", retention, RoutingRules.IsRetention, "Use zero, 30d, or both.");
}
