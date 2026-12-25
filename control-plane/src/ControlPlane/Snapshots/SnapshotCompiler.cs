using System.Text.Json;
using Tollgate.ControlPlane.Data;
using Tollgate.ControlPlane.Routing;

namespace Tollgate.ControlPlane.Snapshots;

/// <summary>Everything a snapshot is made from, read at one moment.</summary>
public sealed record SnapshotInput(long Version, DateTimeOffset ChangedAt, RoutingDocument Routing,
    IReadOnlyList<Tenant> Tenants, IReadOnlyList<Project> Projects, IReadOnlyList<ApiKey> Keys);

/// <summary>The document of contracts/snapshot/snapshot.schema.json.</summary>
public sealed record Snapshot(int SchemaVersion, long Version, DateTimeOffset IssuedAt, IReadOnlyList<SnapshotKey> Keys,
    IReadOnlyList<object> Limits, IReadOnlyList<SnapshotTenant> Tenants, IReadOnlyList<ModelAlias> Aliases, IReadOnlyList<Deployment> Deployments)
{
    public string ToJson() => JsonSerializer.Serialize(this, RoutingDocument.Json);
}

public sealed record SnapshotKey(string Id, string SecretSha256, string TenantId, string ProjectId, DateTimeOffset ExpiresAt, IReadOnlyList<string> Aliases);

public sealed record SnapshotTenant(string Id, IReadOnlyList<string> AllowedRegions, IReadOnlyList<string> AllowedRetention);

public static class SnapshotCompiler
{
    /// <summary>
    /// Leaves out everything that must not work. Expired keys depend on the time and not on the version,
    /// but the gateway refuses them anyway, so two snapshots with one version still act the same.
    /// </summary>
    public static Snapshot Compile(SnapshotInput input, DateTimeOffset now)
    {
        var tenants = input.Tenants.Where(t => t.Status == Status.Active).ToDictionary(t => t.Id);
        var projects = input.Projects.Where(p => p.Status == Status.Active).Select(p => (p.TenantId, p.Id)).ToHashSet();
        var published = input.Routing.Aliases.Select(a => a.Name).ToHashSet();
        var keys =
            from key in input.Keys
            where key.RevokedAt is null && key.ExpiresAt > now
                && tenants.ContainsKey(key.TenantId) && projects.Contains((key.TenantId, key.ProjectId))
            orderby key.Id
            select new SnapshotKey(key.Id, key.SecretSha256, key.TenantId, key.ProjectId, key.ExpiresAt,
                [.. key.Aliases.Where(a => published.Contains(a) && tenants[key.TenantId].AllowedAliases.Contains(a))]);

        return new Snapshot(1, input.Version, input.ChangedAt, [.. keys], [],
            [.. tenants.Values.OrderBy(t => t.Id).Select(t => new SnapshotTenant(t.Id, t.AllowedRegions, t.AllowedRetention))],
            input.Routing.Aliases, input.Routing.Deployments);
    }
}
