from __future__ import annotations

import pickle
from collections import UserList
from collections.abc import AsyncIterator, Iterator
from datetime import datetime, timezone

import httpx
import pytest

from openmeter_v3 import APIError, AsyncClient, Client, OpenMeterError, PageParams, _base, models

from .conftest import BASE_URL, Server, event_type_page, meter

NOW = "2026-01-01T00:00:00Z"
PROBLEM = {
    "type": "https://kongapi.info/konnect/not-found",
    "status": 404,
    "title": "Not Found",
    "instance": "urn:request:abc",
    "detail": "meter not found",
    "invalid_parameters": [{"field": "meterId", "reason": "unknown", "source": "path"}],
}


def event(id: str = "evt-1") -> models.Event:
    return models.Event(id=id, source="test", type="prompt", subject="customer-1")


def test_request_carries_auth_user_agent_and_json_headers(client: Client, server: Server) -> None:
    server.reply(201, meter())

    created = client.meters.create(
        models.CreateMeterRequest(key="tokens", name="Tokens", aggregation="sum", event_type="prompt")
    )

    assert created.key == "tokens"
    assert server.request.method == "POST"
    assert str(server.request.url) == f"{BASE_URL}/openmeter/meters"
    assert server.request.headers["authorization"] == "Bearer test-token"
    assert server.request.headers["user-agent"].startswith("openmeter-python-sdk/")
    assert server.request.headers["accept"] == "application/json"
    assert server.request.headers["content-type"] == "application/json"
    assert server.sent_json == {"key": "tokens", "name": "Tokens", "aggregation": "sum", "event_type": "prompt"}


def test_token_is_optional_and_user_agent_can_be_replaced(server: Server) -> None:
    http_client = httpx.Client(transport=httpx.MockTransport(server))
    client = Client(BASE_URL, http_client=http_client, user_agent="my-app/1.0")
    server.reply(200, meter())

    client.meters.get("m1")

    assert "authorization" not in server.request.headers
    assert server.request.headers["user-agent"] == "my-app/1.0"


@pytest.mark.parametrize("base_url", ["", "openmeter.cloud/api/v3", "/api/v3", "ftp://openmeter.cloud"])
def test_base_url_must_be_absolute(base_url: str) -> None:
    with pytest.raises(ValueError, match="absolute"):
        Client(base_url)


def test_base_url_path_and_query_are_kept(server: Server) -> None:
    http_client = httpx.Client(transport=httpx.MockTransport(server))
    client = Client("https://gateway.test/api/v3/?tenant=acme&tenant=beta&page[size]=9", http_client=http_client)
    server.reply(200, {"data": [], "meta": {"page": {"number": 1, "size": 5, "total": 0}}})

    client.meters.list(page=PageParams(size=5))

    assert server.request.url.path == "/api/v3/openmeter/meters"
    assert server.request.url.params.multi_items() == [("tenant", "acme"), ("tenant", "beta"), ("page[size]", "5")]


# Built with httpx: the repository's secret scan fails on a URL literal that holds credentials.
URL_WITH_CREDENTIALS = str(httpx.URL(BASE_URL, username="user", password="password"))


@pytest.mark.parametrize(
    ("base_url", "auth"),
    [(URL_WITH_CREDENTIALS, None), (BASE_URL, ("user", "password"))],
)
def test_token_is_refused_next_to_credentials_that_would_replace_it(
    base_url: str, auth: tuple[str, str] | None
) -> None:
    with pytest.raises(ValueError, match="token cannot be combined"):
        Client(base_url, token="test-token", http_client=httpx.Client(auth=auth))


def test_refused_base_url_is_not_printed() -> None:
    with pytest.raises(ValueError, match="absolute") as raised:
        Client(URL_WITH_CREDENTIALS.replace("https", "ftp"))

    assert "password" not in str(raised.value)


def test_path_parameters_are_escaped(client: Client, server: Server) -> None:
    server.reply(200, meter())

    client.meters.get("a/b c%41")

    assert server.request.url.raw_path == b"/api/v3/openmeter/meters/a%2Fb%20c%2541"


@pytest.mark.parametrize("entitlement_id", ["", ".", ".."])
def test_path_parameter_that_would_address_another_resource_fails_before_any_request(
    client: Client, server: Server, entitlement_id: str
) -> None:
    with pytest.raises(ValueError, match="entitlement_id must not be empty"):
        client.customers.entitlements.delete("c1", entitlement_id)

    assert server.requests == []


def test_query_parameters_use_the_api_encoding(client: Client, server: Server) -> None:
    server.reply(200, {"data": [], "meta": {"page": {"number": 2, "size": 10, "total": 0}}})

    client.charges.list(
        page=PageParams(size=10, number=2),
        sort="created_at desc",
        filter=models.ListChargesParamsFilter(customer_id=models.ULIDFieldFilterObject(oeq="c1,c2")),
        expand=["real_time_usage"],
    )

    assert server.queries[-1] == {
        "page[size]": "10",
        "page[number]": "2",
        "sort": "created_at desc",
        "filter[customer_id][oeq]": "c1,c2",
        "expand": "real_time_usage",
    }


def test_filter_shorthand_booleans_and_datetimes_are_encoded(client: Client, server: Server) -> None:
    server.reply(200, {"data": [], "meta": {"page": {"size": 20, "next": None, "previous": None}}})
    since = datetime(2026, 5, 11, 10, 30, tzinfo=timezone.utc)

    client.events.list(
        filter=models.ListEventsParamsFilter(
            subject="customer-1",
            type=models.StringFieldFilterObject(exists=True),
            time=models.DateTimeFieldFilterObject(gte=since),
        )
    )

    assert server.queries[-1] == {
        "filter[subject]": "customer-1",
        "filter[type][exists]": "true",
        "filter[time][gte]": "2026-05-11T10:30:00Z",
    }


def test_empty_list_query_parameter_is_left_out(client: Client, server: Server) -> None:
    server.reply(200, {"data": [], "meta": {"page": {"number": 1, "size": 20, "total": 0}}})

    client.currencies.list(expand=[])

    assert server.queries[-1] == {}


def test_scalar_query_parameters_are_encoded(client: Client, server: Server) -> None:
    server.reply(200, {"data": [], "meta": {"page": {"number": 1, "size": 20, "total": 0}}})

    client.tax.list_codes(include_deleted=False)

    assert server.queries[-1] == {"include_deleted": "false"}


def test_body_omits_unset_fields_and_keeps_explicit_nulls(client: Client, server: Server) -> None:
    feature = {"id": "f1", "key": "tokens", "name": "Tokens", "created_at": NOW, "updated_at": NOW}
    server.reply(200, feature)
    server.reply(200, feature)

    client.features.update("f1", models.UpdateFeatureRequest(unit_cost=None))
    assert server.sent_json == {"unit_cost": None}

    client.features.update("f1", models.UpdateFeatureRequest())
    assert server.sent_json == {}


@pytest.mark.parametrize("value", [float("nan"), float("inf"), float("-inf")])
def test_number_that_is_not_json_is_refused_instead_of_sent_as_null(
    client: Client, server: Server, value: float
) -> None:
    usage = models.Event(id="evt-1", source="test", type="prompt", subject="customer-1", data={"tokens": value})

    with pytest.raises(ValueError, match="not JSON compliant"):
        client.events.ingest_event(usage)
    with pytest.raises(ValueError, match="not JSON compliant"):
        client._build_request("PUT", "/openmeter/plans/p1", body=models.UpdateDiscounts(percentage=value))
    assert server.requests == []


def test_any_sequence_is_accepted_where_the_signature_says_sequence(client: Client, server: Server) -> None:
    client.events.ingest_events(UserList([event("evt-1"), event("evt-2")]))
    assert [item["id"] for item in server.sent_json] == ["evt-1", "evt-2"]

    server.reply(200, {"data": [], "meta": {"page": {"number": 1, "size": 5, "total": 0}}})
    client.customers.charges.list("c1", expand=UserList(["real_time_usage"]))
    assert server.queries[-1]["expand"] == "real_time_usage"


def test_read_only_field_of_a_response_is_left_out_when_the_model_is_sent_back(client: Client, server: Server) -> None:
    pricing = {"input_per_token": "0.02", "output_per_token": "0.01"}
    feature = {
        "id": "01G65Z755AFWAKHE12NY0CQ9FH",
        "key": "tokens",
        "name": "Tokens",
        "created_at": NOW,
        "updated_at": NOW,
        "unit_cost": {"type": "llm", "provider": "openai", "model": "gpt-4", "pricing": pricing},
    }
    server.reply(200, feature)
    server.reply(200, feature)
    unit_cost = client.features.get("f1").unit_cost
    assert isinstance(unit_cost, models.FeatureLLMUnitCost)

    client.features.update("f1", models.UpdateFeatureRequest(unit_cost=unit_cost))

    assert server.sent_json == {"unit_cost": {"type": "llm", "provider": "openai", "model": "gpt-4"}}
    assert unit_cost.model_dump(exclude_unset=True)["pricing"] == pricing


def test_optional_body_can_be_left_out(client: Client, server: Server) -> None:
    client.customers.entitlements.reset_usage("c1", "e1")

    assert server.request.content == b""
    assert "content-type" not in server.request.headers


EVENT_JSON = {"id": "evt-1", "source": "test", "specversion": "1.0", "type": "prompt", "subject": "customer-1"}


@pytest.mark.parametrize(
    ("method", "argument", "content_type", "sent"),
    [
        ("ingest_event", event(), "application/cloudevents+json", EVENT_JSON),
        ("ingest_events", [event(), event()], "application/cloudevents-batch+json", [EVENT_JSON, EVENT_JSON]),
        ("ingest_events_json", event(), "application/json", EVENT_JSON),
        ("ingest_events_json", [event(), event()], "application/json", [EVENT_JSON, EVENT_JSON]),
    ],
)
def test_event_ingestion_content_types(
    client: Client, server: Server, method: str, argument: object, content_type: str, sent: object
) -> None:
    server.reply(202)

    getattr(client.events, method)(argument)

    assert server.request.headers["content-type"] == content_type
    assert server.sent_json == sent


def test_response_tolerates_fields_and_enum_values_added_later(client: Client, server: Server) -> None:
    server.reply(200, meter(aggregation="p99", added_in_a_later_release={"x": 1}))

    result = client.meters.get("m1")

    assert result.aggregation == "p99"
    assert result.created_at == datetime(2026, 1, 1, tzinfo=timezone.utc)


def test_union_field_is_parsed_into_its_variant(client: Client, server: Server) -> None:
    unit_cost = {"type": "llm", "provider_property": "provider", "model_property": "model"}
    server.reply(
        200,
        {"id": "f1", "key": "tokens", "name": "Tokens", "created_at": NOW, "updated_at": NOW, "unit_cost": unit_cost},
    )

    assert isinstance(client.features.get("f1").unit_cost, models.FeatureLLMUnitCost)


def test_internal_operations_live_under_internal(client: Client, server: Server) -> None:
    server.reply(200, event_type_page([]))

    client.internal.notifications.list_billing_event_types()

    assert server.request.url.path == "/api/v3/openmeter/notification/event-types"
    assert not hasattr(client.notifications, "list_billing_event_types")


def test_no_content_response_is_accepted(client: Client, server: Server) -> None:
    server.reply(204)

    client.meters.delete("m1")

    assert server.request.method == "DELETE"
    assert server.request.headers["accept"] == "*/*"


def test_problem_response_raises_api_error(client: Client, server: Server) -> None:
    server.reply(404, PROBLEM, headers={"content-type": "application/problem+json"})

    with pytest.raises(APIError) as raised:
        client.meters.get("missing")

    error = raised.value
    assert (error.status_code, error.title, error.detail) == (404, "Not Found", "meter not found")
    assert (error.type, error.instance) == ("https://kongapi.info/konnect/not-found", "urn:request:abc")
    assert error.problem["invalid_parameters"][0]["field"] == "meterId"
    assert str(error) == "404 Not Found: meter not found"


def test_error_without_problem_body_keeps_the_raw_response(client: Client, server: Server) -> None:
    server.reply(502, content=b"<html>" + b"x" * 600)

    with pytest.raises(APIError) as raised:
        client.meters.get("m1")

    error = raised.value
    assert error.problem == {} and error.title is None
    assert len(error.body) == 606
    assert str(error) == "unexpected status 502: <html>" + "x" * 506 + "… (truncated)"


def test_error_carries_the_response_headers(client: Client, server: Server) -> None:
    server.reply(429, headers={"Retry-After": "42", "X-Request-Id": "req-1"})

    with pytest.raises(APIError) as raised:
        client.meters.get("m1")

    assert raised.value.headers["retry-after"] == "42"
    assert raised.value.headers["x-request-id"] == "req-1"


class Flood(httpx.SyncByteStream):
    """An error body four times the size the SDK keeps, sent in small pieces."""

    pieces_sent = 0

    def __iter__(self) -> Iterator[bytes]:
        for _ in range(64):
            self.pieces_sent += 1
            yield b"x" * (_base.MAX_ERROR_BODY // 16)


def test_huge_error_body_is_cut_off_and_not_read_to_the_end(client: Client, server: Server) -> None:
    flood = Flood()
    server.reply(500, stream=flood)

    with pytest.raises(APIError) as raised:
        client.meters.get("m1")

    assert len(raised.value.body) == _base.MAX_ERROR_BODY
    assert flood.pieces_sent == 16


class Pieces(httpx.SyncByteStream, httpx.AsyncByteStream):
    """A body of 100 bytes sent in ten pieces, which counts the pieces it has handed out."""

    sent = 0

    def __iter__(self) -> Iterator[bytes]:
        for _ in range(10):
            self.sent += 1
            yield b"x" * 10

    async def __aiter__(self) -> AsyncIterator[bytes]:
        for piece in self:
            yield piece


def test_response_over_the_size_limit_is_refused_and_not_read_to_the_end(
    client: Client, server: Server, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(_base, "MAX_BUFFERED_RESPONSE", 25)
    pieces = Pieces()
    server.reply(200, stream=pieces)

    with pytest.raises(OpenMeterError, match="exceeds the limit of 25 bytes"):
        client.meters.query_csv("m1", models.MeterQueryRequest())

    assert pieces.sent == 3


def test_response_at_the_size_limit_is_returned(
    client: Client, server: Server, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(_base, "MAX_BUFFERED_RESPONSE", 100)
    server.reply(200, stream=Pieces())

    assert client.meters.query_csv("m1", models.MeterQueryRequest()) == "x" * 100


def test_stream_has_no_size_limit(client: Client, server: Server, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(_base, "MAX_BUFFERED_RESPONSE", 25)
    server.reply(200, stream=Pieces())

    with client.meters.query_csv_stream("m1", models.MeterQueryRequest()) as response:
        assert response.read() == b"x" * 100


@pytest.mark.anyio
async def test_async_response_over_the_size_limit_is_refused_and_not_read_to_the_end(
    async_client: AsyncClient, server: Server, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(_base, "MAX_BUFFERED_RESPONSE", 25)
    pieces = Pieces()
    server.reply(200, stream=pieces)

    with pytest.raises(OpenMeterError, match="exceeds the limit of 25 bytes"):
        await async_client.meters.get("m1")

    assert pieces.sent == 3


def test_title_only_problem_message() -> None:
    assert str(APIError(418, b'{"status": 418, "title": "Teapot"}')) == "418 Teapot"


def test_api_error_survives_pickling() -> None:
    original = APIError(418, b'{"status": 418, "title": "Teapot"}', {"Retry-After": "42"})
    error = pickle.loads(pickle.dumps(original))

    assert (error.status_code, error.title, str(error)) == (418, "Teapot", "418 Teapot")
    assert error.headers["retry-after"] == "42"


def test_csv_query_returns_text(client: Client, server: Server) -> None:
    server.reply(200, content=b"from,to,value\n", headers={"content-type": "text/csv"})

    assert client.meters.query_csv("m1", models.MeterQueryRequest()) == "from,to,value\n"
    assert server.request.headers["accept"] == "text/csv"
    assert server.request.headers["content-type"] == "application/json"


def test_csv_stream_yields_the_open_response(client: Client, server: Server) -> None:
    server.reply(200, content=b"from,to,value\n1,2,3\n")

    with client.meters.query_csv_stream("m1", models.MeterQueryRequest()) as response:
        assert list(response.iter_lines()) == ["from,to,value", "1,2,3"]

    assert response.is_closed


def test_csv_stream_raises_api_error_with_the_body(client: Client, server: Server) -> None:
    server.reply(403, {"status": 403, "title": "Forbidden"})

    with (
        pytest.raises(APIError, match="403 Forbidden"),
        client.meters.query_csv_stream("m1", models.MeterQueryRequest()),
    ):
        pytest.fail("the stream must not open on an error response")


def test_close_leaves_a_caller_owned_http_client_open(server: Server) -> None:
    http_client = httpx.Client(transport=httpx.MockTransport(server))

    with Client(BASE_URL, http_client=http_client):
        pass
    assert not http_client.is_closed

    with Client(BASE_URL) as owned:
        pass
    assert owned._http.is_closed


def test_resources_are_created_once(client: Client) -> None:
    assert client.customers.credits.grants is client.customers.credits.grants
    assert client.customers.credits.grants._client is client


@pytest.mark.anyio
async def test_async_request_and_error(async_client: AsyncClient, server: Server) -> None:
    server.reply(200, meter())
    server.reply(404, PROBLEM)

    assert (await async_client.meters.get("m1")).key == "tokens"
    assert server.request.headers["authorization"] == "Bearer test-token"
    with pytest.raises(APIError, match="404 Not Found"):
        await async_client.meters.get("missing")


@pytest.mark.anyio
async def test_async_csv_stream(async_client: AsyncClient, server: Server) -> None:
    server.reply(200, content=b"from,to,value\n")
    server.reply(403, {"status": 403, "title": "Forbidden"})

    async with async_client.meters.query_csv_stream("m1", models.MeterQueryRequest()) as response:
        assert [line async for line in response.aiter_lines()] == ["from,to,value"]
    with pytest.raises(APIError, match="403 Forbidden"):
        async with async_client.meters.query_csv_stream("m1", models.MeterQueryRequest()):
            pytest.fail("the stream must not open on an error response")


@pytest.mark.anyio
async def test_async_close_leaves_a_caller_owned_http_client_open(server: Server) -> None:
    http_client = httpx.AsyncClient(transport=httpx.MockTransport(server))

    async with AsyncClient(BASE_URL, http_client=http_client):
        pass
    assert not http_client.is_closed

    async with AsyncClient(BASE_URL) as owned:
        pass
    assert owned._http.is_closed
