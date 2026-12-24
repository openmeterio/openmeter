from __future__ import annotations

import json
from typing import Any

import httpx
import pytest
from pydantic import BaseModel, TypeAdapter, ValidationError
from typing_extensions import TypeAliasType

from openmeter_v3 import UnknownVariant, models
from openmeter_v3._base import Model, parse

GENERATED = [value for value in vars(models).values() if getattr(value, "__module__", None) == models.__name__]
CLASSES = [value for value in GENERATED if isinstance(value, type) and issubclass(value, BaseModel)]
ALIASES: list[Any] = [value for value in GENERATED if isinstance(value, TypeAliasType)]


def test_every_generated_model_and_alias_builds() -> None:
    assert len(CLASSES) > 400 and len(ALIASES) > 100
    for model in CLASSES:
        model.model_rebuild(force=True)
    for alias in ALIASES:
        TypeAdapter(alias)


class Inner(Model):
    value: str | None = None


class Outer(Model):
    required: str
    optional: str | None = None
    kind: str = "fixed"
    inner: Inner | None = None
    items: list[Inner] | None = None


def test_unset_optionals_are_omitted_and_defaults_are_kept() -> None:
    assert Outer(required="r").model_dump() == {"required": "r", "kind": "fixed"}


def test_explicit_none_is_sent_as_null() -> None:
    outer = Outer(required="r", optional=None, inner=Inner(value=None), items=[Inner(), Inner(value=None)])

    assert outer.model_dump() == {
        "required": "r",
        "optional": None,
        "kind": "fixed",
        "inner": {"value": None},
        "items": [{}, {"value": None}],
    }


def test_null_received_from_the_api_survives_a_round_trip() -> None:
    assert Outer.model_validate({"required": "r", "optional": None}).model_dump() == {
        "required": "r",
        "optional": None,
        "kind": "fixed",
    }


def test_aliased_field_follows_the_same_rule() -> None:
    assert models.MeterQueryRequest().model_dump(by_alias=True) == {}
    assert models.MeterQueryRequest(from_=None).model_dump(by_alias=True) == {"from": None}
    assert models.MeterQueryRequest.model_validate({"from": None}).model_dump() == {"from_": None}


def test_field_given_under_both_of_its_names_is_refused() -> None:
    with pytest.raises(ValidationError, match="both of its names: from_"):
        models.MeterQueryRequest.model_validate({"from": "2026-01-01T00:00:00Z", "from_": "2026-02-01T00:00:00Z"})


def test_union_variant_sends_its_tag_without_being_told() -> None:
    assert models.PriceFlat(amount="10").model_dump() == {"type": "flat", "amount": "10"}


def test_misspelled_field_is_refused_in_python_and_unknown_field_is_ignored_in_json() -> None:
    with pytest.raises(ValidationError, match="unknown field: optinal"):
        Outer.model_validate({"required": "r", "optinal": "typo"})
    with pytest.raises(ValidationError, match="unknown field: valeu"):
        Outer.model_validate({"required": "r", "inner": {"valeu": "typo"}})

    parsed = Outer.model_validate_json('{"required": "r", "added_later": 1, "inner": {"added_later": 2}}')
    assert parsed.model_dump() == {"required": "r", "kind": "fixed", "inner": {}}


def test_unknown_enum_value_parses() -> None:
    assert TypeAdapter(models.MeterAggregation).validate_python("p99") == "p99"
    assert TypeAdapter(models.CreditAvailabilityPolicy).validate_python("on_settlement") == "on_settlement"


@pytest.mark.parametrize(
    ("model", "field", "secret"),
    [
        (models.InstallAppStripeWithApiKey, "api_key", "s3cret"),
        (models.UpdateAppStripeRequest, "secret_api_key", "s3cret"),
        (models.NotificationChannel, "signing_secret", "s3cret"),
        (models.NotificationChannel, "custom_headers", {"Authorization": "Bearer s3cret"}),
        (models.AppStripeCreateCheckoutSessionResult, "client_secret", "s3cret"),
        (models.AppStripeCreateCheckoutSessionResult, "url", "https://checkout.test/s3cret"),
        (models.AppStripeCreateCustomerPortalSessionResult, "url", "https://portal.test/s3cret"),
    ],
)
def test_secret_is_sent_but_not_printed(model: type[Model], field: str, secret: Any) -> None:
    instance = model.model_construct(**{field: secret})

    assert "s3cret" not in repr(instance)
    assert "s3cret" not in str(instance)
    assert instance.model_dump(by_alias=True)[field] == secret
    assert json.loads(instance.model_dump_json(by_alias=True))[field] == secret


def test_validation_error_does_not_print_the_values_it_was_given() -> None:
    with pytest.raises(ValidationError) as raised:
        models.InstallAppStripeWithApiKey.model_validate({"api_key": "s3cret", "typo": 1})

    assert "unknown field: typo" in str(raised.value)
    assert "s3cret" not in str(raised.value)


def test_error_in_a_response_that_is_a_union_does_not_print_its_values() -> None:
    response = httpx.Response(200, json={"type": "standard", "id": {"nested": "s3cret"}})

    with pytest.raises(ValidationError) as raised:
        parse(models.Invoice, response)

    assert "s3cret" not in str(raised.value)


UNIT_COST: TypeAdapter[models.FeatureUnitCost] = TypeAdapter(models.FeatureUnitCost)


def test_union_variant_added_later_prints_its_field_names_only() -> None:
    added_later = UNIT_COST.validate_json('{"type": "added_later", "api_key": "s3cret"}')

    assert repr(added_later) == "UnknownVariant(fields=['api_key', 'type'])"
    assert "s3cret" not in str(added_later)


def test_union_variant_added_later_is_kept_with_its_fields() -> None:
    added_later = UNIT_COST.validate_json('{"type": "added_later", "rate": "0.1"}')

    assert isinstance(added_later, UnknownVariant)
    assert UNIT_COST.dump_python(added_later) == {"type": "added_later", "rate": "0.1"}
    assert UNIT_COST.validate_python(added_later) is added_later
    # A misspelled tag cannot be told from a tag added later, so the server has to refuse it.
    assert isinstance(UNIT_COST.validate_python({"type": "manaul", "amount": "0.05"}), UnknownVariant)


def test_known_union_variant_is_still_checked() -> None:
    assert isinstance(UNIT_COST.validate_python({"type": "manual", "amount": "0.05"}), models.FeatureManualUnitCost)
    with pytest.raises(ValidationError, match="amount"):
        UNIT_COST.validate_python({"type": "manual"})
    with pytest.raises(ValidationError, match="union_tag_not_found|Unable to extract tag"):
        UNIT_COST.validate_python({"rate": "0.1"})
