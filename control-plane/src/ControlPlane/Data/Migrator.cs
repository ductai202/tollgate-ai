using Microsoft.EntityFrameworkCore;

namespace Tollgate.ControlPlane.Data;

/// <summary>Runs as a separate command with the owner role, never when the application starts.</summary>
public static class Migrator
{
    public static async Task RunAsync(string ownerConnection, CancellationToken cancel)
    {
        await using var db = new ControlPlaneDb(new DbContextOptionsBuilder<ControlPlaneDb>().UseNpgsql(ownerConnection).Options);
        await db.Database.MigrateAsync(cancel);
    }
}
