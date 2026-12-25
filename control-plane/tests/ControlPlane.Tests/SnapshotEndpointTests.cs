using System.Net;
using System.Text.Json.Nodes;
using Microsoft.AspNetCore.Hosting;
using Microsoft.AspNetCore.Mvc.Testing;

namespace Tollgate.ControlPlane.Tests;

/// <summary>What a gateway sees of the control plane.</summary>
public sealed class SnapshotEndpointTests : IDisposable
{
    private const string Path = "/internal/v1/snapshot";
    private static readonly string First = new('a', 40), Second = new('b', 40);
    private readonly PostgresServer server;
    private readonly string file = System.IO.Path.GetTempFileName();
    private readonly WebApplicationFactory<Program> api;

    public SnapshotEndpointTests(PostgresServer server)
    {
        this.server = server;
        File.WriteAllText(file, First + "\n");
        api = WithTokens(server.Api, file);
    }

    public void Dispose()
    {
        api.Dispose();
        File.Delete(file);
    }

    private static WebApplicationFactory<Program> WithTokens(WebApplicationFactory<Program> api, string? file) =>
        api.WithWebHostBuilder(host => host.UseSetting("Gateway:TokenFile", file));

    private static async Task<HttpResponseMessage> Ask(WebApplicationFactory<Program> api, string? token, string? etag = null)
    {
        using var http = api.CreateClient();
        using var request = new HttpRequestMessage(HttpMethod.Get, Path);
        if (token is not null)
        {
            request.Headers.TryAddWithoutValidation("Authorization", "Bearer " + token);
        }
        if (etag is not null)
        {
            request.Headers.TryAddWithoutValidation("If-None-Match", etag);
        }
        return await http.SendAsync(request);
    }

    [Fact]
    public async Task Only_a_gateway_gets_the_snapshot()
    {
        foreach (var wrong in new[] { null, "", "short", First + "x", First.ToUpperInvariant(), Second, ControlPlaneApi.Token(ControlPlaneApi.Platform) })
        {
            using var refused = await Ask(api, wrong);
            Assert.Equal(HttpStatusCode.Unauthorized, refused.StatusCode);
            Assert.DoesNotContain("secret_sha256", await refused.Content.ReadAsStringAsync(), StringComparison.Ordinal);
        }
        using var answer = await Ask(api, First);
        Assert.Equal(HttpStatusCode.OK, answer.StatusCode);
        Assert.Equal("application/json", answer.Content.Headers.ContentType!.MediaType);
        Assert.True(answer.Headers.CacheControl!.NoStore);
    }

    [Fact]
    public async Task Without_its_token_file_the_control_plane_refuses_every_gateway()
    {
        File.Delete(file);
        using var answer = await Ask(api, First);
        Assert.Equal(HttpStatusCode.Unauthorized, answer.StatusCode);
    }

    [Fact]
    public async Task A_gateway_token_opens_no_admin_endpoint()
    {
        using var http = api.CreateClient();
        http.DefaultRequestHeaders.Authorization = new("Bearer", First);
        Assert.Equal(HttpStatusCode.Unauthorized, (await http.GetAsync("/admin/v1/tenants")).StatusCode);
    }

    [Fact]
    public async Task Without_usable_tokens_nobody_gets_in()
    {
        using var none = WithTokens(server.Api, null);
        Assert.Equal(HttpStatusCode.Unauthorized, (await Ask(none, First)).StatusCode);
        await File.WriteAllTextAsync(file, "\n\nshort\n");
        Assert.Equal(HttpStatusCode.Unauthorized, (await Ask(api, "short")).StatusCode);
        Assert.Equal(HttpStatusCode.Unauthorized, (await Ask(api, "")).StatusCode);
    }

    [Fact]
    public async Task A_token_is_replaced_without_a_restart()
    {
        await File.WriteAllTextAsync(file, $"{First}\r\n{Second}\r\n");
        Assert.Equal(HttpStatusCode.OK, (await Ask(api, First)).StatusCode);
        Assert.Equal(HttpStatusCode.OK, (await Ask(api, Second)).StatusCode);
        await File.WriteAllTextAsync(file, Second);
        Assert.Equal(HttpStatusCode.Unauthorized, (await Ask(api, First)).StatusCode);
        Assert.Equal(HttpStatusCode.OK, (await Ask(api, Second)).StatusCode);
    }

    [Fact]
    public async Task An_unchanged_policy_is_not_sent_again()
    {
        // A database of its own, because other tests change the policy.
        var (app, _) = await server.NewDatabaseAsync("distribution");
        await using var quiet = new ControlPlaneApi(app);
        using var gateway = WithTokens(quiet, file);
        using var first = await Ask(gateway, First);
        var etag = first.Headers.ETag!.ToString();
        using var same = await Ask(gateway, First, etag);
        Assert.Equal(HttpStatusCode.NotModified, same.StatusCode);
        Assert.Equal(etag, same.Headers.ETag!.ToString());

        var world = await World.CreateAsync(quiet);
        using var changed = await Ask(gateway, First, etag);
        Assert.Equal(HttpStatusCode.OK, changed.StatusCode);
        Assert.NotEqual(etag, changed.Headers.ETag!.ToString());
        var snapshot = JsonNode.Parse(await changed.Content.ReadAsStringAsync())!;
        Assert.Equal(world.Key, (string?)snapshot["keys"]![0]!["id"]);

        await quiet.As(world.Admin).PostAsync(world.KeyPath + "/revoke");
        using var revoked = await Ask(gateway, First, changed.Headers.ETag!.ToString());
        Assert.Empty(JsonNode.Parse(await revoked.Content.ReadAsStringAsync())!["keys"]!.AsArray());
    }

    [Fact]
    public async Task Without_a_database_it_says_unavailable()
    {
        await using var broken = new ControlPlaneApi("Host=127.0.0.1;Port=1;Username=x;Password=x;Timeout=2");
        using var gateway = WithTokens(broken, file);
        Assert.Equal(HttpStatusCode.ServiceUnavailable, (await Ask(gateway, First)).StatusCode);
        Assert.Equal(HttpStatusCode.Unauthorized, (await Ask(gateway, Second)).StatusCode);
    }
}
