namespace Tollgate.ControlPlane.Data;

/// <summary>Active or paused. Nothing is deleted, so history keeps its references.</summary>
public enum Status { Active, Disabled }

/// <summary>Ordered from least to most powerful.</summary>
public enum TenantRole { TenantViewer, TenantAdmin }

/// <summary>Rows that belong to one tenant. Both isolation layers rely on this column.</summary>
public interface ITenantOwned { string TenantId { get; } }

/// <summary>Rows edited with <c>If-Match</c>. The version grows with every update.</summary>
public interface IVersioned { long RowVersion { get; set; } }

public sealed class Tenant : IVersioned
{
    public required string Id { get; init; }
    public required string Name { get; set; }
    public Status Status { get; set; }
    public required string[] AllowedRegions { get; set; }
    public required string[] AllowedRetention { get; set; }
    public required DateTimeOffset CreatedAt { get; init; }
    public long RowVersion { get; set; } = 1;
}

public sealed class Membership : ITenantOwned, IVersioned
{
    public required string Id { get; init; }
    public required string TenantId { get; init; }
    public required string Issuer { get; init; }
    public required string Subject { get; init; }
    public required TenantRole Role { get; set; }
    public required DateTimeOffset CreatedAt { get; init; }
    public long RowVersion { get; set; } = 1;
}

public sealed class Project : ITenantOwned, IVersioned
{
    public required string Id { get; init; }
    public required string TenantId { get; init; }
    public required string Name { get; set; }
    public Status Status { get; set; }
    public required DateTimeOffset CreatedAt { get; init; }
    public long RowVersion { get; set; } = 1;
}

public sealed class ApiKey : ITenantOwned
{
    public required string Id { get; init; }
    public required string TenantId { get; init; }
    public required string ProjectId { get; init; }
    public required string Name { get; init; }
    public required string SecretSha256 { get; init; }
    public required DateTimeOffset CreatedAt { get; init; }
    public required DateTimeOffset ExpiresAt { get; set; }
    public DateTimeOffset? RevokedAt { get; set; }
    public DateTimeOffset? RotatedAt { get; set; }
    public string? RotatedFrom { get; init; }
}

public sealed class AuditEvent : ITenantOwned
{
    public required string Id { get; init; }
    public required string TenantId { get; init; }
    public required string ActorIssuer { get; init; }
    public required string ActorSubject { get; init; }
    public required string Action { get; init; }
    public required string Target { get; init; }
    /// <summary>JSON object: field name to old and new value. Never a secret or a hash.</summary>
    public required string Changes { get; init; }
    public string? TraceId { get; init; }
    public required DateTimeOffset OccurredAt { get; init; }
}
