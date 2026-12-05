"""Holdfast: durable memory and state for AI agents. A typed client.

    from holdfast import Holdfast, HoldfastError

    hf = Holdfast(namespace="my-agent")          # HOLDFAST_URL, HOLDFAST_API_KEY
    hf.memory_add(content="Ada prefers TypeScript for new services.")
    for hit in hf.memory_search(query="what does Ada like?").memories:
        print(hit.content)

Every operation of the server is a method of the same name. Results are typed
records whose fields are those of the JSON the server answers with: a single
record sits under a field named for what it is (``.memory``, ``.document``,
``.event``, ``.entity``), a list under the plural.
"""

from ._generated import *  # noqa: F401,F403  (records and results)
from ._generated import __all__ as _generated_all
from .client import DEFAULT_URL, Holdfast, HoldfastError

__version__ = "0.1.0"

__all__ = ["DEFAULT_URL", "Holdfast", "HoldfastError", "__version__", *_generated_all]
