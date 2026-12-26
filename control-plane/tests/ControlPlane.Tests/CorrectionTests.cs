using System.Net;
using System.Text.Json;

namespace Tollgate.ControlPlane.Tests;

/// <summary>What nobody knows is charged with its estimate, until a platform administrator corrects it.</summary>
public sealed class CorrectionTests(PostgresServer server)
{
    private Client Platform => server.Api.As(ControlPlaneApi.Platform);

    private static string Request() => "req_" + Guid.NewGuid().ToString("N");

    private Task Add(World world, string request, long cost, string kind = "settlement", string basis = "estimated", int attempt = 1, int sequence = 0,
        string outcome = "deadline", string recorded = "now()", string month = "202611") =>
        Ledger.AddAsync(server.AdminConnection, world.Tenant, request, cost, kind, basis, attempt, sequence, month, outcome: outcome, recorded: recorded);

    private Task<Reply> Correct(World world, string request, long cost, int attempt = 1, string reason = "Invoice 7") =>
        Platform.PostAsync(world.TenantPath + "/usage/corrections", new { request_id = request, attempt_no = attempt, cost_micro_usd = cost, reason });

    /// <summary>Attempt, kind, number, basis, outcome, input tokens, output tokens, cost, month.</summary>
    private Task<List<string>> Entries(string request) => Sql.ReadAsync(server.AdminConnection, $"""
        SELECT concat_ws(' ', attempt_no, kind, sequence, basis, outcome, input_tokens, output_tokens, cost_micro_usd, month)
        FROM usage_entries WHERE request_id = '{request}' ORDER BY id
        """);

    [Fact]
    public async Task A_correction_sets_the_total_and_leaves_an_audit_event()
    {
        var world = await World.CreateAsync(server.Api);
        var request = Request();
        await Add(world, request, 500, "uncertain_hold");
        await Add(world, request, 70, attempt: 2);
        foreach (var cost in new long[] { 120, 0, 1_000_000_000_000_000 })
        {
            var reply = await Correct(world, request, cost);
            Assert.True(reply.Status == HttpStatusCode.OK, reply.Text);
            Assert.Equal((request, "1", $"{cost}"), (reply["request_id"], reply["attempt_no"], reply["cost_micro_usd"]));
        }
        Assert.Equal(HttpStatusCode.OK, (await Correct(world, request, 71, attempt: 2)).Status); // not only uncertain ones
        Assert.Equal(
        [
            "1 uncertain_hold 0 estimated deadline 10 100 500 202611",
            "2 settlement 0 estimated deadline 10 100 70 202611",
            "1 adjustment 2 reconciled deadline 0 0 -380 202611", // 1 is for a gateway that comes back
            "1 adjustment 3 reconciled deadline 0 0 -120 202611",
            "1 adjustment 4 reconciled deadline 0 0 1000000000000000 202611",
            "2 adjustment 2 reconciled deadline 0 0 1 202611",
        ], await Entries(request));
        var same = await Sql.ReadAsync(server.AdminConnection, $"""
            SELECT DISTINCT concat_ws(' ', tenant_id, project_id, api_key_id, alias, deployment_id, price_version, policy_version)
            FROM usage_entries WHERE request_id = '{request}'
            """);
        Assert.Equal([$"{world.Tenant} p_1 k_1 chat d_1 1 1"], same);

        var events = (await Platform.GetAsync(world.TenantPath + "/audit-events")).Json.GetProperty("items").EnumerateArray()
            .Where(e => e.GetProperty("action").GetString() == "usage.corrected").ToList();
        Assert.Equal(4, events.Count);
        Assert.Equal((request, ControlPlaneApi.Platform), (events[^1].GetProperty("target").GetString(), events[^1].GetProperty("actor_subject").GetString()));
        var changes = events[^1].GetProperty("changes");
        Assert.Equal("1", changes.GetProperty("attempt_no").GetProperty("to").GetRawText());
        Assert.Equal(("500", "120"), (changes.GetProperty("cost_micro_usd").GetProperty("from").GetRawText(), changes.GetProperty("cost_micro_usd").GetProperty("to").GetRawText()));
        Assert.Equal("Invoice 7", changes.GetProperty("reason").GetProperty("to").GetString());
    }

    [Fact]
    public async Task The_same_total_again_writes_nothing()
    {
        var world = await World.CreateAsync(server.Api);
        var request = Request();
        await Add(world, request, 500);
        await Correct(world, request, 300);
        var before = (await Platform.GetAsync(world.TenantPath + "/audit-events")).Text;
        var reply = await Correct(world, request, 300);
        Assert.Equal((HttpStatusCode.OK, "300"), (reply.Status, reply["cost_micro_usd"]));
        Assert.Equal(2, (await Entries(request)).Count);
        Assert.Equal(before, (await Platform.GetAsync(world.TenantPath + "/audit-events")).Text);
    }

    [Fact]
    public async Task An_estimate_can_be_confirmed()
    {
        var world = await World.CreateAsync(server.Api);
        var request = Request();
        await Add(world, request, 500, "uncertain_hold");
        for (var i = 0; i < 2; i++) // the second time there is nothing left to confirm
        {
            Assert.Equal(HttpStatusCode.OK, (await Correct(world, request, 500)).Status);
            Assert.Equal(["1 uncertain_hold 0 estimated deadline 10 100 500 202611", "1 adjustment 2 reconciled deadline 0 0 0 202611"], await Entries(request));
        }
        Assert.Equal(0, (await Platform.GetAsync(world.TenantPath + "/usage/uncertain")).Json.GetProperty("items").GetArrayLength());
        Assert.Single((await Platform.GetAsync(world.TenantPath + "/audit-events")).Json.GetProperty("items").EnumerateArray(),
            e => e.GetProperty("action").GetString() == "usage.corrected");
    }

    [Fact]
    public async Task Of_corrections_at_the_same_time_only_one_counts()
    {
        var world = await World.CreateAsync(server.Api);
        var request = Request();
        await Add(world, request, 500);
        await using (var other = await OpenTransaction.StartAsync(server.AdminConnection, Ledger.Insert($"""
            SELECT tenant_id, project_id, api_key_id, request_id, attempt_no, 'adjustment', 2, 'reconciled', outcome, alias, deployment_id, 1, 1, 0, 0, 0, 0, -100, month, now(), now()
            FROM usage_entries WHERE request_id = '{request}'
            """)))
        {
            var call = Correct(world, request, 300);
            await other.CommitAfterAsync(call); // the total was read before this commit
            var reply = await call;
            Assert.Equal(HttpStatusCode.Conflict, reply.Status);
            Assert.Contains("at the same time", reply.Text, StringComparison.Ordinal);
        }
        Assert.Equal(2, (await Entries(request)).Count);

        var replies = await Task.WhenAll(Enumerable.Range(1, 8).Select(i => Correct(world, request, 1000 + i)));
        Assert.All(replies, r => Assert.True(r.Status is HttpStatusCode.OK or HttpStatusCode.Conflict, r.Text));
        var total = Assert.Single(await Sql.ReadAsync(server.AdminConnection, $"SELECT sum(cost_micro_usd) FROM usage_entries WHERE request_id = '{request}'"));
        Assert.Contains(total, replies.Where(r => r.Status == HttpStatusCode.OK).Select(r => r["cost_micro_usd"]));
        var events = (await Platform.GetAsync(world.TenantPath + "/audit-events")).Json.GetProperty("items").EnumerateArray();
        Assert.Equal(replies.Count(r => r.Status == HttpStatusCode.OK), events.Count(e => e.GetProperty("action").GetString() == "usage.corrected"));
    }

    [Fact]
    public async Task An_attempt_that_is_not_there_is_not_found()
    {
        World world = await World.CreateAsync(server.Api), other = await World.CreateAsync(server.Api);
        string request = Request(), early = Request();
        await Add(other, request, 500);
        await Add(world, early, -5, "adjustment", sequence: 1); // its charge is still on the way
        Assert.Equal(HttpStatusCode.NotFound, (await Correct(world, request, 1)).Status);
        Assert.Equal(HttpStatusCode.NotFound, (await Correct(other, request, 1, attempt: 2)).Status);
        Assert.Equal(HttpStatusCode.NotFound, (await Correct(world, early, 1)).Status);
        Assert.Single(await Entries(request));
        Assert.Single(await Entries(early));
    }

    [Theory]
    [InlineData("gateway_lost", "now() - interval '23 hours 59 minutes'", false, HttpStatusCode.Conflict)]
    [InlineData("gateway_lost", "now() - interval '24 hours 1 minute'", false, HttpStatusCode.OK)]
    [InlineData("gateway_lost", "now()", true, HttpStatusCode.OK)] // it came back already
    [InlineData("deadline", "now()", false, HttpStatusCode.OK)]
    public async Task A_lost_attempt_waits_a_day_for_its_gateway(string outcome, string recorded, bool cameBack, HttpStatusCode expected)
    {
        var world = await World.CreateAsync(server.Api);
        var request = Request();
        await Add(world, request, 500, "uncertain_hold", outcome: outcome, recorded: recorded);
        if (cameBack)
        {
            await Add(world, request, -100, "adjustment", "provider_reported", sequence: 1);
        }
        var before = await Entries(request);
        var reply = await Correct(world, request, 300);
        Assert.True(reply.Status == expected, reply.Text);
        if (expected == HttpStatusCode.Conflict)
        {
            Assert.Contains("24 hours", reply.Text, StringComparison.Ordinal);
            Assert.Equal(before, await Entries(request));
            return;
        }
        Assert.Equal($"1 adjustment 2 reconciled {outcome} 0 0 {(cameBack ? -100 : -200)} 202611", (await Entries(request))[^1]);
    }

    [Theory]
    [InlineData("request_id", """{"request_id":"Req-1","attempt_no":1,"cost_micro_usd":1,"reason":"x"}""")]
    [InlineData("attempt_no", """{"request_id":"req_1","attempt_no":0,"cost_micro_usd":1,"reason":"x"}""")]
    [InlineData("cost_micro_usd", """{"request_id":"req_1","attempt_no":1,"cost_micro_usd":-1,"reason":"x"}""")]
    [InlineData("cost_micro_usd", """{"request_id":"req_1","attempt_no":1,"cost_micro_usd":1000000000000001,"reason":"x"}""")]
    [InlineData("reason", """{"request_id":"req_1","attempt_no":1,"cost_micro_usd":1,"reason":""}""")]
    [InlineData("reason", """{"request_id":"req_1","attempt_no":1,"cost_micro_usd":1,"reason":"  "}""")]
    [InlineData("reason", null)] // too long
    [InlineData(null, """{"request_id":"req_1","attempt_no":1,"cost_micro_usd":1}""")]
    [InlineData(null, """{"request_id":"req_1","attempt_no":1,"cost_micro_usd":1.5,"reason":"x"}""")]
    public async Task Bad_corrections_are_refused(string? field, string? body)
    {
        var world = await World.CreateAsync(server.Api);
        body ??= $$"""{"request_id":"req_1","attempt_no":1,"cost_micro_usd":1,"reason":"{{new string('x', 501)}}"}""";
        var reply = await Platform.PostAsync(world.TenantPath + "/usage/corrections", body);
        Assert.Equal(HttpStatusCode.BadRequest, reply.Status);
        if (field is not null)
        {
            Assert.Equal([field], reply.Json.GetProperty("errors").EnumerateObject().Select(e => e.Name));
        }
    }

    [Fact]
    public async Task Uncertain_attempts_are_listed_newest_first_until_they_are_corrected()
    {
        World world = await World.CreateAsync(server.Api), other = await World.CreateAsync(server.Api);
        var requests = Enumerable.Range(0, 5).Select(_ => Request()).ToList();
        foreach (var request in requests)
        {
            await Add(world, request, 500, "uncertain_hold");
        }
        await Add(world, requests[1], 6, "uncertain_hold", attempt: 2);
        await Add(world, Request(), 7); // certain
        await Add(other, Request(), 8, "uncertain_hold");
        await Add(world, requests[4], -3, "adjustment", "provider_reported", sequence: 1); // its gateway came back
        Assert.Equal(HttpStatusCode.OK, (await Correct(world, requests[2], 1)).Status);

        var path = world.TenantPath + "/usage/uncertain";
        var pages = new List<string>();
        string? cursor = null;
        do
        {
            var page = (await Platform.GetAsync($"{path}?limit=2{(cursor is null ? "" : "&cursor=" + cursor)}")).Json;
            pages.Add(string.Join(' ', page.GetProperty("items").EnumerateArray().Select(i => $"{i.GetProperty("request_id")}:{i.GetProperty("attempt_no")}")));
            cursor = page.GetProperty("next_cursor").GetString();
        }
        while (cursor is not null && pages.Count < 5);
        Assert.Equal([$"{requests[1]}:2 {requests[3]}:1", $"{requests[1]}:1 {requests[0]}:1"], pages);

        var first = (await Platform.GetAsync(path)).Json.GetProperty("items")[1];
        Assert.Equal(JsonSerializer.Serialize(new
        {
            request_id = requests[3],
            attempt_no = 1,
            project_id = "p_1",
            api_key_id = "k_1",
            alias = "chat",
            deployment_id = "d_1",
            outcome = "deadline",
            input_tokens = 10,
            output_tokens = 100,
            cost_micro_usd = 500,
            month = "202611",
            occurred_at = "2026-12-05T10:00:00\u002B00:00",
        }), JsonSerializer.Serialize(first));
        Assert.Empty((await Platform.GetAsync(path + "?cursor=abc")).Json.GetProperty("items").EnumerateArray());
        Assert.Equal(HttpStatusCode.BadRequest, (await Platform.GetAsync(path + "?limit=201")).Status);
    }
}
