# Connecting MCP clients

Holdfast serves the Model Context Protocol at `/mcp`, on the same port as its
HTTP API. With a server running (`docker compose up -d`), an agent needs
nothing but that URL. What the agent then gets, and how it should use it, is
in [`docs/agent-guide.md`](../docs/agent-guide.md).

There are three ways to connect. Pick by what your client supports:

| Your client... | Use | Needs |
|---|---|---|
| speaks MCP over HTTP ("Streamable HTTP") | the URL | a running server |
| only launches commands (stdio) | `holdfast mcp --url` | a running server and the `holdfast` binary |
| only launches commands, and you want no server | `holdfast mcp --data` | the `holdfast` binary |

Build the binary with `make build` (it lands in `./bin/holdfast`); configure
clients with its absolute path.

## Over HTTP

### Claude Code

```bash
claude mcp add --transport http holdfast http://localhost:4653/mcp
```

Give a project its own memory by naming a namespace in the URL. Quote the URL
so the shell leaves the `?` alone:

```bash
claude mcp add --transport http holdfast "http://localhost:4653/mcp?namespace=my-project"
```

If the server requires API keys (`HOLDFAST_API_KEYS`), send one as a bearer
token:

```bash
claude mcp add --transport http holdfast http://localhost:4653/mcp --header "Authorization: Bearer $HOLDFAST_API_KEY"
```

To share the configuration with everyone working on a repository, put it in
the repository's `.mcp.json` instead. The key stays out of the file: it is
read from each person's environment.

```json
{
  "mcpServers": {
    "holdfast": {
      "type": "http",
      "url": "http://localhost:4653/mcp?namespace=my-project",
      "headers": { "Authorization": "Bearer ${HOLDFAST_API_KEY}" }
    }
  }
}
```

### Other clients

Any client that supports MCP over HTTP takes the same two things: the URL
`http://localhost:4653/mcp`, and, if keys are required, the header
`Authorization: Bearer <key>`. Where the setting lives differs per client;
look for "remote", "HTTP" or "Streamable HTTP" MCP servers in its
documentation.

## Over stdio, relaying to a server

For clients that start a command and talk to it over stdin and stdout. The
command is a thin relay; any number of clients can share one server this way.

```json
{
  "mcpServers": {
    "holdfast": {
      "command": "/absolute/path/to/holdfast",
      "args": ["mcp", "--url", "http://localhost:4653", "--namespace", "my-project"],
      "env": { "HOLDFAST_API_KEY": "only-if-the-server-requires-keys" }
    }
  }
}
```

The API key is read from the environment and has no flag, so that it never
shows up in a process list. Leave `env` out if the server has no keys.

In Claude Code the same thing is:

```bash
claude mcp add holdfast -- /absolute/path/to/holdfast mcp --url http://localhost:4653 --namespace my-project
```

## Over stdio, with no server

`holdfast mcp --data` opens a data directory itself. It is the least setup,
and the right choice for one client on one machine:

```json
{
  "mcpServers": {
    "holdfast": {
      "command": "/absolute/path/to/holdfast",
      "args": ["mcp", "--data", "/absolute/path/to/holdfast-data", "--namespace", "my-project"]
    }
  }
}
```

Only one process can have a data directory open. A second client pointed at
the same directory fails to start and says so; when that happens, run
`holdfast serve` and switch the clients to `--url`.

## Namespaces

A namespace is an isolated memory. A connection without one uses the server's
default (`default`, unless `HOLDFAST_NAMESPACE` says otherwise). Common ways
to divide:

- **per project**, for a coding agent, so what it learned about one codebase
  does not surface in another;
- **per end user**, for an assistant product, so customers never see each
  other's data;
- **per agent**, for a fleet whose members keep their own working state.

A tool call may still name another namespace in its arguments. Namespaces
keep data apart; they are not a permission boundary between holders of valid
API keys.

## Which tools an agent gets

By default an agent is offered the twelve *core* tools. The server decides
the most any connection can be given:

| `HOLDFAST_MCP_TOOLS` on the server | Agents can be offered |
|---|---|
| `core` (default) | context, memories, state, events, entity resolution |
| `all` | plus history, fetching by ID, entity management, namespace statistics |
| `admin` | plus re-embedding, compacting and deleting a namespace, and reading the raw log |

A connection can ask for less than the server allows, with `?tools=core` on
the URL or `--tools core` on `holdfast mcp`. Asking for more is refused with a
message saying what the server offers. With `holdfast mcp --data` there is no
server, so `--tools` sets the tool set directly.

## Checking a connection

List the tools the endpoint offers, without any MCP client:

```bash
curl -s http://localhost:4653/mcp -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
```

Or call one:

```bash
curl -s http://localhost:4653/mcp -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"context_get","arguments":{"query":"what do you know?"}}}'
```

If an agent has the tools but does not use them, its client may not be
showing it the server's instructions. Put the short prompt from
[`docs/agent-guide.md`](../docs/agent-guide.md#3-the-loop-that-works) into
the agent's system prompt or instruction file.

## Trouble

| What you see | Cause and fix |
|---|---|
| Connection refused | No server on that port. `docker compose up -d`, then `curl http://localhost:4653/healthz`. |
| `401`, `unauthenticated` | The server requires a key. Send `Authorization: Bearer <key>`, or set `HOLDFAST_API_KEY` for `holdfast mcp --url`. |
| `403` mentioning `HOLDFAST_MCP_TOOLS` | The connection asked for a larger tool set than the server offers. Drop `?tools=`, or have the server's operator raise the setting. |
| `403` mentioning an origin | A web page is calling the server. List its origin in `HOLDFAST_ALLOWED_ORIGINS`. |
| "data directory ... is in use" | Another process has the directory open. Use `holdfast serve` and `--url`. |
