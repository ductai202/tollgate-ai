using System.Globalization;
using Microsoft.AspNetCore.Mvc;
using Microsoft.EntityFrameworkCore;
using Tollgate.ControlPlane.Access;
using Tollgate.ControlPlane.Audit;
using Tollgate.ControlPlane.Data;

namespace Tollgate.ControlPlane.Routing;

/// <summary><c>current_version</c> is what the administrator compared with. Null means that nothing was published yet.</summary>
public sealed record Publish(long? CurrentVersion);

/// <summary>What would change, compared with the routing version in force.</summary>
public sealed record RoutingChanges(long? CurrentVersion, IReadOnlyList<RoutingChange> Changes);

public sealed record PolicyVersionSummary(long Version, DateTimeOffset PublishedAt, string PublisherIssuer, string PublisherSubject, long? RolledBackFrom)
{
    public static PolicyVersionSummary Of(PolicyVersion v) => new(v.Version, v.PublishedAt, v.PublisherIssuer, v.PublisherSubject, v.RolledBackFrom);
}

public sealed record PolicyVersionView(long Version, DateTimeOffset PublishedAt, string PublisherIssuer, string PublisherSubject,
    long? RolledBackFrom, RoutingDocument Routing);

public static class RoutingEndpoints
{
    public static void MapRouting(this IEndpointRouteBuilder admin)
    {
        const string draft = "/routing/draft", versions = "/routing/versions", version = versions + "/{version}";
        admin.MapGet(draft, GetDraftAsync).RequirePlatform()
            .Produces<RoutingDocument>().WithSummary("Get the draft of the routing");
        admin.MapPut(draft, SaveDraftAsync).RequirePlatform()
            .WithMetadata(new RequestSizeLimitAttribute(1024 * 1024)) // one document holds every model
            .Produces<RoutingDocument>().ProducesValidationProblem().Refuses(412, 428)
            .WithSummary("Replace the draft. Gateways do not see it until it is published");
        admin.MapGet(draft + "/changes", DraftChangesAsync).RequirePlatform()
            .Produces<RoutingChanges>().WithSummary("Show what publishing the draft would change");
        admin.MapPost(draft + "/publish", PublishAsync).RequirePlatform()
            .Produces<PolicyVersionSummary>(201).ProducesValidationProblem().Refuses(409, 412, 428).WithSummary("Publish the draft");
        admin.MapGet(versions, ListAsync).RequirePlatform()
            .Produces<Page<PolicyVersionSummary>>().ProducesValidationProblem().WithSummary("List published versions, newest first");
        admin.MapGet(version, GetAsync).RequirePlatform()
            .Produces<PolicyVersionView>().Refuses(404).WithSummary("Get a published version");
        admin.MapGet(version + "/changes", VersionChangesAsync).RequirePlatform()
            .Produces<RoutingChanges>().Refuses(404).WithSummary("Show what a rollback to this version would change");
        admin.MapPost(version + "/rollback", RollBackAsync).RequirePlatform()
            .Produces<PolicyVersionSummary>(201).ProducesValidationProblem().Refuses(404, 409)
            .WithSummary("Publish the routing of an old version again. Keys and tenants stay as they are");
    }

    private static async Task<IResult> GetDraftAsync(ControlPlaneDb db, HttpResponse response, CancellationToken cancel)
    {
        var row = await db.RoutingDrafts.AsNoTracking().SingleAsync(cancel);
        return Answers.WithVersion(response, row, RoutingDocument.From(row.Content));
    }

    private static async Task<IResult> SaveDraftAsync(RoutingDocument body, ControlPlaneDb db, AuditLog audit, HttpContext http, CancellationToken cancel)
    {
        if (RoutingRules.Check(body).Problem is { } problem)
        {
            return problem;
        }
        var row = await db.RoutingDrafts.SingleAsync(cancel);
        if (Answers.CheckVersion(http.Request, row) is { } refusal)
        {
            return refusal;
        }
        var changes = RoutingDiff.Between(RoutingDocument.From(row.Content), body);
        if (changes.Count > 0)
        {
            row.Content = body.ToJson();
            row.UpdatedAt = Clock.Now;
            audit.Record(null, "routing.draft_saved", row.Id, Recorded(changes));
            await db.SaveChangesAsync(cancel);
        }
        return Answers.WithVersion(http.Response, row, body);
    }

    private static async Task<IResult> DraftChangesAsync(ControlPlaneDb db, HttpResponse response, CancellationToken cancel)
    {
        var row = await db.RoutingDrafts.AsNoTracking().SingleAsync(cancel);
        var current = await PolicyVersions.CurrentAsync(db, cancel);
        return Answers.WithVersion(response, row, new RoutingChanges(current?.Version,
            RoutingDiff.Between(PolicyVersions.Routing(current), RoutingDocument.From(row.Content))));
    }

    private static async Task<IResult> PublishAsync(Publish body, ControlPlaneDb db, AuditLog audit, HttpContext http, CancellationToken cancel)
    {
        var row = await db.RoutingDrafts.AsNoTracking().SingleAsync(cancel);
        return Answers.CheckVersion(http.Request, row)
            ?? await PutInForceAsync(RoutingDocument.From(row.Content), null, body, db, audit, http, cancel);
    }

    private static async Task<IResult> RollBackAsync(string version, Publish body, ControlPlaneDb db, AuditLog audit, HttpContext http, CancellationToken cancel) =>
        await FindAsync(version, db, cancel) is { } old
            ? await PutInForceAsync(RoutingDocument.From(old.Content), old.Version, body, db, audit, http, cancel)
            : Answers.NotFound();

    private static async Task<IResult> PutInForceAsync(RoutingDocument next, long? rolledBackFrom, Publish body, ControlPlaneDb db,
        AuditLog audit, HttpContext http, CancellationToken cancel)
    {
        // First, because it makes other publishers wait. What is read after it cannot change any more.
        var version = await db.AdvancePolicyAsync(cancel);
        var current = await PolicyVersions.CurrentAsync(db, cancel);
        if (current?.Version != body.CurrentVersion)
        {
            return Answers.Conflict("Another routing version was published. Look at the changes again.");
        }
        // It was valid when it was saved, but the rules may be stricter since then.
        if (RoutingRules.Check(next with { Deployments = [.. next.Deployments.Select(RoutingDiff.WithoutPriceVersion)] }).Problem is { } problem)
        {
            return problem;
        }
        var changes = RoutingDiff.Between(PolicyVersions.Routing(current), next);
        if (changes.Count == 0)
        {
            return Answers.Conflict("This is already the routing in force.");
        }

        var caller = Caller.From(http.User)!;
        var row = new PolicyVersion
        {
            Version = version,
            Content = RoutingDiff.WithPriceVersions(next, PolicyVersions.Routing(current), version).ToJson(),
            PublisherIssuer = caller.Issuer,
            PublisherSubject = caller.Subject,
            PublishedAt = Clock.Now,
            RolledBackFrom = rolledBackFrom,
        };
        db.PolicyVersions.Add(row);
        audit.Record(null, rolledBackFrom is null ? "routing.published" : "routing.rolled_back",
            version.ToString(CultureInfo.InvariantCulture), Recorded(changes));
        await db.SaveChangesAsync(cancel);
        return TypedResults.Created((string?)null, PolicyVersionSummary.Of(row));
    }

    private static Task<IResult> ListAsync([AsParameters] PageRequest page, ControlPlaneDb db, CancellationToken cancel)
    {
        var rows = db.PolicyVersions.AsNoTracking();
        if (page.Cursor is not null)
        {
            // A cursor that is not a version finds nothing.
            var before = Number(page.Cursor) ?? 0;
            rows = rows.Where(v => v.Version < before);
        }
        return page.ReadAsync(rows.OrderByDescending(v => v.Version), v => v.Version.ToString(CultureInfo.InvariantCulture),
            PolicyVersionSummary.Of, cancel);
    }

    private static async Task<IResult> GetAsync(string version, ControlPlaneDb db, CancellationToken cancel) =>
        await FindAsync(version, db, cancel) is { } row
            ? TypedResults.Ok(new PolicyVersionView(row.Version, row.PublishedAt, row.PublisherIssuer, row.PublisherSubject,
                row.RolledBackFrom, RoutingDocument.From(row.Content)))
            : Answers.NotFound();

    private static async Task<IResult> VersionChangesAsync(string version, ControlPlaneDb db, CancellationToken cancel)
    {
        if (await FindAsync(version, db, cancel) is not { } old)
        {
            return Answers.NotFound();
        }
        var current = await PolicyVersions.CurrentAsync(db, cancel);
        return TypedResults.Ok(new RoutingChanges(current?.Version,
            RoutingDiff.Between(PolicyVersions.Routing(current), RoutingDocument.From(old.Content))));
    }

    private static async Task<PolicyVersion?> FindAsync(string version, ControlPlaneDb db, CancellationToken cancel) =>
        Number(version) is { } number ? await db.PolicyVersions.AsNoTracking().SingleOrDefaultAsync(v => v.Version == number, cancel) : null;

    private static long? Number(string text) => long.TryParse(text, NumberStyles.None, CultureInfo.InvariantCulture, out var number) ? number : null;

    private static Changes Recorded(List<RoutingChange> changes) =>
        changes.Aggregate(new Changes(), (all, c) => all.Set($"{c.Kind}.{c.Id}", c.To, c.From));
}
