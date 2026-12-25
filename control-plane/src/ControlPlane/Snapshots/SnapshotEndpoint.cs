using System.Globalization;
using Microsoft.EntityFrameworkCore;
using Tollgate.ControlPlane.Access;
using Tollgate.ControlPlane.Data;

namespace Tollgate.ControlPlane.Snapshots;

/// <summary>Where gateways get their policy. It has its own credential, and no administrator can use it.</summary>
public static class SnapshotEndpoint
{
    public const string Path = "/internal/v1/snapshot";

    // Anonymous for the sign-in of administrators only. The first thing it does is check the gateway's own token.
    public static void MapSnapshot(this IEndpointRouteBuilder app) =>
        app.MapGet(Path, ReadAsync).AllowAnonymous().ExcludeFromDescription();

    private static async Task<IResult> ReadAsync(HttpContext http, GatewayTokens tokens, ControlPlaneDb db, CancellationToken cancel)
    {
        http.Response.Headers.CacheControl = "no-store";
        if (!await tokens.AcceptsAsync(http.Request.Headers.Authorization, cancel))
        {
            return TypedResults.StatusCode(401);
        }
        try
        {
            // Most polls end here, after one small query.
            var counter = await db.PolicyCounters.AsNoTracking().SingleAsync(cancel);
            var known = ETag(counter.Version, counter.ChangedAt);
            if (http.Request.Headers.IfNoneMatch == known)
            {
                http.Response.Headers.ETag = known;
                return TypedResults.StatusCode(304);
            }
            var input = await SnapshotReader.ReadAsync(db, cancel);
            http.Response.Headers.ETag = ETag(input.Version, input.ChangedAt);
            return TypedResults.Text(SnapshotCompiler.Compile(input, DateTimeOffset.UtcNow).ToJson(), "application/json");
        }
        catch (Exception error) when (TenantTransaction.IsUnavailable(error))
        {
            return TypedResults.StatusCode(503);
        }
    }

    /// <summary>The time is part of it, because a restored backup can give out a version number a second time.</summary>
    private static string ETag(long version, DateTimeOffset changedAt) =>
        string.Create(CultureInfo.InvariantCulture, $"\"{version}-{changedAt.UtcTicks}\"");
}
