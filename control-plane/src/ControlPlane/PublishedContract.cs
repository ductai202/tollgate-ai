using Microsoft.AspNetCore.OpenApi;
using Microsoft.OpenApi;

namespace Tollgate.ControlPlane;

/// <summary>Adds what the framework cannot see in the endpoints: the token, the ETag, and the shared errors.</summary>
public static class PublishedContract
{
    private const string Bearer = "bearer";

    public static void Configure(OpenApiOptions options)
    {
        options.AddDocumentTransformer((document, _, _) =>
        {
            document.Info = new OpenApiInfo { Title = "Tollgate Admin API", Version = "v1" };
            document.Components ??= new OpenApiComponents();
            document.Components.SecuritySchemes = new Dictionary<string, IOpenApiSecurityScheme>
            {
                [Bearer] = new OpenApiSecurityScheme
                {
                    Type = SecuritySchemeType.Http,
                    Scheme = "bearer",
                    BearerFormat = "JWT",
                    Description = "An access token of the configured OIDC issuer.",
                },
            };
            return Task.CompletedTask;
        });
        options.AddOperationTransformer((operation, context, _) =>
        {
            operation.Security = [new() { [new OpenApiSecuritySchemeReference(Bearer, context.Document)] = [] }];
            var responses = operation.Responses ??= [];
            responses.TryAdd("401", new OpenApiResponse { Description = "The token is missing or not valid." });
            responses.TryAdd("503", new OpenApiResponse { Description = "The database is not available. A change may or may not have been saved." });
            if (!responses.ContainsKey("428"))
            {
                return Task.CompletedTask;
            }

            // Every endpoint that answers 428 changes one row, and needs the version that the caller read.
            operation.Parameters ??= [];
            operation.Parameters.Add(new OpenApiParameter
            {
                Name = "If-Match",
                In = ParameterLocation.Header,
                Required = true,
                Description = "The ETag of the version you read.",
                Schema = new OpenApiSchema { Type = JsonSchemaType.String },
            });
            if (responses.TryGetValue("200", out var ok) && ok is OpenApiResponse changed)
            {
                changed.Headers = new Dictionary<string, IOpenApiHeader>
                {
                    ["ETag"] = new OpenApiHeader { Description = "The new version.", Schema = new OpenApiSchema { Type = JsonSchemaType.String } },
                };
            }
            return Task.CompletedTask;
        });
    }
}
