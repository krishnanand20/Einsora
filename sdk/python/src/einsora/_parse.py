"""Turns the API's JSON into the SDK's dataclasses, checking every value's type.

A field the SDK doesn't know is kept, with everything else the server sent, in ``raw``. A field of
the wrong type is an error: the SDK never guesses what a value meant.
"""

from __future__ import annotations

import dataclasses
import functools
import re
import types
import typing
from datetime import datetime
from typing import Any, TypeVar, cast

from ._errors import EinsoraError

T = TypeVar("T")


class ResponseError(EinsoraError):
    """The server's answer isn't what the API promises: a field of the wrong type, or not JSON."""


# Go writes times in RFC 3339 with up to nine fractional digits; Python keeps six.
_FRACTION = re.compile(r"(\.\d{6})\d+")


def parse_time(value: str) -> datetime:
    """An RFC 3339 time from the API, timezone-aware, to the microsecond."""
    try:
        t = datetime.fromisoformat(_FRACTION.sub(r"\1", value).replace("Z", "+00:00"))
    except ValueError:
        raise ResponseError(f"the server sent {value!r} as a time") from None
    if t.tzinfo is None:
        raise ResponseError(f"the server sent a time without its timezone: {value!r}")
    return t


def json_name(f: dataclasses.Field[Any]) -> str:
    """The JSON key of a dataclass field: its name, or ``json`` in its metadata (for ``from``)."""
    return str(f.metadata.get("json", f.name))


@functools.cache
def _hints(cls: type) -> dict[str, Any]:
    return typing.get_type_hints(cls)


def parse(cls: type[T], data: object, where: str = "") -> T:
    """data, a JSON object, as cls, a dataclass with a ``raw`` field that keeps data whole."""
    where = where or cls.__name__
    if not isinstance(data, dict):
        raise ResponseError(f"the server sent {where} as {_kind(data)}, not an object")
    hints = _hints(cast(type, cls))
    values: dict[str, Any] = {}
    for f in dataclasses.fields(cast(Any, cls)):
        if f.name == "raw":
            continue
        key = json_name(f)
        if key not in data:
            continue  # the server left it out: the field's default (Go's omitempty)
        values[f.name] = _value(hints[f.name], data[key], f"{where}.{key}")
    return cast(T, cast(Any, cls)(**values, raw=data))


def parse_items(cls: type[T], data: object, where: str) -> tuple[T, ...]:
    """The ``items`` of a list response, each as cls."""
    if not isinstance(data, dict):
        raise ResponseError(f"the server sent {where} as {_kind(data)}, not an object")
    items = data.get("items")
    if items is None:
        return ()
    if not isinstance(items, list):
        raise ResponseError(f"the server sent {where}.items as {_kind(items)}, not a list")
    return tuple(parse(cls, item, f"{where}.items[{i}]") for i, item in enumerate(items))


def _value(tp: Any, v: object, where: str) -> Any:
    origin = typing.get_origin(tp)
    if origin is typing.Union or origin is types.UnionType:
        if v is None:
            return None
        (inner,) = [a for a in typing.get_args(tp) if a is not type(None)]
        return _value(inner, v, where)
    if origin is tuple:
        if v is None:
            return ()  # Go writes an empty list as null
        if not isinstance(v, list):
            raise ResponseError(f"the server sent {where} as {_kind(v)}, not a list")
        item = typing.get_args(tp)[0]
        return tuple(_value(item, x, f"{where}[{i}]") for i, x in enumerate(v))
    if dataclasses.is_dataclass(tp):
        return parse(cast(type, tp), v, where)
    if tp is datetime:
        if not isinstance(v, str):
            raise ResponseError(f"the server sent {where} as {_kind(v)}, not a time")
        return parse_time(v)
    if tp is bool:
        if isinstance(v, bool):
            return v
    elif tp is int:
        if isinstance(v, int) and not isinstance(v, bool):
            return v
    elif tp is str:
        if isinstance(v, str):
            return v
    else:
        raise TypeError(f"{where}: no parser for {tp!r}")  # a bug in the SDK's types
    raise ResponseError(f"the server sent {where} as {_kind(v)}, not {tp.__name__}")


def _kind(v: object) -> str:
    match v:
        case None:
            return "null"
        case bool():
            return "a boolean"
        case int() | float():
            return "a number"
        case str():
            return "a string"
        case list():
            return "a list"
        case dict():
            return "an object"
    return type(v).__name__
