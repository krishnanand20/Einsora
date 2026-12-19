"""The SDK's types against the API's: controlplane/internal/api/testdata/response-fields.json,
which a Go test keeps up to date with every field of every answer (ADR-0042)."""

from __future__ import annotations

import dataclasses
import json

from conftest import REPO
from einsora import types
from einsora._parse import json_name

FIELDS = REPO / "controlplane" / "internal" / "api" / "testdata" / "response-fields.json"


def test_every_type_has_exactly_the_apis_fields() -> None:
    api: dict[str, list[str]] = json.loads(FIELDS.read_text())
    for name, fields in sorted(api.items()):
        cls = getattr(types, name, None)
        assert cls is not None, f"the API answers with {name}, which einsora.types doesn't have"
        mine = sorted(json_name(f) for f in dataclasses.fields(cls) if f.name != "raw")
        assert mine == fields, f"einsora.types.{name} differs from the API's {name}"


def test_every_type_that_reads_an_answer_is_checked() -> None:
    api = json.loads(FIELDS.read_text())
    readers = {
        name
        for name in types.__all__
        if any(f.name == "raw" for f in dataclasses.fields(getattr(types, name)))
    }
    assert readers == set(api)
