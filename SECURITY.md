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
- **The log is sensitive.** `log_read` returns complete past values, which is
  why it is not offered to agents over MCP unless the operator sets
  `HOLDFAST_MCP_TOOLS=admin`.
- **`HOLDFAST_MCP_TOOLS` is a ceiling on what agents are offered.** An MCP
  connection gets that tool set, may ask for a smaller one with `?tools=`, and
  is refused if it asks for a larger one; a tool outside the set cannot be
  called over MCP. It is not access control for the HTTP API, where any holder
  of a valid key can call any operation.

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
what that key may do, and the documented behaviours above.
