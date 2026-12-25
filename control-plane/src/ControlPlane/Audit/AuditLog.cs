using System.Diagnostics;
using System.Text.Json;
using Tollgate.ControlPlane.Access;
using Tollgate.ControlPlane.Data;

namespace Tollgate.ControlPlane.Audit;

/// <summary>
/// The changed fields of one row. Callers name each field, so a new column, for example
/// a secret, does not reach the audit log by accident.
/// </summary>
public sealed class Changes
{
    private readonly Dictionary<string, Change> fields = [];

    private sealed record Change(object? From, object? To);

    public bool Any => fields.Count > 0;

    public Changes Set(string field, object? to, object? from = null)
    {
        fields.Add(field, new Change(from, to));
        return this;
    }

    /// <summary>Applies an optional new value, and records it if it differs. Null means not sent.</summary>
    public Changes Apply<T>(string field, T? wanted, T current, Action<T> apply) where T : class
    {
        if (wanted is not null && !Same(wanted, current))
        {
            Set(field, wanted, current);
            apply(wanted);
        }
        return this;
    }

    public Changes Apply<T>(string field, T? wanted, T current, Action<T> apply) where T : struct, Enum
    {
        if (wanted is { } value && !value.Equals(current))
        {
            Set(field, SnakeCase.From(value.ToString()), SnakeCase.From(current.ToString()));
            apply(value);
        }
        return this;
    }

    private static bool Same(object a, object b) => a is string[] x && b is string[] y ? x.SequenceEqual(y) : a.Equals(b);

    public string ToJson() => JsonSerializer.Serialize(fields, Json);

    private static readonly JsonSerializerOptions Json = new() { PropertyNamingPolicy = JsonNamingPolicy.SnakeCaseLower };
}

/// <summary>Adds an event to the current save, so the change and its record succeed or fail together.</summary>
public sealed class AuditLog(ControlPlaneDb db, IHttpContextAccessor http)
{
    public void Record(string? tenantId, string action, string target, Changes changes)
    {
        var caller = Caller.From(http.HttpContext!.User)!;
        db.AuditEvents.Add(new AuditEvent
        {
            Id = Ids.New("evt"),
            TenantId = tenantId,
            ActorIssuer = caller.Issuer,
            ActorSubject = caller.Subject,
            Action = action,
            Target = target,
            Changes = changes.ToJson(),
            TraceId = Activity.Current?.TraceId.ToString() ?? http.HttpContext.TraceIdentifier,
            OccurredAt = Clock.Now,
        });
    }
}
