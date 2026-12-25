using Tollgate.ControlPlane.Data;

namespace Tollgate.ControlPlane.Access;

/// <summary>The lowest role that may call an endpoint. Platform administrators may call all of them.</summary>
public sealed record AccessRule(TenantRole? Lowest);

public static class AccessRules
{
    public static RouteHandlerBuilder RequirePlatform(this RouteHandlerBuilder endpoint) =>
        endpoint.WithMetadata(new AccessRule(null)).Refuses(StatusCodes.Status403Forbidden);

    public static RouteHandlerBuilder RequireRole(this RouteHandlerBuilder endpoint, TenantRole lowest) =>
        endpoint.WithMetadata(new AccessRule(lowest)).Refuses(StatusCodes.Status403Forbidden);

    /// <summary>Adds error answers to the published contract.</summary>
    public static RouteHandlerBuilder Refuses(this RouteHandlerBuilder endpoint, params int[] statusCodes)
    {
        foreach (var status in statusCodes)
        {
            endpoint.ProducesProblem(status);
        }
        return endpoint;
    }
}
