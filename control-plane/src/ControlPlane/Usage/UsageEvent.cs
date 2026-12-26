using System.Diagnostics;
using System.Diagnostics.CodeAnalysis;
using System.Globalization;
using System.Text;
using System.Text.Encodings.Web;
using System.Text.Json;
using System.Text.Json.Nodes;
using System.Text.Json.Serialization;
using System.Text.RegularExpressions;
using StackExchange.Redis;
using Tollgate.ControlPlane.Data;
using Tollgate.ControlPlane.Routing;

namespace Tollgate.ControlPlane.Usage;

/// <summary>Reads what contracts/usage/usage-event.schema.json describes, and refuses everything else.</summary>
public static partial class UsageEvent
{
    private const string Adjusts = "adjusts";
    private static readonly string[] Names = ["v", "attempt", "result", "cost_micro_usd", "month", "at_ms"];
    private static readonly string[] Outcomes =
        ["completed", "provider_error", "partial", "deadline", "client_cancelled", "client_stalled", "shutdown", "panic", UsageEntry.GatewayLost];

    /// <summary>The largest count in the contract. With it, the sums of a month fit into 64 bits.</summary>
    private const long MostTokens = 1_000_000_000_000;

    private static readonly JsonSerializerOptions Json = new()
    {
        PropertyNamingPolicy = JsonNamingPolicy.SnakeCaseLower,
        UnmappedMemberHandling = JsonUnmappedMemberHandling.Disallow,
        AllowDuplicateProperties = false,
        RespectNullableAnnotations = true,
        RespectRequiredConstructorParameters = true,
    };

    private static readonly JsonSerializerOptions Readable = new() { Encoder = JavaScriptEncoder.UnsafeRelaxedJsonEscaping };

    private sealed record Attempt(string RequestId, int AttemptNo, string TenantId, string ProjectId, string ApiKeyId, string Alias,
        string DeploymentId, long PriceVersion, long PolicyVersion, long EstimatedInputTokens, long EstimatedOutputTokens,
        // Any JSON, because a broken value only loses the trace, never the charge.
        JsonElement TraceParent = default);

    private sealed record Result(string Kind, string Basis, string Outcome, long InputTokens, long OutputTokens);

    /// <summary>Returns the entry, or null and the reason. The reason names a field, but never shows its value.</summary>
    /// <param name="trace">The span of the gateway for this attempt, if the event names a valid one.</param>
    public static UsageEntry? Read(NameValueEntry[] fields, DateTimeOffset now, out string reason, out ActivityContext? trace)
    {
        reason = "";
        trace = null;
        // The attempt was charged before, with its estimate. This event holds the difference.
        var adjusts = fields.Any(f => f.Name == Adjusts);
        var names = adjusts ? Names.Append(Adjusts) : Names;
        if (!fields.Select(f => (string?)f.Name).Order(StringComparer.Ordinal).SequenceEqual(names.Order(StringComparer.Ordinal)))
        {
            reason = "It does not have exactly the fields of the contract.";
            return null;
        }
        string Text(string name) => (string?)fields.Single(f => f.Name == name).Value ?? "";
        if (Text("v") != "1")
        {
            reason = "v is not 1.";
            return null;
        }
        if (adjusts && Text(Adjusts) != "1")
        {
            reason = "adjusts is not 1.";
            return null;
        }
        if (!TryParse<Attempt>(Text("attempt"), out var a))
        {
            reason = "attempt is not the JSON of the contract.";
            return null;
        }
        if (!TryParse<Result>(Text("result"), out var r))
        {
            reason = "result is not the JSON of the contract.";
            return null;
        }
        var amount = Text("cost_micro_usd");
        var negative = adjusts && amount.StartsWith('-');
        long cost = 0, time = 0;
        reason =
            !Ids.IsValid(a.RequestId) ? "request_id is not valid."
            : a.AttemptNo < 1 ? "attempt_no is not valid."
            : !Ids.IsValid(a.TenantId) ? "tenant_id is not valid."
            : !Ids.IsValid(a.ProjectId) ? "project_id is not valid."
            : !Ids.IsValid(a.ApiKeyId) ? "api_key_id is not valid."
            : !RoutingRules.IsAliasName(a.Alias) ? "alias is not valid."
            : !Ids.IsValid(a.DeploymentId) ? "deployment_id is not valid."
            : a.PriceVersion < 1 || a.PolicyVersion < 1 ? "price_version or policy_version is not valid."
            : new[] { a.EstimatedInputTokens, a.EstimatedOutputTokens, r.InputTokens, r.OutputTokens }.Any(n => n is < 0 or > MostTokens) ? "A token count is out of range."
            : r.Kind is not (UsageEntry.Settlement or UsageEntry.UncertainHold) ? "kind is not valid."
            : r.Basis is not (UsageEntry.ProviderReported or UsageEntry.Estimated) ? "basis is not valid."
            : !Outcomes.Contains(r.Outcome) ? "outcome is not valid."
            : !TryDigits(negative ? amount[1..] : amount, 1, 16, out cost) ? "cost_micro_usd is not valid."
            : !TryDigits(Text("month"), 6, 6, out var month) || month % 100 is < 1 or > 12 ? "month is not valid."
            : !TryDigits(Text("at_ms"), 1, 15, out time) || time > DateTimeOffset.MaxValue.ToUnixTimeMilliseconds() ? "at_ms is not valid."
            : "";
        trace = Trace(a.TraceParent);
        return reason.Length > 0 ? null : new UsageEntry
        {
            TenantId = a.TenantId,
            ProjectId = a.ProjectId,
            ApiKeyId = a.ApiKeyId,
            RequestId = a.RequestId,
            AttemptNo = a.AttemptNo,
            Kind = adjusts ? UsageEntry.Adjustment : r.Kind,
            Sequence = adjusts ? 1 : 0,
            Basis = r.Basis,
            Outcome = r.Outcome,
            Alias = a.Alias,
            DeploymentId = a.DeploymentId,
            PriceVersion = a.PriceVersion,
            PolicyVersion = a.PolicyVersion,
            EstimatedInputTokens = adjusts ? 0 : a.EstimatedInputTokens,
            EstimatedOutputTokens = adjusts ? 0 : a.EstimatedOutputTokens,
            InputTokens = adjusts ? r.InputTokens - a.EstimatedInputTokens : r.InputTokens,
            OutputTokens = adjusts ? r.OutputTokens - a.EstimatedOutputTokens : r.OutputTokens,
            CostMicroUsd = negative ? -cost : cost,
            Month = Text("month"),
            OccurredAt = DateTimeOffset.FromUnixTimeMilliseconds(time),
            RecordedAt = now,
        };
    }

    /// <summary>A W3C traceparent of version 00, as in the contract.</summary>
    private static ActivityContext? Trace(JsonElement value)
    {
        string? text;
        try
        {
            text = value.ValueKind == JsonValueKind.String ? value.GetString() : null;
        }
        catch (InvalidOperationException)
        {
            return null; // half of a surrogate pair
        }
        // The IDs of zeros mean "none".
        return text is not null && TraceParentPattern.IsMatch(text) && ActivityContext.TryParse(text, null, isRemote: true, out var context)
            && context.TraceId != default && context.SpanId != default ? context : null;
    }

    [GeneratedRegex(@"^00-[0-9a-f]{32}-[0-9a-f]{16}-0[01]\z")]
    private static partial Regex TraceParentPattern { get; }

    /// <summary>A list, because a name can be there twice. A value that is not text is kept as base64.</summary>
    public static string RawFields(NameValueEntry[] fields) =>
        JsonSerializer.Serialize(fields.Select(f => new[] { Raw(f.Name), Raw(f.Value) }), Readable);

    private static JsonNode Raw(RedisValue value)
    {
        var text = (string?)value ?? "";
        var bytes = (byte[]?)value ?? [];
        return Encoding.UTF8.GetBytes(text).AsSpan().SequenceEqual(bytes) ? JsonValue.Create(text) : new JsonObject { ["base64"] = Convert.ToBase64String(bytes) };
    }

    private static bool TryParse<T>(string text, [NotNullWhen(true)] out T? value) where T : class
    {
        try
        {
            value = JsonSerializer.Deserialize<T>(text, Json);
        }
        catch (JsonException)
        {
            value = null;
        }
        return value is not null;
    }

    private static bool TryDigits(string text, int shortest, int longest, out long number)
    {
        number = 0;
        return text.Length >= shortest && text.Length <= longest && long.TryParse(text, NumberStyles.None, CultureInfo.InvariantCulture, out number);
    }
}
