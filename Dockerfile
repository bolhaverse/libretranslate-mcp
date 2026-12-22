# --- build -------------------------------------------------------------------
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.* VERSION ./
RUN go mod download
COPY *.go CHANGELOG.md ./
COPY internal ./internal
ARG BUILD=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.build=${BUILD}" -o /libretranslate-mcp .

# --- runtime -----------------------------------------------------------------
# distroless static: no shell, ca-certs and a nonroot user.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /libretranslate-mcp /libretranslate-mcp
USER 65532:65532
EXPOSE 8080
# -healthcheck follows LIBRETRANSLATE_MCP_LISTEN, so changing the port keeps the check right.
HEALTHCHECK --interval=30s --timeout=3s --retries=3 CMD ["/libretranslate-mcp", "-healthcheck"]
ENTRYPOINT ["/libretranslate-mcp"]
