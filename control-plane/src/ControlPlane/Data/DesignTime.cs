using Microsoft.EntityFrameworkCore;
using Microsoft.EntityFrameworkCore.Design;

namespace Tollgate.ControlPlane.Data;

/// <summary>Used only by <c>dotnet ef</c>. It does not connect to a database.</summary>
public sealed class DesignTimeDb : IDesignTimeDbContextFactory<ControlPlaneDb>
{
    public ControlPlaneDb CreateDbContext(string[] args) =>
        new(new DbContextOptionsBuilder<ControlPlaneDb>().UseNpgsql("Host=unused").Options);
}
