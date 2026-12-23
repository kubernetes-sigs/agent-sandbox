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
from datetime import datetime, timedelta, timezone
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

from .config import VerlSandboxToolConfig, validate_string_labels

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
        path: str,
        timeout: int = 60,
    ) -> list[FileEntry]: ...


class AsyncSandboxProtocol(Protocol):
    """Protocol satisfied by ``k8s_agent_sandbox.AsyncSandbox`` and test stand-ins."""

    claim_name: str | None
    sandbox_id: str
    namespace: str

    @property
    def commands(self) -> AsyncCommandsProtocol | None: ...

    @property
    def files(self) -> AsyncFilesProtocol | None: ...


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
    release_requested: bool = False
    cleanup_started: bool = False
    deleted: bool = False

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
    """Extract the session ID from a non-empty ``str`` or a veRL ``AgentData`` instance."""
    if isinstance(target, str):
        if not target:
            raise ValueError("session_id must be a non-empty string")
        return target
    extra_fields = getattr(target, "extra_fields", None)
    if isinstance(extra_fields, dict):
        stored = extra_fields.get(AGENT_DATA_SESSION_KEY)
        if isinstance(stored, str) and stored:
            return stored
    request_id = getattr(target, "request_id", None)
    if isinstance(request_id, str) and request_id:
        return request_id
    raise TypeError("target must be a non-empty session_id string or an AgentData object with request_id")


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
        self._closing_client: AsyncSandboxClientProtocol | None = None
        self._client_lock = asyncio.Lock()
        self._session_locks: dict[str, _SessionLockEntry] = {}
        self._sessions: dict[str, SessionRecord] = {}
        # Detached records keyed by id(record) while finishing in-flight checkouts.
        self._closing_records: dict[int, SessionRecord] = {}
        # Failed deletions kept outside _sessions so they are retried without being reused.
        self._pending_deletes: dict[tuple[str, str], str] = {}
        # Reference-counted session IDs currently acquiring or creating a sandbox.
        self._creating_sessions: dict[str, int] = {}
        self._in_flight_deletes = 0
        self._deletes_drained = asyncio.Event()
        self._deletes_drained.set()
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
    async def release_request(cls, target: Any, *, force: bool = False) -> int:
        """Release ``target`` (session ID or ``AgentData``) across shared managers."""
        session_id = resolve_trajectory_session_id(target)
        released = 0
        for manager in cls._all_shared_managers():
            if await manager.release_session(session_id, force=force):
                released += 1
        return released

    @classmethod
    async def close_all_shared(cls) -> None:
        """Close and clear all shared session managers."""
        managers = cls._all_shared_managers()
        cls._fallback_managers.clear()
        cls._loop_managers.clear()
        first_error: Exception | None = None
        for manager in managers:
            try:
                await manager.close()
            except Exception as exc:
                if first_error is None:
                    first_error = exc
        if first_error is not None:
            raise first_error

    @property
    def active_session_ids(self) -> list[str]:
        """Return currently cached session IDs."""
        return list(self._sessions.keys())

    @property
    def pending_delete_claims(self) -> list[tuple[str, str]]:
        """Return ``(namespace, claim_name)`` pairs awaiting deletion retry."""
        return list(self._pending_deletes.keys())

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
        entry = self._session_locks.get(session_id)
        if entry is None:
            entry = _SessionLockEntry()
            self._session_locks[session_id] = entry
        entry.waiters += 1
        try:
            async with entry.lock:
                yield
        finally:
            entry.waiters -= 1
            if entry.waiters == 0 and self._session_locks.get(session_id) is entry:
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
        if not session_id:
            raise ValueError("session_id must be a non-empty string")
        if self._closed:
            raise RuntimeError("SandboxSessionManager is closed")
        if warm_pool_name is not None and (
            not isinstance(warm_pool_name, str) or not warm_pool_name
        ):
            raise ValueError("warm_pool_name must be a non-empty string")
        if ttl_s is not None:
            if isinstance(ttl_s, bool) or not isinstance(ttl_s, int) or ttl_s <= 0:
                raise ValueError("ttl_s must be a positive integer")
            try:
                _ = datetime.now(timezone.utc) + timedelta(seconds=ttl_s)
            except OverflowError as exc:
                raise ValueError(f"ttl_s is too large: {ttl_s}") from exc
        validated_labels = (
            validate_string_labels(claim_labels) if claim_labels is not None else None
        )
        existing_now = self._sessions.get(session_id)
        if (
            existing_now is not None
            and warm_pool_name
            and existing_now.warm_pool_name != warm_pool_name
            and (
                not existing_now.is_expired(self._clock(), self._config.idle_ttl_s)
                and (not existing_now.release_requested or existing_now.in_flight > 0)
            )
        ):
            raise ValueError(
                f"Session '{session_id}' is already bound to warm pool "
                f"'{existing_now.warm_pool_name}', cannot switch to '{warm_pool_name}'"
            )

        self._creating_sessions[session_id] = self._creating_sessions.get(session_id, 0) + 1
        try:
            await self._reap_stale_or_excess(exclude_session_id=session_id)
            async with self._hold_session_lock(session_id):
                if self._closed:
                    raise RuntimeError("SandboxSessionManager is closed")
                now = self._clock()
                record = self._sessions.get(session_id)
                if record is not None and (
                    (record.release_requested and record.in_flight == 0)
                    or record.is_expired(now, self._config.idle_ttl_s)
                ):
                    self._sessions.pop(session_id, None)
                    if record.in_flight == 0:
                        await self._delete_record_claim(record)
                    else:
                        record.release_requested = True
                        self._closing_records[id(record)] = record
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
                        claim_labels=validated_labels,
                        ttl_s=ttl_s,
                    )
                    if self._closed:
                        await self._delete_record_claim(record)
                        raise RuntimeError("SandboxSessionManager is closed")
                    self._sessions[session_id] = record

                record.in_flight += 1
                record.last_used_at = self._clock()
        finally:
            remaining = self._creating_sessions.get(session_id, 0) - 1
            if remaining <= 0:
                self._creating_sessions.pop(session_id, None)
            else:
                self._creating_sessions[session_id] = remaining

        try:
            yield record
        except SandboxNotFoundError:
            record.invalidated = True
            raise
        finally:
            await self._finish_checkout(session_id, record)

    @contextlib.asynccontextmanager
    async def checkout_existing(
        self,
        session_id: str,
    ) -> AsyncIterator[SessionRecord | None]:
        """Check out an active, unexpired session without creating a replacement."""
        if self._closed:
            yield None
            return
        record: SessionRecord | None = None
        async with self._hold_session_lock(session_id):
            if not self._closed:
                now = self._clock()
                candidate = self._sessions.get(session_id)
                if candidate is not None:
                    if (
                        candidate.release_requested and candidate.in_flight == 0
                    ) or candidate.is_expired(now, self._config.idle_ttl_s):
                        self._sessions.pop(session_id, None)
                        if candidate.in_flight == 0:
                            await self._delete_record_claim(candidate)
                        else:
                            candidate.release_requested = True
                            self._closing_records[id(candidate)] = candidate
                    else:
                        candidate.in_flight += 1
                        candidate.last_used_at = now
                        record = candidate

        if record is None:
            yield None
            return

        try:
            yield record
        except SandboxNotFoundError:
            record.invalidated = True
            raise
        finally:
            await self._finish_checkout(session_id, record)

    async def _finish_checkout(self, session_id: str, record: SessionRecord) -> None:
        async with self._hold_session_lock(session_id):
            record.in_flight = max(0, record.in_flight - 1)
            record.last_used_at = self._clock()
            if (record.invalidated or record.release_requested) and record.in_flight == 0:
                if self._sessions.get(session_id) is record:
                    self._sessions.pop(session_id, None)
                self._closing_records.pop(id(record), None)
                await self._delete_record_claim(record)
        max_sessions = self._config.max_active_sessions
        if max_sessions is not None and not self._closed and len(self._sessions) > max_sessions:
            await self._reap_stale_or_excess(exclude_session_id="")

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
        validated_override = (
            validate_string_labels(claim_labels) if claim_labels is not None else {}
        )

        labels = {
            MANAGED_BY_LABEL_KEY: MANAGED_BY_LABEL_VALUE,
            SESSION_HASH_LABEL_KEY: session_label_hash(session_id),
            **self._config.claim_labels,
            **validated_override,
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

    async def _reap_stale_or_excess(
        self,
        *,
        exclude_session_id: str,
    ) -> None:
        await self._retry_pending_deletes(exclude_session_id=exclude_session_id)
        now = self._clock()
        candidates: list[SessionRecord] = []
        candidate_ids: set[str] = set()
        for sid, rec in list(self._sessions.items()):
            if sid == exclude_session_id or rec.in_flight > 0:
                continue
            if rec.release_requested or rec.is_expired(now, self._config.idle_ttl_s):
                candidates.append(rec)
                candidate_ids.add(sid)

        max_sessions = self._config.max_active_sessions
        if max_sessions is not None:
            remaining_idle = [
                rec
                for sid, rec in self._sessions.items()
                if sid != exclude_session_id
                and sid not in candidate_ids
                and sid not in self._creating_sessions
                and rec.in_flight == 0
            ]
            live_session_ids = (set(self._sessions.keys()) - candidate_ids) | set(
                self._creating_sessions.keys()
            )
            if exclude_session_id:
                live_session_ids.add(exclude_session_id)
            overflow = len(live_session_ids) - max_sessions
            if overflow > 0 and remaining_idle:
                remaining_idle.sort(key=lambda r: r.last_used_at)
                candidates.extend(remaining_idle[:overflow])

        for cand in candidates:
            await self.release_session(
                cand.session_id,
                only_if_idle=True,
                expected_record=cand,
            )

    def _has_pending_for_session(self, session_id: str) -> bool:
        return any(sid == session_id for sid in self._pending_deletes.values())

    def _has_closing_for_session(self, session_id: str) -> bool:
        return any(
            rec.session_id == session_id for rec in self._closing_records.values()
        )

    async def release_session(
        self,
        session_id: str,
        *,
        only_if_idle: bool = False,
        expected_record: SessionRecord | None = None,
        force: bool = False,
    ) -> bool:
        """Delete the ``SandboxClaim`` for ``session_id``; return True once deleted.

        Deletes remain deferred while ``record.in_flight > 0`` unless ``force``
        is True. ``only_if_idle`` and ``force`` cannot both be True.
        """
        if only_if_idle and force:
            raise ValueError("only_if_idle and force cannot both be True")
        async with self._hold_session_lock(session_id):
            if expected_record is not None:
                record = self._sessions.get(session_id)
                if record is not expected_record or record.in_flight > 0:
                    return False
                self._sessions.pop(session_id, None)
                self._closing_records.pop(id(record), None)
                deleted_ok = await self._delete_record_claim(record)
                return (
                    deleted_ok
                    and not self._has_pending_for_session(session_id)
                    and not self._has_closing_for_session(session_id)
                )

            retried_keys: set[tuple[str, str]] = {
                key for key, sid in self._pending_deletes.items() if sid == session_id
            }
            had_pending = bool(retried_keys)
            if had_pending:
                await self._retry_pending_for_session(session_id)

            had_closing = False
            closing_all_ok = True
            if force:
                closing_matches = [
                    rec
                    for rec in list(self._closing_records.values())
                    if rec.session_id == session_id
                ]
                if closing_matches:
                    had_closing = True
                    for closing_rec in closing_matches:
                        self._closing_records.pop(id(closing_rec), None)
                        c_key = (closing_rec.namespace, closing_rec.claim_name)
                        if c_key in retried_keys:
                            closing_rec.cleanup_started = True
                            if c_key in self._pending_deletes:
                                closing_all_ok = False
                            else:
                                closing_rec.deleted = True
                            continue
                        if not await self._delete_record_claim(closing_rec):
                            closing_all_ok = False
            else:
                had_closing = self._has_closing_for_session(session_id)

            record = self._sessions.get(session_id)
            if record is None:
                if not had_pending and not had_closing:
                    return False
                return (
                    closing_all_ok
                    and not self._has_pending_for_session(session_id)
                    and not self._has_closing_for_session(session_id)
                )

            if record.in_flight > 0:
                if only_if_idle:
                    return False
                if not force:
                    record.release_requested = True
                    return False

            self._sessions.pop(session_id, None)
            self._closing_records.pop(id(record), None)
            deleted_ok = await self._delete_record_claim(record)
            return (
                deleted_ok
                and closing_all_ok
                and not self._has_pending_for_session(session_id)
                and not self._has_closing_for_session(session_id)
            )

    async def _delete_record_claim(self, record: SessionRecord) -> bool:
        if record.deleted:
            return True
        key = (record.namespace, record.claim_name)
        if record.cleanup_started and key not in self._pending_deletes:
            record.deleted = True
            return True
        record.cleanup_started = True
        deleted = await self._delete_claim_by_key(
            record.namespace,
            record.claim_name,
            record.session_id,
        )
        if deleted:
            record.deleted = True
        return deleted

    async def _delete_claim_by_key(
        self,
        namespace: str,
        claim_name: str,
        session_id: str,
    ) -> bool:
        key = (namespace, claim_name)
        client = self._client
        if client is None:
            if self._closed or key in self._pending_deletes:
                self._pending_deletes[key] = session_id
                return False
            return True
        self._in_flight_deletes += 1
        self._deletes_drained.clear()
        completed = False
        try:
            await client.delete_sandbox(claim_name, namespace=namespace)
            completed = True
        except SandboxNotFoundError:
            completed = True
        except Exception as exc:
            logger.warning(
                "Failed to delete SandboxClaim '%s' in namespace '%s': %s",
                claim_name,
                namespace,
                exc,
            )
            return False
        finally:
            self._in_flight_deletes = max(0, self._in_flight_deletes - 1)
            if self._in_flight_deletes == 0:
                self._deletes_drained.set()
            if completed:
                self._pending_deletes.pop(key, None)
            else:
                self._pending_deletes[key] = session_id
        return True

    async def _retry_pending_for_session(self, session_id: str) -> bool:
        matching = [
            key for key, sid in list(self._pending_deletes.items()) if sid == session_id
        ]
        if not matching:
            return False
        all_deleted = True
        for namespace, claim_name in matching:
            if not await self._delete_claim_by_key(namespace, claim_name, session_id):
                all_deleted = False
        return all_deleted

    async def _retry_pending_deletes(self, *, exclude_session_id: str | None = None) -> None:
        items = [
            (key, sid)
            for key, sid in list(self._pending_deletes.items())
            if sid != exclude_session_id
        ]
        for (namespace, claim_name), sid in items:
            async with self._hold_session_lock(sid):
                if (namespace, claim_name) in self._pending_deletes:
                    await self._delete_claim_by_key(namespace, claim_name, sid)

    async def close(self) -> None:
        """Delete all tracked sessions, retry pending deletes, and close the SDK client."""
        self._closed = True
        known_sids = (
            set(self._sessions.keys())
            | set(self._session_locks.keys())
            | set(self._pending_deletes.values())
            | {rec.session_id for rec in self._closing_records.values()}
        )
        for sid in sorted(known_sids):
            await self.release_session(sid, force=True)
        for closing_rec in list(self._closing_records.values()):
            async with self._hold_session_lock(closing_rec.session_id):
                self._closing_records.pop(id(closing_rec), None)
                await self._delete_record_claim(closing_rec)
        await self._retry_pending_deletes()
        async with self._client_lock:
            if self._client is not None:
                self._closing_client = self._client
                self._client = None
            has_closing_client = self._closing_client is not None
        if has_closing_client:
            await self._deletes_drained.wait()
            async with self._client_lock:
                closing_client = self._closing_client
                if closing_client is not None:
                    await closing_client.close()
                    self._closing_client = None
