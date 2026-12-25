using Microsoft.EntityFrameworkCore;
using Tollgate.ControlPlane.Access;
using Tollgate.ControlPlane.Audit;
using Tollgate.ControlPlane.Data;
using Tollgate.ControlPlane.Revocation;

namespace Tollgate.ControlPlane.Projects;

public sealed record ProjectView(string Id, string Name, Status Status, DateTimeOffset CreatedAt)
{
    public static ProjectView Of(Project p) => new(p.Id, p.Name, p.Status, p.CreatedAt);
}

public sealed record CreateProject(string Name);

public sealed record UpdateProject(string? Name = null, Status? Status = null);

public static class ProjectEndpoints
{
    public static void MapProjects(this IEndpointRouteBuilder admin)
    {
        const string projects = "/tenants/{tenant}/projects", project = projects + "/{project}";
        admin.MapGet(projects, ListAsync).RequireRole(TenantRole.TenantViewer)
            .Produces<Page<ProjectView>>().ProducesValidationProblem().Refuses(404).WithSummary("List projects");
        admin.MapPost(projects, CreateAsync).RequireRole(TenantRole.TenantAdmin)
            .Produces<ProjectView>(201).ProducesValidationProblem().Refuses(404, 409).WithSummary("Create a project");
        admin.MapGet(project, GetAsync).RequireRole(TenantRole.TenantViewer)
            .Produces<ProjectView>().Refuses(404).WithSummary("Get a project");
        admin.MapPatch(project, UpdateAsync).RequireRole(TenantRole.TenantAdmin)
            .Produces<ProjectView>().ProducesValidationProblem().Refuses(404, 409, 412, 428)
            .WithSummary("Change a project. Disabling it is a pause: its keys work again when it is enabled");
    }

    private static Task<IResult> ListAsync(string tenant, [AsParameters] PageRequest page, ControlPlaneDb db, CancellationToken cancel)
    {
        var rows = db.Projects.AsNoTracking().Where(p => p.TenantId == tenant);
        if (page.Cursor is { } cursor)
        {
            rows = rows.Where(p => string.Compare(p.Id, cursor) > 0);
        }
        return page.ReadAsync(rows.OrderBy(p => p.Id), p => p.Id, ProjectView.Of, cancel);
    }

    private static async Task<IResult> CreateAsync(string tenant, CreateProject body, ControlPlaneDb db, AuditLog audit,
        HttpResponse response, CancellationToken cancel)
    {
        if (new Input().Text("name", body.Name).Problem is { } problem)
        {
            return problem;
        }
        var row = new Project { Id = Ids.New("prj"), TenantId = tenant, Name = body.Name, CreatedAt = Clock.Now };
        db.Projects.Add(row);
        audit.Record(tenant, "project.created", row.Id, new Changes().Set("name", row.Name));
        await db.SaveChangesAsync(cancel);
        return Answers.CreatedWithVersion(response, row, ProjectView.Of(row));
    }

    private static async Task<IResult> GetAsync(string tenant, string project, ControlPlaneDb db, HttpResponse response, CancellationToken cancel)
    {
        var row = await db.Projects.AsNoTracking().SingleOrDefaultAsync(p => p.TenantId == tenant && p.Id == project, cancel);
        return row is null ? Answers.NotFound() : Answers.WithVersion(response, row, ProjectView.Of(row));
    }

    private static async Task<IResult> UpdateAsync(string tenant, string project, UpdateProject body, ControlPlaneDb db,
        AuditLog audit, HttpContext http, CancellationToken cancel)
    {
        if (new Input().Text("name", body.Name).Problem is { } problem)
        {
            return problem;
        }
        var row = await db.Projects.SingleOrDefaultAsync(p => p.TenantId == tenant && p.Id == project, cancel);
        if (row is null)
        {
            return Answers.NotFound();
        }
        if (Answers.CheckVersion(http.Request, row) is { } refusal)
        {
            return refusal;
        }
        var before = row.Status;
        var changes = new Changes()
            .Apply("name", body.Name, row.Name, v => row.Name = v)
            .Apply("status", body.Status, row.Status, v => row.Status = v);
        if (changes.Any)
        {
            audit.Record(tenant, "project.updated", project, changes);
            await db.SaveChangesAsync(cancel);
            if (row.Status != before)
            {
                await Outbox.AddAsync(db, Scope.Project, project, revoked: row.Status == Status.Disabled, cancel);
            }
        }
        return Answers.WithVersion(http.Response, row, ProjectView.Of(row));
    }
}
