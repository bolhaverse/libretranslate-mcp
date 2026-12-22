# AGENTS.md — libretranslate-mcp

A public MCP server (go-sdk, stateless streamable HTTP) with the official LibreTranslate MCP's
three tools, backed by a LibreTranslate instance, with limits in front. No pages, no UI: started
from open/base/go-app-template with the page parts removed (templates, assets, i18n, VISUAL.md).

## Commands

```sh
gofmt -l .                  # must print nothing
go vet ./...
go test -p 1 ./...          # what CI runs; no network: a fake LibreTranslate (fakeLT)
go install golang.org/x/vuln/cmd/govulncheck@v1.9.0 && "$(go env GOPATH)/bin/govulncheck" ./...
docker build --build-arg BUILD=local -t libretranslate-mcp:local .
```

## Map

| File | What it holds |
|---|---|
| `main.go` | config from env (`LIBRETRANSLATE_MCP_*`, validated), `-healthcheck`, HTTP server timeouts, shutdown |
| `ops.go`, `ops_test.go` | `/metrics`, `/livez`, `/readyz` (goweb decisions 0018, 0020): `/metrics` only on the LIBRETRANSLATE_MCP_METRICS_LISTEN listener, never on the app's port |
| `server.go` | the MCP server and its tools, `checkText`, `toolErr`, `logCall`, routes (`/mcp` with the body cap), headers, panic recovery |
| `libretranslate.go` | `ltClient`: the only code that calls LibreTranslate; semaphore, wait, timeout, bounded reads, generic errors |
| `version.go`, `internal/relnotes/` | `X.Y.Z-BUILD` (also `serverInfo.version`), `/release-notes.json` from `CHANGELOG.md` |
| `server_test.go` | everything below |
| `docs/decisions/` | 0002: why our own server and not the official package behind a bridge |

## Rules a change must keep

1. **Same tools as the official package**: names `translate`/`detect`/`languages`, arguments
   `text`, `source`, `target`, all read-only (`TestToolsMirrorTheOfficialServer`).
2. **Limits before LibreTranslate**: characters per call, empty/incomplete calls refused
   (`TestLimitsAreCheckedFirst`), body capped at the HTTP layer (`TestBodyIsCapped`), slots with a
   wait then "busy" (`TestBusyWhenSlotsAreTaken`), a timeout on every call. The call's wait plus
   timeout stays below the server's `WriteTimeout`.
3. **No text anywhere but the answer**: never in logs (`TestLogsNeverHoldTheText`), never
   LibreTranslate's error body back to the client (`TestUpstreamErrorsAreGeneric`). The SDK gets
   no logger on purpose.
4. **Stateless**: no session, `GET /mcp` is 405; DNS rebinding protection stays on
   (`TestAnswersTheGatewayHost`).
5. **Headers and health**: security headers on every response (`TestSecurityHeadersEverywhere`),
   healthcheck follows `LIBRETRANSLATE_MCP_LISTEN` (`TestHealthURL`), bad settings refused
   (`TestConfig`), panics contained (`TestPanicIsContained`).
6. **Container**: static binary, distroless nonroot (65532), read-only root, no capabilities.

## Releasing

`VERSION` = `X.Y.Z`; CI adds the build (`X.Y.Z-BUILD`). Every version needs its `CHANGELOG.md`
entry (`TestChangelogHasVersion`). Images go to `registry.gutocarvalho.net/images/libretranslate-mcp`;
the cluster pins `X.Y.Z-BUILD` in open/gcn/k8s-config `apps/libretranslate-mcp`. Code, comments,
commits and README in English.

## Security checks

CI: vet, gofmt, tests, govulncheck, and the shared security stage (gitleaks, trufflehog,
govulncheck and trivy block; gosec, semgrep, hadolint, yamllint, poutine inform). A `#nosec`
needs the rule and the reason on the same line.
