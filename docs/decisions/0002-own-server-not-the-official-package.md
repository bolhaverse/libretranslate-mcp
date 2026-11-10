# 0002. Our own small server instead of wrapping the official package

- Status: Accepted
- Date: 2026-11-09

## Context

LibreTranslate publishes an official MCP server (`@libretranslate/mcp`, AGPL-3.0), but it speaks
only stdio: it is meant to run on each user's machine. To offer it at `mcp.bolha.io` it needs an
HTTP transport. We tried the usual bridge, `supergateway` 4.2.1, in stateless streamable HTTP mode:
it worked and logged nothing, but it starts a new Node process for every request (about 170 ms
each) and forwards any body (a 1.5 MB text went straight to LibreTranslate). Our LibreTranslate is
one replica, CPU heavy, tuned after OOM kills, and shared with the people using its web page; the
MCP route is public and has no Anubis in front.

## Decision

A small Go server with the go-sdk (official MCP SDK), stateless streamable HTTP, exposing the same
three tools with the same names and arguments as the official package (`translate`: text, source,
target; `detect`: text; `languages`). It is written against the LibreTranslate REST API, not
derived from the package's code. The limits live here, not in LibreTranslate: characters per call,
body size, a semaphore with a short wait ("busy"), a timeout per call, and no text in the logs.

## Consequences

- Clients and prompts written for the official server work the same.
- Changing LibreTranslate itself is not needed (a global character limit would also hit the web
  users, and restarting it re-checks every language model).
- We follow LibreTranslate's API ourselves; new tools of the official package are not picked up
  automatically.
