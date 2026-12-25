"""Tests against a running OpenMeter that holds no real data.

They create and delete meters, customers, plans and notification rules, so they
must never run against an organization that is in use. They are skipped unless
OPENMETER_TEST_URL is set, for example
``OPENMETER_TEST_URL=http://localhost:8888/api/v3 uv run pytest -m integration``.
"""

from __future__ import annotations

import inspect
import os
import time
import uuid
from collections.abc import AsyncIterator, Callable, Iterator
from contextlib import ExitStack
from datetime import datetime, timedelta, timezone
from typing import Any, TypeVar

import pytest

from openmeter_v3 import APIError, AsyncClient, Client, OpenMeterError, PageParams, models

# Not OPENMETER_URL and OPENMETER_API_KEY: a shell that has those set for an application
# must not make a plain pytest run write to that application's organization.
URL = os.environ.get("OPENMETER_TEST_URL", "")
TOKEN = os.environ.get("OPENMETER_TEST_API_KEY")

pytestmark = [pytest.mark.integration, pytest.mark.skipif(not URL, reason="OPENMETER_TEST_URL is not set")]

T = TypeVar("T")


def unique(prefix: str) -> str:
    return f"{prefix}_{uuid.uuid4().hex[:12]}"


def eventually(check: Callable[[], T | None], timeout: float = 60) -> T:
    """Poll until ``check`` returns something truthy: ingested events reach storage asynchronously."""
    deadline = time.monotonic() + timeout
    while True:
        result = check()
        if result:
            return result
        if time.monotonic() > deadline:
            pytest.fail(f"condition not met within {timeout}s")
        time.sleep(1)


@pytest.fixture(scope="module")
def client() -> Iterator[Client]:
    with Client(URL, token=TOKEN) as client:
        yield client


@pytest.fixture
async def async_client() -> AsyncIterator[AsyncClient]:
    async with AsyncClient(URL, token=TOKEN) as client:
        yield client


@pytest.fixture
def cleanup() -> Iterator[ExitStack]:
    """Runs the registered callbacks after the test, last one first."""
    with ExitStack() as stack:
        yield stack


def new_meter(client: Client, **overrides: Any) -> models.Meter:
    key = unique("sdk_meter")
    request = models.CreateMeterRequest(
        key=key, name=key, aggregation="sum", event_type=key, value_property="$.tokens", dimensions={"model": "$.model"}
    )
    return client.meters.create(request.model_copy(update=overrides))


def test_meter_lifecycle(client: Client) -> None:
    meter = new_meter(client)
    try:
        assert client.meters.get(meter.id) == meter
        found = client.meters.list(filter=models.ListMetersParamsFilter(key=meter.key))
        assert [item.id for item in found.data] == [meter.id]

        request = models.UpdateMeterRequest.model_validate_json(meter.model_dump_json())
        request.name, request.description = "Renamed", "by the SDK"
        updated = client.meters.update(meter.id, request)
        assert (updated.name, updated.description, updated.dimensions) == ("Renamed", "by the SDK", meter.dimensions)
    finally:
        client.meters.delete(meter.id)

    assert client.meters.list(filter=models.ListMetersParamsFilter(key=meter.key)).data == []


def test_list_all_walks_real_pages(client: Client, cleanup: ExitStack) -> None:
    name = unique("sdk_paging")
    meters = []
    for _ in range(3):
        meter = new_meter(client, name=name)
        cleanup.callback(client.meters.delete, meter.id)
        meters.append(meter)

    listed = client.meters.list_all(
        page=PageParams(size=2), sort="created_at asc", filter=models.ListMetersParamsFilter(name=name)
    )
    assert [meter.id for meter in listed] == [meter.id for meter in meters]


def test_missing_resource_raises_api_error(client: Client) -> None:
    with pytest.raises(APIError) as raised:
        client.meters.get("01G65Z755AFWAKHE12NY0CQ9FH")

    assert raised.value.status_code == 404
    assert raised.value.title and raised.value.instance


def test_invalid_request_reports_the_offending_parameters(client: Client) -> None:
    with pytest.raises(APIError) as raised:
        client.meters.list(sort="no_such_field")

    assert raised.value.status_code == 400
    assert raised.value.problem["invalid_parameters"]


def test_ingested_events_can_be_listed_and_queried(client: Client) -> None:
    meter = new_meter(client)
    subject = unique("sdk_subject")
    now = datetime.now(timezone.utc).replace(microsecond=0)

    def event(tokens: int) -> models.Event:
        return models.Event(
            id=str(uuid.uuid4()),
            source="python-sdk-test",
            type=meter.event_type,
            subject=subject,
            time=now,
            data={"tokens": str(tokens), "model": "gpt"},
        )

    try:
        client.events.ingest_event(event(1))
        client.events.ingest_events([event(2), event(3)])
        client.events.ingest_events_json(event(4))
        client.events.ingest_events_json([event(5)])

        by_subject = models.ListEventsParamsFilter(subject=subject)
        eventually(lambda: len(client.events.list(filter=by_subject).data) == 5)

        walked = list(client.events.list_all(page=models.ListEventsPage(size=2), filter=by_subject))
        assert len({item.event.id for item in walked}) == 5
        assert {item.event.data["tokens"] for item in walked if item.event.data} == {"1", "2", "3", "4", "5"}

        window = models.MeterQueryRequest(from_=now - timedelta(hours=1), to=now + timedelta(hours=1))
        result = eventually(lambda: client.meters.query(meter.id, window).data)
        assert sum(float(row.value) for row in result) == 15

        csv = client.meters.query_csv(meter.id, window)
        assert csv.splitlines()[0].split(",")[:2] == ["from", "to"]
        with client.meters.query_csv_stream(meter.id, window) as response:
            assert "".join(response.iter_text()) == csv
    finally:
        client.meters.delete(meter.id)


def test_customer_lifecycle(client: Client) -> None:
    key = unique("sdk_customer")
    customer = client.customers.create(
        models.CreateCustomerRequest(
            key=key, name="SDK customer", usage_attribution=models.CustomerUsageAttribution(subject_keys=[key])
        )
    )
    try:
        assert client.customers.get(customer.id).key == key
        renamed = client.customers.upsert(customer.id, models.UpsertCustomerRequest(name="Renamed"))
        assert renamed.name == "Renamed"
        found = client.customers.list_all(filter=models.ListCustomersParamsFilter(key=key))
        assert [item.id for item in found] == [customer.id]
    finally:
        client.customers.delete(customer.id)


def test_plan_with_a_union_typed_price_round_trips(client: Client) -> None:
    key = unique("sdk_plan")
    rate_card = models.RateCard(
        key="fee",
        name="Fee",
        price=models.PriceFlat(amount="10"),
        billing_cadence="P1M",
        payment_term="in_advance",
    )
    plan = client.plans.create(
        models.CreatePlanRequest(
            key=key,
            name="SDK plan",
            currency="USD",
            billing_cadence="P1M",
            phases=[models.PlanPhase(key="default", name="Default", rate_cards=[rate_card])],
        )
    )
    try:
        price = client.plans.get(plan.id).phases[0].rate_cards[0].price
        assert isinstance(price, models.PriceFlat) and float(price.amount) == 10
    finally:
        client.plans.delete(plan.id)


def test_plan_subscription_entitlement_and_credit_flow(client: Client, cleanup: ExitStack) -> None:
    meter = new_meter(client)
    cleanup.callback(client.meters.delete, meter.id)
    key = unique("sdk_flow")
    feature = client.features.create(
        models.CreateFeatureRequest(key=key, name="Tokens", meter=models.FeatureMeterReference(id=meter.id))
    )
    cleanup.callback(client.features.delete, feature.id)
    assert client.features.update(feature.id, models.UpdateFeatureRequest()) == feature
    customer = client.customers.create(
        models.CreateCustomerRequest(
            key=key, name="Flow", currency="USD", usage_attribution=models.CustomerUsageAttribution(subject_keys=[key])
        )
    )
    cleanup.callback(client.customers.delete, customer.id)
    usage = models.RateCard(
        key=feature.key,
        name="Usage",
        feature=models.FeatureReference(id=feature.id),
        # A charge would open an invoice, and the server keeps a customer who has an open invoice.
        price=models.PriceFree(),
        billing_cadence="P1M",
    )
    plan = client.plans.create(
        models.CreatePlanRequest(
            key=key,
            name="Flow plan",
            currency="USD",
            billing_cadence="P1M",
            phases=[models.PlanPhase(key="default", name="Default", rate_cards=[usage])],
        )
    )
    cleanup.callback(client.plans.delete, plan.id)
    client.plans.publish(plan.id)
    cleanup.callback(client.plans.archive, plan.id)
    subscription = client.subscriptions.create(
        models.SubscriptionCreate(
            customer=models.SubscriptionCreateCustomer(id=customer.id), plan=models.SubscriptionCreatePlan(id=plan.id)
        )
    )
    cleanup.callback(client.subscriptions.cancel, subscription.id, models.SubscriptionCancel(timing="immediate"))

    assert client.subscriptions.get(subscription.id).customer_id == customer.id
    by_customer = models.ListSubscriptionsParamsFilter(customer_id=customer.id)
    assert [item.id for item in client.subscriptions.list_all(filter=by_customer)] == [subscription.id]

    entitlement = client.customers.entitlements.create(
        customer.id,
        models.CreateEntitlementMeteredRequest(
            feature=models.FeatureReference(id=feature.id), usage_period=models.RecurringPeriodInput(interval="P1M")
        ),
    )
    cleanup.callback(client.customers.entitlements.delete, customer.id, entitlement.id)
    assert isinstance(entitlement, models.EntitlementMetered)
    client.customers.entitlements.grants.create(
        customer.id,
        entitlement.id,
        models.EntitlementGrantCreateRequest(amount="100", effective_at=datetime.now(timezone.utc)),
    )
    assert client.entitlements.get_customer_access(customer.id, feature.key).has_access

    grant = client.customers.credits.grants.create(
        customer.id,
        models.CreateCreditGrantRequest(name="Top-up", funding_method="none", currency="USD", amount="50"),
    )
    cleanup.callback(client.customers.credits.grants.void, customer.id, grant.id)
    assert [item.id for item in client.customers.credits.grants.list_all(customer.id)] == [grant.id]
    transactions = list(client.customers.credits.transactions.list_all(customer.id))
    assert [float(item.amount) for item in transactions] == [50]


def test_model_read_from_the_api_can_be_sent_back(client: Client) -> None:
    profile = next(iter(client.billing.list_profiles_all()), None)
    if profile is None:
        pytest.skip("the server has no billing profile")
    fields = models.UpsertBillingProfileRequest.model_fields
    unchanged = models.UpsertBillingProfileRequest(
        **{name: getattr(profile, name) for name in fields if name in profile.model_fields_set}
    )

    # The supplier carries an id the server fills in and refuses to take back.
    assert client.billing.update_profile(profile.id, unchanged).supplier == profile.supplier


def test_notification_channel_and_rule_lifecycle(client: Client) -> None:
    """Needs a server that delivers webhooks through Svix."""
    name = unique("sdk_channel")
    # The rule matches every new invoice. A name under .invalid never resolves, so nothing can be delivered.
    url = "https://openmeter-sdk-test.invalid/hook"
    channel = client.notifications.create_billing_channel(
        models.CreateNotificationChannelRequest(name=name, type="webhook", url=url)
    )
    try:
        renamed = client.notifications.update_billing_channel(
            channel.id, models.UpdateBillingNotificationChannelRequest(name=f"{name}_2", type="webhook", url=url)
        )
        assert client.notifications.get_billing_channel(channel.id).name == renamed.name == f"{name}_2"

        rules = client.internal.notifications
        rule = rules.create_billing_rule(
            models.NotificationRuleInvoiceCreatedRequest(
                name=name, channels=[models.NotificationChannelReference(id=channel.id)]
            )
        )
        try:
            assert isinstance(rules.get_billing_rule(rule.id), models.NotificationRuleInvoiceCreated)
            assert rule.id in [item.id for item in rules.list_billing_rules_all()]
            event = rules.test_billing_rule(rule.id)
            assert rules.get_billing_event(event.id).rule.id == rule.id
        finally:
            rules.delete_billing_rule(rule.id)
    finally:
        client.notifications.delete_billing_channel(channel.id)


def argument_free_lists(client: Client | AsyncClient) -> list[tuple[str, Callable[[], Any]]]:
    """Every list method of a top-level or internal resource that can be called without arguments."""
    found: list[tuple[str, Callable[[], Any]]] = []
    for prefix, owner in (("", client), ("internal.", client.internal)):
        for attribute in sorted(name for name in dir(type(owner)) if not name.startswith("_")):
            resource = getattr(owner, attribute)
            if not hasattr(resource, "_client"):
                continue
            for name, method in inspect.getmembers(resource, inspect.ismethod):
                parameters = inspect.signature(method).parameters.values()
                required = [parameter for parameter in parameters if parameter.default is inspect.Parameter.empty]
                if name.startswith("list") and not name.endswith("_all") and not required:
                    found.append((f"{prefix}{attribute}.{name}", method))
    return found


def test_every_argument_free_list_parses_real_responses(client: Client) -> None:
    lists = argument_free_lists(client)
    assert len(lists) > 15

    failures = []
    for name, method in lists:
        try:
            assert isinstance(method().data, list)
        except OpenMeterError as error:
            failures.append(f"{name}: {type(error).__name__}: {str(error)[:300]}")
    assert not failures, "\n".join(failures)


@pytest.mark.anyio
async def test_async_client_against_the_server(async_client: AsyncClient) -> None:
    key = unique("sdk_async_meter")
    request = models.CreateMeterRequest(key=key, name=key, aggregation="count", event_type=key)
    meter = await async_client.meters.create(request)
    try:
        assert (await async_client.meters.get(meter.id)).key == key
        by_key = models.ListMetersParamsFilter(key=key)
        assert [item.id async for item in async_client.meters.list_all(filter=by_key)] == [meter.id]
        with pytest.raises(APIError, match="404"):
            await async_client.meters.get("01G65Z755AFWAKHE12NY0CQ9FH")
    finally:
        await async_client.meters.delete(meter.id)

    for name, method in argument_free_lists(async_client):
        assert isinstance((await method()).data, list), name
