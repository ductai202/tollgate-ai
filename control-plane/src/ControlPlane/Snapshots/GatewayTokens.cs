using System.Security.Cryptography;
using System.Text;

namespace Tollgate.ControlPlane.Snapshots;

/// <summary>
/// The secrets that gateways present, one per line in a file. The file is read for each call. To replace
/// a secret without a gap, add the new one, give it to all gateways, then remove the old one.
/// </summary>
public sealed partial class GatewayTokens(IConfiguration configuration, ILogger<GatewayTokens> log)
{
    public const string Setting = "Gateway:TokenFile";
    private const int Shortest = 32;

    public async Task<bool> AcceptsAsync(string? authorization, CancellationToken cancel)
    {
        const string scheme = "Bearer ";
        if (configuration[Setting] is not { Length: > 0 } file || authorization is null
            || !authorization.StartsWith(scheme, StringComparison.OrdinalIgnoreCase))
        {
            return false;
        }
        string[] lines;
        try
        {
            lines = await File.ReadAllLinesAsync(file, cancel);
        }
        catch (Exception error) when (error is IOException or UnauthorizedAccessException)
        {
            LogUnreadable(log, error.GetType().Name);
            return false;
        }
        var presented = Hash(authorization[scheme.Length..]);
        var known = false;
        foreach (var token in Usable(lines))
        {
            known |= CryptographicOperations.FixedTimeEquals(presented, Hash(token));
        }
        return known;
    }

    /// <summary>A short or empty line is never a token, so an empty file accepts nobody.</summary>
    public static IEnumerable<string> Usable(IEnumerable<string> lines) => lines.Select(l => l.Trim()).Where(l => l.Length >= Shortest);

    [LoggerMessage(Level = LogLevel.Error, Message = "The file with the gateway tokens cannot be read, so no gateway gets policy: {Problem}")]
    private static partial void LogUnreadable(ILogger logger, string problem);

    private static byte[] Hash(string token) => SHA256.HashData(Encoding.UTF8.GetBytes(token));
}
