# Give an agent memory over MCP

With a server running, for Claude Code:

```bash
claude mcp add --transport http holdfast http://localhost:4653/mcp
```

Any MCP client that supports HTTP can use that URL. Add `?namespace=my-project`
to give each project its own memory. For clients that launch a command
instead, build the binary (`make build`) and use `holdfast mcp`:

```json
{
  "mcpServers": {
    "holdfast": {
      "command": "/path/to/holdfast",
      "args": ["mcp", "--url", "http://localhost:4653"]
    }
  }
}
```

With no server at all, `"args": ["mcp", "--data", "/path/to/holdfast-data"]`
has the agent's own `holdfast` process own the data directory instead (one
process at a time).

The agent is offered twelve tools (`context_get`, `memory_add`,
`memory_search`, `state_put`, `event_append`, ...) and is told how to use them:
load context when a task starts, store what is worth keeping, correct instead
of contradict. Whoever runs the server decides the most an agent can be given
(`HOLDFAST_MCP_TOOLS`); a connection can ask for fewer tools, never for more.
More in [`docs/agent-guide.md`](agent-guide.md) and
[`examples/mcp.md`](../examples/mcp.md).
