# libretranslate-mcp

A public [MCP](https://modelcontextprotocol.io) server that lets AI agents (Claude, ChatGPT and
others) translate text through a [LibreTranslate](https://libretranslate.com) instance. It runs at
**https://mcp.bolha.io/libretranslate/mcp**, backed by the bolha.io community's LibreTranslate.

## Contents

- [Using it](#using-it)
- [Testing and security](#testing-and-security)
- [Architecture](#architecture)
- [Configuration](#configuration)
- [Container image](#container-image)
- [Build and run](#build-and-run)
- [License](#license)

## Using it

Add it to your MCP client as a remote (streamable HTTP) server:

```sh
claude mcp add --transport http libretranslate https://mcp.bolha.io/libretranslate/mcp
```

No account and no key. Tools, with the same names and arguments as the official LibreTranslate MCP:

| Tool | Arguments | What it does |
|---|---|---|
| `translate` | `text`, `source` (code or `auto`), `target` | translation plus up to 3 alternatives |
| `detect` | `text` | detected language and confidence |
| `languages` | none | the languages and their possible targets |

Limits: 5,000 characters per call (split longer texts), 2 translations at a time on the server
(a call that waits more than 5 seconds gets "busy, try again"), and a per-IP rate limit at the edge.

**Privacy.** The text goes to the bolha.io LibreTranslate only to be translated. Nothing is
stored, and the logs keep only the tool name, the result, the number of characters and the time.

## Testing and security

**Every pipeline.** GitLab CI ([`.gitlab-ci.yml`](.gitlab-ci.yml), plus the shared security
stage from `open/base/ci-templates`, file `security.yml`) runs on every push to `main` and on
merge requests. The image is built and published only from `main`.

- Blocking: `go vet`, a `gofmt` check and the test suite; `govulncheck`; `gitleaks` and
  `trufflehog` (secrets in the whole history); `trivy` (critical vulnerabilities with a fix).
- Informative: `gosec`, `semgrep`, `hadolint`, `yamllint`, `poutine`.

**The test suite** runs the real handler and an MCP client against a fake LibreTranslate:

- the tools keep the official names and arguments and are marked read-only; `serverInfo.version`
  is the app version;
- translate, detect and languages reach LibreTranslate and return its answer;
- limits: over-long, empty or incomplete calls never reach LibreTranslate; an oversized body is
  cut at the HTTP layer; with every slot taken the call answers "busy" instead of piling up;
- LibreTranslate's error text (which can echo the input) never goes back to the client;
- the log never holds the text;
- a foreign Host from a loopback address is refused (DNS rebinding protection), `GET /mcp` is 405;
- security headers everywhere, release notes JSON and its changelog entry, panics contained,
  healthcheck address and settings validated at start.

**Reviews.** None yet beyond the automated checks above.

**Reporting a vulnerability.** Write to contato@gutocarvalho.net. Please don't open a public
issue for it.

## Architecture

**Why it exists.** The official LibreTranslate MCP runs only on the user's machine (stdio). This
server offers the same tools over HTTP, with the limits a public endpoint in front of a shared,
CPU-heavy service needs. Why not wrap the official package: [docs/decisions/0002](docs/decisions/0002-own-server-not-the-official-package.md).

**How it works.**

1. The client posts a JSON-RPC message to `/mcp` (stateless: no session, any replica answers).
2. The body is capped, the text is checked against the character limit, then the call waits for
   one of the slots (2 by default) for up to 5 seconds.
3. The server calls the LibreTranslate REST API (`/translate`, `/detect`, `/languages`) with a
   timeout and returns the result as structured content.

**Components.**

```
MCP client ──HTTPS──▶ edge (rate limit per IP) ──▶ cluster gateway (/libretranslate → /)
                                                       └─▶ libretranslate-mcp ──HTTP──▶ LibreTranslate (in-cluster service)
```

The showcase at https://mcp.bolha.io (open/bolha/mcp) lists it and checks it every minute with an
MCP `initialize`.

## Configuration

All settings come from `LIBRETRANSLATE_MCP_*` environment variables, validated at start: see
[.env.example](.env.example). Only `LIBRETRANSLATE_MCP_API_URL` is required.

## Container image

The image is in our public registry; pulling needs no account.

```bash
docker pull registry.gutocarvalho.net/images/libretranslate-mcp:latest
```

| Tag | Moves? |
|---|---|
| `X.Y.Z-BUILD` | Never. Pin this one in production. |
| `X.Y.Z` | To the newest build of that version. |
| `latest` | On every build. |

Built for linux/amd64. All tags: [libretranslate-mcp](https://gitlab.gutocarvalho.net/images/libretranslate-mcp/container_registry).

## Build and run

```sh
go test ./...
docker build --build-arg BUILD=local -t libretranslate-mcp:local .
docker run --rm -p 127.0.0.1:8080:8080 -e LIBRETRANSLATE_MCP_API_URL=https://libretranslate.example libretranslate-mcp:local
```

## License

MIT, see [LICENSE](LICENSE). LibreTranslate is a separate project (AGPL-3.0); this server only
calls its HTTP API.
