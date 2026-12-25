using Microsoft.AspNetCore.Http.HttpResults;

namespace Tollgate.ControlPlane.Access;

/// <summary>Collects every problem with a request, so the caller can fix them in one go.</summary>
public sealed class Input
{
    private readonly Dictionary<string, string[]> errors = [];

    public Input Check(string field, bool valid, string message)
    {
        if (!valid)
        {
            errors.TryAdd(field, [message]);
        }
        return this;
    }

    public Input Text(string field, string? value, int longest = 100) => Check(field,
        value is null || (value.Length >= 1 && value.Length <= longest && value.Trim() == value && !value.Any(char.IsControl)),
        $"Use 1 to {longest} characters, without spaces at the ends.");

    public Input OneOf(string field, IReadOnlyCollection<string?>? values, Func<string, bool> allowed, string message) => Check(field,
        values is null || (values.Count <= 50 && values.All(v => v is not null && allowed(v)) && values.Distinct().Count() == values.Count),
        message);

    public ValidationProblem? Problem => errors.Count == 0 ? null : TypedResults.ValidationProblem(errors);
}
