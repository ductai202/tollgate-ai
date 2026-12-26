FROM golang:1.27.5 AS build
WORKDIR /src
COPY go.mod main.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/proxy .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/proxy /proxy
ENTRYPOINT ["/proxy"]
