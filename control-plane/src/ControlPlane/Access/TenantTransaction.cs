using Microsoft.EntityFrameworkCore;
using Npgsql;
using Tollgate.ControlPlane.Data;

namespace Tollgate.ControlPlane.Access;

/// <summary>
/// Runs around every admin endpoint: open a transaction, limit it to the tenant in the URL,
/// check the caller's role, run the endpoint, and commit. The answer is sent only after the
/// commit, so nobody receives a key that was not saved.
/// </summary>
public sealed partial class TenantTransaction(
    ControlPlaneDb db, PlatformAdministrators platform, ILogger<TenantTransaction> log) : IEndpointFilter
{
    public async ValueTask<object?> InvokeAsync(EndpointFilterInvocationContext context, EndpointFilterDelegate next)
    {
        var http = context.HttpContext;
        http.Response.Headers.CacheControl = "no-store";
        try
        {
            await using var transaction = await db.Database.BeginTransactionAsync(http.RequestAborted);
            if (await RefuseAsync(http) is { } refusal)
            {
                return refusal;
            }
            var result = await next(context);
            if (result is IStatusCodeHttpResult { StatusCode: < 400 })
            {
                if (db.PolicyChanged)
                {
                    await db.AdvancePolicyAsync(http.RequestAborted);
                }
                // Not cancelled when the client leaves: a commit in flight should finish.
                await transaction.CommitAsync(CancellationToken.None);
                db.Committed?.Invoke();
            }
            return result;
        }
        catch (Exception error) when (error is DbUpdateConcurrencyException ||
            Find<PostgresException>(error) is { SqlState: PostgresErrorCodes.DeadlockDetected })
        {
            return Answers.Changed();
        }
        catch (Exception error) when (Find<PostgresException>(error) is { SqlState: PostgresErrorCodes.UniqueViolation })
        {
            return Answers.Conflict("It already exists. An expired key keeps its name: Revoke it to use the name again.");
        }
        catch (Exception error) when (IsUnavailable(error))
        {
            LogUnavailable(log, error);
            return TypedResults.Problem("The database is not available. A change may or may not have been saved.",
                statusCode: StatusCodes.Status503ServiceUnavailable);
        }
    }

    private async Task<IResult?> RefuseAsync(HttpContext http)
    {
        // Closed by default: an endpoint without a rule is a mistake, and nobody may call it.
        var rule = http.GetEndpoint()?.Metadata.GetMetadata<AccessRule>();
        var caller = Caller.From(http.User);
        if (rule is null || caller is null)
        {
            return Answers.Forbidden();
        }
        if (http.Request.RouteValues.Values.Any(value => !Ids.IsValid(value as string)))
        {
            return Answers.NotFound();
        }

        var isPlatform = platform.Contains(caller);
        if (http.Request.RouteValues.GetValueOrDefault("tenant") is not string tenant)
        {
            if (!isPlatform || rule.Lowest is not null)
            {
                return Answers.Forbidden();
            }
            await db.UsePlatformAsync(http.RequestAborted);
            return null;
        }

        await db.UseTenantAsync(tenant, http.RequestAborted);
        if (isPlatform)
        {
            return await db.Tenants.AnyAsync(t => t.Id == tenant, http.RequestAborted) ? null : Answers.NotFound();
        }
        // A change holds the caller's membership until it commits, so a removed administrator cannot finish one.
        var memberships = HttpMethods.IsGet(http.Request.Method)
            ? db.Memberships
            : db.Memberships.FromSql($"SELECT * FROM memberships WHERE tenant_id = {tenant} AND issuer = {caller.Issuer} AND subject = {caller.Subject} FOR SHARE");
        var membership = await memberships.AsNoTracking()
            .SingleOrDefaultAsync(m => m.Issuer == caller.Issuer && m.Subject == caller.Subject, http.RequestAborted);
        if (membership is null)
        {
            return Answers.NotFound(); // the same answer as for a tenant that does not exist
        }
        return rule.Lowest is { } lowest && membership.Role >= lowest ? null : Answers.Forbidden();
    }

    /// <summary>A slow host name lookup gives a TimeoutException without an NpgsqlException.</summary>
    public static bool IsUnavailable(Exception error) => Find<NpgsqlException>(error) is { } database
        ? database is not PostgresException || database.IsTransient
        : Find<TimeoutException>(error) is not null;

    private static T? Find<T>(Exception? error) where T : Exception
    {
        while (error is not null and not T)
        {
            error = error.InnerException;
        }
        return (T?)error;
    }

    [LoggerMessage(Level = LogLevel.Error, Message = "The database is not available")]
    private static partial void LogUnavailable(ILogger logger, Exception error);
}
