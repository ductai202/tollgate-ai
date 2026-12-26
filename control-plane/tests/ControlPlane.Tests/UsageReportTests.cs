using System.Globalization;
using System.Net;
using System.Text.Json;

namespace Tollgate.ControlPlane.Tests;

/// <summary>What a tenant spent in one month.</summary>
public sealed class UsageReportTests(PostgresServer server)
{
    private Task Add(World world, string request, long cost, string kind = "settlement", string basis = "provider_reported", int attempt = 1, int sequence = 0,
        string month = "202612", string at = "2026-12-05T10:00:00Z", string project = "p_1", string key = "k_1", string alias = "chat", string deployment = "d_1",
        long input = 10, long output = 100) =>
        Ledger.AddAsync(server.AdminConnection, world.Tenant, $"{world.Tenant}_{request}", cost, kind, basis, attempt, sequence, month, at, project, key, alias,
            deployment, input, output);

    /// <summary>Requests, attempts, tokens in, tokens out, cost, estimated cost, uncertain cost.</summary>
    private static string Numbers(JsonElement sum) => string.Join(' ', new[]
    {
        "requests", "attempts", "input_tokens", "output_tokens", "cost_micro_usd", "estimated_cost_micro_usd", "uncertain_cost_micro_usd",
    }.Select(n => sum.GetProperty(n).GetRawText()));

    private static string[] Groups(Reply reply) =>
        [.. reply.Json.GetProperty("groups").EnumerateArray().Select(g => $"{g.GetProperty("key").GetString()}: {Numbers(g)}")];

    private async Task<Reply> Report(World world, string query)
    {
        var reply = await server.Api.As(world.Viewer).GetAsync($"{world.TenantPath}/usage{query}");
        Assert.True(reply.Status == HttpStatusCode.OK, reply.Text);
        return reply;
    }

    [Fact]
    public async Task A_month_is_summed_as_a_whole_and_by_group()
    {
        World world = await World.CreateAsync(server.Api), other = await World.CreateAsync(server.Api);
        await Add(world, "r1", 1000);
        await Add(world, "r1", 50, "uncertain_hold", "estimated", attempt: 2, deployment: "d_2");
        await Add(world, "r2", 300, basis: "estimated", at: "2026-12-05T23:59:59Z", project: "p_2", key: "k_2", alias: "large", deployment: "d_2");
        // Reserved in December, and ended in January.
        await Add(world, "r3", 7, at: "2027-01-01T00:00:01Z", key: "k_3");
        // Corrections: the uncertain attempt was cheaper, and the first one was dearer.
        await Add(world, "r1", -40, "adjustment", "reconciled", attempt: 2, sequence: 1, at: "2026-12-09T00:00:00Z", deployment: "d_2", input: -10, output: -100);
        await Add(world, "r1", 5, "adjustment", "reconciled", sequence: 1, at: "2026-12-09T00:00:00Z", input: 0, output: 1);
        await Add(world, "r4", 9_000_000_000_000_000, month: "202611", at: "2026-11-30T00:00:00Z");
        await Add(other, "r1", 77);

        const string total = "3 4 30 301 1322 350 50";
        var plain = await Report(world, "?month=202612");
        Assert.Equal("202612", plain["month"]);
        Assert.Equal(JsonValueKind.Null, plain.Json.GetProperty("monthly_budget_micro_usd").ValueKind);
        Assert.Equal(total, Numbers(plain.Json.GetProperty("total")));
        Assert.Empty(Groups(plain));

        foreach (var (by, groups) in new Dictionary<string, string[]>
        {
            ["day"] = ["2026-12-05: 2 3 30 300 1350 350 50", "2026-12-09: 0 0 -10 -99 -35 0 0", "2027-01-01: 1 1 10 100 7 0 0"],
            ["project"] = ["p_1: 2 3 20 201 1022 50 50", "p_2: 1 1 10 100 300 300 0"],
            ["api_key"] = ["k_1: 1 2 10 101 1015 50 50", "k_2: 1 1 10 100 300 300 0", "k_3: 1 1 10 100 7 0 0"],
            ["alias"] = ["chat: 2 3 20 201 1022 50 50", "large: 1 1 10 100 300 300 0"],
            ["deployment"] = ["d_1: 2 2 20 201 1012 0 0", "d_2: 2 2 10 100 310 350 50"],
        })
        {
            var reply = await Report(world, "?month=202612&group_by=" + by);
            Assert.Equal(groups, Groups(reply));
            Assert.Equal(total, Numbers(reply.Json.GetProperty("total")));
        }
        Assert.Equal(["2026-11-30: 1 1 10 100 9000000000000000 0 0"], Groups(await Report(world, "?month=202611&group_by=day")));
    }

    [Fact]
    public async Task Without_a_month_it_is_the_current_one_in_utc_with_the_budget_of_now()
    {
        var world = await World.CreateAsync(server.Api);
        await server.Api.As(ControlPlaneApi.Platform).SendAsync("PUT", world.TenantPath + "/limits", new { monthly_budget_micro_usd = 5000 }, "\"0\"");
        await server.Api.As(world.Admin).SendAsync("PUT", world.ProjectPath + "/limits", new { monthly_budget_micro_usd = 4000 }, "\"0\"");
        string Month() => DateTime.UtcNow.ToString("yyyyMM", CultureInfo.InvariantCulture);
        var before = Month();
        var reply = await Report(world, "?group_by=project");
        Assert.Contains(reply["month"], new[] { before, Month() });
        Assert.Equal("5000", reply["monthly_budget_micro_usd"]);
        Assert.Equal("0 0 0 0 0 0 0", Numbers(reply.Json.GetProperty("total")));
        Assert.Empty(Groups(reply));
    }

    [Fact]
    public async Task At_most_1000_groups_are_shown_and_the_total_has_all()
    {
        var world = await World.CreateAsync(server.Api);
        await Sql.RunAsync(server.AdminConnection, Ledger.Insert($"""
            SELECT '{world.Tenant}', 'p', 'k_' || i, '{world.Tenant}_' || i, 1, 'settlement', 0, 'estimated', 'completed', 'a', 'd', 1, 1, 0, 0, 0, 0, i, '202612', now(), now()
            FROM generate_series(1, 1001) i
            """));
        var reply = await Report(world, "?month=202612&group_by=api_key");
        var groups = Groups(reply);
        Assert.Equal(1000, groups.Length);
        Assert.StartsWith("k_1001:", groups[0], StringComparison.Ordinal);
        Assert.StartsWith("k_2:", groups[^1], StringComparison.Ordinal);
        Assert.Equal("1001 1001 0 0 501501 501501 0", Numbers(reply.Json.GetProperty("total")));
    }

    [Theory]
    [InlineData("month", "?month=")]
    [InlineData("month", "?month=2026-12")]
    [InlineData("month", "?month=202613")]
    [InlineData("month", "?month=202600")]
    [InlineData("month", "?month=202612&month=202611")]
    [InlineData("group_by", "?group_by=")]
    [InlineData("group_by", "?group_by=tenant")]
    [InlineData("group_by", "?group_by=Day")]
    [InlineData("group_by", "?group_by=project_id;")]
    public async Task Bad_questions_are_refused_with_the_name_of_the_field(string field, string query)
    {
        var world = await World.CreateAsync(server.Api);
        var reply = await server.Api.As(world.Viewer).GetAsync($"{world.TenantPath}/usage{query}");
        Assert.Equal(HttpStatusCode.BadRequest, reply.Status);
        Assert.Equal([field], reply.Json.GetProperty("errors").EnumerateObject().Select(e => e.Name));
    }
}

/// <summary>Adds rows to the ledger by hand.</summary>
public static class Ledger
{
    public static string Insert(string rows) => $"""
        INSERT INTO usage_entries (tenant_id, project_id, api_key_id, request_id, attempt_no, kind, sequence, basis, outcome, alias, deployment_id, price_version,
            policy_version, estimated_input_tokens, estimated_output_tokens, input_tokens, output_tokens, cost_micro_usd, month, occurred_at, recorded_at) {rows}
        """;

    public static Task AddAsync(string connection, string tenant, string request, long cost, string kind = "settlement", string basis = "provider_reported",
        int attempt = 1, int sequence = 0, string month = "202612", string at = "2026-12-05T10:00:00Z", string project = "p_1", string key = "k_1",
        string alias = "chat", string deployment = "d_1", long input = 10, long output = 100, string outcome = "completed", string recorded = "now()") =>
        Sql.RunAsync(connection, Insert($"""
            VALUES ('{tenant}', '{project}', '{key}', '{request}', {attempt}, '{kind}', {sequence}, '{basis}', '{outcome}', '{alias}', '{deployment}', 1, 1,
                {input}, {output}, {input}, {output}, {cost}, '{month}', '{at}', {recorded})
            """));
}
