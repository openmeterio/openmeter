from __future__ import annotations

import json
from collections.abc import AsyncIterator, Iterator
from typing import Any

import httpx
import pytest

from openmeter_v3 import APIError, AsyncClient, Client, _base, models

from .conftest import BASE_URL, Server, meter


@pytest.fixture
def delays(monkeypatch: pytest.MonkeyPatch) -> list[float]:
    """Record every wait between attempts instead of sleeping."""
    recorded: list[float] = []

    async def sleep(delay: float) -> None:
        recorded.append(delay)

    monkeypatch.setattr(_base.time, "sleep", recorded.append)
    monkeypatch.setattr(_base.anyio, "sleep", sleep)
    monkeypatch.setattr(_base.random, "uniform", lambda low, high: high)
    return recorded


def retrying(handler: httpx.MockTransport | Server, max_retries: int = 2) -> Client:
    transport = handler if isinstance(handler, httpx.MockTransport) else httpx.MockTransport(handler)
    return Client(BASE_URL, http_client=httpx.Client(transport=transport), max_retries=max_retries)


def test_get_is_sent_again_after_a_retryable_status(server: Server, delays: list[float]) -> None:
    server.reply(503)
    server.reply(429, headers={"Retry-After": "7"})
    server.reply(200, meter())

    assert retrying(server).meters.get("m1").key == "tokens"
    assert len(server.requests) == 3
    assert delays == [0.5, 7.0]


def test_last_failure_is_raised_when_retries_run_out(server: Server, delays: list[float]) -> None:
    for _ in range(3):
        server.reply(503)

    with pytest.raises(APIError) as raised:
        retrying(server).meters.get("m1")

    assert raised.value.status_code == 503
    assert len(server.requests) == 3
    assert delays == [0.5, 1.0]


def test_backoff_is_spread_out_and_stops_growing(delays: list[float], monkeypatch: pytest.MonkeyPatch) -> None:
    unreachable = httpx.ConnectError("connection refused")

    assert _base._retry_delay("GET", 0, 5, unreachable) == 0.5
    assert _base._retry_delay("GET", 4000, 5000, unreachable) == _base.MAX_RETRY_DELAY

    monkeypatch.setattr(_base.random, "uniform", lambda low, high: low)
    assert _base._retry_delay("GET", 0, 5, unreachable) == 0.25


def test_retry_after_that_is_not_plain_seconds_falls_back_to_backoff(server: Server, delays: list[float]) -> None:
    server.reply(503, headers=[(b"Retry-After", "\u00b2".encode("latin-1"))])
    server.reply(503, headers={"Retry-After": "Wed, 21 Oct 2026 07:28:00 GMT"})
    server.reply(200, meter())

    retrying(server).meters.get("m1")

    assert delays == [0.5, 1.0]


def test_retry_after_too_long_to_sit_out_is_raised_at_once(server: Server, delays: list[float]) -> None:
    server.reply(429, headers={"Retry-After": "3600"})

    with pytest.raises(APIError) as raised:
        retrying(server).meters.get("m1")

    assert raised.value.headers["retry-after"] == "3600"
    assert len(server.requests) == 1
    assert delays == []


EVENT = models.Event(id="evt-1", source="test", type="prompt", subject="c1")


@pytest.mark.parametrize("status_code", [500, 502, 503, 504])
def test_write_is_not_sent_again_when_the_server_may_have_acted(
    server: Server, delays: list[float], status_code: int
) -> None:
    client = retrying(server)
    calls = [lambda: client.events.ingest_event(EVENT), lambda: client.meters.delete("m1")]

    for call in calls:
        server.reply(status_code)
        with pytest.raises(APIError):
            call()

    assert len(server.requests) == len(calls)
    assert delays == []


def test_write_is_not_sent_again_after_a_lost_response(delays: list[float]) -> None:
    attempts: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        attempts.append(request)
        raise httpx.ReadTimeout("the server acted, the response was lost", request=request)

    with pytest.raises(httpx.ReadTimeout):
        retrying(httpx.MockTransport(handler)).meters.delete("m1")

    assert len(attempts) == 1


def test_redirected_write_is_reported_instead_of_followed_and_sent_again(delays: list[float]) -> None:
    attempts: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        attempts.append(request)
        if request.method == "POST":
            return httpx.Response(303, headers={"Location": "/elsewhere"})
        return httpx.Response(429)

    http_client = httpx.Client(transport=httpx.MockTransport(handler), follow_redirects=True)

    with pytest.raises(APIError) as raised:
        Client(BASE_URL, http_client=http_client).events.ingest_event(EVENT)

    assert raised.value.status_code == 303
    assert [request.method for request in attempts] == ["POST"]


def test_redirected_read_is_followed_when_the_http_client_says_so(delays: list[float]) -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.path.endswith("/m1"):
            return httpx.Response(307, headers={"Location": "/api/v3/openmeter/meters/m2"})
        return httpx.Response(200, json=meter())

    http_client = httpx.Client(transport=httpx.MockTransport(handler), follow_redirects=True)

    assert Client(BASE_URL, http_client=http_client).meters.get("m1").key == "tokens"


def test_retry_sends_the_bytes_of_the_first_attempt(delays: list[float]) -> None:
    attempts: list[httpx.Request] = []
    batch = [EVENT]

    def handler(request: httpx.Request) -> httpx.Response:
        attempts.append(request)
        if len(attempts) == 1:
            batch.append(EVENT.model_copy(update={"id": "evt-2"}))
            raise httpx.ConnectError("connection refused", request=request)
        return httpx.Response(202)

    retrying(httpx.MockTransport(handler)).events.ingest_events(batch)

    assert [[item["id"] for item in json.loads(request.content)] for request in attempts] == [["evt-1"], ["evt-1"]]


def test_write_is_sent_again_when_the_server_did_not_act(delays: list[float]) -> None:
    attempts: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        attempts.append(request)
        if len(attempts) == 1:
            raise httpx.ConnectError("connection refused", request=request)
        return httpx.Response(429 if len(attempts) == 2 else 202)

    retrying(httpx.MockTransport(handler)).events.ingest_event(EVENT)

    assert len(attempts) == 3


class OpenBody(httpx.SyncByteStream, httpx.AsyncByteStream):
    """A response body that stays open until the client closes it, like one read from a socket.

    With ``stalls`` set, reading it times out, like a server that sent its status and then hung.
    """

    closed = False

    def __init__(self, stalls: bool = False) -> None:
        self.stalls = stalls

    def __iter__(self) -> Iterator[bytes]:
        if self.stalls:
            raise httpx.ReadTimeout("the body never arrived")
        yield b""

    async def __aiter__(self) -> AsyncIterator[bytes]:
        if self.stalls:
            raise httpx.ReadTimeout("the body never arrived")
        yield b""

    def close(self) -> None:
        self.closed = True

    async def aclose(self) -> None:
        self.closed = True


def test_response_is_closed_before_the_request_is_sent_again(server: Server, delays: list[float]) -> None:
    rejected = OpenBody()
    server.reply(429, stream=rejected)
    server.reply(200, content=b"from,to,value\n")

    with retrying(server).meters.query_csv_stream("m1", models.MeterQueryRequest()) as response:
        assert response.read() == b"from,to,value\n"

    assert rejected.closed
    assert len(server.requests) == 2


def test_rejected_write_is_sent_again_without_waiting_for_the_body(server: Server, delays: list[float]) -> None:
    rejected = OpenBody(stalls=True)
    server.reply(429, stream=rejected)
    server.reply(202)

    retrying(server).events.ingest_event(EVENT)

    assert rejected.closed
    assert len(server.requests) == 2


def test_status_is_reported_when_the_error_body_never_arrives(server: Server, delays: list[float]) -> None:
    server.reply(500, stream=OpenBody(stalls=True))

    with pytest.raises(APIError) as raised:
        retrying(server, max_retries=0).events.ingest_event(EVENT)

    assert (raised.value.status_code, raised.value.body) == (500, b"")


def test_status_is_reported_when_the_error_body_cannot_be_decoded(server: Server) -> None:
    server.reply(500, content=iter([b"not gzip"]), headers={"Content-Encoding": "gzip"})

    with pytest.raises(APIError) as raised:
        retrying(server, max_retries=0).events.ingest_event(EVENT)

    assert (raised.value.status_code, raised.value.body) == (500, b"")


def test_read_is_sent_again_when_the_body_breaks_off(server: Server, delays: list[float]) -> None:
    server.reply(200, stream=OpenBody(stalls=True))
    server.reply(200, meter())

    assert retrying(server).meters.get("m1").key == "tokens"
    assert len(server.requests) == 2


def test_error_that_cannot_pass_is_not_retried(delays: list[float]) -> None:
    attempts: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        attempts.append(request)
        raise httpx.LocalProtocolError("illegal header value", request=request)

    with pytest.raises(httpx.LocalProtocolError):
        retrying(httpx.MockTransport(handler)).meters.get("m1")

    assert len(attempts) == 1


def test_other_error_status_is_not_retried(server: Server, delays: list[float]) -> None:
    server.reply(404)

    with pytest.raises(APIError):
        retrying(server).meters.get("m1")

    assert len(server.requests) == 1


def test_connection_failure_is_retried(delays: list[float]) -> None:
    attempts: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        attempts.append(request)
        if len(attempts) == 1:
            raise httpx.ConnectError("connection refused", request=request)
        return httpx.Response(200, json=meter())

    assert retrying(httpx.MockTransport(handler)).meters.get("m1").key == "tokens"
    assert len(attempts) == 2


def test_connection_failure_is_raised_when_retries_are_off(delays: list[float]) -> None:
    def handler(request: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("connection refused", request=request)

    with pytest.raises(httpx.ConnectError):
        retrying(httpx.MockTransport(handler), max_retries=0).meters.get("m1")

    assert delays == []


@pytest.mark.parametrize("max_retries", [-1, 2.5, float("nan"), float("inf"), "2", None])
def test_max_retries_that_is_not_a_count_is_refused(max_retries: Any) -> None:
    with pytest.raises(ValueError, match="max_retries"):
        Client(BASE_URL, max_retries=max_retries)


@pytest.mark.anyio
async def test_async_get_is_sent_again(delays: list[float]) -> None:
    attempts: list[httpx.Request] = []

    def handler(request: httpx.Request) -> httpx.Response:
        attempts.append(request)
        if len(attempts) == 1:
            raise httpx.ConnectError("connection refused", request=request)
        return httpx.Response(503 if len(attempts) == 2 else 200, json=meter())

    client = AsyncClient(BASE_URL, http_client=httpx.AsyncClient(transport=httpx.MockTransport(handler)))

    assert (await client.meters.get("m1")).key == "tokens"
    assert len(attempts) == 3
    assert delays == [0.5, 1.0]


@pytest.mark.anyio
async def test_async_response_is_closed_before_the_request_is_sent_again(server: Server, delays: list[float]) -> None:
    rejected = OpenBody()
    server.reply(429, stream=rejected)
    server.reply(200, content=b"from,to,value\n")
    client = AsyncClient(BASE_URL, http_client=httpx.AsyncClient(transport=httpx.MockTransport(server)))

    async with client.meters.query_csv_stream("m1", models.MeterQueryRequest()) as response:
        assert await response.aread() == b"from,to,value\n"

    assert rejected.closed


@pytest.mark.anyio
async def test_async_rejected_write_is_sent_again_and_a_lost_error_body_keeps_the_status(
    server: Server, delays: list[float]
) -> None:
    client = AsyncClient(BASE_URL, http_client=httpx.AsyncClient(transport=httpx.MockTransport(server)), max_retries=1)
    server.reply(429, stream=OpenBody(stalls=True))
    server.reply(500, stream=OpenBody(stalls=True))

    with pytest.raises(APIError) as raised:
        await client.events.ingest_event(EVENT)

    assert (raised.value.status_code, raised.value.body) == (500, b"")
    assert len(server.requests) == 2


@pytest.mark.anyio
async def test_async_status_is_reported_when_the_error_body_cannot_be_decoded(server: Server) -> None:
    async def not_gzip() -> AsyncIterator[bytes]:
        yield b"not gzip"

    client = AsyncClient(BASE_URL, http_client=httpx.AsyncClient(transport=httpx.MockTransport(server)), max_retries=0)
    server.reply(500, content=not_gzip(), headers={"Content-Encoding": "gzip"})

    with pytest.raises(APIError) as raised:
        await client.events.ingest_event(EVENT)

    assert (raised.value.status_code, raised.value.body) == (500, b"")


@pytest.mark.anyio
async def test_async_huge_error_body_is_cut_off(async_client: AsyncClient, server: Server) -> None:
    server.reply(500, content=b"x" * (3 * _base.MAX_ERROR_BODY))

    with pytest.raises(APIError) as raised:
        await async_client.meters.get("m1")

    assert len(raised.value.body) == _base.MAX_ERROR_BODY
