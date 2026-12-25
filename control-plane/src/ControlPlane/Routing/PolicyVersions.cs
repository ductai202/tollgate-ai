using Microsoft.EntityFrameworkCore;
using Tollgate.ControlPlane.Data;

namespace Tollgate.ControlPlane.Routing;

public static class PolicyVersions
{
    /// <summary>The routing version in force, or null before the first one is published.</summary>
    public static Task<PolicyVersion?> CurrentAsync(ControlPlaneDb db, CancellationToken cancel) =>
        db.PolicyVersions.AsNoTracking().OrderByDescending(v => v.Version).FirstOrDefaultAsync(cancel);

    public static async Task<RoutingDocument> CurrentRoutingAsync(ControlPlaneDb db, CancellationToken cancel) =>
        Routing(await CurrentAsync(db, cancel));

    public static RoutingDocument Routing(PolicyVersion? version) =>
        version is null ? RoutingDocument.Empty : RoutingDocument.From(version.Content);
}
