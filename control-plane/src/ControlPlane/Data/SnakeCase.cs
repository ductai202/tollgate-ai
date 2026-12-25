using System.Text.Json;
using Microsoft.EntityFrameworkCore.Storage.ValueConversion;

namespace Tollgate.ControlPlane.Data;

/// <summary>The same names in PostgreSQL as in the JSON API.</summary>
public static class SnakeCase
{
    public static string From(string name) => JsonNamingPolicy.SnakeCaseLower.ConvertName(name);
}

public sealed class SnakeCaseEnumConverter<T>() : ValueConverter<T, string>(
    value => SnakeCase.From(value.ToString()),
    text => Enum.GetValues<T>().Single(value => SnakeCase.From(value.ToString()) == text))
    where T : struct, Enum;
