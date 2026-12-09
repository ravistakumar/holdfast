# Security

## Reporting a vulnerability

Please report security problems **privately**, not in a public issue.

Use GitHub's private vulnerability reporting: on the repository page, open the
**Security** tab and choose **Report a vulnerability**. Include what you
found, how to reproduce it, and the version (`holdfast version`) or commit.

You can expect an acknowledgement within three working days and an assessment
within ten. We will keep you informed while a fix is prepared, credit you in
the release notes unless you prefer otherwise, and coordinate disclosure with
you. Please give us a reasonable chance to release a fix before publishing.

## Supported versions

Holdfast is pre-1.0. Security fixes are made on the `main` branch and included
in the next release; older releases are not patched.

## How Holdfast is meant to be deployed

Knowing the intended trust model helps tell a vulnerability from a setting.

- **Without API keys, every caller is trusted.** That is the default, and it
  is why the default listen address is `127.0.0.1` and the Docker Compose file
  publishes the port to localhost only. Anyone who can reach the port can read
  and change all data in every namespace.
- **With `HOLDFAST_API_KEYS`, every request must carry a key**, except the
  health probes (`/healthz`, `/readyz`) and the index page (`/`), which reveal
  nothing but the version. Keys are compared in constant time and never
  logged. All keys have full access: namespaces separate data, they are not a
  permission boundary between holders of valid keys.
- **Requests from web pages are refused** unless their origin is listed in
  `HOLDFAST_ALLOWED_ORIGINS`. A local server is reachable from any page open
  in the user's browser; this check is what stops such a page from driving it,
  including by DNS rebinding. Programs that are not browsers are unaffected.
  The check covers every request that can return or change stored data;
  those are all `POST`. The few `GET` endpoints (discovery, health, metrics)
  return no stored data.
- **Holdfast does not terminate TLS.** Put it behind a reverse proxy or a load
  balancer that does when it is reachable over a network.
- **Data is not encrypted at rest** by Holdfast. Use an encrypted volume.
- **Deleting becomes physical only with retention set.** A deleted memory or
  state document stops being returned at once (a deleted document's earlier
  versions disappear from `state_history` too), but its old values remain in
  the namespace's log, visible through `log_read` and time travel, as long
  as the server keeps that part of the history. By default it keeps all of
  it, so deleted data stays on disk until the namespace is deleted.
  With `HOLDFAST_RETAIN_FOR` or `HOLDFAST_RETAIN_RECORDS` set, compaction
  deletes whole log files and snapshots once they are older than the bound;
  from then on the deleted values are in no file Holdfast keeps. Run
  `namespace_compact` to do that without waiting for the next automatic
  snapshot. Even then, the bytes may survive on the storage device until it
  reuses them (Holdfast deletes files, it does not overwrite them), in a
  `.torn` file kept by crash recovery if the value was in a write a crash
  cut short, and in your backups. Deleting a namespace removes its directory
  at once. For erasure you can prove, use an encrypted volume and destroy
  its key.
- **Deleting does not hide a value from time travel, and that is by
  design.** The log is the record of what happened, and whoever can read a
  namespace can read its past. `log_read` returns every change with its
  complete value, which is why it is not offered to agents over MCP unless
  the operator sets `HOLDFAST_MCP_TOOLS=admin`. But the read operations in
  the default `core` set accept `as_of` and `as_of_seq`, so an agent can
  still read a value as it was before it was changed or deleted, one key or
  query at a time. Withholding `log_read` stops agents from browsing the
  history; it does not hide deleted data from them. Data an agent must never
  see again has to be gone from the history. `log_purge`, an admin
  operation, removes the values of named memories, state documents, events
  or entities from all of it: the log, snapshots, memory and the files crash
  recovery set aside (see [docs/running.md](docs/running.md#removing-a-value-for-good)).
  An entity is purged only together with every entity it was merged with,
  because a merge copies names, aliases and attributes into the survivor;
  a purge that names part of a merged family is refused and lists the rest.
  It does not reach backups or other copies of the data directory, and does
  not overwrite the disk blocks the old files occupied; for erasure you can
  prove, keep the data directory on an encrypted volume. Retention and
  deleting the namespace remove history wholesale. Better still, keep such
  data out of namespaces agents can read.
- **`HOLDFAST_MCP_TOOLS` is a ceiling on what agents are offered.** An MCP
  connection gets that tool set, may ask for a smaller one with `?tools=`, and
  is refused if it asks for a larger one; a tool outside the set cannot be
  called over MCP. It is not access control for the HTTP API, where any holder
  of a valid key can call any operation.

- **Namespace names cannot reach outside the data directory.** A namespace
  is a directory, and its name must match `[a-z0-9][a-z0-9._-]*` (at most 128
  characters, no trailing dot, no Windows device names). Collection, key and
  entity names never become file names.
- **The data directory is trusted.** Anyone who can write to it can change the
  data anyway. Holdfast still treats what it reads there as possibly damaged:
  a log or snapshot that fails its checksums or does not parse is refused
  (a snapshot is then rebuilt from the log), never trusted, and the parsers
  are fuzzed (`go test -fuzz` targets in `internal/wal`, `engine` and
  `internal/filter`). Deciding whether damage in a log is an interrupted write
  searches the damaged region for intact frames; that search is bounded
  (8 GiB of checksum work), so a deliberately crafted log can make opening
  a namespace cost seconds of CPU, not hang it.

## Limits, and what they do not cover

Every request is bounded: a body is at most 8 MiB; a memory's text 64 KiB; a
state document or event payload 1 MiB; metadata 64 KiB; a client-supplied
embedding 16384 dimensions; a batch 256 records; a search 100 results;
`context_get` 200 keys; a filter 128 conditions, 1000 items per `$in` or
`$nin` and 8 levels of nesting. Request headers must arrive within 10 seconds and a
whole request body within a minute; idle connections close after two.

How many namespaces exist is bounded for the whole server, not per caller:
`HOLDFAST_MAX_NAMESPACES` (default 10,000) refuses the write that would
create one more. Each namespace used since the server started keeps an open
file and its state in memory until it stops, so this limit is also what
keeps a client from exhausting the process's file descriptors; keep it below
the open-file limit (`ulimit -n`) of the server process. What is not bounded
per caller: how much each namespace holds, and so how much memory and disk
the server uses, since all state is kept in memory and the log on disk. A filter's cost grows with
the size of the documents it is matched against, and a search or listing
holds the namespace's read lock while it runs, so writes to that namespace
wait for it. Reads at a past point (`as_of`,
`as_of_seq`) rebuild that point from the nearest snapshot, which costs more
the further it is from one. Responses have no time limit, so that long
operations such as `namespace_reembed` can finish. Anyone holding a key can
therefore make the server use a lot of memory, disk or CPU without breaking
a rule. If keys go to parties you do not fully trust, put a proxy in front
that limits request rates and sizes, and watch the server's memory and disk.

## The client libraries

The Python and TypeScript clients send the API key only to the URL they are
given: they refuse to follow HTTP redirects (Holdfast never sends one), and
report one as an `unavailable` error that names where it pointed. The Go
client and `holdfast mcp --url` use Go's HTTP client, which follows
redirects but drops the key when one leads anywhere but the original host or
its subdomains. The key
is read from `HOLDFAST_API_KEY` or passed in code, never on a command line,
and error messages show the server URL without any password in it.

## A checklist for exposing Holdfast beyond localhost

1. Set `HOLDFAST_API_KEYS` to long random values (`openssl rand -hex 24`), one
   named key per client (`name:key,name:key`) so that changes are
   attributable: the log records each change's author as `key:<name>`.
2. Terminate TLS in front of it.
3. Leave `HOLDFAST_MCP_TOOLS` at `core` unless agents need more. It is the
   most any MCP connection can be given.
4. Keep `HOLDFAST_ALLOWED_ORIGINS` empty unless a browser application needs
   access, and then list exact origins.
5. Give the metrics scraper a key of its own. Once keys are set, `/metrics`
   requires one like everything else except the health probes.
6. Back up the data directory, and store the backups as carefully as the data.

## What counts as a vulnerability

Examples: bypassing API key authentication, reaching data through the origin
check from a web page, reading or writing outside the data directory, crashing
or corrupting the server with a crafted request, leaking a secret into logs or
responses.

Not vulnerabilities: anything that requires a valid API key and stays within
what that key may do (including using resources within the limits above), and
the documented behaviours above. A file in the data directory that crashes or
hangs Holdfast is a bug worth fixing; report it as an ordinary issue.
