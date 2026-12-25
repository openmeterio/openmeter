from __future__ import annotations

import json
from collections.abc import Callable
from typing import Any

import httpx
import pytest

from openmeter_v3 import AsyncClient, Client

BASE_URL = "https://openmeter.test/api/v3"

Handler = Callable[[httpx.Request], httpx.Response]


class Server:
    """A fake API that records every request and answers with a canned response or failure."""

    def __init__(self) -> None:
        self.requests: list[httpx.Request] = []
        self.responses: list[httpx.Response | httpx.TransportError] = []

    def reply(self, status_code: int = 200, body: Any = None, **kwargs: Any) -> None:
        if body is not None:
            kwargs["json"] = body
        self.responses.append(httpx.Response(status_code, **kwargs))

    def fail(self, error: httpx.TransportError) -> None:
        self.responses.append(error)

    def __call__(self, request: httpx.Request) -> httpx.Response:
        self.requests.append(request)
        response = self.responses.pop(0) if self.responses else httpx.Response(204)
        if isinstance(response, httpx.TransportError):
            raise response
        return response

    @property
    def request(self) -> httpx.Request:
        return self.requests[-1]

    @property
    def sent_json(self) -> Any:
        return json.loads(self.request.content)

    @property
    def queries(self) -> list[dict[str, str]]:
        return [dict(request.url.params) for request in self.requests]


@pytest.fixture
def no_proxy_settings(monkeypatch: pytest.MonkeyPatch) -> None:
    for name in ("ALL_PROXY", "HTTP_PROXY", "HTTPS_PROXY", "SSL_CERT_FILE", "SSL_CERT_DIR"):
        monkeypatch.delenv(name, raising=False)
        monkeypatch.delenv(name.lower(), raising=False)


@pytest.fixture
def anyio_backend() -> str:
    return "asyncio"


@pytest.fixture
def server() -> Server:
    return Server()


@pytest.fixture
def client(server: Server) -> Client:
    http_client = httpx.Client(transport=httpx.MockTransport(server))
    return Client(BASE_URL, token="test-token", http_client=http_client, max_retries=0)


@pytest.fixture
def async_client(server: Server) -> AsyncClient:
    http_client = httpx.AsyncClient(transport=httpx.MockTransport(server))
    return AsyncClient(BASE_URL, token="test-token", http_client=http_client, max_retries=0)


def meter(key: str = "tokens", **overrides: Any) -> dict[str, Any]:
    return {
        "id": "01G65Z755AFWAKHE12NY0CQ9FH",
        "key": key,
        "name": "Tokens",
        "aggregation": "sum",
        "event_type": "prompt",
        "created_at": "2026-01-01T00:00:00Z",
        "updated_at": "2026-01-01T00:00:00Z",
        **overrides,
    }


def meter_page(keys: list[str], *, number: int, size: int, total: int) -> dict[str, Any]:
    return {"data": [meter(key) for key in keys], "meta": {"page": {"number": number, "size": size, "total": total}}}


def event_page(ids: list[str], *, next: str | None = None, previous: str | None = None) -> dict[str, Any]:
    events = [
        {
            "event": {"id": id, "source": "test", "specversion": "1.0", "type": "prompt", "subject": "customer-1"},
            "ingested_at": "2026-01-01T00:00:00Z",
            "stored_at": "2026-01-01T00:00:00Z",
        }
        for id in ids
    ]
    return {"data": events, "meta": {"page": {"size": 2, "next": next, "previous": previous}}}


def event_type_page(types: list[str], *, next: str | None = None, previous: str | None = None) -> dict[str, Any]:
    data = [{"type": type, "description": "An event type", "rule_based": True} for type in types]
    return {"data": data, "meta": {"page": {"size": 2, "next": next, "previous": previous}}}
