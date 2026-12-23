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

"""Trajectory-scoped SandboxClaim session manager for multi-turn veRL rollouts."""

from __future__ import annotations

import asyncio
import contextlib
import dataclasses
import hashlib
import logging
import time
import weakref
from collections.abc import AsyncIterator, Awaitable, Callable
from typing import Any, Literal, Protocol, cast

from kubernetes_asyncio import client as async_k8s_client
from kubernetes_asyncio import config as async_k8s_config

from k8s_agent_sandbox.async_sandbox import AsyncSandbox
from k8s_agent_sandbox.async_sandbox_client import AsyncSandboxClient
from k8s_agent_sandbox.exceptions import SandboxNotFoundError
from k8s_agent_sandbox.models import ExecutionResult, FileEntry, SandboxFileConfig
from k8s_agent_sandbox.pod_metadata import validate_labels

from .config import VerlSandboxToolConfig

logger = logging.getLogger(__name__)

MANAGED_BY_LABEL_KEY = "app.kubernetes.io/managed-by"
MANAGED_BY_LABEL_VALUE = "k8s-agent-sandbox-verl"
SESSION_HASH_LABEL_KEY = "verl.agents.x-k8s.io/session-hash"
AGENT_DATA_SESSION_KEY = "_k8s_agent_sandbox_session_id"


class AsyncCommandsProtocol(Protocol):
    """Protocol for the ``sandbox.commands`` interface."""

    async def run(
        self,
        command: str,
        timeout: int = 60,
        command_timeout: float | None = None,
        *,
        env: dict[str, str] | None = None,
        cwd: str | None = None,
    ) -> ExecutionResult: ...


class AsyncFilesProtocol(Protocol):
    """Protocol for the ``sandbox.files`` interface."""

    async def write(
        self,
        path: str,
        content: bytes | str,
        timeout: int = 60,
        allow_unsafe_paths: bool = False,
        append: bool = False,
        create_only: bool = False,
    ) -> None: ...

    async def read(
        self,
        path: str,
        timeout: int = 60,
        allow_unsafe_paths: bool = False,
    ) -> bytes: ...

    async def list(
        self,
        path: str = ".",
        timeout: int = 60,
    ) -> list[FileEntry]: ...


class AsyncSandboxProtocol(Protocol):
    """Protocol satisfied by ``k8s_agent_sandbox.AsyncSandbox`` and test stand-ins."""

    claim_name: str | None
    sandbox_id: str
    namespace: str

    @property
    def commands(self) -> AsyncCommandsProtocol: ...

    @property
    def files(self) -> AsyncFilesProtocol: ...


class AsyncSandboxClientProtocol(Protocol):
    """Protocol satisfied by ``k8s_agent_sandbox.AsyncSandboxClient`` and fakes."""

    async def create_sandbox(
        self,
        warmpool: str,
        namespace: str = "default",
        sandbox_ready_timeout: int = 180,
        labels: dict[str, str] | None = None,
        *,
        claim_name: str | None = None,
        adopt_existing: bool = False,
        shutdown_after_seconds: int | None = None,
        shutdown_policy: Literal["Delete", "DeleteForeground", "Retain"] | None = None,
    ) -> AsyncSandboxProtocol: ...

    async def delete_sandbox(self, claim_name: str, namespace: str = "default") -> None: ...

    async def close(self) -> None: ...


ClientFactory = Callable[[VerlSandboxToolConfig], Awaitable[AsyncSandboxClientProtocol]]


@dataclasses.dataclass
class _SessionLockEntry:
    """Reference-counted per-session lock so active waiters never split locks."""

    lock: asyncio.Lock = dataclasses.field(default_factory=asyncio.Lock)
    waiters: int = 0


@dataclasses.dataclass
class SessionRecord:
    """Tracked SandboxClaim bound to a single veRL rollout trajectory."""

    session_id: str
    claim_name: str
    sandbox_id: str
    namespace: str
    warm_pool_name: str
    sandbox: AsyncSandboxProtocol
    created_at: float
    last_used_at: float
    ttl_s: int
    in_flight: int = 0
    invalidated: bool = False

    def is_expired(self, now: float, idle_ttl_s: float | None) -> bool:
        if self.invalidated or now - self.created_at >= self.ttl_s:
            return True
        if idle_ttl_s is not None and self.in_flight == 0 and now - self.last_used_at >= idle_ttl_s:
            return True
        return False


def session_label_hash(session_id: str) -> str:
    """Hash an arbitrary session ID into a 16-hex Kubernetes label value."""
    return hashlib.sha256(session_id.encode("utf-8")).hexdigest()[:16]


def resolve_trajectory_session_id(target: Any) -> str:
    """Extract the session ID from a ``str`` or a veRL ``AgentData`` instance."""
    if isinstance(target, str):
        return target
    extra_fields = getattr(target, "extra_fields", None)
    if isinstance(extra_fields, dict):
        stored = extra_fields.get(AGENT_DATA_SESSION_KEY)
        if isinstance(stored, str) and stored:
            return stored
    request_id = getattr(target, "request_id", None)
    if isinstance(request_id, str) and request_id:
        return request_id
    raise TypeError("target must be a session_id string or an AgentData object with request_id")


class _ContextBoundClientWrapper:
    """Closes an injected ``kubernetes_asyncio.client.ApiClient`` alongside ``AsyncSandboxClient``.

    ``AsyncK8sHelper`` treats an injected ``api_client`` as caller-owned and
    leaves it open on ``AsyncSandboxClient.close()``. Wrapping it ensures no
    ``aiohttp.ClientSession`` leaks when ``kube_context`` is configured.
    """

    def __init__(
        self,
        sdk_client: AsyncSandboxClientProtocol,
        owned_api_client: async_k8s_client.ApiClient | None,
    ) -> None:
        self._sdk_client = sdk_client
        self._owned_api_client = owned_api_client

    async def create_sandbox(
        self,
        warmpool: str,
        namespace: str = "default",
        sandbox_ready_timeout: int = 180,
        labels: dict[str, str] | None = None,
        *,
        claim_name: str | None = None,
        adopt_existing: bool = False,
        shutdown_after_seconds: int | None = None,
        shutdown_policy: Literal["Delete", "DeleteForeground", "Retain"] | None = None,
    ) -> AsyncSandboxProtocol:
        return await self._sdk_client.create_sandbox(
            warmpool=warmpool,
            namespace=namespace,
            sandbox_ready_timeout=sandbox_ready_timeout,
            labels=labels,
            claim_name=claim_name,
            adopt_existing=adopt_existing,
            shutdown_after_seconds=shutdown_after_seconds,
            shutdown_policy=shutdown_policy,
        )

    async def delete_sandbox(self, claim_name: str, namespace: str = "default") -> None:
        await self._sdk_client.delete_sandbox(claim_name, namespace=namespace)

    async def close(self) -> None:
        try:
            await self._sdk_client.close()
        finally:
            if self._owned_api_client is not None:
                await self._owned_api_client.close()
                self._owned_api_client = None


async def _default_client_factory(config: VerlSandboxToolConfig) -> AsyncSandboxClientProtocol:
    api_client: async_k8s_client.ApiClient | None = None
    if config.kube_context:
        api_client = await async_k8s_config.new_client_from_config(context=config.kube_context)
    sdk_client: AsyncSandboxClient[AsyncSandbox] = AsyncSandboxClient(
        connection_config=config.build_connection_config(),
        cleanup=False,
        api_client=api_client,
        file_config=SandboxFileConfig(max_download_size=config.max_file_read_bytes),
    )
    return _ContextBoundClientWrapper(
        cast(AsyncSandboxClientProtocol, sdk_client),
        api_client,
    )


_ManagerCacheKey = tuple[tuple[Any, ...], ClientFactory | None]


class SandboxSessionManager:
    """Manages trajectory-scoped ``SandboxClaim`` sessions across multi-turn tool calls.

    veRL's ``ToolAgentLoop._call_tool`` invokes ``create()``, ``execute()``, and
    ``release()`` around each individual tool call and instantiates each tool
    class separately from YAML. Sharing a ``SandboxSessionManager`` keyed by
    the live event loop and target warm-pool configuration lets ``Bash``,
    ``Python``, and ``File`` tools reuse one ``SandboxClaim`` across turns for
    the same trajectory and run parallel tool calls safely.
    """

    _loop_managers: weakref.WeakKeyDictionary[
        asyncio.AbstractEventLoop, dict[_ManagerCacheKey, SandboxSessionManager]
    ] = weakref.WeakKeyDictionary()
    _fallback_managers: dict[_ManagerCacheKey, SandboxSessionManager] = {}

    def __init__(
        self,
        config: VerlSandboxToolConfig,
        *,
        client_factory: ClientFactory | None = None,
        clock: Callable[[], float] = time.monotonic,
    ) -> None:
        self._config = config
        self._client_factory = client_factory or _default_client_factory
        self._clock = clock
        self._client: AsyncSandboxClientProtocol | None = None
        self._client_lock = asyncio.Lock()
        self._state_lock = asyncio.Lock()
        self._session_locks: dict[str, _SessionLockEntry] = {}
        self._sessions: dict[str, SessionRecord] = {}
        self._closed = False

    @classmethod
    def _registry_for_current_loop(cls) -> dict[_ManagerCacheKey, SandboxSessionManager]:
        try:
            loop = asyncio.get_running_loop()
        except RuntimeError:
            return cls._fallback_managers
        bucket = cls._loop_managers.get(loop)
        if bucket is None:
            bucket = {}
            cls._loop_managers[loop] = bucket
        return bucket

    @classmethod
    def _all_shared_managers(cls) -> list[SandboxSessionManager]:
        managers = list(cls._fallback_managers.values())
        for bucket in list(cls._loop_managers.values()):
            managers.extend(bucket.values())
        return managers

    @classmethod
    def for_config(
        cls,
        config: VerlSandboxToolConfig,
        *,
        client_factory: ClientFactory | None = None,
    ) -> SandboxSessionManager:
        """Return the shared manager for ``config`` on the current event loop."""
        registry = cls._registry_for_current_loop()
        key: _ManagerCacheKey = (config.pool_cache_key(), client_factory)
        manager = registry.get(key)
        if manager is None or manager._closed:
            manager = cls(config, client_factory=client_factory)
            registry[key] = manager
        return manager

    @classmethod
    async def release_request(cls, target: Any) -> int:
        """Release ``target`` (session ID or ``AgentData``) across shared managers."""
        session_id = resolve_trajectory_session_id(target)
        released = 0
        for manager in cls._all_shared_managers():
            if await manager.release_session(session_id):
                released += 1
        return released

    @classmethod
    async def close_all_shared(cls) -> None:
        """Close and clear all shared session managers."""
        managers = cls._all_shared_managers()
        cls._fallback_managers.clear()
        cls._loop_managers.clear()
        for manager in managers:
            await manager.close()

    @property
    def active_session_ids(self) -> list[str]:
        """Return currently cached session IDs."""
        return list(self._sessions.keys())

    def get_record(self, session_id: str) -> SessionRecord | None:
        """Return the active ``SessionRecord`` for ``session_id``, if any."""
        return self._sessions.get(session_id)

    async def _get_client(self) -> AsyncSandboxClientProtocol:
        if self._closed:
            raise RuntimeError("SandboxSessionManager is closed")
        if self._client is not None:
            return self._client
        async with self._client_lock:
            if self._closed:
                raise RuntimeError("SandboxSessionManager is closed")
            if self._client is None:
                self._client = await self._client_factory(self._config)
            return self._client

    @contextlib.asynccontextmanager
    async def _hold_session_lock(self, session_id: str) -> AsyncIterator[None]:
        async with self._state_lock:
            entry = self._session_locks.get(session_id)
            if entry is None:
                entry = _SessionLockEntry()
                self._session_locks[session_id] = entry
            entry.waiters += 1
        try:
            async with entry.lock:
                yield
        finally:
            async with self._state_lock:
                entry.waiters -= 1
                if (
                    entry.waiters == 0
                    and session_id not in self._sessions
                    and self._session_locks.get(session_id) is entry
                ):
                    self._session_locks.pop(session_id, None)

    @contextlib.asynccontextmanager
    async def checkout(
        self,
        session_id: str,
        *,
        warm_pool_name: str | None = None,
        claim_labels: dict[str, str] | None = None,
        ttl_s: int | None = None,
    ) -> AsyncIterator[SessionRecord]:
        """Acquire or reuse the sandbox for ``session_id`` for one tool operation."""
        if self._closed:
            raise RuntimeError("SandboxSessionManager is closed")
        await self._reap_stale_or_excess(exclude_session_id=session_id)
        async with self._hold_session_lock(session_id):
            if self._closed:
                raise RuntimeError("SandboxSessionManager is closed")
            now = self._clock()
            record = self._sessions.get(session_id)
            if record is not None and record.is_expired(now, self._config.idle_ttl_s):
                self._sessions.pop(session_id, None)
                await self._delete_claim_quietly(record)
                record = None

            if record is not None and warm_pool_name and record.warm_pool_name != warm_pool_name:
                raise ValueError(
                    f"Session '{session_id}' is already bound to warm pool "
                    f"'{record.warm_pool_name}', cannot switch to '{warm_pool_name}'"
                )

            if record is None:
                record = await self._create_record(
                    session_id,
                    warm_pool_name=warm_pool_name,
                    claim_labels=claim_labels,
                    ttl_s=ttl_s,
                )
                if self._closed:
                    await self._delete_claim_quietly(record)
                    raise RuntimeError("SandboxSessionManager is closed")
                self._sessions[session_id] = record

            record.in_flight += 1
            record.last_used_at = self._clock()

        try:
            yield record
        except SandboxNotFoundError:
            record.invalidated = True
            raise
        finally:
            async with self._hold_session_lock(session_id):
                record.in_flight = max(0, record.in_flight - 1)
                record.last_used_at = self._clock()
                if record.invalidated and record.in_flight == 0:
                    if self._sessions.get(session_id) is record:
                        self._sessions.pop(session_id, None)
                    await self._delete_claim_quietly(record)

    async def _create_record(
        self,
        session_id: str,
        *,
        warm_pool_name: str | None = None,
        claim_labels: dict[str, str] | None = None,
        ttl_s: int | None = None,
    ) -> SessionRecord:
        client = await self._get_client()
        resolved_pool = warm_pool_name or self._config.warm_pool_name
        resolved_ttl = ttl_s if ttl_s is not None else self._config.ttl_s
        if resolved_ttl <= 0:
            raise ValueError("ttl_s must be positive")
        if claim_labels:
            validate_labels(claim_labels)

        labels = {
            MANAGED_BY_LABEL_KEY: MANAGED_BY_LABEL_VALUE,
            SESSION_HASH_LABEL_KEY: session_label_hash(session_id),
            **self._config.claim_labels,
            **(claim_labels or {}),
        }
        sandbox = await client.create_sandbox(
            warmpool=resolved_pool,
            namespace=self._config.namespace,
            sandbox_ready_timeout=self._config.ready_timeout_s,
            labels=labels,
            shutdown_after_seconds=resolved_ttl,
            shutdown_policy="Delete",
        )
        claim_name = sandbox.claim_name or sandbox.sandbox_id
        now = self._clock()
        return SessionRecord(
            session_id=session_id,
            claim_name=claim_name,
            sandbox_id=sandbox.sandbox_id,
            namespace=sandbox.namespace,
            warm_pool_name=resolved_pool,
            sandbox=sandbox,
            created_at=now,
            last_used_at=now,
            ttl_s=resolved_ttl,
        )

    async def _reap_stale_or_excess(self, *, exclude_session_id: str) -> None:
        now = self._clock()
        candidates: list[str] = []
        for sid, rec in list(self._sessions.items()):
            if sid == exclude_session_id or rec.in_flight > 0:
                continue
            if rec.is_expired(now, self._config.idle_ttl_s):
                candidates.append(sid)

        max_sessions = self._config.max_active_sessions
        if max_sessions is not None:
            remaining_idle = [
                rec
                for sid, rec in self._sessions.items()
                if sid != exclude_session_id and sid not in candidates and rec.in_flight == 0
            ]
            active_total = len(self._sessions) - len(candidates)
            if exclude_session_id not in self._sessions:
                overflow = active_total + 1 - max_sessions
            else:
                overflow = active_total - max_sessions
            if overflow > 0 and remaining_idle:
                remaining_idle.sort(key=lambda r: r.last_used_at)
                candidates.extend(r.session_id for r in remaining_idle[:overflow])

        for sid in candidates:
            await self.release_session(sid, only_if_idle=True)

    async def release_session(self, session_id: str, *, only_if_idle: bool = False) -> bool:
        """Delete the ``SandboxClaim`` for ``session_id``; return True if removed."""
        async with self._hold_session_lock(session_id):
            record = self._sessions.get(session_id)
            if record is None:
                return False
            if only_if_idle and record.in_flight > 0:
                return False
            self._sessions.pop(session_id, None)
            await self._delete_claim_quietly(record)
            return True

    async def _delete_claim_quietly(self, record: SessionRecord) -> None:
        if self._client is None:
            return
        try:
            await self._client.delete_sandbox(record.claim_name, namespace=record.namespace)
        except SandboxNotFoundError:
            return
        except Exception as exc:
            logger.warning(
                "Failed to delete SandboxClaim '%s' in namespace '%s': %s",
                record.claim_name,
                record.namespace,
                exc,
            )

    async def close(self) -> None:
        """Delete all tracked sessions and close the underlying SDK client."""
        self._closed = True
        async with self._state_lock:
            known_sids = set(self._sessions.keys()) | set(self._session_locks.keys())
        for sid in known_sids:
            await self.release_session(sid)
        async with self._client_lock:
            client = self._client
            self._client = None
        if client is not None:
            await client.close()
