using Microsoft.EntityFrameworkCore;
using Tollgate.ControlPlane.Access;
using Tollgate.ControlPlane.Audit;
using Tollgate.ControlPlane.Data;
using Tollgate.ControlPlane.Limits;
using Tollgate.ControlPlane.Revocation;

namespace Tollgate.ControlPlane.Keys;

/// <summary>A key without its secret or hash.</summary>
public sealed record KeyView(string Id, string ProjectId, string Name, string[] Aliases, DateTimeOffset CreatedAt, DateTimeOffset ExpiresAt,
    DateTimeOffset? RevokedAt, DateTimeOffset? RotatedAt, string? RotatedFrom, string Etag)
{
    public static KeyView Of(ApiKey k) => new(k.Id, k.ProjectId, k.Name, k.Aliases, k.CreatedAt, k.ExpiresAt, k.RevokedAt,
        k.RotatedAt, k.RotatedFrom, Answers.Tag(k));
}

/// <summary>The only answer that holds the token. It cannot be shown again.</summary>
public sealed record IssuedKey(string Id, string ProjectId, string Name, string[] Aliases, string Token, DateTimeOffset CreatedAt, DateTimeOffset ExpiresAt,
    string? RotatedFrom);

public sealed record CreateKey(string Name, DateTimeOffset? ExpiresAt = null, string[]? Aliases = null);

public sealed record UpdateKey(string[] Aliases);

public sealed record RotateKey(int? OverlapHours = null, DateTimeOffset? ExpiresAt = null);

public static class KeyEndpoints
{
    private static readonly TimeSpan DefaultLife = TimeSpan.FromDays(90), LongestLife = TimeSpan.FromDays(365);
    private const int DefaultOverlapHours = 24, LongestOverlapHours = 7 * 24;

    public static void MapKeys(this IEndpointRouteBuilder admin)
    {
        const string keys = "/tenants/{tenant}/projects/{project}/keys", key = keys + "/{key}";
        admin.MapGet(keys, ListAsync).RequireRole(TenantRole.TenantViewer)
            .Produces<Page<KeyView>>().ProducesValidationProblem().Refuses(404).WithSummary("List keys, without secrets");
        admin.MapPost(keys, CreateAsync).RequireRole(TenantRole.TenantAdmin)
            .Produces<IssuedKey>(201).ProducesValidationProblem().Refuses(404, 409)
            .WithSummary("Issue a key. The token is shown once");
        admin.MapPatch(key, UpdateAsync).RequireRole(TenantRole.TenantAdmin)
            .Produces<KeyView>().ProducesValidationProblem().Refuses(404, 409, 412, 428)
            .WithSummary("Change the aliases that a key may use");
        admin.MapPost(key + "/rotate", RotateAsync).RequireRole(TenantRole.TenantAdmin)
            .Produces<IssuedKey>(201).ProducesValidationProblem().Refuses(404, 409)
            .WithSummary("Issue a successor. The old key ends after the overlap");
        admin.MapPost(key + "/revoke", RevokeAsync).RequireRole(TenantRole.TenantAdmin)
            .Produces<KeyView>().Refuses(404).WithSummary("Revoke a key for good. Its successor, if any, keeps working");
    }

    private static async Task<IResult> ListAsync(string tenant, string project, [AsParameters] PageRequest page, ControlPlaneDb db, CancellationToken cancel)
    {
        if (!await db.Projects.AnyAsync(p => p.TenantId == tenant && p.Id == project, cancel))
        {
            return Answers.NotFound();
        }
        var rows = db.ApiKeys.AsNoTracking().Where(k => k.TenantId == tenant && k.ProjectId == project);
        if (page.Cursor is { } cursor)
        {
            rows = rows.Where(k => string.Compare(k.Id, cursor) > 0);
        }
        return await page.ReadAsync(rows.OrderBy(k => k.Id), k => k.Id, KeyView.Of, cancel);
    }

    private static async Task<IResult> CreateAsync(string tenant, string project, CreateKey body, ControlPlaneDb db, AuditLog audit, CancellationToken cancel)
    {
        var now = Clock.Now;
        if (CheckExpiry(new Input().Text("name", body.Name), body.ExpiresAt, now).Problem is { } problem)
        {
            return problem;
        }
        if (await RefuseNewKeyAsync(tenant, project, db, cancel) is { } refusal)
        {
            return refusal;
        }
        if (await RefuseAliasesAsync(tenant, body.Aliases ?? [], [], db, cancel) is { } unknown)
        {
            return unknown;
        }
        var issued = Issue(tenant, project, body.Name, body.Aliases ?? [], body.ExpiresAt, null, now, db, audit);
        await db.SaveChangesAsync(cancel);
        return TypedResults.Created((string?)null, issued);
    }

    private static async Task<IResult> UpdateAsync(string tenant, string project, string key, UpdateKey body, ControlPlaneDb db,
        AuditLog audit, HttpContext http, CancellationToken cancel)
    {
        var row = await LockAsync(tenant, project, key, db, cancel);
        if (row is null)
        {
            return Answers.NotFound();
        }
        if (Answers.CheckVersion(http.Request, row) is { } refusal)
        {
            return refusal;
        }
        if (row.RevokedAt is not null || row.ExpiresAt <= Clock.Now)
        {
            return Answers.Conflict("The key is revoked or expired.");
        }
        if (await RefuseAliasesAsync(tenant, body.Aliases, row.Aliases, db, cancel) is { } unknown)
        {
            return unknown;
        }
        var changes = new Changes().Apply("aliases", body.Aliases, row.Aliases, v => row.Aliases = v);
        if (changes.Any)
        {
            audit.Record(tenant, "api_key.updated", key, changes);
            await db.SaveChangesAsync(cancel);
        }
        return Answers.WithVersion(http.Response, row, KeyView.Of(row));
    }

    /// <summary>A new alias must be one that the tenant may use. One that the tenant lost may stay, and has no effect.</summary>
    private static async Task<IResult?> RefuseAliasesAsync(string tenant, string[] wanted, string[] current, ControlPlaneDb db, CancellationToken cancel)
    {
        var allowed = await db.Tenants.Where(t => t.Id == tenant).Select(t => t.AllowedAliases).SingleAsync(cancel);
        return new Input().OneOf("aliases", wanted, a => allowed.Contains(a) || current.Contains(a),
            "Use different aliases that the tenant may use.").Problem;
    }

    private static async Task<IResult> RotateAsync(string tenant, string project, string key, RotateKey body, ControlPlaneDb db,
        AuditLog audit, CancellationToken cancel)
    {
        var now = Clock.Now;
        var overlap = body.OverlapHours ?? DefaultOverlapHours;
        var input = CheckExpiry(new Input(), body.ExpiresAt, now)
            .Check("overlap_hours", overlap is >= 0 and <= LongestOverlapHours, $"Use 0 to {LongestOverlapHours}.");
        if (input.Problem is { } problem)
        {
            return problem;
        }
        if (await RefuseNewKeyAsync(tenant, project, db, cancel) is { } refusal)
        {
            return refusal;
        }
        var old = await LockAsync(tenant, project, key, db, cancel);
        if (old is null)
        {
            return Answers.NotFound();
        }
        if (old.RevokedAt is not null || old.RotatedAt is not null || old.ExpiresAt <= now)
        {
            return Answers.Conflict("The key is revoked, expired, or already rotated.");
        }

        var changes = new Changes().Set("rotated_at", now);
        old.RotatedAt = now;
        var end = now.AddHours(overlap);
        if (end < old.ExpiresAt)
        {
            changes.Set("expires_at", end, old.ExpiresAt);
            old.ExpiresAt = end;
        }
        audit.Record(tenant, "api_key.rotated", old.Id, changes);
        await db.SaveChangesAsync(cancel); // first, because it frees the name for the successor

        var issued = Issue(tenant, project, old.Name, old.Aliases, body.ExpiresAt, old.Id, now, db, audit);
        await LimitEndpoints.CopyToSuccessorAsync(tenant, old.Id, issued.Id, db, audit, cancel);
        await db.SaveChangesAsync(cancel);
        return TypedResults.Created((string?)null, issued);
    }

    private static async Task<IResult> RevokeAsync(string tenant, string project, string key, ControlPlaneDb db, AuditLog audit, CancellationToken cancel)
    {
        var row = await LockAsync(tenant, project, key, db, cancel);
        if (row is null)
        {
            return Answers.NotFound();
        }
        if (row.RevokedAt is null)
        {
            row.RevokedAt = Clock.Now;
            audit.Record(tenant, "api_key.revoked", key, new Changes().Set("revoked_at", row.RevokedAt));
            await db.SaveChangesAsync(cancel);
            await Outbox.AddAsync(db, Scope.Key, key, revoked: true, cancel);
        }
        return TypedResults.Ok(KeyView.Of(row));
    }

    /// <summary>Reads a key and holds it until the transaction ends, so two changes happen one after the other.</summary>
    public static Task<ApiKey?> LockAsync(string tenant, string project, string key, ControlPlaneDb db, CancellationToken cancel) =>
        db.ApiKeys.FromSql($"SELECT * FROM api_keys WHERE tenant_id = {tenant} AND project_id = {project} AND id = {key} FOR UPDATE")
            .SingleOrDefaultAsync(cancel);

    private static async Task<IResult?> RefuseNewKeyAsync(string tenant, string project, ControlPlaneDb db, CancellationToken cancel)
    {
        // Shared locks: many keys can be issued at once, but nobody can disable the tenant or project in between.
        var owner = await db.Tenants.FromSql($"SELECT * FROM tenants WHERE id = {tenant} FOR SHARE").AsNoTracking().SingleAsync(cancel);
        var row = await db.Projects.FromSql($"SELECT * FROM projects WHERE tenant_id = {tenant} AND id = {project} FOR SHARE")
            .AsNoTracking().SingleOrDefaultAsync(cancel);
        if (row is null)
        {
            return Answers.NotFound();
        }
        return owner.Status == Status.Active && row.Status == Status.Active
            ? null
            : Answers.Conflict("The tenant or project is disabled.");
    }

    private static Input CheckExpiry(Input input, DateTimeOffset? expiresAt, DateTimeOffset now) => input.Check("expires_at",
        expiresAt is not { } end || (end > now && end <= now + LongestLife),
        $"Use a time in the future, at most {LongestLife.Days} days from now.");

    private static IssuedKey Issue(string tenant, string project, string name, string[] aliases, DateTimeOffset? expiresAt,
        string? rotatedFrom, DateTimeOffset now, ControlPlaneDb db, AuditLog audit)
    {
        var secret = KeySecret.New();
        var row = new ApiKey
        {
            Id = Ids.New("key"),
            TenantId = tenant,
            ProjectId = project,
            Name = name,
            SecretSha256 = KeySecret.Hash(secret),
            Aliases = aliases,
            CreatedAt = now,
            ExpiresAt = Clock.Stored(expiresAt ?? now + DefaultLife),
            RotatedFrom = rotatedFrom,
        };
        db.ApiKeys.Add(row);
        audit.Record(tenant, "api_key.created", row.Id, new Changes()
            .Set("name", name).Set("aliases", aliases).Set("project_id", project).Set("expires_at", row.ExpiresAt).Set("rotated_from", rotatedFrom));
        return new IssuedKey(row.Id, project, name, aliases, KeySecret.Token(row.Id, secret), row.CreatedAt, row.ExpiresAt, rotatedFrom);
    }
}
