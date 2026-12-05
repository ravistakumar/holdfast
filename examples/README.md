# Examples

Each example runs as it is and checks its own results, so each doubles as a
smoke test.

| Example | Shows | Needs |
|---|---|---|
| [`quickstart.sh`](quickstart.sh) | Every kind of data over plain HTTP, in five minutes | a running server, `curl` |
| [`python/agent_memory.py`](python/agent_memory.py) | An agent's memory loop across two conversations: load context, record, remember, correct | a running server, Python 3.9+ (uses [`sdk/python`](../sdk/python) from this repository) |
| [`typescript/agent_memory.ts`](typescript/agent_memory.ts) | The same loop in TypeScript | a running server, Node 22.18+ (uses [`sdk/typescript`](../sdk/typescript) from this repository) |
| [`embedded/`](embedded/main.go) | The engine as a Go library, with no server at all | Go |
| [`mcp.md`](mcp.md) | Connecting MCP clients: HTTP, stdio, namespaces, tool sets | an MCP client |

Start a server for the first three with `docker compose up -d` from the
repository root, or `go run ./cmd/holdfast serve`.

```bash
./examples/quickstart.sh
```

```bash
python3 examples/python/agent_memory.py
```

```bash
node examples/typescript/agent_memory.ts
```

```bash
go run ./examples/embedded
```

The HTTP examples honour `HOLDFAST_URL` (default `http://localhost:4653`) and
`HOLDFAST_API_KEY`.
