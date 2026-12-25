using System.Collections.Concurrent;
using System.Net;
using System.Net.Http.Headers;
using System.Net.Http.Json;
using System.Security.Cryptography;
using System.Text.Json;
using Microsoft.AspNetCore.Hosting;
using Microsoft.AspNetCore.Mvc.Testing;
using Microsoft.Extensions.DependencyInjection;
using Microsoft.Extensions.Logging;
using Microsoft.IdentityModel.JsonWebTokens;
using Microsoft.IdentityModel.Tokens;

namespace Tollgate.ControlPlane.Tests;

/// <summary>The real application in memory, with locally signed tokens and captured logs.</summary>
public sealed class ControlPlaneApi(string connection, string environment = "Development", bool captureLogs = false, string redis = "") : WebApplicationFactory<Program>
{
    public const string Issuer = "https://idp.test/realm";
    public const string Audience = "tollgate-admin";
    public const string Platform = "platform-admin";
    public static readonly byte[] SigningKey = RandomNumberGenerator.GetBytes(64);

    public ConcurrentQueue<string> Logs { get; } = [];

    protected override void ConfigureWebHost(IWebHostBuilder builder)
    {
        builder.UseEnvironment(environment);
        const string scheme = "Authentication:Schemes:Bearer:";
        builder.UseSetting("ConnectionStrings:ControlPlane", connection);
        builder.UseSetting("ConnectionStrings:Redis", redis);
        builder.UseSetting(scheme + "ValidIssuer", Issuer);
        builder.UseSetting(scheme + "ValidAudiences:0", Audience);
        builder.UseSetting(scheme + "SigningKeys:0:Issuer", Issuer);
        builder.UseSetting(scheme + "SigningKeys:0:Value", Convert.ToBase64String(SigningKey));
        builder.UseSetting("PlatformAdministrators:0:Issuer", Issuer);
        builder.UseSetting("PlatformAdministrators:0:Subject", Platform);
        builder.ConfigureLogging(logging =>
        {
            logging.ClearProviders();
            if (captureLogs)
            {
                logging.SetMinimumLevel(LogLevel.Trace).AddProvider(new LogCapture(Logs));
                foreach (var category in new[] { "Default", "Microsoft.AspNetCore", "Microsoft.EntityFrameworkCore" })
                {
                    logging.AddFilter<LogCapture>(category == "Default" ? null : category, LogLevel.Trace);
                }
            }
        });
    }

    public Client As(string subject) => WithToken(Token(subject));

    public Client WithToken(string? token)
    {
        var http = CreateClient();
        if (token is not null)
        {
            http.DefaultRequestHeaders.Authorization = new AuthenticationHeaderValue("Bearer", token);
        }
        return new Client(http);
    }

    public static string Token(string subject, string issuer = Issuer, string audience = Audience,
        SigningCredentials? credentials = null, DateTime? expires = null, bool noExpiry = false) =>
        new JsonWebTokenHandler { SetDefaultTimesOnTokenCreation = false }.CreateToken(new SecurityTokenDescriptor
        {
            Issuer = issuer,
            Audience = audience,
            Claims = new Dictionary<string, object> { ["sub"] = subject },
            Expires = noExpiry ? null : expires ?? DateTime.UtcNow.AddMinutes(10),
            SigningCredentials = credentials ?? new SigningCredentials(new SymmetricSecurityKey(SigningKey), SecurityAlgorithms.HmacSha256),
        });

    private sealed class LogCapture(ConcurrentQueue<string> lines) : ILoggerProvider, ILogger
    {
        public ILogger CreateLogger(string categoryName) => this;
        public IDisposable? BeginScope<TState>(TState state) where TState : notnull => null;
        public bool IsEnabled(LogLevel logLevel) => true;
        public void Log<TState>(LogLevel logLevel, EventId eventId, TState state, Exception? exception,
            Func<TState, Exception?, string> formatter) => lines.Enqueue($"{formatter(state, exception)} {exception}");
        public void Dispose() { }
    }
}

public sealed record Reply(HttpStatusCode Status, JsonElement Json, string? ETag, string Text)
{
    public string this[string property] => Json.GetProperty(property).ToString();
}

public sealed class Client(HttpClient http)
{
    public async Task<Reply> SendAsync(string method, string path, object? body = null, string? ifMatch = null)
    {
        using var request = new HttpRequestMessage(new HttpMethod(method), "/admin/v1" + path);
        if (body is not null)
        {
            request.Content = body is string raw
                ? new StringContent(raw, new MediaTypeHeaderValue("application/json"))
                : JsonContent.Create(body);
        }
        if (ifMatch is not null)
        {
            request.Headers.TryAddWithoutValidation("If-Match", ifMatch);
        }
        using var response = await http.SendAsync(request);
        var text = await response.Content.ReadAsStringAsync();
        var json = text.Length > 0 && text[0] == '{' ? JsonDocument.Parse(text).RootElement : default;
        return new Reply(response.StatusCode, json, response.Headers.ETag?.ToString(), text);
    }

    public Task<Reply> GetAsync(string path) => SendAsync("GET", path);
    public Task<Reply> PostAsync(string path, object? body = null) => SendAsync("POST", path, body);
    public Task<Reply> PatchAsync(string path, object body, string? ifMatch) => SendAsync("PATCH", path, body, ifMatch);
}

/// <summary>One tenant with a project, a key, an administrator, and a viewer.</summary>
public sealed record World(string Tenant, string Project, string Key, string KeyToken, string Member, string Admin, string Viewer)
{
    public string TenantPath => $"/tenants/{Tenant}";
    public string ProjectPath => $"{TenantPath}/projects/{Project}";
    public string KeyPath => $"{ProjectPath}/keys/{Key}";

    public static string Unique(string prefix) => $"{prefix}-{Guid.NewGuid():N}";

    public static async Task<World> CreateAsync(ControlPlaneApi api)
    {
        var platform = api.As(ControlPlaneApi.Platform);
        string admin = Unique("admin"), viewer = Unique("viewer");
        var tenant = await Created(platform.PostAsync("/tenants", new
        {
            name = Unique("Tenant"),
            allowed_regions = new[] { "eu" },
            allowed_retention = new[] { "zero" },
        }));
        var path = $"/tenants/{tenant["id"]}";
        await Created(platform.PostAsync(path + "/members", new { issuer = ControlPlaneApi.Issuer, subject = admin, role = "tenant_admin" }));
        var member = await Created(platform.PostAsync(path + "/members", new { issuer = ControlPlaneApi.Issuer, subject = viewer, role = "tenant_viewer" }));
        var project = await Created(platform.PostAsync(path + "/projects", new { name = "Search" }));
        var key = await Created(platform.PostAsync($"{path}/projects/{project["id"]}/keys", new { name = "backend" }));
        return new World(tenant["id"], project["id"], key["id"], key["token"], member["id"], admin, viewer);
    }

    private static async Task<Reply> Created(Task<Reply> call)
    {
        var reply = await call;
        Assert.True(reply.Status == HttpStatusCode.Created, $"{reply.Status}: {reply.Text}");
        return reply;
    }
}
