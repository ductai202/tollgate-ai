using System.Text.Json;
using System.Text.Json.Serialization;
using Tollgate.ControlPlane.Data;
using Tollgate.ControlPlane.Routing;

namespace Tollgate.ControlPlane.Snapshots;

/// <summary>Everything a snapshot is made from, read at one moment.</summary>
public sealed record SnapshotInput(long Version, DateTimeOffset ChangedAt, RoutingDocument Routing,
    IReadOnlyList<Tenant> Tenants, IReadOnlyList<Project> Projects, IReadOnlyList<ApiKey> Keys, IReadOnlyList<Limit> Limits);

/// <summary>The document of contracts/snapshot/snapshot.schema.json.</summary>
public sealed record Snapshot(int SchemaVersion, long Version, DateTimeOffset IssuedAt, IReadOnlyList<SnapshotKey> Keys,
    IReadOnlyList<SnapshotLimit> Limits, IReadOnlyList<SnapshotTenant> Tenants, IReadOnlyList<ModelAlias> Aliases, IReadOnlyList<Deployment> Deployments)
{
    public string ToJson() => JsonSerializer.Serialize(this, RoutingDocument.Json);
}

public sealed record SnapshotKey(string Id, string SecretSha256, string TenantId, string ProjectId, DateTimeOffset ExpiresAt, IReadOnlyList<string> Aliases);

/// <summary>A missing value is no limit of that kind. The contract has no null here.</summary>
public sealed record SnapshotLimit(string Scope, string Id,
    [property: JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingNull)] long? Rpm,
    [property: JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingNull)] long? Burst,
    [property: JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingNull)] long? Tpm,
    [property: JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingNull)] long? Concurrency,
    [property: JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingNull)] long? MonthlyBudgetMicroUsd);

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
        SnapshotKey[] keys =
        [..
            from key in input.Keys
            where key.RevokedAt is null && key.ExpiresAt > now
                && tenants.ContainsKey(key.TenantId) && projects.Contains((key.TenantId, key.ProjectId))
            orderby key.Id
            select new SnapshotKey(key.Id, key.SecretSha256, key.TenantId, key.ProjectId, key.ExpiresAt,
                [.. key.Aliases.Where(a => published.Contains(a) && tenants[key.TenantId].AllowedAliases.Contains(a))]),
        ];
        var usable = keys.Select(k => (k.TenantId, k.Id)).ToHashSet();
        var limits =
            from limit in input.Limits
            where (limit.Rpm ?? limit.Burst ?? limit.Tpm ?? limit.Concurrency ?? limit.MonthlyBudgetMicroUsd) is not null
                && tenants.ContainsKey(limit.TenantId)
                && limit.ScopeType switch
                {
                    Scope.Project => projects.Contains((limit.TenantId, limit.ScopeId)),
                    Scope.Key => usable.Contains((limit.TenantId, limit.ScopeId)),
                    _ => limit.ScopeId == limit.TenantId,
                }
            orderby limit.ScopeType, limit.ScopeId
            select new SnapshotLimit(SnakeCase.From(limit.ScopeType.ToString()), limit.ScopeId, limit.Rpm, limit.Burst, limit.Tpm,
                limit.Concurrency, limit.MonthlyBudgetMicroUsd);

        return new Snapshot(1, input.Version, input.ChangedAt, keys, [.. limits],
            [.. tenants.Values.OrderBy(t => t.Id).Select(t => new SnapshotTenant(t.Id, t.AllowedRegions, t.AllowedRetention))],
            input.Routing.Aliases, input.Routing.Deployments);
    }
}
