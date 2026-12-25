namespace Tollgate.ControlPlane.Data;

/// <summary>Active or paused. Nothing is deleted, so history keeps its references.</summary>
public enum Status { Active, Disabled }

/// <summary>Ordered from least to most powerful.</summary>
public enum TenantRole { TenantViewer, TenantAdmin }

/// <summary>What a limit or a revocation applies to, from the widest to the narrowest.</summary>
public enum Scope { Tenant, Project, Key }

/// <summary>Rows that belong to one tenant. Both isolation layers rely on this column.</summary>
public interface ITenantOwned { string TenantId { get; } }

/// <summary>Rows that a policy snapshot is made from. Changing one raises the policy version.</summary>
public interface IPolicyInput;

/// <summary>Rows edited with <c>If-Match</c>. The version grows with every update.</summary>
public interface IVersioned { long RowVersion { get; set; } }

public sealed class Tenant : IVersioned, IPolicyInput
{
    public required string Id { get; init; }
    public required string Name { get; set; }
    public Status Status { get; set; }
    public required string[] AllowedRegions { get; set; }
    public required string[] AllowedRetention { get; set; }
    public required string[] AllowedAliases { get; set; }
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

public sealed class Project : ITenantOwned, IVersioned, IPolicyInput
{
    public required string Id { get; init; }
    public required string TenantId { get; init; }
    public required string Name { get; set; }
    public Status Status { get; set; }
    public required DateTimeOffset CreatedAt { get; init; }
    public long RowVersion { get; set; } = 1;
}

public sealed class ApiKey : ITenantOwned, IVersioned, IPolicyInput
{
    public required string Id { get; init; }
    public required string TenantId { get; init; }
    public required string ProjectId { get; init; }
    public required string Name { get; init; }
    public required string SecretSha256 { get; init; }
    /// <summary>What the key asks for. The tenant and the routing can still take it away.</summary>
    public required string[] Aliases { get; set; }
    public required DateTimeOffset CreatedAt { get; init; }
    public required DateTimeOffset ExpiresAt { get; set; }
    public DateTimeOffset? RevokedAt { get; set; }
    public DateTimeOffset? RotatedAt { get; set; }
    public string? RotatedFrom { get; init; }
    public long RowVersion { get; set; } = 1;
}

/// <summary>The limits of one tenant, project, or key. Null is no limit of that kind, and 0 blocks.</summary>
public sealed class Limit : ITenantOwned, IVersioned, IPolicyInput
{
    public required string TenantId { get; init; }
    public required Scope ScopeType { get; init; }
    public required string ScopeId { get; init; }
    public long? Rpm { get; set; }
    /// <summary>The size of the request bucket. Null means as large as <see cref="Rpm"/>.</summary>
    public long? Burst { get; set; }
    public long? Tpm { get; set; }
    public long? Concurrency { get; set; }
    public long RowVersion { get; set; } = 1;
}

/// <summary>A message for Redis, saved in the transaction of the change it is about.</summary>
public sealed class OutboxMessage
{
    public const string Revoked = "revoked", Restored = "restored";
    public long Id { get; init; }
    public required string Topic { get; init; }
    public required string Payload { get; init; }
    public required DateTimeOffset CreatedAt { get; init; }
    public DateTimeOffset? SentAt { get; init; }
}

public sealed class AuditEvent
{
    public required string Id { get; init; }
    /// <summary>Null for a change that belongs to no tenant, such as publishing routing.</summary>
    public required string? TenantId { get; init; }
    public required string ActorIssuer { get; init; }
    public required string ActorSubject { get; init; }
    public required string Action { get; init; }
    public required string Target { get; init; }
    /// <summary>JSON object: field name to old and new value. Never a secret or a hash.</summary>
    public required string Changes { get; init; }
    public string? TraceId { get; init; }
    public required DateTimeOffset OccurredAt { get; init; }
}

/// <summary>The one shared draft of the routing. It is always valid, but the gateway never sees it.</summary>
public sealed class RoutingDraft : IVersioned
{
    public const string OnlyId = "draft";
    public required string Id { get; init; }
    public required string Content { get; set; }
    public required DateTimeOffset UpdatedAt { get; set; }
    public long RowVersion { get; set; } = 1;
}

/// <summary>Published routing. Rows are never changed. The newest one is in force.</summary>
public sealed class PolicyVersion
{
    public required long Version { get; init; }
    public required string Content { get; init; }
    public required string PublisherIssuer { get; init; }
    public required string PublisherSubject { get; init; }
    public required DateTimeOffset PublishedAt { get; init; }
    public long? RolledBackFrom { get; init; }
}

/// <summary>One row that numbers every change a gateway can see.</summary>
public sealed class PolicyCounter
{
    public const int OnlyId = 1;
    public required int Id { get; init; }
    public required long Version { get; init; }
    public required DateTimeOffset ChangedAt { get; init; }
}
