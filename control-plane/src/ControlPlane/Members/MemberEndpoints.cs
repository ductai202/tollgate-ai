using Microsoft.EntityFrameworkCore;
using Tollgate.ControlPlane.Access;
using Tollgate.ControlPlane.Audit;
using Tollgate.ControlPlane.Data;

namespace Tollgate.ControlPlane.Members;

/// <summary>Holds the ETag, because a member is read from the list and has no address of its own to GET.</summary>
public sealed record MemberView(string Id, string Issuer, string Subject, TenantRole Role, DateTimeOffset CreatedAt, string Etag)
{
    public static MemberView Of(Membership m) => new(m.Id, m.Issuer, m.Subject, m.Role, m.CreatedAt, Answers.Tag(m));
}

public sealed record AddMember(string Issuer, string Subject, TenantRole Role);

public sealed record UpdateMember(TenantRole Role);

public static class MemberEndpoints
{
    public static void MapMembers(this IEndpointRouteBuilder admin)
    {
        const string members = "/tenants/{tenant}/members", member = members + "/{member}";
        admin.MapGet(members, ListAsync).RequireRole(TenantRole.TenantAdmin)
            .Produces<Page<MemberView>>().ProducesValidationProblem().Refuses(404).WithSummary("List members");
        admin.MapPost(members, AddAsync).RequireRole(TenantRole.TenantAdmin)
            .Produces<MemberView>(201).ProducesValidationProblem().Refuses(404, 409).WithSummary("Give a person a role in the tenant");
        admin.MapPatch(member, UpdateAsync).RequireRole(TenantRole.TenantAdmin)
            .Produces<MemberView>().Refuses(400, 404, 412, 428).WithSummary("Change a member's role");
        admin.MapDelete(member, RemoveAsync).RequireRole(TenantRole.TenantAdmin)
            .Produces(204).Refuses(404).WithSummary("Remove a member. Keys they issued keep working");
    }

    private static Task<IResult> ListAsync(string tenant, [AsParameters] PageRequest page, ControlPlaneDb db, CancellationToken cancel)
    {
        var rows = db.Memberships.AsNoTracking().Where(m => m.TenantId == tenant);
        if (page.Cursor is { } cursor)
        {
            rows = rows.Where(m => string.Compare(m.Id, cursor) > 0);
        }
        return page.ReadAsync(rows.OrderBy(m => m.Id), m => m.Id, MemberView.Of, cancel);
    }

    private static async Task<IResult> AddAsync(string tenant, AddMember body, ControlPlaneDb db, AuditLog audit,
        HttpResponse response, CancellationToken cancel)
    {
        if (new Input().Text("issuer", body.Issuer, 500).Text("subject", body.Subject, 255).Problem is { } problem)
        {
            return problem;
        }
        var row = new Membership
        {
            Id = Ids.New("mem"),
            TenantId = tenant,
            Issuer = body.Issuer,
            Subject = body.Subject,
            Role = body.Role,
            CreatedAt = Clock.Now,
        };
        db.Memberships.Add(row);
        audit.Record(tenant, "member.added", row.Id, new Changes()
            .Set("issuer", row.Issuer).Set("subject", row.Subject).Set("role", SnakeCase.From(row.Role.ToString())));
        await db.SaveChangesAsync(cancel);
        return Answers.CreatedWithVersion(response, row, MemberView.Of(row));
    }

    private static async Task<IResult> UpdateAsync(string tenant, string member, UpdateMember body, ControlPlaneDb db,
        AuditLog audit, HttpContext http, CancellationToken cancel)
    {
        var row = await db.Memberships.SingleOrDefaultAsync(m => m.TenantId == tenant && m.Id == member, cancel);
        if (row is null)
        {
            return Answers.NotFound();
        }
        if (Answers.CheckVersion(http.Request, row) is { } refusal)
        {
            return refusal;
        }
        var changes = new Changes().Apply("role", (TenantRole?)body.Role, row.Role, v => row.Role = v);
        if (changes.Any)
        {
            audit.Record(tenant, "member.updated", member, changes);
            await db.SaveChangesAsync(cancel);
        }
        return Answers.WithVersion(http.Response, row, MemberView.Of(row));
    }

    private static async Task<IResult> RemoveAsync(string tenant, string member, ControlPlaneDb db, AuditLog audit, CancellationToken cancel)
    {
        // Locked, so the second of two removals finds nothing.
        var row = await db.Memberships
            .FromSql($"SELECT * FROM memberships WHERE tenant_id = {tenant} AND id = {member} FOR UPDATE").SingleOrDefaultAsync(cancel);
        if (row is null)
        {
            return Answers.NotFound();
        }
        db.Memberships.Remove(row);
        audit.Record(tenant, "member.removed", member, new Changes()
            .Set("issuer", null, row.Issuer).Set("subject", null, row.Subject).Set("role", null, SnakeCase.From(row.Role.ToString())));
        await db.SaveChangesAsync(cancel);
        return TypedResults.NoContent();
    }
}
