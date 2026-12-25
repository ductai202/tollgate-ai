using System.Collections.Concurrent;
using System.Net;
using System.Net.Sockets;
using Microsoft.Extensions.Configuration;
using Microsoft.Extensions.Hosting;
using Microsoft.Extensions.Logging;

namespace Tollgate.ControlPlane.Tests;

/// <summary>A background worker alone, as one more control plane would run it.</summary>
public abstract class RunningWorker<T> : IAsyncDisposable, ILogger<T> where T : BackgroundService
{
    private readonly T worker;

    protected RunningWorker(string database, string? redis, Func<IConfiguration, ILogger<T>, T> create)
    {
        worker = create(new ConfigurationBuilder().AddInMemoryCollection(new Dictionary<string, string?>
        {
            ["ConnectionStrings:ControlPlane"] = database,
            ["ConnectionStrings:Redis"] = redis,
        }).Build(), this);
        worker.StartAsync(CancellationToken.None).GetAwaiter().GetResult();
    }

    public ConcurrentQueue<(LogLevel Level, string Text)> Logs { get; } = [];
    public bool Running => !worker.ExecuteTask!.IsCompleted;
    public int Problems => Logs.Count(l => l.Level >= LogLevel.Warning);

    public async ValueTask DisposeAsync()
    {
        await worker.StopAsync(CancellationToken.None);
        worker.Dispose();
        GC.SuppressFinalize(this);
    }

    public IDisposable? BeginScope<TState>(TState state) where TState : notnull => null;
    public bool IsEnabled(LogLevel logLevel) => true;
    public void Log<TState>(LogLevel logLevel, EventId eventId, TState state, Exception? exception, Func<TState, Exception?, string> formatter) =>
        Logs.Enqueue((logLevel, $"{formatter(state, exception)} {exception}"));
}

/// <summary>A network to Redis or PostgreSQL that can be cut.</summary>
public sealed class Cable(string target) : IDisposable
{
    private readonly ConcurrentBag<TcpClient> open = [];
    private TcpListener? listener;
    private int port;

    public string Address => $"127.0.0.1:{port}";

    /// <summary>Takes a free port. Nothing listens on it before <see cref="Connect"/>.</summary>
    public Cable Reserve()
    {
        Connect();
        Cut();
        return this;
    }

    public void Connect()
    {
        listener = new TcpListener(IPAddress.Loopback, port);
        listener.Start();
        port = ((IPEndPoint)listener.LocalEndpoint).Port;
        _ = AcceptAsync(listener);
    }

    public void Cut()
    {
        listener?.Stop();
        while (open.TryTake(out var client))
        {
            client.Dispose();
        }
    }

    private async Task AcceptAsync(TcpListener from)
    {
        try
        {
            while (true)
            {
                TcpClient near = await from.AcceptTcpClientAsync(), far = new();
                open.Add(near);
                open.Add(far);
                await far.ConnectAsync(IPEndPoint.Parse(target));
                _ = CopyAsync(near, far);
                _ = CopyAsync(far, near);
            }
        }
        catch (Exception error) when (error is SocketException or ObjectDisposedException or InvalidOperationException)
        {
            // Cut.
        }
    }

    private static async Task CopyAsync(TcpClient from, TcpClient to)
    {
        try
        {
            await from.GetStream().CopyToAsync(to.GetStream());
        }
        catch (Exception error) when (error is IOException or ObjectDisposedException or InvalidOperationException)
        {
            // Cut.
        }
        from.Dispose();
        to.Dispose();
    }

    public void Dispose() => Cut();
}

public static class Waiting
{
    public static async Task Until(Func<Task<bool>> condition, string what, int seconds = 15)
    {
        for (var end = DateTime.UtcNow.AddSeconds(seconds); !await condition(); await Task.Delay(50))
        {
            Assert.True(DateTime.UtcNow < end, "Not in time: " + what);
        }
    }
}
