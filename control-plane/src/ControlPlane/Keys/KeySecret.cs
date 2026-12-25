using System.Security.Cryptography;
using System.Text;

namespace Tollgate.ControlPlane.Keys;

/// <summary>
/// The format the gateway reads: <c>tgw_&lt;key id&gt;_&lt;secret&gt;</c>. The gateway splits at the last
/// underscore, so the secret has none. A fast hash is enough because the secret is 256 random bits.
/// </summary>
public static class KeySecret
{
    public static string New() => Convert.ToHexStringLower(RandomNumberGenerator.GetBytes(32));

    /// <summary>Hashes the 64 characters, not the 32 bytes behind them. The gateway does the same.</summary>
    public static string Hash(string secret) => Convert.ToHexStringLower(SHA256.HashData(Encoding.UTF8.GetBytes(secret)));

    public static string Token(string keyId, string secret) => $"tgw_{keyId}_{secret}";
}
