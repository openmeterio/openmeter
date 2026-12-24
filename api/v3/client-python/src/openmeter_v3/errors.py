from __future__ import annotations

import json
from collections.abc import Mapping
from typing import Any

import httpx

_MAX_INLINE_BODY = 512


class OpenMeterError(Exception):
    """Base class of the errors raised by this SDK."""


class APIError(OpenMeterError):
    """A non-2xx response from the API.

    The API answers errors with an RFC 7807 problem document. Its well-known
    fields are exposed as attributes and the whole document as ``problem``, so
    extension fields such as ``invalid_parameters`` stay reachable. When the
    body is not a problem document, for example an HTML page from a proxy,
    ``problem`` is empty and ``body`` still holds the raw response, cut off
    after 1 MiB. ``headers`` holds the response headers, for example
    ``Retry-After`` on a 429.
    """

    def __init__(self, status_code: int, body: bytes, headers: Mapping[str, str] | None = None) -> None:
        self.status_code = status_code
        self.body = body
        self.headers = httpx.Headers(headers)
        try:
            problem = json.loads(body)
        except ValueError:
            problem = None
        self.problem: dict[str, Any] = problem if isinstance(problem, dict) else {}
        self.title = self._text("title")
        self.type = self._text("type")
        self.detail = self._text("detail")
        self.instance = self._text("instance")
        # The constructor arguments are kept as args so the error survives pickling and copying.
        super().__init__(status_code, body, self.headers)

    def _text(self, key: str) -> str | None:
        value = self.problem.get(key)
        return value if isinstance(value, str) and value else None

    def __str__(self) -> str:
        if self.title and self.detail:
            return f"{self.status_code} {self.title}: {self.detail}"
        if self.title:
            return f"{self.status_code} {self.title}"
        text = self.body[:_MAX_INLINE_BODY].decode(errors="replace")
        suffix = "… (truncated)" if len(self.body) > _MAX_INLINE_BODY else ""
        return f"unexpected status {self.status_code}: {text}{suffix}"
