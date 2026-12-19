from __future__ import annotations

import os
import sys
from importlib import import_module
from types import ModuleType
from typing import TYPE_CHECKING, TypeAlias

if TYPE_CHECKING:
    import httpx
    import httpx2

    AsyncHTTPClient: TypeAlias = httpx.AsyncClient | httpx2.AsyncClient
    HTTPTimeout: TypeAlias = httpx.Timeout | httpx2.Timeout

_BACKENDS = ("httpx", "httpx2")
_BACKEND_ENVVAR_NAME = "K8S_AGENT_SANDBOX_HTTP_BACKEND"


def load_http_backend() -> ModuleType:
    selected = os.getenv(key=_BACKEND_ENVVAR_NAME)
    if selected is not None and selected not in _BACKENDS:
        raise ValueError(
            f"{_BACKEND_ENVVAR_NAME} must be 'httpx' or 'httpx2'. "
            f"{selected!r} is not supported."
        )

    candidates = (selected,) if selected is not None else _BACKENDS
    for candidate in candidates:
        try:
            return import_module(candidate)
        except ModuleNotFoundError as exc:
            if exc.name != candidate:
                # only fall back to another candidate if the backend itself is missing
                raise

    extra = "async-next" if selected == "httpx2" else "async"
    missing = selected or "httpx or httpx2"
    raise ImportError(
        f"The async SDK requires {missing}. Install with "
        f"`pip install 'k8s-agent-sandbox[{extra}]'`"
    )


def backend_for_client(client: AsyncHTTPClient) -> ModuleType:
    for name in _BACKENDS:
        backend = sys.modules.get(name)
        if backend is not None and isinstance(client, backend.AsyncClient):
            return backend
    raise TypeError("Expected an httpx.AsyncClient or httpx2.AsyncClient.")


def http_error_types() -> tuple[type[Exception], ...]:
    """Return HTTP error classes from the loaded backends."""
    return tuple(
        backend.HTTPError
        for name in _BACKENDS
        if (backend := sys.modules.get(name)) is not None
    )
