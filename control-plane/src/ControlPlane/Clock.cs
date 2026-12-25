namespace Tollgate.ControlPlane;

/// <summary>PostgreSQL keeps microseconds. Rounding here makes the first answer equal to every later one.</summary>
public static class Clock
{
    public static DateTimeOffset Now => Stored(DateTimeOffset.UtcNow);

    public static DateTimeOffset Stored(DateTimeOffset time)
    {
        var utc = time.ToUniversalTime();
        return utc.AddTicks(-(utc.Ticks % TimeSpan.TicksPerMicrosecond));
    }
}
