using System.Text.Json;
using Microsoft.EntityFrameworkCore;
using Tollgate.ControlPlane.Access;
using Tollgate.ControlPlane.Data;

namespace Tollgate.ControlPlane.Audit;

public sealed record AuditEventView(string Id, string ActorIssuer, string ActorSubject, string Action, string Target,
    JsonElement Changes, string? TraceId, DateTimeOffset OccurredAt);

public static class AuditEndpoints
{
    public static void MapAudit(this IEndpointRouteBuilder admin)
    {
        admin.MapGet("/audit-events", (HttpContext http, [AsParameters] PageRequest page, ControlPlaneDb db) =>
                ListAsync(null, page, db, http.RequestAborted)).RequirePlatform()
            .Produces<Page<AuditEventView>>().ProducesValidationProblem()
            .WithSummary("List audit events that belong to no tenant, newest first");
        admin.MapGet("/tenants/{tenant}/audit-events", ListAsync).RequireRole(TenantRole.TenantAdmin)
            .Produces<Page<AuditEventView>>().ProducesValidationProblem().Refuses(404)
            .WithSummary("List audit events, newest first");
    }

    private static Task<IResult> ListAsync(string? tenant, [AsParameters] PageRequest page, ControlPlaneDb db, CancellationToken cancel)
    {
        var rows = db.AuditEvents.AsNoTracking().Where(e => e.TenantId == tenant);
        if (page.Cursor is { } cursor)
        {
            rows = rows.Where(e => string.Compare(e.Id, cursor) < 0);
        }
        return page.ReadAsync(rows.OrderByDescending(e => e.Id), e => e.Id, e => new AuditEventView(e.Id, e.ActorIssuer,
            e.ActorSubject, e.Action, e.Target, JsonSerializer.Deserialize<JsonElement>(e.Changes), e.TraceId, e.OccurredAt), cancel);
    }
}
