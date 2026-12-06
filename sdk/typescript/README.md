# Holdfast for TypeScript

A typed client for [Holdfast](https://github.com/ravistakumar/holdfast), the durable memory and state
engine for AI agents. ESM, no runtime dependencies: it needs only a global
`fetch`, so it runs on Node 20+, Deno, Bun, browsers and edge runtimes.

```bash
# not on npm yet (the npm package "holdfast" is unrelated): build it in a clone, then install it from there
(cd sdk/typescript && npm install && npm run build)
npm install /path/to/holdfast/sdk/typescript
```

```typescript
import { Holdfast, HoldfastError } from "holdfast-sdk";

const hf = new Holdfast({ namespace: "my-agent" }); // url: HOLDFAST_URL, apiKey: HOLDFAST_API_KEY

const { memory } = await hf.memoryAdd({
  content: "Ada prefers Go for new services.",
  kind: "preference",
  entities: [{ type: "person", name: "Ada" }],
});
const { memories } = await hf.memorySearch({ query: "what does Ada prefer?" });

await hf.updateState<{ step: number }>("plans", "launch", (plan) => ({ ...plan, step: 2 }));

try {
  await hf.stateGet({ key: "missing" });
} catch (error) {
  if (error instanceof HoldfastError) console.log(error.code, error.message); // not_found ...
}
```

- **Every operation is a method**, camelCased (`memory_add` is `memoryAdd`),
  taking one object whose fields are those of the JSON API (snake_case, as
  the server reads them) and resolving to the typed answer: `memoryAdd`
  resolves to `{ memory }`, `stateGet` to `{ document }`.
- **Timestamps** are RFC 3339 strings; a `Date` is accepted wherever one is
  passed in.
- **`namespace`** given to the constructor applies to every call that does not
  name one (`namespaceDelete` always needs it explicitly).
- **`HoldfastError`** has `code` (branch on it), `message`, `details` and the
  HTTP `status`. An unreachable server rejects with code `unavailable`.
- **`updateState(collection, key, fn)`** reads a state document, calls `fn`
  with its value (`undefined` if it does not exist) and writes the result back
  with compare-and-swap, retrying on `version_conflict`.
- **`call(operation, args)`** runs an operation by name and returns the raw
  JSON, for tools chosen by a model at run time.
- **`fetch`** and **`timeoutMs`** options replace the global fetch (for a
  proxy, retries or tests) and the 30-second default timeout.

`src/generated.ts` is generated from the server's operation registry by
`make sdk`; do not edit it. The tests run against a live server and need
Node 22.18+, which runs TypeScript directly:

```bash
npm install
HOLDFAST_URL=http://localhost:4653 npm test
```
