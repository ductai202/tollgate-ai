using System.Text.RegularExpressions;
using Tollgate.ControlPlane.Access;

namespace Tollgate.ControlPlane.Routing;

/// <summary>
/// The checks that the gateway makes on routing, except its own list of hosts. A document that
/// passes here must pass there. Both sides test the shared files in contracts/snapshot.
/// </summary>
public static partial class RoutingRules
{
    private const long MostTokens = 100_000_000, HighestPrice = 10_000_000_000;
    private const int MostTargets = 10;

    private static readonly string[] Strategies = ["static", "priority", "cost", "latency"];

    private static readonly string[] Everything =
    [
        "tools", "tool_choice_forced", "parallel_tool_calls", "strict_tools", "temperature", "top_p", "seed", "frequency_penalty",
        "presence_penalty", "json_object", "json_schema", "reasoning_effort", "mid_conversation_system",
    ];

    /// <summary>What each provider's API can do with at least one model.</summary>
    public static readonly IReadOnlyDictionary<string, string[]> Capabilities = new Dictionary<string, string[]>
    {
        ["fake"] = Everything,
        ["openai"] = Everything,
        ["anthropic"] = [.. Everything.Except(["temperature", "top_p", "seed", "frequency_penalty", "presence_penalty", "json_object"])],
    };

    public static Input Check(RoutingDocument document)
    {
        var input = new Input();
        for (var i = 0; i < document.Deployments.Count; i++)
        {
            CheckDeployment(input, $"deployments[{i}]", document.Deployments[i]);
        }
        for (var i = 0; i < document.Aliases.Count; i++)
        {
            CheckAlias(input, $"aliases[{i}]", document.Aliases[i], document);
        }
        return input
            .Check("deployments", Unique(document.Deployments, d => d?.Id), "Two deployments have the same id.")
            .Check("aliases", Unique(document.Aliases, a => a?.Name), "Two aliases have the same name.");
    }

    private static void CheckDeployment(Input input, string at, Deployment? d)
    {
        if (d is null)
        {
            input.Check(at, false, "It is null.");
            return;
        }
        var known = Capabilities.GetValueOrDefault(d.Provider);
        input.Check($"{at}.id", Ids.IsValid(d.Id), "Use 1 to 64 lowercase letters, digits, or underscores.")
            .Check($"{at}.provider", known is not null, $"Use {string.Join(", ", Capabilities.Keys)}.")
            .Check($"{at}.region", Region().IsMatch(d.Region), "Use a region such as eu or us-east.")
            .Check($"{at}.base_url", IsHostOnly(d.BaseUrl, d.Provider), "Use https and a host, without a path. Only the fake provider may use http.")
            .Text($"{at}.upstream_model", d.UpstreamModel, 200)
            .Check($"{at}.credential_ref", CredentialName().IsMatch(d.CredentialRef), "Use the plain name of a secret on the gateway, never the secret.")
            .Check($"{at}.retention", IsRetention(d.Retention), "Use zero or 30d.")
            .Check($"{at}.context_tokens", d.ContextTokens is >= 1 and <= MostTokens, $"Use 1 to {MostTokens}.")
            .OneOf($"{at}.capabilities", d.Capabilities, c => known is null || known.Contains(c), "Use different capabilities that the provider offers.")
            .Check($"{at}.price", d.Price.InputMicroUsdPerMtok is >= 0 and <= HighestPrice && d.Price.OutputMicroUsdPerMtok is >= 0 and <= HighestPrice,
                $"Use 0 to {HighestPrice} micro-USD per million tokens.")
            .Check($"{at}.price.version", d.Price.Version is null, "The server sets the version.");
    }

    private static void CheckAlias(Input input, string at, ModelAlias? a, RoutingDocument document)
    {
        if (a is null)
        {
            input.Check(at, false, "It is null.");
            return;
        }
        input.Check($"{at}.name", IsAliasName(a.Name), "Use 1 to 64 lowercase letters, digits, dots, hyphens, or underscores.")
            .Check($"{at}.strategy", Strategies.Contains(a.Strategy), $"Use {string.Join(", ", Strategies)}.")
            .Check($"{at}.default_max_output_tokens", a.DefaultMaxOutputTokens is >= 1 and <= MostTokens, $"Use 1 to {MostTokens}.")
            .Check($"{at}.deployments", a.Deployments is { Count: >= 1 and <= MostTargets } targets
                    && (a.Strategy != "static" || targets.Count == 1)
                    && targets.All(t => t is { Priority: >= 1 } && document.Deployments.Any(d => d?.Id == t.Id))
                    && Unique(targets, t => t.Id),
                $"Use 1 to {MostTargets} different existing deployments, each with a priority of 1 or more. A static alias takes exactly one.");
    }

    public static bool IsAliasName(string name) => AliasName().IsMatch(name);

    public static bool IsRegion(string region) => Region().IsMatch(region);

    public static bool IsRetention(string retention) => retention is "zero" or "30d";

    private static bool Unique<T>(IEnumerable<T> items, Func<T, string?> name) =>
        items.Select(name).GroupBy(n => n).All(group => group.Count() == 1);

    /// <summary>Compared as text, because Uri quietly repairs addresses that the gateway refuses.</summary>
    private static bool IsHostOnly(string address, string provider) =>
        (HttpsHost().IsMatch(address) || (provider == "fake" && HttpHost().IsMatch(address)))
        && Uri.TryCreate(address, UriKind.Absolute, out _);

    [GeneratedRegex(@"\Ahttps://[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?\z")]
    private static partial Regex HttpsHost();

    [GeneratedRegex(@"\Ahttp://[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?\z")]
    private static partial Regex HttpHost();

    [GeneratedRegex(@"\A[a-z0-9][a-z0-9._-]{0,63}\z")]
    private static partial Regex AliasName();

    [GeneratedRegex(@"\A[a-z0-9][a-z0-9-]{0,31}\z")]
    private static partial Regex Region();

    [GeneratedRegex(@"\A[A-Za-z0-9][A-Za-z0-9._-]{0,127}\z")]
    private static partial Regex CredentialName();
}
