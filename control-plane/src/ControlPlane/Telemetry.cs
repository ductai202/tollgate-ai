using System.Diagnostics;
using System.Diagnostics.Metrics;
using OpenTelemetry.Exporter;
using OpenTelemetry.Metrics;
using OpenTelemetry.Resources;
using OpenTelemetry.Trace;
using Tollgate.ControlPlane.Data;

namespace Tollgate.ControlPlane;

/// <summary>
/// What the control plane tells about itself (ADR-0016). No label of a metric holds an ID of a tenant, project, or key.
/// Gauges only give back what a worker has seen, so reading them costs no query.
/// </summary>
public sealed class Telemetry : IDisposable
{
    public const string Name = "Tollgate.ControlPlane";

    /// <summary>Older than this, a value is not given out: an old number would look like a current one.</summary>
    private static readonly TimeSpan Fresh = TimeSpan.FromMinutes(1);

    private readonly Counter<long> recorded, refused, repaired, lost, corrections;
    private Seen? usage, revocations;

    private sealed record Seen(long Count, TimeSpan Age, long At);

    public Meter Meter { get; } = new(Name);
    public ActivitySource Source { get; } = new(Name);

    public Telemetry()
    {
        recorded = Meter.CreateCounter<long>("tollgate.usage.recorded", "{event}", "Entries added to the ledger");
        refused = Meter.CreateCounter<long>("tollgate.usage.refused", "{event}", "Usage events moved to usage_rejects");
        repaired = Meter.CreateCounter<long>("tollgate.budget.repaired", "{counter}", "Budget counters that did not match the ledger");
        lost = Meter.CreateCounter<long>("tollgate.budget.lost", "{loss}", "Times that Redis had lost all budget counters");
        corrections = Meter.CreateCounter<long>("tollgate.corrections", "{correction}", "Corrections by hand that changed the ledger");
        Meter.CreateObservableGauge("tollgate.usage.waiting", () => Count(usage), "{event}", "Usage events that wait in Redis");
        Meter.CreateObservableGauge("tollgate.usage.waiting.age", () => Age(usage), "s", "Age of the oldest waiting usage event");
        Meter.CreateObservableGauge("tollgate.revocations.waiting", () => Count(revocations), "{revocation}", "Revocations not yet in Redis");
        Meter.CreateObservableGauge("tollgate.revocations.waiting.age", () => Age(revocations), "s", "Age of the oldest waiting revocation");
    }

    /// <param name="oldest">How old the oldest one is now. Zero if none waits.</param>
    public void SawUsage(long count, TimeSpan oldest)
    {
        Volatile.Write(ref usage, new(count, oldest, Stopwatch.GetTimestamp()));
        // A counter appears with its first value. Without a zero, the first increase would be invisible to an alert.
        recorded.Add(0);
        refused.Add(0);
        repaired.Add(0);
        lost.Add(0);
        corrections.Add(0);
    }

    public void SawRevocations(long count, TimeSpan oldest) => Volatile.Write(ref revocations, new(count, oldest, Stopwatch.GetTimestamp()));

    public void Recorded(long count) => recorded.Add(count);
    public void Refused(long count) => refused.Add(count);
    public void Repaired(long count) => repaired.Add(count);
    public void Lost() => lost.Add(1);
    public void Corrected() => corrections.Add(1);

    /// <summary>
    /// The span of an entry in the ledger, in the trace of its attempt. It follows the sampling decision of the
    /// gateway, unless <c>OTEL_TRACES_SAMPLER</c> says otherwise.
    /// </summary>
    public void Entry(ActivityContext attempt, DateTimeOffset start, UsageEntry entry)
    {
        if (!attempt.TraceFlags.HasFlag(ActivityTraceFlags.Recorded))
        {
            return;
        }
        using var span = Source.StartActivity("ledger.record", ActivityKind.Consumer, attempt,
            [new("tollgate.request_id", entry.RequestId), new("tollgate.attempt", entry.AttemptNo), new("tollgate.usage.kind", entry.Kind)],
            startTime: start);
    }

    public void Dispose()
    {
        Meter.Dispose();
        Source.Dispose();
    }

    private static IEnumerable<Measurement<long>> Count(Seen? seen) => Current(seen) is { } s ? [new(s.Count)] : [];

    private static IEnumerable<Measurement<double>> Age(Seen? seen) => Current(seen) is { } s
        ? [new(s.Count == 0 ? 0 : Math.Max(0, (s.Age + Stopwatch.GetElapsedTime(s.At)).TotalSeconds))]
        : [];

    private static Seen? Current(Seen? seen) => seen is not null && Stopwatch.GetElapsedTime(seen.At) < Fresh ? seen : null;
}

/// <summary>
/// Sends metrics and traces with OTLP, only where an endpoint is set, with the standard variables of OpenTelemetry.
/// Sending happens in the background, so a collector that is away stops nothing.
/// </summary>
public static class TelemetrySetup
{
    /// <summary>
    /// Keeps one request in ten. The caller's own decision does not count, because anybody could then have every request
    /// recorded. An entry of the ledger is started only if the gateway keeps its trace, so it is always kept.
    /// </summary>
    private sealed class Sampling : Sampler
    {
        private readonly TraceIdRatioBasedSampler requests = new(0.1);

        public override SamplingResult ShouldSample(in SamplingParameters span) =>
            span.Kind == ActivityKind.Consumer ? new(SamplingDecision.RecordAndSample) : requests.ShouldSample(span);
    }

    private const string Prefix = "OTEL_EXPORTER_OTLP_";

    public static void AddTelemetry(this WebApplicationBuilder builder)
    {
        builder.Services.AddSingleton<Telemetry>();
        var settings = builder.Configuration;
        bool IsSet(string name) => !string.IsNullOrEmpty(settings[name]);
        var metrics = IsSet(Prefix + "ENDPOINT") || IsSet(Prefix + "METRICS_ENDPOINT");
        var traces = IsSet(Prefix + "ENDPOINT") || IsSet(Prefix + "TRACES_ENDPOINT");
        if (!metrics && !traces)
        {
            return;
        }
        // As a setting and not in code, because the exporter then still adds the path of each signal to the endpoint.
        settings[Prefix + "PROTOCOL"] ??= "http/protobuf";
        // The exporter of one signal does not read the variables of that signal, so they are applied here.
        void UseOwnEndpoint(OtlpExporterOptions exporter, string signal)
        {
            if (Uri.TryCreate(settings[Prefix + signal + "_ENDPOINT"], UriKind.Absolute, out var endpoint))
            {
                exporter.Endpoint = endpoint; // used as given
            }
        }
        var telemetry = builder.Services.AddOpenTelemetry().ConfigureResource(r => r.AddService("tollgate-control-plane"));
        if (metrics)
        {
            // Npgsql has activities too, but they hold the messages of errors, so only its metrics are on.
            telemetry.WithMetrics(m => m.AddMeter(Telemetry.Name, "Microsoft.AspNetCore.Hosting", "Npgsql", "System.Runtime")
                .AddOtlpExporter((exporter, reader) =>
                {
                    UseOwnEndpoint(exporter, "METRICS");
                    reader.PeriodicExportingMetricReaderOptions.ExportIntervalMilliseconds ??= 15_000;
                }));
        }
        if (traces)
        {
            telemetry.WithTracing(t =>
            {
                // The library adds route and status to the span of a request. It hides the values of a query, but not other text of the client.
                t.AddSource(Telemetry.Name).AddAspNetCoreInstrumentation(o => o.EnrichWithHttpRequest = (span, _) =>
                {
                    span.TraceStateString = null;
                    span.SetTag("user_agent.original", null);
                }).AddOtlpExporter(exporter => UseOwnEndpoint(exporter, "TRACES"));
                // A sampler set in code would win over the variable.
                if (!IsSet("OTEL_TRACES_SAMPLER"))
                {
                    t.SetSampler(new Sampling());
                }
            });
        }
    }
}
