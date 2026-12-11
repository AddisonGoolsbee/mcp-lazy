# mcp-lazy

A small wrapper for stdio MCP servers that doesn't start the server until a client actually uses it.

Claude Code starts every configured MCP server in every session, even if the session never calls a tool. With a lot of sessions open that adds up. The browser-use server takes about 78 MB per session, so 25 sessions is around 2 GB doing nothing.

mcp-lazy sits between the client and the server. It answers `initialize` and `tools/list` from a JSON cache, so the client sees the server's tools right away. The real server starts only when the first other request comes in (usually a tool call). After that mcp-lazy replays the handshake to the server and forwards everything. With `--idle`, it stops the server again once nothing is pending and nothing has happened for that long, and the next call starts it again. An idle session costs 1 to 3 MB for the wrapper.

## Install

Needs Go 1.27.1 or newer (see go.mod).

```sh
go install github.com/AddisonGoolsbee/mcp-lazy@latest   # puts mcp-lazy in $(go env GOPATH)/bin
```

## Usage

```
mcp-lazy --cache <file> [--refresh] [--idle <duration>] -- <cmd> [args...]
```

Everything after `--` is the command that starts the real server. The cache file and its directory are created if they don't exist.

`--idle 10m` stops the server after 10 minutes with no requests in flight and no traffic (any Go duration works; the default 0 keeps it running for the session). A call that takes longer than that is never cut off. Stopping closes the server's stdin and kills it after 5 seconds. Whatever state the server kept in memory is gone when it restarts, so pick a limit longer than the pauses inside a normal task.

Example with browser-use as a user-scope server in Claude Code:

```sh
claude mcp add --scope user browser-use -- \
  ~/.local/bin/mcp-lazy --cache ~/.cache/mcp-lazy/browser-use.json --idle 10m -- \
  ~/.local/bin/browser-use --cli-mcp
```

If you had the browser-use plugin enabled, turn it off so you don't end up with both.

## Cache

The cache stores the server's `initialize` and `tools/list` results along with the command line and the launcher it resolved to. mcp-lazy finds the launcher (`<cmd>`) on PATH, follows symlinks, and records the file's mtime and size.

On startup the cache is rebuilt if it's missing or unreadable, if the command line changed, or if the launcher's path, mtime or size changed. Rebuilding means starting the server once, doing the handshake, listing tools and shutting it down, so that one session pays the startup cost. Upgrading a tool usually rewrites its launcher, which is what triggers the rebuild.

If the server changes without touching the launcher (a config file, an env var, a dependency updated in place), the cache won't notice. Force a rebuild with:

```sh
mcp-lazy --cache ~/.cache/mcp-lazy/browser-use.json --refresh -- ~/.local/bin/browser-use --cli-mcp
```

`--refresh` rebuilds the cache and exits without serving.

## Limitations

- Only servers whose only capability is `tools`. If the server's `initialize` result lists anything else (resources, prompts, logging, ...) the cache build fails.
- No paginated `tools/list`. If the server returns a `nextCursor` the cache build fails.
- The protocol version is pinned to `2025-06-18` (the `protocolVersion` constant in main.go). The server has to answer with that version, and the cached `initialize` result is what every client gets.
- Notifications from the client while the server is stopped (a cancel, for example) are dropped, since there's nothing to cancel.
- Without `--idle`, the server stays up for the rest of the session once it starts.
- Requests other than `initialize`, `tools/list` and `ping` start the server. Client notifications sent before that are dropped.
- If the cache build fails, mcp-lazy exits with the error on stderr and the client sees the server as failed.

## License

MIT
