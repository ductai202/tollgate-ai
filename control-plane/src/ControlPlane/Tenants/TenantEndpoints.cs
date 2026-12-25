using System.Text.RegularExpressions;
using Microsoft.EntityFrameworkCore;
using Tollgate.ControlPlane.Access;
using Tollgate.ControlPlane.Audit;
using Tollgate.ControlPlane.Data;

namespace Tollgate.ControlPlane.Tenants;

public sealed record TenantView(string Id, string Name, Status Status, string[] AllowedRegions, string[] AllowedRetention, DateTimeOffset CreatedAt)
{
    public static TenantView Of(Tenant t) => new(t.Id, t.Name, t.Status, t.AllowedRegions, t.AllowedRetention, t.CreatedAt);
}

public sealed record CreateTenant(string Name, string[] AllowedRegions, string[] AllowedRetention);

public sealed record UpdateTenant(string? Name = null, Status? Status = null, string[]? AllowedRegions = null, string[]? AllowedRetention = null);

public static partial class TenantEndpoints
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
        await db.UsePlatformAsync(cancel);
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
        var row = new Tenant
        {
            Id = Ids.New("ten"),
            Name = body.Name,
            AllowedRegions = body.AllowedRegions,
            AllowedRetention = body.AllowedRetention,
            CreatedAt = Clock.Now,
        };
        await db.UseTenantAsync(row.Id, cancel);
        db.Tenants.Add(row);
        audit.Record(row.Id, "tenant.created", row.Id, new Changes().Set("name", row.Name)
            .Set("allowed_regions", row.AllowedRegions).Set("allowed_retention", row.AllowedRetention));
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
        var changes = new Changes()
            .Apply("name", body.Name, row.Name, v => row.Name = v)
            .Apply("status", body.Status, row.Status, v => row.Status = v)
            .Apply("allowed_regions", body.AllowedRegions, row.AllowedRegions, v => row.AllowedRegions = v)
            .Apply("allowed_retention", body.AllowedRetention, row.AllowedRetention, v => row.AllowedRetention = v);
        if (changes.Any)
        {
            audit.Record(tenant, "tenant.updated", tenant, changes);
            await db.SaveChangesAsync(cancel);
        }
        return Answers.WithVersion(http.Response, row, TenantView.Of(row));
    }

    private static Input Validate(string? name, string[]? regions, string[]? retention) => new Input()
        .Text("name", name)
        .OneOf("allowed_regions", regions, Region().IsMatch, "Use different regions, such as eu or us-east.")
        .OneOf("allowed_retention", retention, r => r is "zero" or "30d", "Use zero, 30d, or both.");

    [GeneratedRegex(@"\A[a-z0-9][a-z0-9-]{0,31}\z")]
    private static partial Regex Region();
}
