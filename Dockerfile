FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/...

FROM gcr.io/distroless/static-debian12:nonroot AS demo-backend
COPY --from=build /out/demo-backend /demo-backend
ENTRYPOINT ["/demo-backend"]

FROM gcr.io/distroless/static-debian12:nonroot AS demo-ai
COPY --from=build /out/demo-ai /demo-ai
ENTRYPOINT ["/demo-ai"]

FROM gcr.io/distroless/static-debian12:nonroot AS gateway
COPY --from=build /out/gateway /gateway
COPY configs /configs
EXPOSE 8080
HEALTHCHECK --interval=10s --timeout=3s CMD ["/gateway", "-healthcheck"]
ENTRYPOINT ["/gateway"]
