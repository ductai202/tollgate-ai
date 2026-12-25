using System.Text.Json;
using System.Text.Json.Serialization;

namespace Tollgate.ControlPlane.Routing;

/// <summary>Which models exist, what they cost, and which names clients use for them.</summary>
public sealed record RoutingDocument(IReadOnlyList<Deployment> Deployments, IReadOnlyList<ModelAlias> Aliases)
{
    public static readonly RoutingDocument Empty = new([], []);

    /// <summary>The names match the snapshot contract, so a stored document can be sent as it is.</summary>
    public static readonly JsonSerializerOptions Json = new()
    {
        PropertyNamingPolicy = JsonNamingPolicy.SnakeCaseLower,
        UnmappedMemberHandling = JsonUnmappedMemberHandling.Disallow,
    };

    public string ToJson() => JsonSerializer.Serialize(this, Json);

    public static RoutingDocument From(string json) => JsonSerializer.Deserialize<RoutingDocument>(json, Json)!;
}

public sealed record Deployment(string Id, string Provider, string Region, string BaseUrl, string UpstreamModel, string CredentialRef,
    string Retention, long ContextTokens, IReadOnlyList<string> Capabilities, Price Price);

/// <summary>In micro-USD per million tokens. The server sets the version when it publishes.</summary>
public sealed record Price(long InputMicroUsdPerMtok, long OutputMicroUsdPerMtok)
{
    [JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingNull)]
    public long? Version { get; init; }
}

public sealed record ModelAlias(string Name, string Strategy, long DefaultMaxOutputTokens, bool RetryUncertain, IReadOnlyList<AliasTarget> Deployments);

public sealed record AliasTarget(string Id, int Priority);
