from __future__ import annotations

import runpy
from pathlib import Path
from typing import Any

import pytest

# The generator has its own dependencies. A run without them, such as the one on the lowest
# supported versions, skips this file.
pytest.importorskip("yaml")
GENERATOR = runpy.run_path(str(Path(__file__).parents[1] / "generate.py"))
REF = GENERATOR["REF"]


def anonymous(**extra: Any) -> dict[str, Any]:
    return {"type": "object", "properties": {"key": {"type": "string"}}, **extra}


def simplified(**schemas: Any) -> dict[str, Any]:
    """Run ``simplify`` over the given schemas, next to the ones it looks up by name."""
    schemas["Known"] = {"properties": {key: {"type": "string"} for key in GENERATOR["SECRET_PROPERTIES"]}}
    for name, key in [*GENERATOR["SECRET_LINKS"], *GENERATOR["COUNTS"]]:
        schemas.setdefault(name, {"properties": {}})["properties"][key] = {"type": "number"}
    GENERATOR["simplify"](schemas)
    return schemas


def test_anonymous_objects_in_a_list_and_a_map_are_named_after_their_owner() -> None:
    schemas = {
        "Addon": {
            "properties": {
                "customers": {"type": "array", "items": anonymous()},
                "plan": {"type": "object", "additionalProperties": anonymous()},
            }
        }
    }

    GENERATOR["hoist_inline_objects"](schemas)

    assert schemas["Addon"]["properties"]["customers"]["items"] == {"$ref": REF + "AddonCustomers"}
    assert schemas["Addon"]["properties"]["plan"]["additionalProperties"] == {"$ref": REF + "AddonPlan"}


def test_read_only_and_nullable_stay_on_the_property_of_an_anonymous_object() -> None:
    schemas = {"Cost": {"properties": {"resolved": anonymous(readOnly=True, nullable=True)}}}

    GENERATOR["hoist_inline_objects"](schemas)

    assert schemas["Cost"]["properties"]["resolved"] == {
        "allOf": [{"$ref": REF + "CostResolved"}],
        "nullable": True,
        "readOnly": True,
    }
    assert schemas["CostResolved"] == anonymous()


def test_anonymous_object_whose_name_is_taken_stops_the_generator() -> None:
    schemas = {"Addon": {"properties": {"plan": anonymous()}}, "AddonPlan": anonymous()}

    with pytest.raises(SystemExit, match="AddonPlan"):
        GENERATOR["hoist_inline_objects"](schemas)


def test_union_written_above_its_variants_is_opened() -> None:
    source = """from __future__ import annotations
from typing import Annotated, Literal, Union
from pydantic import Field
Charge = Annotated[Union["Flat", "Usage"], Field(discriminator="type")]
class Flat:
    type: Literal["flat"]
class Usage:
    type: Literal["usage"]
"""

    opened = GENERATOR["open_discriminated_unions"](source)

    assert "Annotated['Flat', Tag(\"flat\")] | Annotated['Usage', Tag(\"usage\")] | Annotated[UnknownVariant" in opened


def test_union_with_more_than_its_discriminator_stops_the_generator() -> None:
    source = """Charge = Annotated[Flat, Field(discriminator="type"), Field(title="Charge")]
class Flat:
    type: Literal["flat"]
"""

    with pytest.raises(SystemExit, match="cannot open"):
        GENERATOR["open_discriminated_unions"](source)


def test_models_without_a_discriminated_union_stop_the_generator() -> None:
    with pytest.raises(SystemExit, match="no discriminated union"):
        GENERATOR["open_discriminated_unions"]("class Flat:\n    type: str\n")


def test_secrets_behind_a_reference_or_in_a_list_or_a_map_are_hidden() -> None:
    password = {"type": "string", "format": "password"}
    fields: dict[str, Any] = {
        "shared": {"allOf": [{"$ref": REF + "ApiSecret"}]},
        "listed": {"type": "array", "items": dict(password)},
        "mapped": {"type": "object", "additionalProperties": dict(password)},
        "plain": {"type": "string"},
    }

    simplified(ApiSecret=dict(password), Install={"properties": fields})

    assert [key for key, field in fields.items() if field.get("repr") is False] == ["shared", "listed", "mapped"]


def test_secret_property_the_document_no_longer_has_stops_the_generator() -> None:
    known = GENERATOR["SECRET_PROPERTIES"] - {"signing_secret"}

    with pytest.raises(SystemExit, match="signing_secret"):
        GENERATOR["simplify"]({"Known": {"properties": {key: {"type": "string"} for key in known}}})


def test_only_a_field_the_api_can_clear_is_marked_nullable() -> None:
    fields: dict[str, Any] = {
        "direct": {"type": "string", "nullable": True},
        "shared": {"$ref": REF + "Clearable"},
        "read_only": {"type": "string", "nullable": True, "json_schema_extra": {"readOnly": True}},
        "plain": {"type": "string"},
    }

    simplified(Clearable={"type": "string", "nullable": True}, Update={"properties": fields})

    assert {key: field.get("json_schema_extra") for key, field in fields.items()} == {
        "direct": {"nullable": True},
        "shared": {"nullable": True},
        "read_only": {"readOnly": True, "nullable": True},
        "plain": None,
    }


def test_page_counts_are_whole_numbers() -> None:
    schemas = simplified()

    assert [schemas[name]["properties"][key]["type"] for name, key in GENERATOR["COUNTS"]] == ["integer"] * 4


def signature_of(parameter: dict[str, Any]) -> Any:
    spec = {"paths": {"/things": {"get": {"parameters": [{"in": "query", **parameter}]}}}}
    return GENERATOR["Emitter"](spec, {}).signature(GENERATOR["Method"]("list", "GET", "/things"))


def test_array_parameter_that_is_not_joined_with_commas_stops_the_generator() -> None:
    schema = {"type": "array", "items": {"type": "string"}}
    wrapped = {"allOf": [schema]}

    assert signature_of({"name": "expand", "schema": schema, "explode": False})[2] == {"expand": "expand"}
    assert signature_of({"name": "expand", "schema": wrapped, "explode": False})[2] == {"expand": "expand"}
    for parameter in (
        {"schema": schema},
        {"schema": wrapped},
        {"schema": schema, "explode": False, "style": "pipeDelimited"},
    ):
        with pytest.raises(SystemExit, match="expand"):
            signature_of({"name": "expand", **parameter})


def test_parameter_that_is_not_in_the_path_or_the_query_stops_the_generator() -> None:
    with pytest.raises(SystemExit, match="header parameter Idempotency-Key"):
        signature_of({"name": "Idempotency-Key", "in": "header", "schema": {"type": "string"}})


def test_python_keywords_get_an_underscore() -> None:
    assert GENERATOR["snake"]("Import") == "import_"
    assert signature_of({"name": "async", "schema": {"type": "boolean"}})[2] == {"async": "async_"}
