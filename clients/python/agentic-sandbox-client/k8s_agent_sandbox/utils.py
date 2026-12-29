# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Utility functions for the Kubernetes Agent Sandbox Python client."""

from collections.abc import AsyncIterator, Iterator, Mapping, Sequence
from contextlib import asynccontextmanager, contextmanager, suppress
from contextvars import ContextVar
from datetime import datetime, timedelta, timezone
import _thread
import functools
import inspect
import ipaddress
import json
import os
import signal
import sys
import tempfile
import threading
import time
from typing import Any, Callable, Literal, ParamSpec, TypeVar, cast

from .constants import SANDBOX_NAME_HASH_LABEL
from .models import (
    SandboxClaimEnvVar,
    SandboxConnectionConfig,
    SandboxdInClusterConnectionConfig,
    SandboxdPodTunnelConnectionConfig,
    SandboxdRouterTunnelConnectionConfig,
)


def sandboxd_auth_headers(config: SandboxConnectionConfig) -> dict[str, str]:
    """Return the transport credential for REST headers and gRPC metadata."""
    if isinstance(config, SandboxdRouterTunnelConnectionConfig):
        headers = {}
        if config.router_auth_token is not None:
            headers["authorization"] = f"Bearer {config.router_auth_token.get_secret_value()}"
        # The router strips Authorization, so sandboxd gets its token here.
        if config.auth_token is not None:
            headers["x-sandboxd-token"] = config.auth_token.get_secret_value()
        return headers
    if isinstance(config, (SandboxdPodTunnelConnectionConfig, SandboxdInClusterConnectionConfig)):
        if config.auth_token is not None:
            return {"authorization": f"Bearer {config.auth_token.get_secret_value()}"}
    return {}


def merge_headers(*layers: Mapping[str, str] | None) -> dict[str, str]:
    """Merge header mappings case-insensitively; later layers win.

    ``None`` layers are skipped. Returns a new dict.
    """
    merged: dict[str, tuple[str, str]] = {}
    for layer in layers:
        for name, value in (layer or {}).items():
            merged[name.lower()] = (name, value)
    return dict(merged.values())


P = ParamSpec("P")
R = TypeVar("R")


_skip_latency_metric_var: ContextVar[bool] = ContextVar(
    "skip_latency_metric", default=False
)


def skip_latency_metric() -> None:
    """Suppress the latency sample of the current record_latency invocation only."""
    _skip_latency_metric_var.set(True)


def record_latency(metric: Any) -> Callable[[Callable[P, R]], Callable[P, R]]:
    """Decorator to measure and record execution latency to a Prometheus metric.

    Does not record metrics if skip_latency_metric() is called during execution.
    Suppression is local to the invocation, so a concurrent call cannot suppress
    another call's sample.
    """
    def decorator(func: Callable[P, R]) -> Callable[P, R]:
        @functools.wraps(func)
        def wrapper(self: Any, *args: P.args, **kwargs: P.kwargs) -> R:
            token = _skip_latency_metric_var.set(False)
            start_time = time.perf_counter()
            response = None
            try:
                response = func(self, *args, **kwargs)
                return response
            except Exception as e:
                if not _skip_latency_metric_var.get():
                    status = "failure"
                    duration = (time.perf_counter() - start_time) * 1000.0
                    metric.labels(status=status).observe(duration)
                raise
            finally:
                skip = _skip_latency_metric_var.get()
                _skip_latency_metric_var.reset(token)
                if response is not None and not skip:
                    duration = (time.perf_counter() - start_time) * 1000.0
                    status = "success" if getattr(response, "success", False) else "failure"
                    metric.labels(status=status).observe(duration)
        return cast(Callable[P, R], wrapper)
    return decorator

def construct_sandbox_claim_lifecycle_spec(
    shutdown_after_seconds: int | None = None,
    *,
    shutdown_policy: Literal["Delete", "DeleteForeground", "Retain"] | None = None,
    ttl_seconds_after_finished: int | None = None,
) -> dict[str, Any]:
    """Construct spec.lifecycle from optional timers and shutdownPolicy.

    When a timer is set and no policy is given, the SDK sends Delete; the API's
    own default for an omitted policy is Retain. Omitted options produce an
    empty dict. Invalid policies or timer values raise ValueError.
    """
    lifecycle: dict[str, Any] = {}
    if shutdown_policy is not None:
        if shutdown_policy not in ("Delete", "DeleteForeground", "Retain"):
            raise ValueError(
                f"shutdown_policy must be Delete, DeleteForeground, or Retain, got {shutdown_policy!r}"
            )
        lifecycle["shutdownPolicy"] = shutdown_policy
    if ttl_seconds_after_finished is not None:
        if not (type(ttl_seconds_after_finished) is int and 0 <= ttl_seconds_after_finished <= 2147483647):
            raise ValueError(
                f"ttl_seconds_after_finished must be a nonnegative 32-bit integer, got {ttl_seconds_after_finished!r}"
            )
        lifecycle["ttlSecondsAfterFinished"] = ttl_seconds_after_finished
    if shutdown_after_seconds is not None:
        if type(shutdown_after_seconds) is not int:
            raise ValueError(
                f"shutdown_after_seconds must be an integer, got {type(shutdown_after_seconds).__name__}"
            )
        if shutdown_after_seconds <= 0:
            raise ValueError(
                f"shutdown_after_seconds must be positive, got {shutdown_after_seconds}"
            )
        try:
            shutdown_time = datetime.now(timezone.utc) + timedelta(seconds=shutdown_after_seconds)
        except OverflowError:
            raise ValueError(
                f"shutdown_after_seconds is too large: {shutdown_after_seconds}"
            ) from None
        lifecycle["shutdownTime"] = shutdown_time.strftime("%Y-%m-%dT%H:%M:%SZ")
    if lifecycle:
        lifecycle.setdefault("shutdownPolicy", "Delete")
    return lifecycle


def sandbox_handle_options(
    file_config: Any | None, wait_for_termination: bool, termination_timeout: float,
) -> dict[str, Any]:
    """Returns the client settings to pass to a sandbox handle, leaving defaults out.

    Omitting defaults keeps a ``sandbox_class`` written against the older
    constructor working.
    """
    options: dict[str, Any] = {}
    if file_config is not None:
        options["file_config"] = file_config
    if wait_for_termination:
        options["wait_for_termination"] = True
        options["termination_timeout"] = termination_timeout
    return options


def claim_uid(claim: Mapping[str, Any] | None) -> str | None:
    """Returns the UID of a SandboxClaim object, or ``None`` if it is missing."""
    if not isinstance(claim, Mapping):
        return None
    uid = (claim.get("metadata") or {}).get("uid")
    return uid if isinstance(uid, str) and uid else None


def pin_claim_uid(sandbox: Any, claim: Mapping[str, Any] | None) -> None:
    """Makes a waiting ``terminate()`` delete only this claim, even if its name is reused."""
    uid = claim_uid(claim)
    if uid and sandbox._wait_for_termination:
        sandbox._claim_uid_to_delete = uid


def claim_delete_options(
    expected_uid: str | None, foreground: bool, *, options: Callable[..., Any], preconditions: Callable[..., Any],
) -> Any | None:
    """Builds the delete body for a SandboxClaim, or ``None`` when no option is set.

    The sync and async Kubernetes clients ship separate ``V1DeleteOptions`` and
    ``V1Preconditions`` classes, so the caller passes in the ones it uses.
    """
    kwargs: dict[str, Any] = {}
    if expected_uid is not None:
        kwargs["preconditions"] = preconditions(uid=expected_uid)
    if foreground:
        kwargs["propagation_policy"] = "Foreground"
    return options(**kwargs) if kwargs else None


def select_pod_ip(ips: Sequence[object] | None) -> str | None:
    """Selects a prioritized and normalized Pod IP address from a list of IPs.

    Scans the list of IP entries, validates them, and returns the
    normalized/canonical IP address string (preferring IPv4 over IPv6).

    The elements in the input list can be:
    - String representation of IP addresses (e.g. "10.0.0.1").
    - Mappings containing an "ip" key (e.g. {"ip": "10.0.0.1"}).
    - Objects containing an "ip" attribute.

    In dual-stack environments, we explicitly prefer IPv4 over IPv6.
    If no IPv4 is found, it falls back to the first syntactically valid IP.
    IPv4-mapped IPv6 addresses (e.g., "::ffff:10.0.0.1") are normalized and
    returned as standard IPv4 addresses (e.g., "10.0.0.1").
    """
    if not ips:
        return None

    first_valid: str | None = None
    for ip_entry in ips:
        ip_str = None
        if isinstance(ip_entry, str):
            ip_str = ip_entry
        elif isinstance(ip_entry, Mapping):
            ip_str = ip_entry.get("ip")
        elif ip_entry is not None:
            ip_str = getattr(ip_entry, "ip", None)

        if not isinstance(ip_str, str) or not ip_str:
            continue
        cleaned = ip_str.strip()
        if not cleaned:
            continue
        try:
            parsed = ipaddress.ip_address(cleaned)
            if parsed.version == 4:
                return str(parsed)
            if isinstance(parsed, ipaddress.IPv6Address) and parsed.ipv4_mapped:
                return str(parsed.ipv4_mapped)

            if first_valid is None:
                first_valid = str(parsed)
        except ValueError:
            continue

    return first_valid


def is_valid_ip(s: str) -> bool:
    if not isinstance(s, str):
        return False
    import ipaddress
    try:
        ipaddress.ip_address(s)
        return True
    except ValueError:
        return False


def _is_integer_label(label: str) -> bool:
    if not label:
        return False
    if label.isdigit():
        return True
    if label.lower().startswith("0x"):
        val = label[2:]
        return len(val) == 0 or all(c in "0123456789abcdef" for c in val.lower())
    return False


def is_valid_gateway_hostname(s: str) -> bool:
    if not isinstance(s, str):
        return False
    if not s or len(s) > 253:
        return False
    labels = s.split('.')
    # Reject hostnames that consist entirely of integer labels (decimal or hex)
    # as they can resolve to loopback or other IP addresses via libc resolvers.
    if all(_is_integer_label(label) for label in labels):
        return False
    # Enforce DNS label length limit of 63 characters (RFC 1123 / RFC 1035)
    if any(len(label) > 63 for label in labels):
        return False
    for i, c in enumerate(s):
        if 'a' <= c <= 'z' or 'A' <= c <= 'Z' or '0' <= c <= '9':
            continue
        elif c == '-':
            if i == 0 or s[i-1] == '.':
                return False
        elif c == '.':
            if i == 0 or s[i-1] == '.' or s[i-1] == '-':
                return False
        else:
            return False
    last = s[-1]
    return last != '-' and last != '.'


def extract_sandbox_name_hash(sandbox_object: dict[str, Any]) -> str | None:
    status = sandbox_object.get("status") or {}
    selector = status.get("selector") or ""
    for requirement in selector.split(","):
        key, sep, value = requirement.partition("=")
        if sep and key.strip() == SANDBOX_NAME_HASH_LABEL:
            return value.strip() or None

    return None


def current_not_ready(obj: Mapping[str, Any]) -> Mapping[str, Any] | None:
    """Return the object's Ready=False condition, or None if Ready is absent,
    not False, or describes an older generation than the object's current spec.

    A failure reported for an older generation may already be fixed by the
    current spec, so it must not end a wait.
    """
    generation = (obj.get("metadata") or {}).get("generation")
    for cond in (obj.get("status") or {}).get("conditions") or []:
        if cond.get("type") != "Ready":
            continue
        if cond.get("status") != "False":
            return None
        observed = cond.get("observedGeneration")
        if observed and generation is not None and observed < generation:
            return None
        return cast(Mapping[str, Any], cond)
    return None


def construct_sandbox_claim_env_spec(env: Mapping[str, str] | None) -> list[SandboxClaimEnvVar]:
    """Construct SandboxClaim env spec entries from a mapping of names to values."""
    if not env:
        return []

    return [
        SandboxClaimEnvVar(name=name, value=value)
        for name, value in env.items()
    ]


def kubeconfig_from_configuration(
    configuration: Any,
    authorization: str | None,
    default_headers: Mapping[str, str] | None = None,
) -> dict[str, Any]:
    """Build a kubeconfig for the cluster a Kubernetes ``Configuration`` targets.

    ``authorization`` is the resolved ``Authorization`` header value, falling
    back to the ``Authorization`` in ``default_headers``. Only a bearer token is
    carried over; basic auth is not. ``default_headers`` are the
    ``ApiClient``'s; besides that token, only the impersonation user and group
    are carried over.
    """
    cluster: dict[str, Any] = {"server": configuration.host}
    # kubectl rejects a CA with insecure-skip-tls-verify. The Python clients
    # ignore the CA when verify_ssl is off, so do the same.
    if not configuration.verify_ssl:
        cluster["insecure-skip-tls-verify"] = True
    elif configuration.ssl_ca_cert:
        cluster["certificate-authority"] = configuration.ssl_ca_cert
    if getattr(configuration, "tls_server_name", None):
        cluster["tls-server-name"] = configuration.tls_server_name
    if getattr(configuration, "proxy", None):
        cluster["proxy-url"] = configuration.proxy

    user: dict[str, Any] = {}
    if configuration.cert_file:
        user["client-certificate"] = configuration.cert_file
    if configuration.key_file:
        user["client-key"] = configuration.key_file
    headers = {k.lower(): v for k, v in (default_headers or {}).items()}
    # An ApiClient built with header_name/header_value has no api_key token.
    scheme, _, credential = (authorization or headers.get("authorization") or "").partition(" ")
    if scheme.lower() == "bearer" and credential:
        user["token"] = credential
    if headers.get("impersonate-user"):
        user["as"] = headers["impersonate-user"]
    if headers.get("impersonate-group"):
        user["as-groups"] = [headers["impersonate-group"]]

    return {
        "apiVersion": "v1",
        "kind": "Config",
        "clusters": [{"name": "sandbox", "cluster": cluster}],
        "users": [{"name": "sandbox", "user": user}],
        "contexts": [
            {"name": "sandbox", "context": {"cluster": "sandbox", "user": "sandbox"}}
        ],
        "current-context": "sandbox",
    }


# load_kube_config stores a token under BearerToken. Older kubernetes releases
# and hand-built configurations use authorization.
_AUTHORIZATION_KEYS = ("BearerToken", "authorization")


@contextmanager
def _temporary_kubeconfig(
    api_client: Any, authorization: str | None
) -> Iterator[list[str]]:
    # mkstemp creates the file 0600, and it can hold a bearer token.
    fd, path = tempfile.mkstemp(prefix="sandbox-kubeconfig-", suffix=".json")
    try:
        with os.fdopen(fd, "w") as f:
            json.dump(
                kubeconfig_from_configuration(
                    api_client.configuration, authorization, api_client.default_headers
                ),
                f,
            )
        yield ["--kubeconfig", path]
    finally:
        with suppress(FileNotFoundError):
            os.unlink(path)


@contextmanager
def kubectl_kubeconfig_args(api_client: Any | None) -> Iterator[list[str]]:
    """Yield the ``kubectl`` flags that target an injected ``ApiClient``'s cluster.

    ``kubectl`` otherwise uses the ambient kubeconfig, which may be a different
    cluster than the one ``api_client`` talks to. Yields no flags when
    ``api_client`` is None. The kubeconfig is deleted on exit, which is safe
    once ``kubectl`` has started because it reads the file only at startup.
    """
    if api_client is None:
        yield []
        return
    configuration = api_client.configuration
    authorization = None
    for key in _AUTHORIZATION_KEYS:
        authorization = configuration.get_api_key_with_prefix(key)
        if authorization:
            break
    with _temporary_kubeconfig(api_client, authorization) as args:
        yield args


@asynccontextmanager
async def async_kubectl_kubeconfig_args(api_client: Any | None) -> AsyncIterator[list[str]]:
    """Async variant of :func:`kubectl_kubeconfig_args` for ``kubernetes_asyncio``."""
    if api_client is None:
        yield []
        return
    configuration = api_client.configuration
    authorization = None
    for key in _AUTHORIZATION_KEYS:
        # kubernetes_asyncio runs a possibly async refresh hook here.
        authorization = configuration.get_api_key_with_prefix(key)
        if inspect.isawaitable(authorization):
            authorization = await authorization
        if authorization:
            break
    with _temporary_kubeconfig(api_client, authorization) as args:
        yield args


# Total time SIGTERM cleanup may take, kept well inside the Kubernetes default 30 s grace period.
_SIGTERM_CLEANUP_TIMEOUT_SECONDS = 10

# Keyed by a token per registration, so a stale stop function cannot remove a later one.
_sigterm_cleanups: dict[object, tuple[int, Callable[[], None]]] = {}


def run_cleanup_on_sigterm(cleanup: Callable[[], None]) -> Callable[[], None]:
    """Runs cleanup on SIGTERM, then terminates the process as SIGTERM normally would.

    Returns a function that stops it, and the last one stopped restores the default
    SIGTERM action. Registering the same cleanup again returns a no-op. Only the main
    thread can install the handler. An existing SIGTERM handler or an ignored SIGTERM
    is left alone.
    """
    if any(registered is cleanup for _, registered in _sigterm_cleanups.values()):
        return lambda: None
    token = object()
    _sigterm_cleanups[token] = (os.getpid(), cleanup)
    _swap_sigterm_handler(signal.SIG_DFL, _on_sigterm)

    def stop() -> None:
        _sigterm_cleanups.pop(token, None)
        if not _sigterm_cleanups:
            _swap_sigterm_handler(_on_sigterm, signal.SIG_DFL)

    return stop


def _swap_sigterm_handler(old: Any, new: Any) -> None:
    # signal.signal() only works on the main thread.
    if threading.current_thread() is threading.main_thread() and signal.getsignal(signal.SIGTERM) is old:
        signal.signal(signal.SIGTERM, new)


def _terminate(signum: int) -> None:
    # raise_signal() signals the calling thread, so the default action ends the
    # process before it returns, also when called from the timeout thread.
    signal.raise_signal(signum)
    # PID 1 does not get the default SIGTERM action, so exit explicitly.
    os._exit(128 + signum)


def _terminate_after_timeout(signum: int) -> None:
    time.sleep(_SIGTERM_CLEANUP_TIMEOUT_SECONDS)
    _terminate(signum)


def _on_sigterm(signum: int, frame: Any) -> None:
    # Clean up here rather than raising SystemExit: interpreter exit waits for
    # non-daemon threads before atexit runs, so it may never get there.
    signal.signal(signum, signal.SIG_DFL)
    try:
        # Ends the process if cleanup takes too long, for example on a stalled API server.
        # Not threading.Timer, which can deadlock or never fire if the signal interrupted
        # the main thread while it held one of threading's internal locks.
        _thread.start_new_thread(_terminate_after_timeout, (signum,))
        pid = os.getpid()
        for owner, cleanup in list(_sigterm_cleanups.values()):
            # A forked child must not delete sandboxes its parent still uses.
            if owner == pid:
                try:
                    cleanup()
                except Exception as e:
                    if sys.stderr is not None:
                        print(f"[agent-sandbox] Warning: SIGTERM cleanup failed: {e}", file=sys.stderr)
    finally:
        _terminate(signum)
