using System.Security.Claims;

namespace Tollgate.ControlPlane.Access;

/// <summary>Who sent the request. A subject is unique only together with its issuer.</summary>
public sealed record Caller(string Issuer, string Subject)
{
    public static Caller? From(ClaimsPrincipal user) =>
        user.FindFirstValue("iss") is { Length: > 0 } issuer && user.FindFirstValue("sub") is { Length: > 0 } subject
            ? new Caller(issuer, subject)
            : null;
}

/// <summary>Platform administrators come from the configuration, so a tenant can never create one.</summary>
public sealed class PlatformAdministrators(IConfiguration configuration)
{
    private readonly HashSet<Caller> callers =
        configuration.GetSection("PlatformAdministrators").GetChildren()
            .Select(entry => new Caller(entry["Issuer"]!, entry["Subject"]!)).ToHashSet();

    public bool Contains(Caller caller) => callers.Contains(caller);
}
