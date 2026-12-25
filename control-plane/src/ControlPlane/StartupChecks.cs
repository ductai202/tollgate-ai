using Tollgate.ControlPlane.Revocation;
using Tollgate.ControlPlane.Snapshots;

namespace Tollgate.ControlPlane;

/// <summary>Refuses to start with a configuration that is not safe, for example one that accepts tokens it should not.</summary>
public static class StartupChecks
{
    public static void Verify(IConfiguration configuration, bool development)
    {
        var bearer = configuration.GetSection("Authentication:Schemes:Bearer");
        Require(!string.IsNullOrEmpty(configuration.GetConnectionString("ControlPlane")),
            "ConnectionStrings:ControlPlane is missing.");
        Require(bearer.GetSection("ValidAudiences").GetChildren().Any(a => !string.IsNullOrEmpty(a.Value)),
            "Authentication:Schemes:Bearer:ValidAudiences is missing.");
        Require(configuration.GetSection("PlatformAdministrators").GetChildren()
            .All(a => !string.IsNullOrEmpty(a["Issuer"]) && !string.IsNullOrEmpty(a["Subject"])),
            "Each entry of PlatformAdministrators needs an Issuer and a Subject.");
        var redis = configuration.GetConnectionString(RedisSettings.Name) is { Length: > 0 } text
            ? RedisSettings.TryParse(text) ?? throw new InvalidOperationException("ConnectionStrings:Redis is not valid.")
            : null;
        if (development)
        {
            return;
        }
        Require(configuration[GatewayTokens.Setting] is { Length: > 0 } file && File.Exists(file) && GatewayTokens.Usable(File.ReadLines(file)).Any(),
            "Gateway:TokenFile must name a file with at least one token of 32 characters or more.");
        Require(redis is { Ssl: true }, "ConnectionStrings:Redis is required outside Development, and must have ssl=true.");
        Require(!bearer.GetSection("SigningKeys").Exists(), "Local signing keys are allowed only in Development.");
        Require(Uri.TryCreate(bearer["Authority"], UriKind.Absolute, out var authority) && authority.Scheme == Uri.UriSchemeHttps,
            "Authentication:Schemes:Bearer:Authority must be an https address.");
        Require(!bearer.GetSection("MetadataAddress").Exists() && !bearer.GetSection("ValidIssuer").Exists() && !bearer.GetSection("ValidIssuers").Exists(),
            "Outside Development, the issuer comes from the Authority only.");
        Require(bearer.GetValue("RequireHttpsMetadata", true), "RequireHttpsMetadata can be turned off only in Development.");
    }

    private static void Require(bool condition, string message)
    {
        if (!condition)
        {
            throw new InvalidOperationException(message);
        }
    }
}
