using System.Security.Cryptography;

namespace Tollgate.ControlPlane;

public static class Ids
{
    /// <summary>
    /// A prefix, the time in microseconds, and 72 random bits. Sorting by ID is sorting by time,
    /// and the characters fit the ID pattern of the snapshot contract.
    /// </summary>
    public static string New(string prefix)
    {
        var microseconds = (DateTimeOffset.UtcNow - DateTimeOffset.UnixEpoch).Ticks / TimeSpan.TicksPerMicrosecond;
        return $"{prefix}_{microseconds:x14}{Convert.ToHexStringLower(RandomNumberGenerator.GetBytes(9))}";
    }

    public static bool IsValid(string? id) =>
        id is { Length: >= 1 and <= 64 } && id.All(c => c is >= 'a' and <= 'z' or >= '0' and <= '9' or '_');
}
