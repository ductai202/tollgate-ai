using System.Text.Json;
using System.Text.Json.Serialization;
using Microsoft.EntityFrameworkCore;
using Tollgate.ControlPlane.Data;

namespace Tollgate.ControlPlane.Revocation;

/// <summary>What the gateways' admission check looks for: a key, project, or tenant that must not be used.</summary>
public sealed record Marker(string Scope, string Id)
{
    [JsonIgnore]
    public string RedisKey => $"revoked:{Scope}:{Id}";

    public string ToJson() => JsonSerializer.Serialize(this, Json);

    public static Marker From(string json) => JsonSerializer.Deserialize<Marker>(json, Json)!;

    private static readonly JsonSerializerOptions Json = new() { PropertyNamingPolicy = JsonNamingPolicy.SnakeCaseLower };
}

/// <summary>Messages for Redis, stored in the transaction of the change. The relay sends them after the commit.</summary>
public static class Outbox
{
    /// <summary>
    /// Call it after the save. The save holds the row of the target until the commit, so a second change of the same
    /// target takes its number after the first has committed. Numbers of one target are therefore in the order of its
    /// changes, and a lower number never appears after a higher one was sent. Different targets do not depend on each other.
    /// </summary>
    public static async Task AddAsync(ControlPlaneDb db, Scope scope, string id, bool revoked, CancellationToken cancel)
    {
        var topic = revoked ? OutboxMessage.Revoked : OutboxMessage.Restored;
        var payload = new Marker(SnakeCase.From(scope.ToString()), id).ToJson();
        // Not through EF Core. It would read the new number back, and only the relay may read this table.
        await db.Database.ExecuteSqlAsync(
            $"INSERT INTO outbox (topic, payload, created_at) VALUES ({topic}, {payload}::jsonb, {Clock.Now})", cancel);
    }
}
