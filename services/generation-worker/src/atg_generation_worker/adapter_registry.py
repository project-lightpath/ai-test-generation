"""Explicit output adapter selection for the worker entrypoint."""

from __future__ import annotations

from .adapters.java_junit_v1 import JAVA_JUNIT_V1

ADAPTERS = {JAVA_JUNIT_V1.name: JAVA_JUNIT_V1}


class AdapterConfigurationError(ValueError):
    """The required output adapter is missing or unsupported."""


def resolve_adapter(name: str | None):
    if not name:
        raise AdapterConfigurationError("generation_adapter_required")
    try:
        return ADAPTERS[name]
    except KeyError:
        raise AdapterConfigurationError("unknown_generation_adapter") from None
