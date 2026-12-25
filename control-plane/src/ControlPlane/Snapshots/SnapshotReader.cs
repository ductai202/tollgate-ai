using System.Data;
using Microsoft.EntityFrameworkCore;
using Tollgate.ControlPlane.Data;
using Tollgate.ControlPlane.Routing;

namespace Tollgate.ControlPlane.Snapshots;

public static class SnapshotReader
{
    /// <summary>
    /// Repeatable read shows all queries the same moment. Each change commits together with its version,
    /// so the number always belongs to the content.
    /// </summary>
    public static async Task<SnapshotInput> ReadAsync(ControlPlaneDb db, CancellationToken cancel)
    {
        await using var transaction = await db.Database.BeginTransactionAsync(IsolationLevel.RepeatableRead, cancel);
        await db.UseCompilerAsync(cancel);
        var counter = await db.PolicyCounters.AsNoTracking().SingleAsync(cancel);
        var input = new SnapshotInput(counter.Version, counter.ChangedAt, await PolicyVersions.CurrentRoutingAsync(db, cancel),
            await db.Tenants.AsNoTracking().ToListAsync(cancel),
            await db.Projects.IgnoreQueryFilters().AsNoTracking().ToListAsync(cancel),
            await db.ApiKeys.IgnoreQueryFilters().AsNoTracking().Where(k => k.RevokedAt == null).ToListAsync(cancel),
            await db.Limits.IgnoreQueryFilters().AsNoTracking().ToListAsync(cancel));
        await transaction.CommitAsync(cancel);
        return input;
    }
}
