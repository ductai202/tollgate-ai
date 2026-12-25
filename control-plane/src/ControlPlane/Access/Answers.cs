using Microsoft.AspNetCore.Http.HttpResults;
using Microsoft.Net.Http.Headers;
using Tollgate.ControlPlane.Data;

namespace Tollgate.ControlPlane.Access;

/// <summary>The error answers, and the version check, that all endpoints share.</summary>
public static class Answers
{
    public static ProblemHttpResult NotFound() =>
        TypedResults.Problem("It does not exist, or you have no access to it.", statusCode: StatusCodes.Status404NotFound);

    public static ProblemHttpResult Forbidden() =>
        TypedResults.Problem("Your role does not allow this.", statusCode: StatusCodes.Status403Forbidden);

    public static ProblemHttpResult Conflict(string detail) =>
        TypedResults.Problem(detail, statusCode: StatusCodes.Status409Conflict);

    public static ProblemHttpResult Changed() =>
        TypedResults.Problem("Someone changed it after you read it. Read it again, then repeat your change.",
            statusCode: StatusCodes.Status412PreconditionFailed);

    /// <summary>
    /// Compares <c>If-Match</c> with the version just read. The version is also a concurrency
    /// token, so a change between this check and the save is caught by the database.
    /// </summary>
    public static ProblemHttpResult? CheckVersion(HttpRequest request, IVersioned row)
    {
        var expected = request.Headers.IfMatch.ToString();
        if (expected.Length == 0)
        {
            return TypedResults.Problem("Send the ETag of the version you read in If-Match.",
                statusCode: StatusCodes.Status428PreconditionRequired);
        }
        return expected == Tag(row) ? null : Changed();
    }

    public static Ok<T> WithVersion<T>(HttpResponse response, IVersioned row, T body)
    {
        response.Headers[HeaderNames.ETag] = Tag(row);
        return TypedResults.Ok(body);
    }

    public static Created<T> CreatedWithVersion<T>(HttpResponse response, IVersioned row, T body)
    {
        response.Headers[HeaderNames.ETag] = Tag(row);
        return TypedResults.Created((string?)null, body);
    }

    public static string Tag(IVersioned row) => $"\"{row.RowVersion}\"";
}
