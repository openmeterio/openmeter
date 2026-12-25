from __future__ import annotations

from typing import Any

import pytest

from openmeter_v3 import AsyncClient, Client, OpenMeterError, PageParams, _base, models

from .conftest import Server, event_page, event_type_page, meter_page


def test_list_all_walks_pages_until_the_total_is_reached(client: Client, server: Server) -> None:
    server.reply(200, meter_page(["m1", "m2"], number=1, size=2, total=4))
    server.reply(200, meter_page(["m3", "m4"], number=2, size=2, total=4))

    meters = client.meters.list_all(page=PageParams(size=2), sort="key", filter=models.ListMetersParamsFilter(name="m"))

    assert [meter.key for meter in meters] == ["m1", "m2", "m3", "m4"]
    assert server.queries == [
        {"page[size]": "2", "sort": "key", "filter[name]": "m"},
        {"page[size]": "2", "page[number]": "2", "sort": "key", "filter[name]": "m"},
    ]


def test_page_counts_are_whole_numbers(client: Client, server: Server) -> None:
    server.reply(200, meter_page(["m1"], number=1, size=100, total=12))

    page = client.meters.list().meta.page
    assert repr((page.number, page.size, page.total)) == "(1, 100, 12)"


def test_list_all_stops_on_a_short_page(client: Client, server: Server) -> None:
    server.reply(200, meter_page(["m1", "m2"], number=1, size=2, total=99))
    server.reply(200, meter_page(["m3"], number=2, size=2, total=99))

    assert len(list(client.meters.list_all())) == 3
    assert len(server.requests) == 2


def test_list_all_stops_on_an_empty_page(client: Client, server: Server) -> None:
    server.reply(200, meter_page([], number=1, size=20, total=0))

    assert list(client.meters.list_all()) == []
    assert server.queries == [{"page[size]": "100"}]


def test_list_all_starts_from_the_requested_page(client: Client, server: Server) -> None:
    server.reply(200, meter_page(["m5", "m6"], number=3, size=2, total=7))
    server.reply(200, meter_page(["m7"], number=4, size=2, total=7))

    assert [meter.key for meter in client.meters.list_all(page=PageParams(size=2, number=3))] == ["m5", "m6", "m7"]
    assert [query["page[number]"] for query in server.queries] == ["3", "4"]


def test_list_all_reads_the_same_page_as_list_when_the_page_sets_a_number(client: Client, server: Server) -> None:
    server.reply(200, meter_page([], number=3, size=20, total=0))

    list(client.meters.list_all(page=PageParams(number=3)))

    assert server.queries == [{"page[number]": "3"}]


def test_list_all_fetches_lazily(client: Client, server: Server) -> None:
    server.reply(200, meter_page(["m1", "m2"], number=1, size=2, total=4))

    assert next(iter(client.meters.list_all())).key == "m1"
    assert len(server.requests) == 1


def test_cursor_walk_follows_next(client: Client, server: Server) -> None:
    server.reply(200, event_page(["e1", "e2"], next="cur2"))
    server.reply(200, event_page(["e3"]))

    events = client.events.list_all(page=models.ListEventsPage(size=2))

    assert [item.event.id for item in events] == ["e1", "e2", "e3"]
    assert server.queries == [{"page[size]": "2"}, {"page[size]": "2", "page[after]": "cur2"}]


def test_cursor_walk_with_before_follows_previous(client: Client, server: Server) -> None:
    server.reply(200, event_type_page(["t9a", "t9b"], next="ignored", previous="cur8"))
    server.reply(200, event_type_page(["t8"], next="ignored"))

    event_types = client.internal.notifications.list_billing_event_types_all(
        page=models.CursorPaginationQueryPage(before="cur9")
    )

    assert [item.type for item in event_types] == ["t9a", "t9b", "t8"]
    assert server.queries == [
        {"page[size]": "100", "page[before]": "cur9"},
        {"page[size]": "100", "page[before]": "cur8"},
    ]


def test_cursor_walk_stops_on_an_empty_page_even_with_a_cursor(client: Client, server: Server) -> None:
    server.reply(200, event_page([], next="cur2"))

    assert list(client.events.list_all()) == []
    assert len(server.requests) == 1


def test_cursor_walk_rejects_both_cursors_before_any_request(client: Client, server: Server) -> None:
    events = client.events.list_all(page=models.ListEventsPage(after="a", before="b"))

    with pytest.raises(ValueError, match="both after and before"):
        next(iter(events))
    assert server.requests == []


def test_page_of_the_wrong_kind_is_refused_before_any_request(client: Client, server: Server) -> None:
    numbered: Any = PageParams(size=2)
    by_cursor: Any = models.ListEventsPage(size=2)

    with pytest.raises(TypeError, match="page must be a ListEventsPage: got PageParams"):
        next(iter(client.events.list_all(page=numbered)))
    with pytest.raises(TypeError, match="page must be a PageParams: got ListEventsPage"):
        next(iter(client.meters.list_all(page=by_cursor)))
    assert server.requests == []


def test_runaway_pagination_is_cut_off(client: Client, server: Server, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(_base, "MAX_PAGES", 3)
    for cursor in ("cur2", "cur3", "cur4"):
        server.reply(200, event_page(["e1", "e2"], next=cursor))

    with pytest.raises(OpenMeterError, match="did not end within 3 pages"):
        list(client.events.list_all())
    assert len(server.requests) == 3


def test_cursor_that_does_not_advance_ends_the_walk_without_repeating_items(client: Client, server: Server) -> None:
    server.reply(200, event_page(["e1", "e2"], next="stuck"))
    server.reply(200, event_page(["e3", "e4"], next="stuck"))
    events = client.events.list_all()

    assert [next(events).event.id for _ in range(4)] == ["e1", "e2", "e3", "e4"]
    with pytest.raises(OpenMeterError, match="did not advance"):
        next(events)
    assert len(server.requests) == 2


@pytest.mark.anyio
async def test_async_list_all_walks_pages(async_client: AsyncClient, server: Server) -> None:
    server.reply(200, meter_page(["m1", "m2"], number=1, size=2, total=3))
    server.reply(200, meter_page(["m3"], number=2, size=2, total=3))

    meters = [meter.key async for meter in async_client.meters.list_all(page=PageParams(size=2))]

    assert meters == ["m1", "m2", "m3"]
    assert [query.get("page[number]") for query in server.queries] == [None, "2"]


@pytest.mark.anyio
async def test_async_cursor_walk_and_cut_off(
    async_client: AsyncClient, server: Server, monkeypatch: pytest.MonkeyPatch
) -> None:
    server.reply(200, event_page(["e1", "e2"], next="cur2"))
    server.reply(200, event_page(["e3"]))
    assert [item.event.id async for item in async_client.events.list_all()] == ["e1", "e2", "e3"]

    monkeypatch.setattr(_base, "MAX_PAGES", 1)
    server.reply(200, event_page(["e1", "e2"], next="cur2"))
    with pytest.raises(OpenMeterError, match="did not end within 1 pages"):
        [item async for item in async_client.events.list_all()]


@pytest.mark.anyio
async def test_async_cursor_walk_rejects_both_cursors_before_any_request(
    async_client: AsyncClient, server: Server
) -> None:
    events = async_client.events.list_all(page=models.ListEventsPage(after="a", before="b"))

    with pytest.raises(ValueError, match="both after and before"):
        [item async for item in events]
    assert server.requests == []


@pytest.mark.anyio
async def test_async_page_of_the_wrong_kind_is_refused_and_a_missing_size_is_filled_in(
    async_client: AsyncClient, server: Server
) -> None:
    numbered: Any = PageParams(size=2)

    with pytest.raises(TypeError, match="page must be a ListEventsPage: got PageParams"):
        [item async for item in async_client.events.list_all(page=numbered)]
    assert server.requests == []

    server.reply(200, event_page([]))
    assert [item async for item in async_client.events.list_all(page=models.ListEventsPage(after="cur1"))] == []
    assert server.queries == [{"page[size]": "100", "page[after]": "cur1"}]
