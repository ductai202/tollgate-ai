using System.Net;
using System.Text.Json;
using System.Text.Json.Nodes;
using Microsoft.AspNetCore.Authentication.JwtBearer;
using Microsoft.AspNetCore.Hosting;
using Microsoft.AspNetCore.Mvc.Testing;
using Microsoft.Extensions.Configuration;
using Microsoft.Extensions.DependencyInjection;
using Microsoft.Extensions.Options;
using Tollgate.ControlPlane.Access;

namespace Tollgate.ControlPlane.Tests;

public sealed class StartupTests(PostgresServer server)
{
    private static string TokenFile(string content)
    {
        var file = Path.GetTempFileName();
        File.WriteAllText(file, content);
        return file;
    }

    private static readonly Dictionary<string, string?> Production = new()
    {
        ["ConnectionStrings:ControlPlane"] = "Host=db",
        ["ConnectionStrings:Redis"] = "redis:6380,ssl=true,password=canary-secret",
        ["Authentication:Schemes:Bearer:Authority"] = "https://idp.example",
        ["Authentication:Schemes:Bearer:ValidAudiences:0"] = "tollgate-admin",
        ["Gateway:TokenFile"] = TokenFile(new string('t', 32)),
    };

    private static void Check(string? key, string? value, bool development = false)
    {
        var settings = new Dictionary<string, string?>(Production);
        if (key is not null)
        {
            settings[key] = value;
        }
        StartupChecks.Verify(new ConfigurationBuilder().AddInMemoryCollection(settings).Build(), development);
    }

    [Fact]
    public void A_safe_production_configuration_is_accepted() => Check(null, null);

    [Theory]
    [InlineData("Authentication:Schemes:Bearer:SigningKeys:0:Value", "c2VjcmV0")]
    [InlineData("Authentication:Schemes:Bearer:Authority", null)]
    [InlineData("Authentication:Schemes:Bearer:Authority", "http://idp.example")]
    [InlineData("Authentication:Schemes:Bearer:RequireHttpsMetadata", "false")]
    [InlineData("Authentication:Schemes:Bearer:ValidAudiences:0", null)]
    [InlineData("ConnectionStrings:ControlPlane", null)]
    [InlineData("Authentication:Schemes:Bearer:MetadataAddress", "https://other.example")]
    [InlineData("Authentication:Schemes:Bearer:ValidIssuer", "https://other.example")]
    [InlineData("Authentication:Schemes:Bearer:ValidIssuers:0", "https://other.example")]
    [InlineData("PlatformAdministrators:0:Subject", "someone")]
    [InlineData("ConnectionStrings:Redis", null)]
    [InlineData("ConnectionStrings:Redis", "")]
    [InlineData("ConnectionStrings:Redis", "redis:6380")]
    [InlineData("ConnectionStrings:Redis", "redis:6380,ssl=false")]
    [InlineData("ConnectionStrings:Redis", "ssl=true")]
    [InlineData("Gateway:TokenFile", null)]
    [InlineData("Gateway:TokenFile", "does-not-exist")]
    public void An_unsafe_production_configuration_is_refused(string key, string? value) =>
        Assert.Throws<InvalidOperationException>(() => Check(key, value));

    [Fact]
    public void Development_needs_no_redis_but_a_wrong_setting_is_refused_without_showing_it()
    {
        Check("ConnectionStrings:Redis", null, development: true);
        Check("ConnectionStrings:Redis", "localhost:6379", development: true);
        var error = Assert.Throws<InvalidOperationException>(() => Check("ConnectionStrings:Redis", "redis:6380,password=a,canary=b", development: true));
        Assert.DoesNotContain("canary", error.ToString(), StringComparison.Ordinal);
    }

    [Fact]
    public void A_file_without_a_long_token_is_refused_in_production() =>
        Assert.Throws<InvalidOperationException>(() => Check("Gateway:TokenFile", TokenFile("too-short\n")));

    [Fact]
    public void The_application_runs_these_checks()
    {
        // The test configuration has a local signing key, which only Development allows.
        using var api = new ControlPlaneApi(server.AppConnection, "Production");
        Assert.ThrowsAny<Exception>(() => api.CreateClient());
    }

    [Fact]
    public void Production_accepts_only_asymmetric_signatures_and_checks_everything()
    {
        using var api = new WebApplicationFactory<Program>().WithWebHostBuilder(host =>
        {
            host.UseEnvironment("Production");
            foreach (var (key, value) in Production)
            {
                host.UseSetting(key, value);
            }
        });
        var rules = api.Services.GetRequiredService<IOptionsMonitor<JwtBearerOptions>>().Get("Bearer").TokenValidationParameters;
        Assert.Equal(["RS256", "PS256", "ES256"], rules.ValidAlgorithms);
        Assert.True(rules.ValidateIssuer && rules.ValidateAudience && rules.ValidateLifetime && rules.ValidateIssuerSigningKey
            && rules.RequireSignedTokens && rules.RequireExpirationTime);
        Assert.Empty(rules.ValidIssuers ?? []);
    }

    [Fact]
    public async Task Health_endpoints_need_no_token()
    {
        using var http = server.Api.CreateClient();
        Assert.Equal(HttpStatusCode.OK, (await http.GetAsync("/livez")).StatusCode);
        Assert.Equal(HttpStatusCode.OK, (await http.GetAsync("/readyz")).StatusCode);
    }

    [Fact]
    public async Task Without_a_database_the_api_answers_503()
    {
        await using var api = new ControlPlaneApi("Host=127.0.0.1;Port=1;Username=x;Password=x;Database=x;Timeout=2");
        using var http = api.CreateClient();
        Assert.Equal(HttpStatusCode.OK, (await http.GetAsync("/livez")).StatusCode);
        Assert.Equal(HttpStatusCode.ServiceUnavailable, (await http.GetAsync("/readyz")).StatusCode);
        var reply = await api.As(ControlPlaneApi.Platform).GetAsync("/tenants");
        Assert.Equal(HttpStatusCode.ServiceUnavailable, reply.Status);
        Assert.DoesNotContain("127.0.0.1", reply.Text, StringComparison.Ordinal);
    }

    [Fact]
    public void A_slow_name_lookup_counts_as_unavailable()
    {
        // Npgsql gives a bare TimeoutException here, and EF Core wraps it.
        Assert.True(TenantTransaction.IsUnavailable(new InvalidOperationException("x", new TimeoutException())));
        Assert.False(TenantTransaction.IsUnavailable(new InvalidOperationException("x")));
    }

    [Fact]
    public async Task A_role_that_bypasses_row_level_security_is_never_ready()
    {
        await using var api = new ControlPlaneApi(server.AdminConnection);
        using var http = api.CreateClient();
        Assert.Equal(HttpStatusCode.ServiceUnavailable, (await http.GetAsync("/readyz")).StatusCode);
    }

    [Fact]
    public async Task The_published_contract_matches_the_api()
    {
        using var http = server.Api.CreateClient();
        var actual = JsonNode.Parse(await http.GetStringAsync("/openapi/v1.json"))!.AsObject();
        actual.Remove("servers");
        var file = Repository.PathTo("contracts/openapi/admin.v1.json");
        if (Environment.GetEnvironmentVariable("UPDATE_CONTRACT") == "1")
        {
            await File.WriteAllTextAsync(file, actual.ToJsonString(new JsonSerializerOptions { WriteIndented = true, NewLine = "\n" }) + "\n");
        }
        Assert.True(JsonNode.DeepEquals(JsonNode.Parse(await File.ReadAllTextAsync(file)), actual),
            "The API changed. Review the change, then run the tests with UPDATE_CONTRACT=1.");
    }

    [Fact]
    public async Task The_contract_tells_a_client_all_it_needs()
    {
        using var http = server.Api.CreateClient();
        var paths = JsonNode.Parse(await http.GetStringAsync("/openapi/v1.json"))!["paths"]!.AsObject();
        foreach (var (path, item) in paths)
        {
            foreach (var (method, operation) in item!.AsObject().Where(o => o.Key is "get" or "post" or "put" or "patch" or "delete"))
            {
                var name = $"{method} {path}";
                var responses = operation!["responses"]!.AsObject();
                Assert.True(responses.ContainsKey("401") && responses.ContainsKey("503"), name);
                Assert.True(operation["security"]?.AsArray().Count == 1, name);
                var ifMatch = operation["parameters"]?.AsArray().Any(p => (string?)p!["name"] == "If-Match" && (bool?)p["required"] == true) ?? false;
                var edits = method is "put" or "patch";
                Assert.True(ifMatch == (edits || path.EndsWith("/publish", StringComparison.Ordinal)), name);
                Assert.True(!edits || responses["200"]!["headers"]?["ETag"] is not null, name);
            }
        }
    }

    [Fact]
    public async Task Answers_are_never_cached()
    {
        using var http = server.Api.CreateClient();
        http.DefaultRequestHeaders.Authorization = new("Bearer", ControlPlaneApi.Token(ControlPlaneApi.Platform));
        var response = await http.GetAsync("/admin/v1/tenants");
        Assert.True(response.Headers.CacheControl!.NoStore);
    }
}
