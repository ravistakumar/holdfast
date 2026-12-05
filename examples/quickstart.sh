#!/usr/bin/env bash
#
# A five-minute tour of Holdfast over plain HTTP. Needs only curl.
#
#   docker compose up -d          # or: go run ./cmd/holdfast serve
#   ./examples/quickstart.sh
#
# Every operation is POST /v1/<operation> with a JSON object, and answers with
# a JSON object. The script checks each answer, so it also serves as a smoke
# test: it exits non-zero if the server does not behave as described.
#
# Settings: HOLDFAST_URL (default http://localhost:4653), HOLDFAST_API_KEY.

set -euo pipefail

URL="${HOLDFAST_URL:-http://localhost:4653}"
KEY="${HOLDFAST_API_KEY:-}"

# call <operation> <json>: run an operation, print the exchange, keep the
# response in $REPLY.
call() {
  echo "  POST /v1/$1  $2"
  REPLY="$(curl -sS ${KEY:+-H "Authorization: Bearer $KEY"} -H 'Content-Type: application/json' -d "$2" "$URL/v1/$1")"
  echo "  -> $REPLY"
  echo
}

# expect <text>: fail unless the last response contains the text.
expect() {
  if [[ "$REPLY" != *"$1"* ]]; then
    echo "FAILED: expected the response to contain: $1" >&2
    exit 1
  fi
}

# field <name>: the first value of a string or number field in the last response.
field() {
  sed -n "s/.*\"$1\":\"\{0,1\}\([^\",}]*\).*/\1/p" <<<"$REPLY" | head -n 1
}

step() { printf '\n== %s\n\n' "$1"; }

if ! curl -fsS "$URL/healthz" >/dev/null; then
  echo "No Holdfast server at $URL. Start one with: docker compose up -d" >&2
  exit 1
fi

step "1. Remember things: memories are text, found again by meaning and keywords"

call memory_add '{"content": "Ada prefers TypeScript for new services", "kind": "preference", "entities": [{"type": "person", "name": "Ada"}]}'
expect '"id":"mem_'
ADA_MEMORY="$(field id)"

call memory_add '{"content": "The staging database is called pg-stage-2 and is reset every Sunday night", "kind": "fact", "metadata": {"project": "atlas"}}'
call memory_add '{"content": "Deploys to production need a second approval since the March incident", "kind": "decision", "metadata": {"project": "atlas"}}'

call memory_search '{"query": "what is the staging database called?", "limit": 2}'
expect 'pg-stage-2'

call memory_search '{"query": "production deploys", "filter": {"project": "atlas"}, "kind": "decision"}'
expect 'second approval'

step "2. Correct a memory instead of contradicting it"

call memory_update "{\"id\": \"$ADA_MEMORY\", \"content\": \"Ada prefers TypeScript for front ends and Go for new services\"}"
expect 'Go for new services'

step "3. Keep state: versioned JSON documents with compare-and-swap"

call state_put '{"collection": "tasks", "key": "onboarding", "value": {"status": "running", "step": 1}}'
expect '"version":'
VERSION="$(field version)"
FIRST_SEQ="$(field seq)"

call state_put "{\"collection\": \"tasks\", \"key\": \"onboarding\", \"value\": {\"step\": 2}, \"merge\": true, \"if_version\": $VERSION}"
expect '"step":2'
expect '"status":"running"'

echo "  A writer holding a stale version loses, and is told the current one:"
call state_put "{\"collection\": \"tasks\", \"key\": \"onboarding\", \"value\": {\"step\": 99}, \"if_version\": $VERSION}"
expect '"code":"version_conflict"'
expect '"current_version":'

step "4. Record what happened: an append-only timeline of events"

call event_append '{"type": "tool_call", "session": "run-1", "tool": "web_search", "status": "ok", "duration_ms": 412, "payload": {"query": "holdfast quick start"}}'
expect '"id":"evt_'
CAUSE="$(field id)"
call event_append "{\"type\": \"message\", \"session\": \"run-1\", \"actor\": \"assistant\", \"parent_id\": \"$CAUSE\", \"payload\": {\"text\": \"Found the docs.\"}, \"entities\": [{\"type\": \"person\", \"name\": \"Ada\"}]}"
call event_list '{"session": "run-1", "order": "asc"}'
expect 'web_search'

step "5. Entities: one canonical record per person, project or thing"

call entity_resolve '{"type": "person", "name": "ada"}'
expect '"created":false'
expect '"name":"Ada"'

step "6. Everything a task needs, in one call"

call context_get '{"query": "which language should the new service use?", "session": "run-1", "collection": "tasks", "keys": ["onboarding"]}'
expect '"memories":['
expect '"events":['
expect '"state":['
expect 'Go for new services'

step "7. Time travel: read anything as it was"

call state_get "{\"collection\": \"tasks\", \"key\": \"onboarding\", \"as_of_seq\": $FIRST_SEQ}"
expect '"step":1'

step "8. The log: every change, in order, with complete images"

call log_read '{"limit": 2}'
expect '"records":['
expect '"next_after_seq":'

echo "All checks passed. Next: docs/api.md lists every operation; docs/agent-guide.md shows how to connect an agent."
