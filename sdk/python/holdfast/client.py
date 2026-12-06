"""The hand-written part of the Holdfast client: transport, errors and helpers.

The typed methods themselves (one per operation) are generated from the
server's operation registry into _generated.py.
"""

import json
import os
import urllib.error
import urllib.request
from datetime import datetime, timezone
from typing import Any, Callable, Dict, Optional

from ._generated import Operations, StateDoc

__all__ = ["DEFAULT_URL", "Holdfast", "HoldfastError"]

#: The server address used when neither url nor HOLDFAST_URL is given.
DEFAULT_URL = "http://localhost:4653"

_VERSION = "0.1.0"


class _RefuseRedirects(urllib.request.HTTPRedirectHandler):
    """Never follow a redirect. urllib would resend the Authorization header
    to wherever the redirect points, another host included; Holdfast itself
    never redirects, so a redirect means a proxy or a wrong URL in between."""

    def redirect_request(self, req, fp, code, msg, headers, newurl):  # type: ignore[no-untyped-def]
        return None


def _build_opener(*handlers: Any) -> urllib.request.OpenerDirector:
    return urllib.request.build_opener(_RefuseRedirects, *handlers)


_OPENER = _build_opener()


class HoldfastError(Exception):
    """A failed call.

    Branch on ``code`` (for example ``not_found`` or ``version_conflict``;
    the full list is in docs/api.md). ``message`` says what was wrong and how
    to fix the call, and is written to be shown to a person or a model.
    ``details`` carries structured context when there is any. ``status`` is
    the HTTP status, or None when the server could not be reached.
    """

    def __init__(
        self,
        code: str,
        message: str,
        details: Optional[Dict[str, Any]] = None,
        status: Optional[int] = None,
    ) -> None:
        super().__init__(f"{code}: {message}")
        self.code = code
        self.message = message
        self.details: Dict[str, Any] = details or {}
        self.status = status


def _encode(value: Any) -> Any:
    if isinstance(value, datetime):
        if value.tzinfo is None:
            raise TypeError(
                "timestamps sent to Holdfast need a time zone; use datetime.now(timezone.utc) "
                "or pass an RFC 3339 string such as 2026-01-31T09:00:00Z"
            )
        return value.astimezone(timezone.utc).isoformat()
    raise TypeError(f"{type(value).__name__} cannot be sent as JSON")


class Holdfast(Operations):
    """A client for a Holdfast server.

    Every operation is a method named after it, taking its arguments as
    keyword arguments and returning a typed result::

        from holdfast import Holdfast

        hf = Holdfast(namespace="my-agent")
        memory = hf.memory_add(content="Ada prefers TypeScript.").memory
        print(memory.id)

    Args:
        url: The server, for example http://localhost:4653. Defaults to the
            HOLDFAST_URL environment variable, else http://localhost:4653.
        namespace: The namespace used by calls that do not name one. Defaults
            to the server's default namespace.
        api_key: Sent as a bearer token. Defaults to HOLDFAST_API_KEY.
        timeout: Seconds to wait for each call.
    """

    def __init__(
        self,
        url: Optional[str] = None,
        *,
        namespace: Optional[str] = None,
        api_key: Optional[str] = None,
        timeout: float = 30.0,
    ) -> None:
        self.url = (url or os.environ.get("HOLDFAST_URL") or DEFAULT_URL).rstrip("/")
        self.namespace = namespace
        self.api_key = api_key if api_key is not None else os.environ.get("HOLDFAST_API_KEY", "")
        self.timeout = timeout

    def __repr__(self) -> str:
        return f"Holdfast(url={self.url!r}, namespace={self.namespace!r})"

    def call(self, operation: str, arguments: Optional[Dict[str, Any]] = None) -> Dict[str, Any]:
        """Run an operation by name with a dict of arguments and return the raw JSON result.

        Prefer the typed methods; this is for operations newer than this
        library. The client's namespace is not filled in.
        """
        return self._call(operation, arguments or {}, False)

    def _call(self, operation: str, arguments: Dict[str, Any], namespaced: bool) -> Dict[str, Any]:
        body = {name: value for name, value in arguments.items() if value is not None}
        if namespaced and "namespace" not in body and self.namespace:
            body["namespace"] = self.namespace
        request = urllib.request.Request(
            f"{self.url}/v1/{operation}",
            data=json.dumps(body, default=_encode).encode(),
            method="POST",
            headers={
                "Content-Type": "application/json",
                "Accept": "application/json",
                "User-Agent": f"holdfast-python/{_VERSION}",
            },
        )
        if self.api_key:
            request.add_unredirected_header("Authorization", f"Bearer {self.api_key}")
        try:
            with _OPENER.open(request, timeout=self.timeout) as response:
                result = json.load(response)
        except urllib.error.HTTPError as failure:
            if 300 <= failure.code < 400:
                raise HoldfastError(
                    "unavailable",
                    f"{self.url} answered with a redirect (HTTP {failure.code}) to "
                    f"{failure.headers.get('Location', 'nowhere')}; the client does not follow "
                    "redirects, so that the API key is never sent elsewhere. Set url to the "
                    "address of the Holdfast server itself.",
                    None,
                    failure.code,
                ) from None
            raise _error_from(failure) from None
        except (urllib.error.URLError, OSError) as failure:
            reason = getattr(failure, "reason", failure)
            raise HoldfastError(
                "unavailable", f"could not reach Holdfast at {self.url}: {reason}"
            ) from failure
        if not isinstance(result, dict):
            raise HoldfastError("internal", f"{operation} answered with a JSON {type(result).__name__}, not an object")
        return result

    def update_state(
        self,
        collection: str,
        key: str,
        fn: Callable[[Any], Any],
        *,
        namespace: Optional[str] = None,
        attempts: int = 10,
    ) -> StateDoc:
        """Read a state document, change it with fn, and write it back safely.

        fn receives the current value (None if the document does not exist)
        and returns the new one. The write carries the version that was read
        as if_version, so it succeeds only if nobody wrote in between; on a
        version_conflict the document is read again and fn called again, up
        to ``attempts`` times. fn may therefore run more than once and should
        only compute the new value.

        Returns:
            The document as written.
        """
        for _ in range(attempts):
            try:
                current = self.state_get(collection=collection, key=key, namespace=namespace).document
                value, version = current.value, current.version
            except HoldfastError as error:
                if error.code != "not_found":
                    raise
                value, version = None, 0  # if_version 0 means "must not exist yet"
            try:
                return self.state_put(
                    collection=collection, key=key, value=fn(value), if_version=version, namespace=namespace
                ).document
            except HoldfastError as error:
                if error.code != "version_conflict":
                    raise
        raise HoldfastError(
            "version_conflict",
            f"{collection}/{key} kept changing while it was being updated; gave up after {attempts} attempts",
        )


def _error_from(failure: urllib.error.HTTPError) -> HoldfastError:
    """Turn an HTTP failure into a HoldfastError. Failures are JSON too:
    {"error": {"code", "message", "details"}}."""
    try:
        error = json.load(failure)["error"]
        return HoldfastError(error["code"], error["message"], error.get("details"), failure.code)
    except (ValueError, KeyError, TypeError):
        return HoldfastError("internal", f"HTTP {failure.code} without an error object", None, failure.code)
