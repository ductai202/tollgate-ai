# Build context: this folder.
FROM --platform=$BUILDPLATFORM mcr.microsoft.com/dotnet/sdk:10.0.405 AS build
WORKDIR /src
COPY global.json Directory.Build.props ./
COPY src/ControlPlane/ControlPlane.csproj src/ControlPlane/packages.lock.json src/ControlPlane/
RUN dotnet restore src/ControlPlane --locked-mode
COPY src src
RUN dotnet publish src/ControlPlane --no-restore -c Release -o /out -p:UseAppHost=false

# No shell and no package manager. It runs as a user without rights.
FROM mcr.microsoft.com/dotnet/aspnet:10.0-noble-chiseled
WORKDIR /app
COPY --from=build /out .
EXPOSE 8080
ENTRYPOINT ["dotnet", "ControlPlane.dll"]
