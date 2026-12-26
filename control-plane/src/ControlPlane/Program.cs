using System.Text.Json;
using System.Text.Json.Serialization;
using Microsoft.AspNetCore.Authentication.JwtBearer;
using Microsoft.AspNetCore.Authorization;
using Microsoft.EntityFrameworkCore;
using Microsoft.IdentityModel.Tokens;
using Tollgate.ControlPlane;
using Tollgate.ControlPlane.Access;
using Tollgate.ControlPlane.Audit;
using Tollgate.ControlPlane.Data;
using Tollgate.ControlPlane.Keys;
using Tollgate.ControlPlane.Limits;
using Tollgate.ControlPlane.Members;
using Tollgate.ControlPlane.Projects;
using Tollgate.ControlPlane.Revocation;
using Tollgate.ControlPlane.Routing;
using Tollgate.ControlPlane.Snapshots;
using Tollgate.ControlPlane.Tenants;
using Tollgate.ControlPlane.Usage;

var builder = WebApplication.CreateBuilder(args);

if (args is ["migrate"])
{
    await Migrator.RunAsync(builder.Configuration.GetConnectionString("Owner")
        ?? throw new InvalidOperationException("ConnectionStrings:Owner is missing."), CancellationToken.None);
    return;
}

StartupChecks.Verify(builder.Configuration, builder.Environment.IsDevelopment());
builder.WebHost.ConfigureKestrel(kestrel => kestrel.Limits.MaxRequestBodySize = 64 * 1024);

// Issuer, audience, and keys come from Authentication:Schemes:Bearer. The checks are fixed here,
// because the framework turns a check off when its setting is missing.
builder.Services.AddAuthentication().AddJwtBearer(bearer =>
{
    bearer.MapInboundClaims = false;
    var rules = bearer.TokenValidationParameters;
    rules.ValidateIssuer = rules.ValidateAudience = rules.ValidateLifetime = rules.ValidateIssuerSigningKey = true;
    rules.RequireSignedTokens = rules.RequireExpirationTime = true;
    rules.ClockSkew = TimeSpan.FromSeconds(30);
    rules.ValidAlgorithms = builder.Configuration.GetSection("Authentication:Schemes:Bearer:SigningKeys").Exists()
        ? [SecurityAlgorithms.HmacSha256]
        : [SecurityAlgorithms.RsaSha256, SecurityAlgorithms.RsaSsaPssSha256, SecurityAlgorithms.EcdsaSha256];
    bearer.Events = new JwtBearerEvents
    {
        OnTokenValidated = context =>
        {
            if (Caller.From(context.Principal!) is null)
            {
                context.Fail("The token has no subject.");
            }
            return Task.CompletedTask;
        },
    };
});
builder.Services.AddAuthorizationBuilder()
    .SetFallbackPolicy(new AuthorizationPolicyBuilder(JwtBearerDefaults.AuthenticationScheme).RequireAuthenticatedUser().Build());

builder.Services.AddDbContext<ControlPlaneDb>(db => db.UseTollgate(builder.Configuration.GetConnectionString("ControlPlane")));
builder.AddTelemetry();
builder.Services.AddSingleton<PlatformAdministrators>();
builder.Services.AddSingleton<GatewayTokens>();
builder.Services.AddScoped<AuditLog>();
builder.Services.AddScoped<TenantTransaction>();
builder.Services.AddHttpContextAccessor();
builder.Services.AddHostedService<RevocationRelay>();
builder.Services.AddHostedService<UsageRecorder>();
builder.Services.AddProblemDetails();
builder.Services.AddOpenApi(PublishedContract.Configure);
builder.Services.Configure<RouteHandlerOptions>(routes => routes.ThrowOnBadRequest = false);
builder.Services.ConfigureHttpJsonOptions(json =>
{
    json.SerializerOptions.PropertyNamingPolicy = JsonNamingPolicy.SnakeCaseLower;
    json.SerializerOptions.UnmappedMemberHandling = JsonUnmappedMemberHandling.Disallow;
    json.SerializerOptions.RespectNullableAnnotations = true;
    json.SerializerOptions.RespectRequiredConstructorParameters = true;
    json.SerializerOptions.NumberHandling = JsonNumberHandling.Strict;
    json.SerializerOptions.Converters.Add(new JsonStringEnumConverter(JsonNamingPolicy.SnakeCaseLower, allowIntegerValues: false));
});

var app = builder.Build();

app.UseExceptionHandler();
app.UseStatusCodePages();
app.UseAuthentication();
app.UseAuthorization();

app.MapGet("/livez", () => TypedResults.Ok()).AllowAnonymous().ExcludeFromDescription();
app.MapGet("/readyz", ReadyAsync).AllowAnonymous().ExcludeFromDescription();
if (app.Environment.IsDevelopment())
{
    app.MapOpenApi().AllowAnonymous();
}

app.MapSnapshot();
var admin = app.MapGroup("/admin/v1").AddEndpointFilter((context, next) =>
    context.HttpContext.RequestServices.GetRequiredService<TenantTransaction>().InvokeAsync(context, next));
admin.MapTenants();
admin.MapMembers();
admin.MapProjects();
admin.MapKeys();
admin.MapLimits();
admin.MapRouting();
admin.MapAudit();
admin.MapUsage();
admin.MapCorrections();

app.Run();

// Ready means that the database answers, and that row-level security applies to this role.
static async Task<IResult> ReadyAsync(ControlPlaneDb db, CancellationToken cancel)
{
    try
    {
        var bypass = await db.Database.SqlQuery<bool>(
            $"SELECT rolsuper OR rolbypassrls AS \"Value\" FROM pg_roles WHERE rolname = current_user").SingleAsync(cancel);
        return bypass ? TypedResults.StatusCode(503) : TypedResults.Ok();
    }
    catch (Exception error) when (TenantTransaction.IsUnavailable(error))
    {
        return TypedResults.StatusCode(503);
    }
}

public partial class Program;
