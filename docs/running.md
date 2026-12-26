# Running Holdfast

Install, run, connect agents, configure, back up, and fix what goes wrong.
For what each operation does, with real requests and answers, see
[usage.md](usage.md); for every field, [api.md](api.md).

Outputs on this page were captured from the binary built from this
repository. Where a step could not be run where this page was written
(anything that listens on a port), that is said next to it.

## Install

Holdfast is one static binary. Any of these gives you the same program.

**Prebuilt binary** (Linux and macOS, amd64 and arm64), checked against the
release's checksums:

```bash
VERSION=0.1.0
OS=$(uname -s | tr '[:upper:]' '[:lower:]')                   # linux or darwin
ARCH=$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')     # amd64 or arm64
FILE=holdfast_${VERSION}_${OS}_${ARCH}.tar.gz
curl -fsSLO "https://github.com/ravistakumar/holdfast/releases/download/v${VERSION}/${FILE}"
curl -fsSLO "https://github.com/ravistakumar/holdfast/releases/download/v${VERSION}/SHA256SUMS"
grep " ${FILE}\$" SHA256SUMS | shasum -a 256 -c -
tar xzf "$FILE" && sudo install "holdfast_${VERSION}_${OS}_${ARCH}/holdfast" /usr/local/bin/
holdfast version
```

Each archive also has build provenance, which
`gh attestation verify "$FILE" --repo ravistakumar/holdfast` checks. The
macOS binaries are not notarized; a binary downloaded with a browser rather
than `curl` is quarantined by Gatekeeper until you run
`xattr -d com.apple.quarantine holdfast`. There is no Windows build yet;
`go install` works there.

**With Go 1.24 or newer:**

```bash
go install github.com/ravistakumar/holdfast/cmd/holdfast@v0.1.0
```

**Docker Compose**, from a clone: `docker compose up -d` builds the image and
starts the server with its data in a named volume and every setting
documented in [docker-compose.yml](../docker-compose.yml). The CI `compose`
job runs exactly that and the README's quick start against it on every push.
The published image needs no clone:

```bash
docker run -d -p 127.0.0.1:4653:4653 -v holdfast-data:/data ghcr.io/ravistakumar/holdfast:0.1.0
```

It is built for linux/amd64 and linux/arm64, and listens on all interfaces inside the container,
so publish the port to `127.0.0.1` unless you have set `HOLDFAST_API_KEYS`. Compose keeps its data in a
volume of its own (`holdfast_holdfast-data` from a clone named `holdfast`), so switching between the two
starts with an empty one.

**From source**, with Go 1.24 or newer and nothing else:

```bash
git clone https://github.com/ravistakumar/holdfast && cd holdfast
make build            # ./bin/holdfast
./bin/holdfast version
```

From a git checkout the version is the commit (`git describe`); from a source
archive without git history it is `dev`.

The download and `go install` commands above were written before the
release existed and were checked against the release workflow's output, not
run against the published release on the machine this page was written on.
The `docker run` command was checked against the Dockerfile and the published
image's manifest, not run.

## Three ways to run it

| | Command | When |
|---|---|---|
| Server | `holdfast serve` | Several programs or agents share the data, over HTTP (`/v1`) and MCP (`/mcp`) |
| MCP over stdio | `holdfast mcp --data DIR` or `holdfast mcp --url URL` | An MCP client that launches a command |
| No server | `holdfast <operation> --data DIR`, or the Go `engine` package | Scripts, tests, one program owning the data |

Only one process can have a data directory open at a time. A second one is
refused, and nothing is touched:

```
$ holdfast memory_search --data lk/data
{
  "error": {
    "code": "failed_precondition",
    "message": "data directory lk/data is in use by another Holdfast process (resource temporarily unavailable)"
  }
}
```

### The server

```bash
holdfast serve                  # 127.0.0.1:4653, data in ./holdfast-data
```

`holdfast serve --help` lists every setting; each flag defaults to an
environment variable:

```
  -addr address
    	address to listen on ($HOLDFAST_ADDR) (default "127.0.0.1:4653")
  -allowed-origins origins
    	comma-separated web origins whose pages may call the server from a browser ($HOLDFAST_ALLOWED_ORIGINS)
  -data directory
    	data directory ($HOLDFAST_DATA_DIR) (default "./holdfast-data")
  -embedder string
    	how text becomes vectors: hash, openai or none ($HOLDFAST_EMBEDDER) (default "hash")
  -fsync string
    	when writes are forced to disk: always, interval or never ($HOLDFAST_FSYNC) (default "always")
  -max-namespaces namespaces
    	refuse to create a namespace once the data directory holds this many namespaces; existing ones keep working; none for no limit ($HOLDFAST_MAX_NAMESPACES) (default "10000")
  -mcp-tools string
    	largest tool set offered at /mcp: core, all or admin; a connection can ask for less with ?tools= ($HOLDFAST_MCP_TOOLS) (default "core")
  -retain-for duration
    	keep history readable (time travel, log_read) for this duration, such as 720h or 30d, and delete older log files; all keeps everything ($HOLDFAST_RETAIN_FOR) (default "all")
  -snapshot-every records
    	write a snapshot of a namespace every this many records, so that opening it replays only what came after; off to disable ($HOLDFAST_SNAPSHOT_EVERY) (default "10000")
  -vector-index string
    	auto reads only the clusters of vectors that can hold the nearest ones once a namespace has 20,000 vectors; exact always scans every vector ($HOLDFAST_VECTOR_INDEX) (default "auto")
```

(An excerpt; the full list is also in the README's configuration table.) Two
settings are secrets and are read from the environment only, never from
flags: `HOLDFAST_API_KEYS` and `HOLDFAST_EMBEDDER_API_KEY`.

Endpoints: `POST /v1/<operation>`, `/mcp`, `GET /healthz` and `/readyz` for
probes, `GET /metrics` for Prometheus, `GET /v1/operations` (JSON Schemas) and
`GET /v1/openapi.json`.

## Connect an agent over MCP

An MCP client that speaks HTTP connects to the server's `/mcp`. For Claude Code:

```bash
claude mcp add --transport http holdfast http://localhost:4653/mcp
```

Add `?namespace=my-project` to the URL to give each project its own memory,
and `&tools=all` for more than the twelve core tools (up to the server's
`HOLDFAST_MCP_TOOLS`). With `holdfast mcp`, the same choice is the `--tools`
flag.

A client that launches a command uses `holdfast mcp`, either relaying to a
server or owning a data directory itself:

```json
{
  "mcpServers": {
    "holdfast": {
      "command": "/absolute/path/to/holdfast",
      "args": ["mcp", "--data", "/absolute/path/to/holdfast-data"]
    }
  }
}
```

This is the stdio exchange such a client has with it (requests on stdin, one
JSON object per line; the answers are real, the long `instructions` text the
agent is given is shortened here with `...`):

```
> {"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"x","version":"0"}}}
< {"jsonrpc":"2.0","id":1,"result":{"capabilities":{"tools":{}},"instructions":"Holdfast is your durable memory and state. What you store here survives the end of this conversation; what you do not store is gone.\n\nHow to use it: ...","protocolVersion":"2025-06-18","serverInfo":{"name":"holdfast","title":"Holdfast","version":"dev"}}}
> {"jsonrpc":"2.0","method":"notifications/initialized"}
> {"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"memory_add","arguments":{"content":"hello"}}}
< {"jsonrpc":"2.0","id":2,"result":{"content":[{"text":"{\"memory\":{\"id\":\"mem_01m94z2y52vgrm7s8cqggtpc0q\",\"content\":\"hello\",\"created_at\":\"2026-12-06T06:01:31.554902Z\",\"updated_at\":\"2026-12-06T06:01:31.554902Z\",\"seq\":2}}","type":"text"}],"isError":false}}
```

More client configurations: [examples/mcp.md](../examples/mcp.md). How an
agent should use the tools: [agent-guide.md](agent-guide.md).

## Use it from code

- **Go, in-process:** the `engine` package; [examples/embedded](../examples/embedded/main.go)
  is a complete program (`go run ./examples/embedded`).
- **Go, over HTTP:** the [`client`](../client/client.go) package.
- **Python and TypeScript:** typed clients in [sdk/python](../sdk/python) and
  [sdk/typescript](../sdk/typescript), installed from a clone; packages on PyPI
  and npm will follow. The packages called `holdfast` there are unrelated
  projects.
  Complete agent loops: [examples/python](../examples/python/agent_memory.py),
  [examples/typescript](../examples/typescript/agent_memory.ts). These need a
  running server; `make e2e` and CI run them against one.
- **Anything else:** every call is a `POST` of a JSON object, as in [usage.md](usage.md).

## Choosing an embedder

The default, `hash`, needs no model and no network and matches on shared words
and word pieces. For recall by meaning, use any OpenAI-compatible embeddings
API:

```bash
HOLDFAST_EMBEDDER=openai
HOLDFAST_EMBEDDER_URL=http://localhost:11434/v1     # Ollama; or https://api.openai.com/v1
HOLDFAST_EMBEDDER_MODEL=nomic-embed-text
HOLDFAST_EMBEDDER_API_KEY=...                       # only if the service needs one
```

After changing embedders, run `namespace_reembed` on each namespace (see
[usage.md](usage.md#namespace_reembed)); until then searches by meaning in
that namespace report a `notice` and fall back to keywords.

## Durability settings

`HOLDFAST_FSYNC=always` (the default) acknowledges a write only once it is on
disk. Concurrent writers share one disk flush, so this costs little under
load. `interval` flushes every 200 ms and can lose that window on power
loss (not on a process crash); `never` leaves it to the operating system.

## Backups and restore

The data directory is the whole database. Stop the server (or the program
that has the directory open), copy the directory, start again. Restoring is
copying it back:

```
$ holdfast memory_add --data holdfast-data --content "The release train leaves on Thursdays" | grep -E "\"(id|seq)\""
    "id": "mem_01m94z9f8ytx8r6x45v53n5fnj",
    "seq": 2

$ cp -R holdfast-data holdfast-backup

$ rm -rf holdfast-data

$ cp -R holdfast-backup holdfast-data

$ holdfast memory_search --data holdfast-data --query "release train" | grep content
      "content": "The release train leaves on Thursdays",
```

An atomic volume or filesystem snapshot taken while the server runs also
works: to Holdfast it looks like a crash, and recovery handles a write cut
short. A file-by-file copy of a running server's directory is not atomic; stop
the server first for that. Online backup and
point-in-time restore are not built in yet.

## Removing a value for good

Deleting a memory or a state document stops it from being returned, but the
history keeps it: `as_of` and `log_read` still show it. When a value must be
gone for good, such as a leaked secret or personal data under an erasure
request, call `log_purge` with the items' IDs or keys and a short `reason`
for the audit trail ([example](usage.md#log_purge), [reference](api.md#log_purge)).
It is an admin operation: over MCP only with `HOLDFAST_MCP_TOOLS=admin`.

A purge deletes the items that still exist and replaces every earlier record
of them in the log with a stub that keeps only IDs, keys, versions and times.
It rewrites the snapshots and deletes the `.torn` files crash recovery set
aside. Reads of the past then show the items with `purged: true` and their
values gone. Writes to the namespace wait while it runs. If the process
stops part way, the next start finishes the purge.

Entities that were merged are purged together. `entity_merge` copies the
merged entity's name, aliases and attributes into the survivor, and nothing
records afterwards which values came from where. So a purge that names any
entity of a merged family, the survivor or one merged into it, must name all
of them; otherwise it is refused with `failed_precondition`, nothing changes,
and the error lists the IDs to add. To keep the survivor's own values, write
them again after the purge with `entity_resolve` or `entity_update`.

What it does not do:

- **Reach copies.** Backups and other copies of the data directory still
  hold the value. Purge them too, or restore from a backup taken after the
  purge.
- **Overwrite freed disk blocks.** The old files are replaced, not
  scrubbed. For erasure you can prove, keep the data directory on an
  encrypted volume.
- **Remove identifiers.** The IDs and keys named, and the `reason`, stay in
  the log as the record of the purge. Do not put personal data in keys or
  reasons.
- **Allow a downgrade.** Holdfast 0.1.0 cannot open a namespace that has
  been purged; `namespace_stats` reports `purges` for each namespace.

## Troubleshooting

**`cannot listen on 127.0.0.1:4653`.** Something else has the port, or the
environment forbids listening. Pick another address with `--addr` /
`HOLDFAST_ADDR`. Seen in a sandbox that forbids local ports:

```
holdfast: cannot listen on 127.0.0.1:4653: listen tcp 127.0.0.1:4653: bind: operation not permitted
```

**`cannot reach Holdfast at http://localhost:4653`** from the CLI or a client:
no server is running there. Start one, point `HOLDFAST_URL` at it, or give the
CLI `--data DIR` to work on a data directory without a server.

**`data directory ... is in use by another Holdfast process`.** Another
server, `holdfast mcp --data` or CLI call has it open. Use that process (for
example through `HOLDFAST_URL`), or stop it.

**A warning about an incomplete write at startup.** A process died while
writing, which is expected after a crash or power loss. The unfinished write,
which was never acknowledged, is cut off and kept beside the log:

```
$ printf "half-written" >> holdfast-data/namespaces/default/00000000000000000000.wal

$ holdfast namespace_stats --data holdfast-data | grep -E "\"(seq|memories)\""
time=2026-12-06T00:05:05.757-06:00 level=WARN msg="cut an incomplete write off the end of the log (expected after a crash); the bytes were kept beside it in a .torn file" namespace=default bytes=12
  "seq": 2,
  "memories": 1,

$ ls holdfast-data/namespaces/default/
00000000000000000000.wal
00000000000000000000.wal.torn-1796537105749442000
snap-00000000000000000002.hfs
```

**`the log of namespace ... is damaged`.** Damage anywhere but an unfinished
last write. Holdfast does not repair it on its own, because that would drop
records that were acknowledged; the namespace stays unavailable, other
namespaces keep working, and the message says exactly where and what to do.
Here a byte in the middle of a log was flipped and its snapshots removed:

```json
{
  "error": {
    "code": "failed_precondition",
    "message": "the log of namespace \"default\" is damaged and has been left untouched; the namespace is unavailable until it is repaired, other namespaces are not affected. wal: corrupt log: d4/namespaces/default/00000000000000000000.wal: record 30 at offset 29402: checksum mismatch. The record at offset 31018 was written after everything before it had been flushed to disk, so this is damage to stored data and not an interrupted write. Nothing was changed. Restore the file from a backup. To keep only the 30 records before the damage in this file and discard the rest, truncate it to 29402 bytes.",
    "details": {
      "namespace": "default"
    }
  }
}
```

**`version_conflict` on `state_put`.** Someone else wrote the document since
you read it. Read it again, apply your change, and retry with the new
`if_version`. This is the protection working.

**`unknown field`.** Holdfast never ignores a field it does not know; the
message suggests the one you probably meant and lists the valid ones.

**Search returns weak matches.** It always returns the nearest memories. Cut
off with `min_similarity`, or look at each hit's `vector_score` and
`text_score`. With the default `hash` embedder, matches are by shared words;
configure a real embedder for meaning.

**A namespace takes long to open.** Opening loads the newest snapshot and
replays the records after it. Lower `HOLDFAST_SNAPSHOT_EVERY` if many records
accumulate between snapshots, or run `namespace_compact`.
