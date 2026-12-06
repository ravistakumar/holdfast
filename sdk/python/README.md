# Holdfast for Python

A typed client for [Holdfast](https://github.com/ravistakumar/holdfast), the durable memory and state
engine for AI agents. Python 3.9+, standard library only.

```bash
pip install ./sdk/python        # from the root of a clone of the repository
```

pip fetches setuptools 61 or newer to build the package, so this needs
network access unless that is already installed. With no install at all,
`PYTHONPATH=sdk/python` makes `import holdfast` work: the client is
standard-library Python.

The distribution is called `holdfast-sdk`; the module you import is `holdfast`.
The `holdfast` package on PyPI is an unrelated project.

```python
from holdfast import Holdfast, HoldfastError

hf = Holdfast(namespace="my-agent")  # url from HOLDFAST_URL, api_key from HOLDFAST_API_KEY

memory = hf.memory_add(content="Ada prefers Go for new services.", kind="preference",
                       entities=[{"type": "person", "name": "Ada"}]).memory
for hit in hf.memory_search(query="what does Ada prefer?").memories:
    print(hit.content, hit.score)

hf.update_state("plans", "launch", lambda plan: {**(plan or {}), "step": 2})

try:
    hf.state_get(key="missing")
except HoldfastError as error:
    print(error.code, error.message)   # not_found ...
```

- **Every operation is a method** of the same name with keyword arguments,
  documented from the server's own descriptions. Arguments left at `None` are
  not sent. `entity_merge`'s `from` is spelled `from_`.
- **Results are dataclasses** shaped like the JSON answer: `memory_add`
  returns a `MemoryAddResult` whose `.memory` is a `Memory`; `state_get`
  returns `.document`, a `StateDoc`. Timestamps are RFC 3339 strings; a
  timezone-aware `datetime` is accepted wherever one is passed in.
- **`namespace`** given to the constructor applies to every call that does not
  name one (`namespace_delete` always needs it explicitly).
- **`HoldfastError`** has `code` (branch on it), `message`, `details` and the
  HTTP `status`. An unreachable server raises it with code `unavailable`.
- **`update_state(collection, key, fn)`** reads a state document, calls `fn`
  with its value (`None` if it does not exist) and writes the result back with
  compare-and-swap, retrying on `version_conflict`.
- **`call(operation, arguments)`** runs an operation by name and returns the
  raw JSON, for tools chosen by a model at run time.

`holdfast/_generated.py` is generated from the server's operation registry by
`make sdk`; do not edit it. The tests run against a live server, from this directory (`sdk/python`):

```bash
HOLDFAST_URL=http://localhost:4653 python3 -m unittest discover -s tests -v
```
