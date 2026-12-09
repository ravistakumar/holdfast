#!/usr/bin/env python3
"""End-to-end check: run the built binary and do what the documentation says.

    make e2e          # builds ./bin/holdfast, then runs this script

The Go tests in this repository never open a socket. This script is their
complement. It starts the real binary on 127.0.0.1 and

  - calls it over HTTP, over MCP (both protocol eras, over HTTP and over
    stdio) and through the CLI, checking every answer as parsed JSON;
  - stops it, kills it in the middle of writing, and restarts it on the same
    data; does the same while it writes snapshots and compacts its logs, and
    checks that deleted data is gone from disk once compaction has passed it;
  - runs it with API keys, and with exactly the environment that
    docker-compose.yml gives it;
  - runs the README's five quick-start curl commands, its Python and
    TypeScript blocks and the curl commands in examples/mcp.md exactly as
    printed, the Python block in docs/agent-guide.md with only the server
    address changed, and the example programs;
  - runs the test suites of the Python and TypeScript clients in sdk/
    against it.

A failure here means that someone following the documentation would be
misled, so fix the code or the documentation, not this script.

Needs python3 (3.9 or newer), bash, curl, and Node.js 22.18 or newer with npm
(the first run installs sdk/typescript's development dependencies with
`npm ci`), on Linux or macOS. It listens on
port 46531 (E2E_PORT to change it) and, when that port is free, on the default
port 4653 for the checks that give no settings at all. Everything is written
to a temporary directory, which is kept when a check fails or E2E_KEEP=1.
The API key it uses is generated for the run and never printed.
"""
import json
import os
import re
import secrets
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
BIN = os.environ.get("HOLDFAST_BIN", os.path.join(ROOT, "bin", "holdfast"))
PORT = int(os.environ.get("E2E_PORT", "46531"))
DEFAULT_PORT = 4653
WORK = tempfile.mkdtemp(prefix="holdfast-e2e-")
DATA = os.path.join(WORK, "data")
# The run must not inherit settings from the developer's shell.
BASE_ENV = {k: v for k, v in os.environ.items() if not k.startswith("HOLDFAST_")}

LEGACY_VERSIONS = ("2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05")
MODERN = "2026-07-28"
META = {"io.modelcontextprotocol/protocolVersion": MODERN, "io.modelcontextprotocol/clientCapabilities": {}}

url = f"http://127.0.0.1:{PORT}"  # the server under test; part_defaults points it at the default port
passed = 0
failed = []
running = []


# ---- reporting ----------------------------------------------------------------


def section(title):
    print(f"== {title}")


def check(label, test, detail=""):
    """Record one check.

    test is a bool or a callable. A callable is evaluated here, so that an
    answer of an unexpected shape (KeyError, TypeError) fails the check
    instead of ending the run.
    """
    global passed
    problem = ""
    try:
        ok = bool(test()) if callable(test) else bool(test)
    except Exception as e:  # noqa: BLE001 - any surprise is a failed check
        ok, problem = False, f"{type(e).__name__}: {e}. "
    if ok:
        passed += 1
        print(f"  ok    {label}")
        return True
    failed.append(label)
    try:
        shown = detail() if callable(detail) else detail
    except Exception as e:  # noqa: BLE001
        shown = f"(no detail: {e})"
    print(f"  FAIL  {label}\n          {problem}{str(shown)[:800]}")
    return False


# ---- talking to the server ----------------------------------------------------


def request(method, path, body=None, headers=None):
    """One HTTP exchange: (status, body bytes). Never raises on an HTTP error."""
    data = None
    if body is not None:
        data = body if isinstance(body, (bytes, bytearray)) else json.dumps(body).encode()
    req = urllib.request.Request(url + path, data=data, method=method, headers=dict(headers or {}))
    try:
        with urllib.request.urlopen(req, timeout=30) as response:
            return response.status, response.read()
    except urllib.error.HTTPError as e:
        return e.code, e.read()


def parse(raw):
    try:
        return json.loads(raw)
    except (ValueError, TypeError):
        return None


def op(name, arguments=None, key=None):
    """Call an operation over HTTP: (status, parsed answer)."""
    headers = {"Content-Type": "application/json"}
    if key:
        headers["Authorization"] = "Bearer " + key
    status, raw = request("POST", "/v1/" + name, arguments if arguments is not None else {}, headers)
    return status, parse(raw)


def mcp(method, params=None, id=1, query="", key=None, modern=False, name=None, headers=None):
    """One MCP request over HTTP: (status, parsed answer, raw text).

    modern=True sends it the way revision 2026-07-28 requires: protocol
    version and method in headers, and version and capabilities in _meta.
    """
    body = {"jsonrpc": "2.0", "method": method}
    if id is not None:
        body["id"] = id
    send = {"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
    if key:
        send["Authorization"] = "Bearer " + key
    if modern:
        params = dict(params or {}, _meta=META)
        send["MCP-Protocol-Version"] = MODERN
        send["Mcp-Method"] = method
        if name:
            send["Mcp-Name"] = name
    if params is not None:
        body["params"] = params
    send.update(headers or {})
    status, raw = request("POST", "/mcp" + query, body, send)
    return status, parse(raw), raw.decode("utf-8", "replace")


def tool(answer):
    """(isError, the operation's answer) from a tools/call response."""
    result = answer["result"]
    return result.get("isError"), parse(result["content"][0]["text"])


def tool_names(answer):
    return sorted(t["name"] for t in answer["result"]["tools"])


def cli(*args, env=None, stdin=None):
    """Run the binary: (exit code, stdout, stderr)."""
    p = subprocess.run([BIN, *args], env=dict(BASE_ENV, **(env or {})), input=stdin,
                       capture_output=True, text=True, timeout=60)
    return p.returncode, p.stdout, p.stderr


def stdio(args, messages, env=None):
    """Run `holdfast mcp` with messages on stdin: (exit code, parsed lines, stdout, stderr)."""
    rc, out, err = cli("mcp", *args, env=env, stdin="".join(json.dumps(m) + "\n" for m in messages))
    return rc, [parse(line) for line in out.splitlines() if line.strip()], out, err


def sh(command, env=None):
    """Run a shell command from the repository root: (exit code, output)."""
    p = subprocess.run(["bash", "-c", command], env=dict(BASE_ENV, **(env or {})), cwd=ROOT,
                       capture_output=True, text=True, timeout=180)
    return p.returncode, p.stdout + p.stderr


# What `pip install ./sdk/python`, which the README asks for, would make importable.
SDK_PYTHONPATH = {"PYTHONPATH": os.path.join(ROOT, "sdk", "python")}
TS_SDK = os.path.join(ROOT, "sdk", "typescript")


def python(code, env=None):
    p = subprocess.run([sys.executable, "-B", "-c", code], env=dict(BASE_ENV, **SDK_PYTHONPATH, **(env or {})),
                       capture_output=True, text=True, timeout=60)
    return p.returncode, p.stdout, p.stderr


def typescript(code, env=None):
    """Type-check and run a TypeScript block in a project where `holdfast-sdk` is installed:
    (exit code, stdout, stderr). The TypeScript client must have been built."""
    project = tempfile.mkdtemp(prefix="ts-block-", dir=WORK)
    os.makedirs(os.path.join(project, "node_modules"))
    os.symlink(TS_SDK, os.path.join(project, "node_modules", "holdfast-sdk"))
    with open(os.path.join(project, "package.json"), "w") as f:
        f.write('{"type": "module"}\n')
    with open(os.path.join(project, "main.ts"), "w") as f:
        f.write(code + "\n")
    with open(os.path.join(project, "tsconfig.json"), "w") as f:
        json.dump({"compilerOptions": {"strict": True, "noEmit": True, "target": "es2022", "module": "nodenext",
                                       "lib": ["es2022", "dom"], "types": []}, "files": ["main.ts"]}, f)
    tsc = os.path.join(TS_SDK, "node_modules", ".bin", "tsc")
    p = subprocess.run([tsc, "-p", "."], cwd=project, capture_output=True, text=True, timeout=120)
    if p.returncode != 0:
        return p.returncode, p.stdout, "type check failed: " + p.stdout + p.stderr
    p = subprocess.run(["node", "main.ts"], cwd=project, env=dict(BASE_ENV, **(env or {})),
                       capture_output=True, text=True, timeout=60)
    return p.returncode, p.stdout, p.stderr


# ---- running the server -------------------------------------------------------


def start(log, addr="", data=DATA, **env):
    """Start `holdfast serve` and wait until it answers. addr=None leaves the address at its default."""
    e = dict(BASE_ENV, HOLDFAST_DATA_DIR=data)
    if addr is not None:
        e["HOLDFAST_ADDR"] = addr or f"127.0.0.1:{PORT}"
    e.update(env)
    p = subprocess.Popen([BIN, "serve"], env=e, stdout=open(log, "w"), stderr=subprocess.STDOUT)
    running.append(p)
    for _ in range(400):
        if p.poll() is not None:
            break
        try:
            urllib.request.urlopen(url + "/healthz", timeout=1).read()
            return p
        except OSError:
            time.sleep(0.025)
    sys.exit("the server did not come up:\n" + open(log).read())


def stop(p, sig=signal.SIGTERM):
    """Signal the server and wait for it: its exit code, or None if it had to be killed."""
    p.send_signal(sig)
    try:
        rc = p.wait(timeout=20)
    except subprocess.TimeoutExpired:
        p.kill()
        rc = None
    running.remove(p)
    return rc


def port_free(port):
    probe = socket.socket()
    try:
        probe.bind(("127.0.0.1", port))
        return True
    except OSError:
        return False
    finally:
        probe.close()


# ---- reading the documentation ------------------------------------------------


def blocks(path, language):
    """(line number, text) of each fenced code block in that language."""
    text = open(os.path.join(ROOT, path), encoding="utf-8").read()
    for m in re.finditer(r"```" + language + r"\n(.*?)```", text, flags=re.S):
        yield text[: m.start()].count("\n") + 1, m.group(1).strip()


def curls(path):
    return [(line, body) for line, body in blocks(path, "bash") if body.startswith("curl ")]


def here(text):
    """The same command, aimed at the server under test instead of the default address."""
    return text.replace(f"localhost:{DEFAULT_PORT}", f"127.0.0.1:{PORT}")


def compose_environment():
    """The environment docker-compose.yml passes, each ${NAME:-default} at its default."""
    text = open(os.path.join(ROOT, "docker-compose.yml"), encoding="utf-8").read()
    pattern = r"^\s+(HOLDFAST_[A-Z_]+):\s*\$\{HOLDFAST_[A-Z_]+:-([^}]*)\}\s*$"
    return {m.group(1): m.group(2) for m in re.finditer(pattern, text, flags=re.M)}


def readme_settings():
    """The settings in the README's configuration table, the one list of them.

    A row may name several: `HOLDFAST_EMBEDDER_URL` `_MODEL` means
    HOLDFAST_EMBEDDER_URL and HOLDFAST_EMBEDDER_MODEL."""
    text = open(os.path.join(ROOT, "README.md"), encoding="utf-8").read()
    table = text.split("| Variable | Default | Meaning |", 1)[1].split("\n\n", 1)[0]
    names = []
    for row in table.splitlines()[2:]:
        tokens = re.findall(r"`([A-Z_]+)`", row.split("|")[1])
        for token in tokens:
            if token.startswith("_"):
                token = tokens[0].rsplit("_", 1)[0] + token
            names.append(token)
    return names


# Settings the README lists that Compose does not pass: the image sets the
# address and the data directory itself.
NOT_IN_COMPOSE = {"HOLDFAST_ADDR", "HOLDFAST_DATA_DIR"}


# ---- the checks ---------------------------------------------------------------


def part_basics(log):
    section("a server with default settings")
    text = open(log).read()
    check("the log says where it listens", "holdfast is listening" in text and f"127.0.0.1:{PORT}" in text, text)
    check("the log warns that no API keys are set", "no API keys are set" in text, text)
    for path in ("/healthz", "/readyz"):
        status, raw = request("GET", path)
        check(f"GET {path} is 200", status == 200, (status, raw))
    status, raw = request("GET", "/")
    index = parse(raw)
    check("GET / describes the server", lambda: status == 200 and index["name"] == "holdfast" and index["mcp"] == "/mcp", raw)
    status, raw = request("GET", "/v1/operations")
    ops = (parse(raw) or {}).get("operations", [])
    core = sorted(o["name"] for o in ops if o.get("core"))
    everything = sorted(o["name"] for o in ops)
    check("GET /v1/operations lists 26 operations, 12 of them core", len(everything) == 26 and len(core) == 12, (len(everything), len(core)))
    status, raw = request("GET", "/v1/openapi.json")
    spec = parse(raw)
    check("GET /v1/openapi.json is OpenAPI 3.1 with a path per operation",
          lambda: status == 200 and spec["openapi"].startswith("3.1") and len(spec["paths"]) == len(everything), raw[:200])
    rc, out, err = cli("healthcheck", "--url", url)
    check("holdfast healthcheck exits 0 against the server", rc == 0, (rc, out, err))
    rc, out, err = cli("healthcheck", "--url", "http://127.0.0.1:9")
    check("holdfast healthcheck exits 1 when nothing answers", rc == 1, (rc, out, err))
    rc, out, err = cli("version")
    check("holdfast version", rc == 0 and out.startswith("holdfast "), (rc, out, err))
    rc, out, err = cli("ops")
    check("holdfast ops lists every operation", rc == 0 and all(n in out for n in everything), (rc, out[:300]))
    return core, everything


def part_documentation():
    section("the documentation, as printed, on a fresh server")
    answers = {}
    for line, body in curls("README.md"):
        rc, out = sh(here(body))
        answers[body.split("/v1/")[1].split()[0]] = (line, parse(out), out)

    def readme(name, test):
        line, answer, out = answers.get(name, (0, None, "the README has no such command"))
        check(f"README.md:{line} {name}", lambda: test(answer), out)

    check("the README quick start has five curl commands", len(answers) == 5, sorted(answers))
    readme("memory_add", lambda a: a["memory"]["id"].startswith("mem_") and len(a["memory"]["entities"]) == 1)
    readme("memory_search", lambda a: a["memories"][0]["content"].startswith("Ada prefers") and a["mode"] == "hybrid")
    readme("state_put", lambda a: a["document"]["version"] == 1 and a["document"]["value"] == {"step": 1})
    readme("event_append", lambda a: a["event"]["id"].startswith("evt_") and a["event"]["session"] == "run-1")
    readme("context_get", lambda a: len(a["memories"]) == 1 and len(a["events"]) == 1 and a["state"][0]["value"] == {"step": 1}
           and [e["name"] for e in a["entities"]] == ["Ada"])

    for line, body in blocks("README.md", "python"):
        rc, out, err = python(here(body), env={"HOLDFAST_URL": url})
        check(f"README.md:{line} python block prints a memory it can find", rc == 0 and out.startswith("Ada prefers"), (out, err[-500:]))

    for line, body in blocks("docs/agent-guide.md", "python"):
        # The guide defines tools() and call(); use them the way it describes.
        rc, out, err = python(here(body) + (
            "\ncore, everything = tools(), tools(core_only=False)\n"
            "print(json.dumps({'core': len(core), 'all': len(everything), 'keys': sorted(core[0]),\n"
            "    'good': call('memory_add', {'content': 'from the guide', 'namespace': 'guide'}),\n"
            "    'bad': call('memory_add', {'text': 'wrong field'})}))\n"))
        got = parse(out)
        check(f"docs/agent-guide.md:{line} python block builds tool definitions and hands errors back",
              lambda: got["core"] == 12 and got["all"] == 26 and got["keys"] == ["description", "input_schema", "name"]
              and got["good"]["memory"]["id"].startswith("mem_") and got["bad"]["error"]["code"] == "invalid_argument",
              (out[:400], err[-400:]))


def part_examples(env, label=""):
    section("the examples" + label)
    for attempt in ("", " again, on the same data"):
        rc, out = sh("./examples/quickstart.sh", env=env)
        check("examples/quickstart.sh passes" + attempt, rc == 0 and "All checks passed" in out, out[-700:])
    rc, out = sh(f"{sys.executable} -B examples/python/agent_memory.py", env=env)
    check("examples/python/agent_memory.py passes", rc == 0 and out.strip().endswith("All checks passed."), out[-900:])
    rc, out = sh("node examples/typescript/agent_memory.ts", env=env)
    check("examples/typescript/agent_memory.ts passes", rc == 0 and out.strip().endswith("All checks passed."), out[-900:])
    if not label:
        # docs/usage.md is generated by running each of its examples with the
        # binary; it needs no server. Regenerate it to prove every example still
        # gives the answer its section describes (the script stops otherwise).
        rc, out = sh(f"{sys.executable} -B scripts/usage_doc.py {BIN} > /dev/null")
        check("every example in docs/usage.md still runs (scripts/usage_doc.py)", rc == 0, out[-900:])


def part_sdks():
    """The client libraries' own test suites, against the server under test."""
    section("the Python and TypeScript clients")
    env = {"HOLDFAST_URL": url}
    rc, out = sh(f"{sys.executable} -B -m unittest discover -s sdk/python/tests -v", env=env)
    check("sdk/python: every test passes, none skipped",
          rc == 0 and re.search(r"^OK$", out, flags=re.M) is not None and "skipped" not in out, out[-1500:])

    if shutil.which("node") is None or shutil.which("npm") is None:
        check("Node.js and npm are installed (needed for sdk/typescript)", False)
        return
    if not os.path.exists(os.path.join(TS_SDK, "node_modules", ".bin", "tsc")):
        rc, out = sh("cd sdk/typescript && npm ci --no-audit --no-fund")
        if not check("sdk/typescript: npm ci installs the development dependencies", rc == 0, out[-1500:]):
            return
    rc, out = sh("cd sdk/typescript && npm run build")
    check("sdk/typescript builds with tsc", rc == 0, out[-1500:])
    rc, out = sh("cd sdk/typescript && npm test", env=env)
    check("sdk/typescript: it type-checks and every test passes",
          rc == 0 and re.search(r"^# fail 0$", out, flags=re.M) is not None and re.search(r"^# skipped 0$", out, flags=re.M) is not None,
          out[-1500:])
    for line, body in blocks("README.md", "typescript"):
        rc, out, err = typescript(body, env=env)
        check(f"README.md:{line} typescript block type-checks and prints a memory it can find",
              rc == 0 and out.startswith("Ada prefers"), (out, err[-800:]))


def part_ci():
    workflow = open(os.path.join(ROOT, ".github", "workflows", "ci.yml"), encoding="utf-8").read()
    searches = [line.strip() for line in workflow.splitlines() if "curl" in line and "memory_search" in line]
    check("the search the CI workflow makes after restarting Compose finds the quick start's memory",
          lambda: sh(here(searches[0]))[0] == 0, searches)
    status, listing = op("namespace_list")
    check("the python example deleted its namespace",
          lambda: not [n for n in listing["namespaces"] if n["name"].startswith("example-agent-")], listing)


def part_http():
    section("errors over HTTP")
    status, a = op("memory_add", {"contnet": "x"})
    check("an unknown field is refused and the valid ones are listed",
          lambda: status == 400 and a["error"]["code"] == "invalid_argument" and "content" in a["error"]["details"]["valid_fields"], a)
    status, a = op("memory_serach", {})
    check("an unknown operation is 404 and suggests the nearest one", lambda: status == 404 and "memory_search" in a["error"]["message"], (status, a))
    status, a = op("state_put", {"namespace": "bad.", "key": "k", "value": 1})
    check("a namespace ending in a dot is refused", lambda: status == 400 and a["error"]["code"] == "invalid_argument", (status, a))
    deep = ('{"key":"k","value":' + "[" * 150 + "]" * 150 + "}").encode()
    status, raw = request("POST", "/v1/state_put", deep, {"Content-Type": "application/json"})
    a = parse(raw)
    check("JSON nested 150 levels deep is refused",
          lambda: status == 400 and a["error"]["code"] == "invalid_argument" and "nest" in a["error"]["message"], (status, raw[:300]))
    status, a = op("state_put", {"namespace": "ghost", "key": "k", "value": 1, "if_version": 7})
    check("compare-and-swap against a missing document is 409 version_conflict",
          lambda: status == 409 and a["error"]["code"] == "version_conflict", (status, a))
    status, a = op("namespace_list")
    check("that refused first write left no namespace behind", lambda: "ghost" not in [n["name"] for n in a["namespaces"]], a)
    status, a = op("memory_add", {"namespace": "vec", "content": "x", "embedding": [1, 0, 0]})
    check("a client vector of the wrong size is refused with the size expected",
          lambda: status == 400 and a["error"]["details"]["expected_dimensions"] == 256, (status, a))
    status, raw = request("POST", "/v1/namespace_list", b"{}", {"Content-Type": "application/json", "Origin": "https://evil.example"})
    check("a request from a web page's origin is 403", status == 403 and b"HOLDFAST_ALLOWED_ORIGINS" in raw, (status, raw))
    status, raw = request("POST", "/v1/memory_add", b"{not json", {"Content-Type": "application/json"})
    a = parse(raw)
    check("a body that is not JSON is 400 invalid_argument", lambda: status == 400 and a["error"]["code"] == "invalid_argument", (status, raw))
    status, raw = request("GET", "/v1/memory_search")
    a = parse(raw)
    check("GET on an operation is 405 and says to POST", lambda: status == 405 and "POST" in a["error"]["message"], (status, raw))
    status, raw = request("POST", "/v1/memory_add", b'{"content": "sent the way curl -d sends it", "namespace": "curl"}',
                          {"Content-Type": "application/x-www-form-urlencoded"})
    a = parse(raw)
    check("a body sent the way plain `curl -d` sends it is accepted", lambda: status == 200 and a["memory"]["id"].startswith("mem_"), (status, raw))
    status, a = op("state_get", {"key": "nope", "namespace": "curl"})
    check("a missing document is 404 not_found", lambda: status == 404 and a["error"]["code"] == "not_found", (status, a))
    event = {"type": "note", "id": "evt-e2e-1", "namespace": "curl"}
    first, second = op("event_append", event), op("event_append", event)
    check("an event with a caller-chosen id is stored once; the retry is 409 already_exists",
          lambda: first[0] == 200 and first[1]["event"]["id"] == "evt-e2e-1" and second[0] == 409
          and second[1]["error"]["code"] == "already_exists", (first, second))
    status, a = op("memory_add", {"content": "x" * (70 * 1024), "namespace": "curl"})
    check("memory text over 64 KiB is refused", lambda: status in (400, 413) and "error" in a, (status, a))


def part_mcp_legacy(core):
    section("MCP over HTTP: the handshake current clients use")
    hello = {"capabilities": {}, "clientInfo": {"name": "e2e", "version": "0"}}
    for version in LEGACY_VERSIONS:
        status, a, raw = mcp("initialize", dict(hello, protocolVersion=version))
        check(f"initialize agrees on {version} and carries instructions",
              lambda: status == 200 and a["result"]["protocolVersion"] == version and a["result"]["serverInfo"]["name"] == "holdfast"
              and "tools" in a["result"]["capabilities"] and "context_get" in a["result"]["instructions"], raw[:400])
    status, a, raw = mcp("initialize", dict(hello, protocolVersion="1999-01-01"))
    check("initialize with an unknown version is answered with one the server speaks",
          lambda: a["result"]["protocolVersion"] in LEGACY_VERSIONS, raw[:300])
    status, a, raw = mcp("notifications/initialized", id=None)
    check("a notification is accepted with 202 and no body", status == 202 and raw == "", (status, raw))
    status, a, raw = mcp("ping")
    check("ping", lambda: status == 200 and a["result"] == {}, raw)
    status, a, raw = mcp("tools/list", headers={"MCP-Protocol-Version": "2025-06-18"})
    check("tools/list offers exactly the 12 core operations, each with an object schema",
          lambda: tool_names(a) == core and all(t["inputSchema"]["type"] == "object" for t in a["result"]["tools"]), raw[:300])
    status, a, raw = mcp("tools/call", {"name": "memory_add", "arguments": {"content": "written over MCP", "namespace": "mcp"}})
    check("tools/call memory_add stores a memory", lambda: tool(a)[0] is False and tool(a)[1]["memory"]["id"].startswith("mem_"), raw[:400])
    search = {"name": "memory_search", "arguments": {"query": "written"}}
    status, a, raw = mcp("tools/call", search, query="?namespace=mcp")
    check("?namespace= on the URL is the connection's default namespace",
          lambda: tool(a)[1]["memories"][0]["content"] == "written over MCP", raw[:400])
    status, a, raw = mcp("tools/call", search)
    check("without it, the same search runs in the default namespace",
          lambda: all(m["content"] != "written over MCP" for m in tool(a)[1]["memories"]), raw[:400])
    status, a, raw = mcp("tools/call", {"name": "state_get", "arguments": {"key": "nope"}})
    check("a failed tool call is a result with isError and the error object",
          lambda: tool(a)[0] is True and tool(a)[1]["error"]["code"] == "not_found", raw[:400])
    status, a, raw = mcp("tools/call", {"name": "namespace_delete", "arguments": {"namespace": "mcp", "confirm": "mcp"}})
    check("a tool outside the offered set cannot be called", lambda: a["error"]["code"] == -32602 and "namespace_delete" in a["error"]["message"], raw[:300])
    status, a = op("namespace_stats", {"namespace": "mcp"})
    check("... and the namespace it aimed at is untouched", lambda: a["exists"] is True and a["memories"] == 1, a)
    status, a, raw = mcp("resources/list")
    check("a method the server does not have is a JSON-RPC method-not-found", lambda: a["error"]["code"] == -32601, raw[:300])
    status, raw = request("GET", "/mcp")
    check("GET /mcp is 405: the server never opens a stream of its own", status == 405, (status, raw[:200]))

    section("examples/mcp.md, as printed")
    for line, body in curls("examples/mcp.md"):
        rc, out = sh(here(body))
        a = parse(out)
        if "tools/list" in body:
            check(f"examples/mcp.md:{line} lists the 12 core tools", lambda: tool_names(a) == core, out[:300])
        else:
            check(f"examples/mcp.md:{line} calls a tool", lambda: tool(a)[0] is False and "memories" in tool(a)[1], out[:300])


def part_mcp_modern(core):
    section(f"MCP over HTTP: revision {MODERN}")
    status, a, raw = mcp("server/discover")
    check("server/discover needs no headers and returns versions, capabilities and instructions",
          lambda: status == 200 and MODERN in a["result"]["supportedVersions"] and "tools" in a["result"]["capabilities"]
          and "context_get" in a["result"]["instructions"], raw[:400])
    status, a, raw = mcp("tools/list", modern=True)
    check("tools/list returns the 12 core tools as a complete result",
          lambda: status == 200 and tool_names(a) == core and a["result"]["resultType"] == "complete", raw[:300])
    put = {"name": "state_put", "arguments": {"key": "k", "value": {"a": 1}, "namespace": "mcp"}}
    status, a, raw = mcp("tools/call", put, modern=True, name="state_put")
    check("tools/call state_put writes version 1",
          lambda: status == 200 and tool(a)[0] is False and tool(a)[1]["document"]["version"] == 1, raw[:500])
    status, a = op("namespace_stats", {"namespace": "mcp"})
    check("that write is in the namespace: seq 3 after the vector space, the memory and the document",
          lambda: a["seq"] == 3 and a["state_docs"] == 1, a)
    status, a, raw = mcp("tools/call", put, modern=True, headers={"Mcp-Method": "tools/list"})
    check("headers that disagree with the body are refused with 400", lambda: status == 400 and "error" in a, (status, raw[:300]))
    status, a, raw = mcp("tools/call", put, modern=True)
    check("tools/call without the Mcp-Name header is refused with 400", lambda: status == 400 and "error" in a, (status, raw[:300]))
    status, a, raw = mcp("tools/list", headers={"MCP-Protocol-Version": MODERN, "Mcp-Method": "tools/list"})
    check("the modern header without _meta is refused with 400", lambda: status == 400 and "error" in a, (status, raw[:300]))
    status, a = op("namespace_stats", {"namespace": "mcp"})
    check("none of the refused calls wrote anything", lambda: a["seq"] == 3, a)

    section("MCP tool sets: the server's setting is a ceiling")
    status, a, raw = mcp("tools/list", query="?tools=core")
    check("?tools=core is allowed on a core server", lambda: status == 200 and tool_names(a) == core, raw[:200])
    for wanted in ("all", "admin"):
        status, a, raw = mcp("tools/list", query="?tools=" + wanted)
        check(f"?tools={wanted} is refused with 403 and says why",
              status == 403 and "at most" in raw and "HOLDFAST_MCP_TOOLS" in raw, (status, raw[:300]))
    status, a, raw = mcp("tools/list", query="?tools=everything")
    check("?tools= with an unknown value is refused", status in (400, 403), (status, raw[:300]))


def part_stdio(core, everything):
    section("MCP over stdio")
    hello = {"jsonrpc": "2.0", "id": 1, "method": "initialize",
             "params": {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "e2e", "version": "0"}}}
    ready = {"jsonrpc": "2.0", "method": "notifications/initialized"}
    listing = {"jsonrpc": "2.0", "id": 2, "method": "tools/list"}

    def call(name, arguments):
        return {"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": {"name": name, "arguments": arguments}}

    rc, lines, out, err = stdio(["--url", url, "--namespace", "mcp"], [hello, ready, listing, call("memory_search", {"query": "written"})])
    check("the relay answers initialize, tools/list and tools/call, and nothing for the notification",
          lambda: rc == 0 and len(lines) == 3 and lines[0]["result"]["serverInfo"]["name"] == "holdfast"
          and tool_names(lines[1]) == core and tool(lines[2])[1]["memories"][0]["content"] == "written over MCP",
          (rc, out[:500], err[:300]))
    rc, lines, out, err = stdio(["--url", url, "--tools", "admin"], [listing])
    check("the relay explains a refused tool set", "at most" in out + err and "HOLDFAST_MCP_TOOLS" in out + err, (rc, out[:400], err[:400]))
    rc, lines, out, err = stdio(["--url", "http://127.0.0.1:9"], [listing])
    check("the relay says so when no server answers", "127.0.0.1:9" in out + err, (rc, out[:400], err[:400]))

    own = os.path.join(WORK, "stdio-data")
    rc, lines, out, err = stdio(["--data", own, "--tools", "admin"], [hello, listing, call("memory_add", {"content": "kept by the stdio server"})])
    check("holdfast mcp --data serves all 26 tools from its own directory and stores a memory",
          lambda: rc == 0 and tool_names(lines[1]) == everything and tool(lines[2])[0] is False, (rc, out[:400], err[:300]))
    rc, lines, out, err = stdio(["--data", own], [listing, call("memory_search", {"query": "kept"})])
    check("a second run on that directory finds the memory, and offers the core set by default",
          lambda: tool_names(lines[0]) == core and tool(lines[1])[1]["memories"][0]["content"] == "kept by the stdio server",
          (rc, out[:400], err[:300]))
    rc, lines, out, err = stdio(["--data", DATA], [listing])
    check("a data directory that the server has open is refused, with advice", rc != 0 and "holdfast serve" in out + err, (rc, out[:300], err[:400]))


def part_cli():
    section("the CLI against the server")
    env = {"HOLDFAST_URL": url}
    rc, out, err = cli("state_put", "--namespace", "cli", "--key", "plan", "--value", '{"step":1}', env=env)
    check("an operation command writes", lambda: rc == 0 and parse(out)["document"]["version"] == 1, (rc, out, err))
    rc, out, err = cli("state_get", "--namespace", "cli", "--key", "plan", env=env)
    check("... and reads it back", lambda: rc == 0 and parse(out)["document"]["value"] == {"step": 1}, (rc, out, err))
    rc, out, err = cli("namespace_stats", "--url", url, "--namespace", "cli")
    check("--url works in place of HOLDFAST_URL", lambda: rc == 0 and parse(out)["state_docs"] == 1, (rc, out, err))
    rc, out, err = cli("memory_add", "--namespace", "cli", "--content", "Ada likes tea",
                       "--entities", '[{"type":"person","name":"Ada"}]', env=env)
    check("a flag that takes JSON", lambda: rc == 0 and len(parse(out)["memory"]["entities"]) == 1, (rc, out, err))
    rc, out, err = cli("state_get", "--namespace", "cli", "--key", "nope", env=env)
    check("a failed call exits non-zero and names the error", rc != 0 and "not_found" in out + err, (rc, out, err))
    rc, out, err = cli("memory_add", "--namespace", "cli", "--contnet", "x", env=env)
    check("a mistyped flag is refused", rc != 0 and "contnet" in out + err, (rc, out, err))
    rc, out, err = cli("memory_search", "--help")
    check("--help for an operation lists its fields", rc == 0 and "--query" in out + err and "--limit" in out + err, (rc, (out + err)[:200]))
    rc, out, err = cli("state_put", "--data", os.path.join(WORK, "cli-data"), "--key", "local", "--value", "1")
    check("--data opens a directory directly, with no server", lambda: rc == 0 and parse(out)["document"]["version"] == 1, (rc, out, err))
    status, raw = request("GET", "/metrics")
    text = raw.decode()
    check("GET /metrics counts operations by outcome",
          status == 200 and 'holdfast_operations_total{operation="memory_add",code="ok"}' in text and "holdfast_namespaces" in text, text[:300])


def part_restart(server, log):
    section("shutdown and restart")
    names = ["default", "mcp", "cli", "curl", "guide"]
    before = {n: op("namespace_stats", {"namespace": n})[1] for n in names}
    found = op("memory_search", {"namespace": "mcp", "query": "written"})[1]
    rc = stop(server)
    check("SIGTERM stops the server with exit code 0", rc == 0, rc)
    check("the shutdown is logged", "shutting down" in open(log).read(), open(log).read()[-400:])
    server = start(os.path.join(WORK, "server-restarted.log"))
    after = {n: op("namespace_stats", {"namespace": n})[1] for n in names}
    # The shutdown wrote a snapshot of each namespace, which is the only difference.
    snapshots = {n: after[n].pop("snapshot_seq", None) for n in names}
    for n in names:
        before[n].pop("snapshot_seq", None)
    check("every namespace reports the same statistics after the restart", before == after,
          lambda: next((before[n], after[n]) for n in names if before[n] != after[n]))
    check("the shutdown wrote a snapshot of every namespace, so the restart replayed nothing",
          all(snapshots[n] == after[n]["seq"] for n in names), snapshots)
    again = op("memory_search", {"namespace": "mcp", "query": "written"})[1]
    check("search returns the same hit with the same scores: the indexes are rebuilt from the log",
          lambda: again["memories"] == found["memories"] and len(again["memories"]) == 1, (found, again))
    status, a = op("namespace_stats", {"namespace": "mcp", "as_of_seq": 1})
    check("time travel works across the restart", lambda: a["seq"] == 1 and a["memories"] == 0, a)

    section("kill -9 in the middle of writing")
    acknowledged = sum(op("state_put", {"namespace": "crash", "collection": "c", "key": f"k{i}", "value": {"i": i}})[0] == 200
                       for i in range(60))
    status, a = op("memory_add", {"namespace": "crash", "content": "the last acknowledged write before the crash"})
    last = (a or {}).get("memory", {}).get("seq")
    server.send_signal(signal.SIGKILL)
    server.wait(timeout=20)
    running.remove(server)
    log = os.path.join(WORK, "server-after-kill.log")
    server = start(log)
    status, a = op("namespace_stats", {"namespace": "crash"})
    check("all 60 acknowledged documents and the final memory survive SIGKILL",
          lambda: acknowledged == 60 and a["state_docs"] == 60 and a["memories"] == 1 and a["seq"] == last, (acknowledged, last, a))
    status, a = op("state_get", {"namespace": "crash", "collection": "c", "key": "k59"})
    check("the last document reads back intact", lambda: a["document"]["value"] == {"i": 59}, a)
    check("the restart after the crash logs no error", "level=ERROR" not in open(log).read(), open(log).read()[:600])
    check("the server stops cleanly after recovering", stop(server) == 0)


def part_compaction():
    section("snapshots and compaction, and kill -9 while they run")
    data = os.path.join(WORK, "data-compaction")
    settings = {"HOLDFAST_SNAPSHOT_EVERY": "7", "HOLDFAST_RETAIN_RECORDS": "20"}
    ns = "compact"
    acked = {}  # key -> value of every acknowledged write
    lock = threading.Lock()

    def writer(w, start, stop_event):
        # Each writer has keys of its own and writes ever larger values, so
        # a key's value can only grow.
        i = start
        while not stop_event.is_set():
            key = f"w{w}-k{i % 50}"
            try:
                status, _ = op("state_put", {"namespace": ns, "key": key, "value": {"i": i}})
            except OSError:
                return  # the server is gone
            if status == 200:
                with lock:
                    acked[key] = i
            i += 1

    def compactor(stop_event):
        while not stop_event.is_set():
            try:
                op("namespace_compact", {"namespace": ns})
            except OSError:
                return

    log = os.path.join(WORK, "server-compaction-0.log")
    server = start(log, data=data, **settings)
    survived, rounds, errors = True, 8, []
    for r in range(rounds):
        stop_event = threading.Event()
        threads = [threading.Thread(target=writer, args=(w, r * 1_000_000, stop_event)) for w in range(3)]
        threads.append(threading.Thread(target=compactor, args=(stop_event,)))
        for t in threads:
            t.start()
        time.sleep(0.15 + 0.05 * r)
        server.send_signal(signal.SIGKILL)
        server.wait(timeout=20)
        running.remove(server)
        stop_event.set()
        for t in threads:
            t.join()
        log = os.path.join(WORK, f"server-compaction-{r + 1}.log")
        server = start(log, data=data, **settings)
        if "level=ERROR" in open(log).read():
            errors.append(open(log).read()[:600])
        for key, value in sorted(acked.items()):
            status, a = op("state_get", {"namespace": ns, "key": key})
            # A write sent before the kill may have landed without being
            # acknowledged, so the value read back may be newer, never older.
            got = (a or {}).get("document", {}).get("value", {}).get("i", -1) if status == 200 else -1
            if got < value:
                survived = False
                errors.append((r, key, value, status, a))
                break
    status, stats = op("namespace_stats", {"namespace": ns})
    check(f"every acknowledged write survives {rounds} kills while snapshots are written and logs compacted",
          survived and len(acked) > 0, (len(acked), errors[:3]))
    check("the restarts after those kills log no error", not errors, errors[:1])
    check("compaction ran: namespace_stats reports a snapshot and the oldest point kept",
          lambda: stats["snapshot_seq"] > 0 and stats["oldest_seq"] > 0 and stats["oldest_time"], stats)
    status, a = op("namespace_stats", {"namespace": ns, "as_of_seq": 1})
    check("time travel before the oldest point kept fails with the documented error",
          lambda: status == 400 and a["error"]["code"] == "invalid_argument" and
          a["error"]["details"]["oldest_seq"] == stats["oldest_seq"] and "compaction" in a["error"]["message"], a)
    status, a = op("namespace_stats", {"namespace": ns, "as_of_seq": stats["oldest_seq"]})
    check("time travel at the oldest point kept works", lambda: status == 200 and a["seq"] == stats["oldest_seq"], a)
    status, a = op("log_read", {"namespace": ns, "after_seq": 0})
    check("log_read before the oldest record kept fails and names it",
          lambda: status == 400 and a["error"]["details"]["oldest_seq"] > 1, a)

    secret = "e2e-secret-" + secrets.token_hex(8)
    status, a = op("memory_add", {"namespace": ns, "content": "the code is " + secret})
    op("memory_delete", {"namespace": ns, "id": a["memory"]["id"]})
    nsdir = os.path.join(data, "namespaces", ns)

    def on_disk():
        """Files of the namespace that contain the secret. A background snapshot
        may finish (its .tmp file renamed) or be cleaned up between listing the
        directory and reading a file; a file that is gone holds nothing. A .tmp
        that is still there is read like any other file."""
        found = []
        for f in os.listdir(nsdir):
            try:
                with open(os.path.join(nsdir, f), "rb") as fh:
                    if secret.encode() in fh.read():
                        found.append(f)
            except FileNotFoundError:
                pass
        return found
    check("a deleted memory is still in the log before compaction passes it", on_disk(), os.listdir(nsdir))
    for _ in range(3):
        for i in range(25):
            op("event_append", {"namespace": ns, "type": "tick"})
        op("namespace_compact", {"namespace": ns})
    check("after compaction has passed it, the deleted memory is in no file of the namespace", not on_disk(), on_disk())
    check("the server stops cleanly", stop(server) == 0)


def part_keys(core, everything):
    section("a server that requires API keys")
    key = secrets.token_hex(16)
    log = os.path.join(WORK, "server-keys.log")
    server = start(log, HOLDFAST_API_KEYS="e2e:" + key, HOLDFAST_MCP_TOOLS="admin")
    status, a = op("namespace_list")
    check("without a key: 401 unauthenticated", lambda: status == 401 and a["error"]["code"] == "unauthenticated", (status, a))
    status, a = op("namespace_list", key="not-the-key")
    check("with a wrong key: 401", lambda: status == 401 and a["error"]["code"] == "unauthenticated", (status, a))
    status, a = op("namespace_list", key=key)
    check("with the key: 200", lambda: status == 200 and "mcp" in [n["name"] for n in a["namespaces"]], (status, a))
    for path, want in (("/healthz", 200), ("/readyz", 200), ("/", 200), ("/metrics", 401), ("/v1/operations", 401), ("/v1/openapi.json", 401)):
        status, raw = request("GET", path)
        check(f"GET {path} without a key is {want}", status == want, (status, raw[:200]))
    status, a, raw = mcp("tools/list")
    check("MCP without a key: 401", status == 401, (status, raw[:300]))
    status, a, raw = mcp("tools/list", key=key)
    check("on a server set to admin, a connection gets all 26 tools by default", lambda: status == 200 and tool_names(a) == everything, raw[:200])
    status, a, raw = mcp("tools/list", key=key, query="?tools=core")
    check("... and can narrow itself to the core set", lambda: tool_names(a) == core, raw[:200])
    mcp("tools/call", {"name": "state_put", "arguments": {"key": "who", "value": 1, "namespace": "audit"}}, key=key)
    status, a = op("log_read", {"namespace": "audit"}, key=key)
    check("the log names the key that made a change (actor key:e2e)",
          lambda: a["records"][-1]["op"] == "state.put" and a["records"][-1]["actor"] == "key:e2e", a)
    listing = {"jsonrpc": "2.0", "id": 2, "method": "tools/list"}
    rc, lines, out, err = stdio(["--url", url], [listing], env={"HOLDFAST_API_KEY": key})
    check("the relay sends the key it reads from HOLDFAST_API_KEY", lambda: tool_names(lines[0]) == everything, (rc, out[:300], err[:300]))
    rc, lines, out, err = stdio(["--url", url], [listing])
    check("the relay without a key reports the 401", "401" in out + err, (rc, out[:300], err[:300]))
    rc, out, err = cli("namespace_list", env={"HOLDFAST_URL": url, "HOLDFAST_API_KEY": key})
    check("the CLI sends the key it reads from HOLDFAST_API_KEY", rc == 0 and '"mcp"' in out, (rc, out[:200], err[:200]))
    rc, out, err = cli("namespace_list", env={"HOLDFAST_URL": url})
    check("the CLI without a key fails with unauthenticated", rc != 0 and "unauthenticated" in out + err, (rc, out[:200], err[:200]))
    part_examples({"HOLDFAST_URL": url, "HOLDFAST_API_KEY": key}, ", with the key")
    rc = stop(server)
    text = open(log).read()
    check("the key never appears in the server's log", key not in text and "api_keys=true" in text,
          "the key is in the log" if key in text else text[:300])
    check("the keyed server stops cleanly", rc == 0, rc)


def part_defaults():
    """Nothing is told where the server is: every address, URL and flag is at its default."""
    global url
    section(f"defaults as shipped: the Compose file's environment, on localhost:{DEFAULT_PORT}")
    env = compose_environment()
    documented = set(readme_settings()) - NOT_IN_COMPOSE
    check(f"docker-compose.yml passes the {len(documented)} settings the README lists (all but the address and data directory), each with a default",
          lambda: set(env) == documented, {"missing": sorted(documented - set(env)), "not in the README": sorted(set(env) - documented)})
    example = open(os.path.join(ROOT, ".env.example"), encoding="utf-8").read()
    check(".env.example mentions every setting Compose passes",
          lambda: all(re.search(rf"^#? ?{name}=", example, flags=re.M) for name in env),
          [name for name in sorted(env) if not re.search(rf"^#? ?{name}=", example, flags=re.M)])
    check("Compose's defaults are the shipped ones",
          lambda: env["HOLDFAST_FSYNC"] == "always" and env["HOLDFAST_RETAIN_FOR"] == "all" and env["HOLDFAST_MCP_TOOLS"] == "core" and env["HOLDFAST_EMBEDDER"] == "hash" and env["HOLDFAST_API_KEYS"] == "", env)
    if not port_free(DEFAULT_PORT):
        print(f"        skipped: port {DEFAULT_PORT} is in use on this machine")
        return
    saved, url = url, f"http://127.0.0.1:{DEFAULT_PORT}"
    try:
        log = os.path.join(WORK, "server-defaults.log")
        server = start(log, addr=None, data=os.path.join(WORK, "defaults-data"), **env)
        text = open(log).read()
        check("with those values, several of them empty, the server starts on its default address",
              f"api=http://127.0.0.1:{DEFAULT_PORT}/v1" in text and "embedder=hash-v1:256" in text and "api_keys=false" in text, text[:500])
        rc, out, err = cli("healthcheck")
        check("holdfast healthcheck with no arguments, which is the image's HEALTHCHECK, exits 0", rc == 0, (rc, out, err))
        works = [body for line, body in curls("README.md") if "error" not in (parse(sh(body)[1]) or {"error": 1})]
        check("the README's five curl commands work exactly as printed", len(works) == 5, len(works))
        for line, body in blocks("README.md", "python"):
            rc, out, err = python(body)
            check("the README's python block works exactly as printed", rc == 0 and out.startswith("Ada prefers"), (out, err[-300:]))
        for line, body in blocks("README.md", "typescript"):
            rc, out, err = typescript(body)
            check("the README's typescript block works exactly as printed", rc == 0 and out.startswith("Ada prefers"), (out, err[-300:]))
        rc, out = sh("./examples/quickstart.sh")
        check("./examples/quickstart.sh with no settings", rc == 0 and "All checks passed" in out, out[-500:])
        rc, out = sh(f"{sys.executable} -B examples/python/agent_memory.py")
        check("examples/python/agent_memory.py with no settings", rc == 0 and out.strip().endswith("All checks passed."), out[-500:])
        rc, out = sh("node examples/typescript/agent_memory.ts")
        check("examples/typescript/agent_memory.ts with no settings", rc == 0 and out.strip().endswith("All checks passed."), out[-500:])
        rc, out, err = cli("memory_search", "--query", "what is the staging database called?", "--limit", "1")
        check("the CLI with no settings finds the quick start's memory",
              lambda: rc == 0 and "pg-stage-2" in parse(out)["memories"][0]["content"], (rc, out[:300], err[:300]))
        for line, body in curls("examples/mcp.md"):
            rc, out = sh(body)
            check(f"examples/mcp.md:{line} works exactly as printed", lambda: rc == 0 and "result" in parse(out), out[:300])
        rc, lines, out, err = stdio(["--url", f"http://localhost:{DEFAULT_PORT}", "--namespace", "my-project"],
                                    [{"jsonrpc": "2.0", "id": 2, "method": "tools/list"}])
        check("the relay with the arguments examples/mcp.md gives", lambda: len(tool_names(lines[0])) == 12, (rc, out[:300], err[:300]))
        check("that server stops cleanly", stop(server) == 0)
    finally:
        url = saved


def main():
    if not os.path.exists(BIN):
        sys.exit(f"{BIN} does not exist; run `make build` first (or `make e2e`, which does).")
    log = os.path.join(WORK, "server.log")
    server = start(log)
    core, everything = part_basics(log)
    part_documentation()
    part_examples({"HOLDFAST_URL": url})
    part_sdks()
    part_ci()
    part_http()
    part_mcp_legacy(core)
    part_mcp_modern(core)
    part_stdio(core, everything)
    part_cli()
    part_restart(server, log)
    part_compaction()
    part_keys(core, everything)
    part_defaults()


if __name__ == "__main__":
    stopped = None
    try:
        main()
    except SystemExit as e:  # raised with a message when the run cannot go on
        stopped = e.code
    finally:
        for process in running:
            process.kill()
    print(f"\npassed {passed}, failed {len(failed)}")
    for label in failed:
        print(f"  failed: {label}")
    if stopped:
        print(f"stopped early: {stopped}")
    if failed or stopped or os.environ.get("E2E_KEEP"):
        print(f"server logs and data are in {WORK}")
    else:
        shutil.rmtree(WORK, ignore_errors=True)
    sys.exit(1 if failed or stopped else 0)
