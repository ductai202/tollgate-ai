using StackExchange.Redis;

namespace Tollgate.ControlPlane.Revocation;

public static class RedisSettings
{
    public const string Name = "Redis";

    /// <summary>Returns null if the text is not valid. The reason stays out, because it can quote a part with the password.</summary>
    public static ConfigurationOptions? TryParse(string text)
    {
        ConfigurationOptions options;
        try
        {
            options = ConfigurationOptions.Parse(text);
        }
        catch (Exception error) when (error is ArgumentException or FormatException)
        {
            return null;
        }
        if (options.EndPoints.Count == 0)
        {
            return null;
        }
        options.AbortOnConnectFail = false; // start without Redis, and connect when it is there
        options.ReconnectRetryPolicy = new LinearRetry(1000);
        // A command that waits for a connection could be sent after newer ones. The workers repeat it instead.
        options.BacklogPolicy = BacklogPolicy.FailFast;
        // The library asks the server about itself when it connects. The workers do not need the answers,
        // so their Redis user needs no rights for administration.
        options.CommandMap = CommandMap.Create(["CLIENT", "CONFIG", "INFO", "CLUSTER", "SUBSCRIBE"], available: false);
        options.TieBreaker = "";
        options.ConfigurationChannel = "";
        options.SetClientLibrary = false;
        return options;
    }
}
