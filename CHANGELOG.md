# Changelog

All notable changes to libretranslate-mcp. Versions follow [SemVer](https://semver.org/); images are
published as `registry.gutocarvalho.net/images/libretranslate-mcp:<version>-<build>`.

## 0.1.0 — 2026-11-09

- First version: a public MCP server (streamable HTTP at `/mcp`) with the tools `translate`, `detect` and `languages`, the same names and arguments as the official LibreTranslate MCP, backed by a LibreTranslate instance.
- Limits in front of the instance: 5,000 characters per call, a capped request body, 2 calls at a time with a short wait before answering "busy", and a timeout per call.
- Keeps nothing and logs no text: only the tool, the result, the size and the time of each call.
