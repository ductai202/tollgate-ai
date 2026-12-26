// The smallest useful proxy in ASP.NET Core, for the comparison with the one in Go next
// to it. Both read the request, check a token, change the name of the model, and pass the
// answer on. It is no product: it has no limits and no timeouts.
using System.Net.Http.Headers;
using System.Text.Json;

var builder = WebApplication.CreateSlimBuilder(args);
builder.Logging.ClearProviders();
var app = builder.Build();
var upstream = Environment.GetEnvironmentVariable("UPSTREAM") + "/v1/chat/completions";
var token = "Bearer " + Environment.GetEnvironmentVariable("PROXY_TOKEN");
var client = new HttpClient(new SocketsHttpHandler { UseCookies = false, UseProxy = false }) { Timeout = Timeout.InfiniteTimeSpan };
var model = JsonDocument.Parse("\"fake-1\"").RootElement;
var json = new MediaTypeHeaderValue("application/json");

app.MapPost("/v1/chat/completions", async (HttpContext http) =>
{
    var left = http.RequestAborted;
    if (http.Request.Headers.Authorization != token)
    {
        http.Response.StatusCode = StatusCodes.Status401Unauthorized;
        return;
    }
    Dictionary<string, JsonElement>? body;
    try
    {
        body = await JsonSerializer.DeserializeAsync<Dictionary<string, JsonElement>>(http.Request.Body, cancellationToken: left);
    }
    catch (JsonException)
    {
        body = null;
    }
    if (body is null)
    {
        http.Response.StatusCode = StatusCodes.Status400BadRequest;
        return;
    }
    body["model"] = model;
    using var request = new HttpRequestMessage(HttpMethod.Post, upstream) { Content = new ByteArrayContent(JsonSerializer.SerializeToUtf8Bytes(body)) };
    request.Content.Headers.ContentType = json;
    HttpResponseMessage answer;
    try
    {
        answer = await client.SendAsync(request, HttpCompletionOption.ResponseHeadersRead, left);
    }
    catch (HttpRequestException)
    {
        http.Response.StatusCode = StatusCodes.Status502BadGateway;
        return;
    }
    using (answer)
    {
        http.Response.StatusCode = (int)answer.StatusCode;
        http.Response.ContentType = answer.Content.Headers.ContentType?.ToString();
        await using var source = await answer.Content.ReadAsStreamAsync(left);
        var buffer = new byte[16 << 10];
        for (int n; (n = await source.ReadAsync(buffer, left)) > 0;)
        {
            await http.Response.Body.WriteAsync(buffer.AsMemory(0, n), left);
            await http.Response.Body.FlushAsync(left);
        }
    }
});
app.Run("http://0.0.0.0:8080");
