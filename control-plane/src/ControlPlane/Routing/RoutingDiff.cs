using System.Text.Json;

namespace Tollgate.ControlPlane.Routing;

/// <summary>One deployment or alias that differs. <c>from</c> is null if it is new, <c>to</c> if it is gone.</summary>
public sealed record RoutingChange(string Kind, string Id, JsonElement? From, JsonElement? To);

public static class RoutingDiff
{
    public static List<RoutingChange> Between(RoutingDocument from, RoutingDocument to) =>
    [
        .. Compare("deployment", from.Deployments.Select(WithoutPriceVersion), to.Deployments.Select(WithoutPriceVersion), d => d.Id),
        .. Compare("alias", from.Aliases, to.Aliases, a => a.Name),
    ];

    public static Deployment WithoutPriceVersion(Deployment d) => d with { Price = d.Price with { Version = null } };

    /// <summary>Keeps the version of a price that did not change, and gives the others the new one.</summary>
    public static RoutingDocument WithPriceVersions(RoutingDocument next, RoutingDocument current, long version)
    {
        var known = current.Deployments.ToDictionary(d => d.Id, d => d.Price);
        return next with
        {
            Deployments = [.. next.Deployments.Select(d => d with
            {
                Price = known.TryGetValue(d.Id, out var price) && price with { Version = null } == d.Price with { Version = null }
                    ? price
                    : d.Price with { Version = version },
            })],
        };
    }

    private static IEnumerable<RoutingChange> Compare<T>(string kind, IEnumerable<T> from, IEnumerable<T> to, Func<T, string> id)
    {
        var before = from.ToDictionary(id, Json);
        var after = to.ToDictionary(id, Json);
        foreach (var name in before.Keys.Union(after.Keys).Order(StringComparer.Ordinal))
        {
            JsonElement? old = before.TryGetValue(name, out var a) ? a : null, now = after.TryGetValue(name, out var b) ? b : null;
            if (old is null || now is null || !JsonElement.DeepEquals(old.Value, now.Value))
            {
                yield return new RoutingChange(kind, name, old, now);
            }
        }
    }

    private static JsonElement Json<T>(T item) => JsonSerializer.SerializeToElement(item, RoutingDocument.Json);
}
