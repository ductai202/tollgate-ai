using Microsoft.EntityFrameworkCore;

namespace Tollgate.ControlPlane.Access;

/// <summary>One page of a list. <c>next_cursor</c> is null on the last page.</summary>
public sealed record Page<T>(IReadOnlyList<T> Items, string? NextCursor);

/// <summary>The query string of every list.</summary>
public sealed record PageRequest(int? Limit, string? Cursor)
{
    public const int Default = 50, Most = 200;

    /// <summary>The caller has already sorted the rows by ID and skipped to the cursor.</summary>
    public async Task<IResult> ReadAsync<TRow, T>(IQueryable<TRow> rows, Func<TRow, string> id, Func<TRow, T> show, CancellationToken cancel)
    {
        var size = Limit ?? Default;
        var input = new Input()
            .Check("limit", size is >= 1 and <= Most, $"Use 1 to {Most}.")
            .Check("cursor", Cursor is null || Ids.IsValid(Cursor), "Use next_cursor of the page before.");
        if (input.Problem is { } problem)
        {
            return problem;
        }
        var found = await rows.Take(size + 1).ToListAsync(cancel);
        var page = found.Take(size).ToList();
        return TypedResults.Ok(new Page<T>(page.ConvertAll(row => show(row)), found.Count > size ? id(page[^1]) : null));
    }
}
