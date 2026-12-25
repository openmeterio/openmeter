from __future__ import annotations

import asyncio
import re
import runpy
from pathlib import Path
from typing import Any

import httpx
import pytest

from openmeter_v3 import _base

from .conftest import BASE_URL, meter, meter_page

README = Path(__file__).parent.parent / "README.md"
QUERY_ROW = {"value": "1", "from": "2026-01-01T00:00:00Z", "to": "2026-01-02T00:00:00Z", "dimensions": {}}
CATALOG_ITEM = {"type": "stripe", "name": "Stripe", "description": "", "capabilities": [], "install_methods": []}
STRIPE_APP = meter(
    type="stripe", status="ready", account_id="acct_1", livemode=False, masked_api_key="sk_", definition=CATALOG_ITEM
)


def answer(request: httpx.Request) -> httpx.Response:
    if request.headers.get("accept") == "text/csv":
        return httpx.Response(200, text="from,to,value\n")
    if request.url.path.endswith("/query"):
        return httpx.Response(200, json={"data": [QUERY_ROW]})
    if request.method == "GET" and request.url.path.endswith(("/meters", "/customers", "/apps")):
        page = meter_page(["tokens"], number=1, size=100, total=1)
        if request.url.path.endswith("/apps"):
            page["data"] = [STRIPE_APP, {"type": "added_later"}]
        return httpx.Response(200, json=page)
    return httpx.Response(200, json=meter())


def refuse(request: httpx.Request) -> httpx.Response:
    return httpx.Response(404, json={"status": 404, "title": "Not Found"})


def through_the_placeholder_proxy(request: httpx.Request) -> None:
    raise AssertionError(f"{request.method} {request.url} would go through the placeholder proxy of the README")


@pytest.mark.usefixtures("no_proxy_settings")
def test_examples_run_from_top_to_bottom(monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> None:
    async def answer_async(transport: httpx.AsyncHTTPTransport, request: httpx.Request) -> httpx.Response:
        return answer(request)

    monkeypatch.setenv("OPENMETER_API_KEY", "test")
    monkeypatch.setattr(httpx.AsyncHTTPTransport, "handle_async_request", answer_async)
    blocks = re.findall(r"```(\w*)\n(.*?)```", README.read_text(), re.DOTALL)
    assert {language for language, _ in blocks} == {"python", "bash"}
    examples = [code for language, code in blocks if language == "python"]
    names: dict[str, Any] = {}

    for number, example in enumerate(examples, start=1):
        script = tmp_path / f"readme_example_{number}.py"
        script.write_text(example)
        reply = refuse if "except APIError" in example else answer
        monkeypatch.setattr(httpx.HTTPTransport, "handle_request", lambda _, request, reply=reply: reply(request))
        names = runpy.run_path(str(script), init_globals=names)
        if "http_client" in names:
            names["http_client"].event_hooks = {"request": [through_the_placeholder_proxy]}

    asyncio.run(names["export"](names["AsyncClient"](BASE_URL), "m1"))


def test_limits_are_the_ones_in_the_code() -> None:
    text = README.read_text()

    assert f"at most {_base.MAX_PAGES:,} pages" in text
    assert f"the first {_base.MAX_ERROR_BODY >> 20} MiB" in text
    assert f"up to {_base.MAX_BUFFERED_RESPONSE >> 20} MiB" in text
    assert f"asks for {_base.LIST_ALL_PAGE_SIZE} items per page" in text
    assert f"doubles up to {_base.MAX_RETRY_DELAY:.0f} seconds" in text
    assert f"allows {_base.DEFAULT_TIMEOUT:.0f} seconds" in text
