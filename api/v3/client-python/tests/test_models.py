from __future__ import annotations

import json
from types import MappingProxyType
from typing import Annotated, Any

import pytest
from pydantic import BaseModel, Field, TypeAdapter, ValidationError
from pydantic_core import to_jsonable_python
from typing_extensions import TypeAliasType

from openmeter_v3 import OpenMeterError, UnknownVariant, models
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


def test_json_schema_of_a_dumped_model_lists_its_fields() -> None:
    assert "key" in models.Meter.model_json_schema(mode="serialization")["properties"]


class Inner(Model):
    value: str | None = None


class Outer(Model):
    required: str
    optional: str | None = None
    kind: str = "fixed"
    inner: Inner | None = None
    items: list[Inner] | None = None


def test_model_the_program_never_called_can_be_sent() -> None:
    class Part(Model):
        name: str

    class Whole(Model):
        part: Part

    nested = Whole.model_validate({"part": {"name": "x"}}).part

    assert to_jsonable_python(nested) == {"name": "x"}


def test_unset_optionals_are_omitted_and_defaults_are_kept() -> None:
    assert Outer(required="r").model_dump() == {"required": "r", "kind": "fixed"}


def test_none_on_a_field_the_api_cannot_clear_is_left_out() -> None:
    outer = Outer(required="r", optional=None, inner=Inner(value=None), items=[Inner(), Inner(value=None)])

    assert outer.model_dump() == {"required": "r", "kind": "fixed", "inner": {}, "items": [{}, {}]}
    assert models.MeterQueryRequest(from_=None).model_dump(by_alias=True) == {}
    assert models.MeterQueryRequest.model_validate({"from": None}).model_dump() == {}


def test_none_on_a_nullable_field_is_sent_as_null_once_it_is_set() -> None:
    assert models.UpdateFeatureRequest(unit_cost=None).model_dump() == {"unit_cost": None}
    assert models.UpdateFeatureRequest.model_validate_json('{"unit_cost": null}').model_dump() == {"unit_cost": None}
    assert models.UpdateFeatureRequest().model_dump() == {}


def test_model_field_time_without_a_timezone_is_refused() -> None:
    with pytest.raises(ValidationError, match="timezone"):
        models.MeterQueryRequest.model_validate({"from_": "2026-01-01T00:00:00"})


def test_field_given_under_both_of_its_names_is_refused() -> None:
    with pytest.raises(ValidationError, match="both of its names: from_"):
        models.MeterQueryRequest.model_validate({"from": "2026-01-01T00:00:00Z", "from_": "2026-02-01T00:00:00Z"})


def test_union_variant_sends_its_tag_without_being_told() -> None:
    assert models.PriceFlat(amount="10").model_dump() == {"type": "flat", "amount": "10"}


def test_misspelled_field_is_refused_in_python_and_unknown_field_is_ignored_in_json() -> None:
    with pytest.raises(ValidationError, match="unknown field: optinal"):
        Outer.model_validate({"required": "r", "optinal": "typo"})
    with pytest.raises(ValidationError, match="unknown field: valeu"):
        Outer.model_validate({"required": "r", "inner": MappingProxyType({"valeu": "typo"})})

    parsed = Outer.model_validate_json('{"required": "r", "added_later": 1, "inner": {"added_later": 2}}')
    assert parsed.model_dump() == {"required": "r", "kind": "fixed", "inner": {}}


def test_model_copy_refuses_a_name_that_is_not_a_field() -> None:
    query = models.MeterQueryRequest(granularity="P1D")

    with pytest.raises(ValueError, match="unknown field: from$"):
        query.model_copy(update={"from": "2026-01-01T00:00:00Z"})
    with pytest.raises(ValueError, match="unknown field: granularty"):
        query.model_copy(update={"granularty": "PT1H"})
    assert query.model_copy(update={"granularity": "PT1H"}).model_dump() == {"granularity": "PT1H"}


def test_deep_model_copy_does_not_share_nested_models() -> None:
    query = models.MeterQueryRequest(filters=models.MeterQueryFilters())

    assert query.model_copy(deep=True).filters is not query.filters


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
    assert "s3cret" not in str(raised.value.errors(include_input=False))


def test_error_in_a_response_that_is_a_union_does_not_print_its_values() -> None:
    with pytest.raises(OpenMeterError, match="cannot read the response body") as raised:
        parse(models.Invoice, b'{"type": "standard", "id": {"nested": "s3cret"}}')

    assert "s3cret" not in str(raised.value)


def test_error_in_a_response_that_is_a_model_does_not_print_its_values() -> None:
    class Secret(Model):
        api_key: str

    with pytest.raises(OpenMeterError, match="cannot read the response body") as raised:
        parse(Secret, b'{"api_key": {"nested": "s3cret"}}')

    assert "s3cret" not in str(raised.value)
    with pytest.raises(ValidationError) as refused:
        TypeAdapter(Secret).validate_python({"api_key": ["s3cret"]})
    assert "s3cret" not in str(refused.value)


def test_response_that_is_a_list_is_read() -> None:
    assert parse(list[Inner], b'[{"value": "v"}]') == [Inner(value="v")]


def test_null_list_or_map_in_a_response_is_read_as_empty() -> None:
    class Line(Model):
        detailed_lines: list[Inner]
        tax_ids: Annotated[dict[str, str], Field(alias="taxIds")]
        labels: dict[str, str] | None = None

    line = Line.model_validate_json('{"detailed_lines": null, "taxIds": null, "labels": null}')

    assert (line.detailed_lines, line.tax_ids, line.labels) == ([], {}, None)
    with pytest.raises(ValidationError, match="detailed_lines"):
        Line.model_validate_json('{"taxIds": {}}')
    with pytest.raises(ValidationError, match="detailed_lines"):
        Line.model_validate({"detailed_lines": None, "tax_ids": {}})
    with pytest.raises(ValidationError, match="detailed_lines"):
        Line.model_validate_strings({"detailed_lines": None, "taxIds": {}})


UNIT_COST: TypeAdapter[models.FeatureUnitCost] = TypeAdapter(models.FeatureUnitCost)


def test_union_variant_added_later_prints_its_field_names_only() -> None:
    added_later = UNIT_COST.validate_json('{"type": "added_later", "api_key": "s3cret"}')

    assert repr(added_later) == "UnknownVariant(fields=['api_key', 'type'])"
    with pytest.raises(ValidationError) as raised:
        UnknownVariant.model_validate_json('{"api_key": "s3cret"')
    assert "s3cret" not in str(raised.value)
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
    with pytest.raises(ValidationError, match="discriminator 'type'"):
        UNIT_COST.validate_python({"rate": "0.1"})
