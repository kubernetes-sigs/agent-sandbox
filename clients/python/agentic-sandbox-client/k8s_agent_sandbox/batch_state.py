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

"""
Batch state core shared by both sync and async batch handles.

Contains methods for modifying and re-populating a batch's state that operate on already-fetched
Kubernetes objects and thus do not perform any network I/O, threading, or locking of their own.
"""

from bisect import bisect_right
from collections import Counter, deque
from collections.abc import Sequence
from enum import Enum
from operator import itemgetter
from typing import Any

from .constants import (
    BATCH_GROUP_MIN_READY_ANNOTATION,
    BATCH_GROUP_SIZE_ANNOTATION,
    COLD_CLAIM_READY_REASONS,
    TERMINAL_CLAIM_READY_REASONS,
)
from .exceptions import BatchError, BatchTimeoutError, QuorumUnreachableError, TerminalMemberError
from .models import BatchEvent, BatchEventType, BatchGroup, GroupOutcome, Member, MemberState
from .utils import select_pod_ip

CREATE_FAILED_REASON = "CreateFailed"


class ConsumerMode(Enum):
    """How a batch hands out Ready members. Set by the first consumer type called."""
    # Set upon calling events() first. Here, every Ready member is streamed.
    STREAM = "stream"
    # Set by calling group consumer (group_outcomes()) first. Here, members are handed out per group.
    GROUP = "group"
    # Set by calling wait_for_quorum() first. Here, members are held until every group has min_ready of them.
    QUORUM = "quorum"


_CONSUMER_METHODS = {
    ConsumerMode.STREAM: "events()",
    ConsumerMode.GROUP: "group_outcomes()",
    ConsumerMode.QUORUM: "wait_for_quorum()",
}


def parse_ordinal(batch_id: str, claim_name: str) -> int | None:
    """Extracts the ordinal from a ``<batch-id>-<ordinal>`` claim name."""
    prefix = f"{batch_id}-"
    if not claim_name.startswith(prefix):
        return None
    suffix = claim_name[len(prefix):]
    if not suffix.isdigit():
        return None
    return int(suffix)


def ordinal_sort_key(ordinal: int | None) -> tuple[bool, int]:
    """Sorts by ordinal, putting a claim name without an ordinal after every claim that has one."""
    return (ordinal is None, ordinal or 0)


def reconstruct_groups(batch_id: str, claim_objs: Sequence[dict[str, Any]]) -> list[BatchGroup]:
    """Rebuilds each pool's ``BatchGroup`` from its claims' group annotations.

    Groups come back in the order the batch was created with, so a handle from ``get_batch``
    lists ``groups`` in the same order as the handle that created the batch. The claims don't
    record that order directly, but each group's claims are numbered consecutively in it, so
    sorting the groups by the lowest ordinal among their remaining claims restores it. A pool with
    no group annotations on any of its claims becomes ``BatchGroup(size=0, min_ready=0)``, and
    claims that are detected with different or invalid annotation values in the same pool raise
    ``BatchError``.
    """
    by_pool: dict[str, tuple[str, str]] = {}
    # Each pool's sort key is its lowest ordinal.
    pool_order: dict[str, tuple[bool, int]] = {}
    for claim_obj in claim_objs:
        spec = claim_obj.get("spec") or {}
        warmpool = (spec.get("warmPoolRef") or {}).get("name", "")
        metadata = claim_obj.get("metadata") or {}
        key = ordinal_sort_key(parse_ordinal(batch_id, metadata.get("name", "")))
        pool_order[warmpool] = min(pool_order.get(warmpool, key), key)
        annotations = metadata.get("annotations") or {}
        size_str = annotations.get(BATCH_GROUP_SIZE_ANNOTATION)
        min_ready_str = annotations.get(BATCH_GROUP_MIN_READY_ANNOTATION)
        if size_str is None and min_ready_str is None:
            continue
        if size_str is None or min_ready_str is None:
            raise BatchError(
                f"claim {(claim_obj.get('metadata') or {}).get('name')!r} for pool "
                f"{warmpool!r} carries only one of the batch group annotations"
            )
        pair = (size_str, min_ready_str)
        if warmpool in by_pool and by_pool[warmpool] != pair:
            raise BatchError(
                f"pool {warmpool!r} has conflicting batch group annotations "
                "across its claims"
            )
        by_pool[warmpool] = pair

    groups = []
    for pool in sorted(pool_order, key=lambda p: (pool_order[p], p)):
        if pool in by_pool:
            size_str, min_ready_str = by_pool[pool]
            try:
                groups.append(
                    BatchGroup(warmpool=pool, size=int(size_str), min_ready=int(min_ready_str))
                )
            except ValueError as e:
                # pydantic's ValidationError is a ValueError too, so this covers both
                # non-integer values and a size/min_ready pair BatchGroup rejects.
                raise BatchError(
                    f"pool {pool!r} has invalid batch group annotations "
                    f"(size={size_str!r}, min_ready={min_ready_str!r})"
                ) from e
        else:
            groups.append(BatchGroup(warmpool=pool, size=0, min_ready=0))
    return groups


def derive_member(claim_obj: dict[str, Any]) -> Member:
    """Builds a ``Member`` from a raw SandboxClaim object."""
    metadata = claim_obj.get("metadata") or {}
    spec = claim_obj.get("spec") or {}
    status = claim_obj.get("status") or {}
    conditions = status.get("conditions") or []

    sandbox_status = status.get("sandbox") or {}
    sandbox_name = sandbox_status.get("name") or None

    state = MemberState.PENDING
    reason: str | None = None
    message: str | None = None
    ready_condition = next((c for c in conditions if c.get("type") == "Ready"), None)
    if ready_condition is not None:
        reason = ready_condition.get("reason")
        message = ready_condition.get("message")
        if ready_condition.get("status") == "True":
            if sandbox_name is not None:
                state = MemberState.READY
        # We do not treat WarmPoolNotFound or TemplateNotFound as terminal, because the controller
        # requeues those every minute rather than failing the claim.
        elif ready_condition.get("status") == "False" and reason in TERMINAL_CLAIM_READY_REASONS:
            state = MemberState.FAILED

    # The controller stops reconciling a terminating claim, so its Ready condition goes stale.
    # Treat it as already deleted, the same way mark_lost does, so the DELETED event changes nothing.
    terminating = metadata.get("deletionTimestamp") is not None
    if terminating and state is not MemberState.FAILED:
        state = MemberState.LOST
        reason = message = None

    return Member(
        claim_name=metadata.get("name", ""),
        claim_uid=metadata.get("uid") or None,
        sandbox_name=sandbox_name,
        warmpool=(spec.get("warmPoolRef") or {}).get("name", ""),
        pod_ips=() if terminating else tuple(sandbox_status.get("podIPs") or []),
        service_fqdn=None if terminating else sandbox_status.get("serviceFQDN"),
        state=state,
        reason=reason,
        message=message,
    )


def still_reaches(member: Member | None, sandbox_name: str | None, pod_ip: str | None) -> bool:
    """Returns whether a connection made to sandbox ``sandbox_name`` at ``pod_ip`` still reaches
    ``member``. Once the member's pod is gone, which shows as a lost or failed member or a changed
    or missing pod IP, the old IP may go to another sandbox, even one in the same batch. A claim
    whose sandbox was deleted can also be bound to a new sandbox on the same pod IP. The name tells
    them apart unless the new sandbox reuses the claim's name, as one created without the warm pool
    does. A member that is only not Ready keeps its pod and its IP, so its connection still reaches
    it."""
    return (
        member is not None
        and member.state in (MemberState.READY, MemberState.PENDING)
        and member.sandbox_name == sandbox_name
        and select_pod_ip(member.pod_ips) == pod_ip
    )


class _OrdinalRanges:
    """A set of claim ordinals kept as merged ranges.

    Ordinals are handed out in order and never reused, so the ordinals of released claims form
    long runs, and the set costs one range per claim still alive between them rather than one
    entry per claim ever released.
    """

    def __init__(self) -> None:
        # Sorted, non-adjacent half-open ranges, as parallel lists so lookups can bisect.
        self._starts: list[int] = []
        self._ends: list[int] = []

    def __contains__(self, ordinal: int) -> bool:
        i = bisect_right(self._starts, ordinal) - 1
        return i >= 0 and ordinal < self._ends[i]

    def __len__(self) -> int:
        """The number of ranges, which is what the set's memory grows with."""
        return len(self._starts)

    def add(self, ordinal: int) -> None:
        i = bisect_right(self._starts, ordinal)
        if i and ordinal < self._ends[i - 1]:
            return
        joins_previous = i > 0 and self._ends[i - 1] == ordinal
        joins_next = i < len(self._starts) and self._starts[i] == ordinal + 1
        if joins_previous and joins_next:
            self._ends[i - 1] = self._ends[i]
            del self._starts[i]
            del self._ends[i]
        elif joins_previous:
            self._ends[i - 1] = ordinal + 1
        elif joins_next:
            self._starts[i] = ordinal
        else:
            self._starts.insert(i, ordinal)
            self._ends.insert(i, ordinal + 1)


class BatchState:
    """The internal state of a batch handle, containing its members and metadata.

    Exposes methods for tracking the batch's fill (its initial claims, which carry the group annotations).
    Each change to a fill member queues the events and group outcomes that ``events()`` and
    ``group_outcomes()`` yield, and decides the quorum ``wait_for_quorum()`` returns, in O(1).
    """

    def __init__(self, batch_id: str, groups: Sequence[BatchGroup], next_ordinal: int = 0) -> None:
        self.batch_id = batch_id
        self.groups: list[BatchGroup] = list(groups)
        self.size = sum(g.size for g in self.groups)

        self._members: dict[str, Member] = {}
        # Per-pool indexes so per-pool lookups and release_group() cost O(pool size) instead of a
        # scan over every member.
        self._members_by_pool: dict[str, dict[str, Member]] = {}
        self._declared_pools: set[str] = {g.warmpool for g in self.groups}
        # Ordinals are never reused, since a released claim may still be terminating when its
        # successor is created. The fill takes 0 to size - 1, and ``next_ordinal`` is the one a
        # detached handle recorded.
        self._next_ordinal = max(self.size, next_ordinal)
        # Claims of the initial fill. Ordinals can't tell them apart from later claims, since a
        # re-attached handle only knows the sizes of the groups that still have claims.
        self._fill_claims: set[str] = set()
        self._error: Exception | None = None

        # A group created with size 0 has no initial claims and gets its members from acquire(), so it
        # is left out and the quorum consumers skip it.
        self._group_by_pool: dict[str, BatchGroup] = {g.warmpool: g for g in self.groups if g.size > 0}
        # BatchGroup sets a min_ready of None to size, so we use ``or 0`` only to satisfy the type checker.
        self._min_ready: dict[str, int] = {g.warmpool: g.min_ready or 0 for g in self.groups}
        self._mode: ConsumerMode | None = None
        # The Ready fill members not yet handed out, per pool. A dict is used as an ordered set to return
        # members in the order they became ready.
        self._waiting: dict[str, dict[str, None]] = {pool: {} for pool in self._group_by_pool}
        # Set of claims already handed to the handle
        self._dispatched: set[str] = set()
        # Fill members that can no longer become Ready (terminal, lost or released). Each is counted once and never
        # removed, even if its claim comes back, so group outcomes and the settle check never contradict
        # what callers were already told.
        self._unable: set[str] = set()
        self._failed: dict[str, int] = dict.fromkeys(self._group_by_pool, 0)
        self._lost: dict[str, int] = dict.fromkeys(self._group_by_pool, 0)
        # Fill claims that will never exist (e.g., creates skipped because their group failed, and
        # claims missing when a batch is re-attached). These have no name, so they are not added to _unable.
        self._never_created = 0
        # Fill claims each group lacked when the batch was re-attached, also counted in _lost and
        # _never_created. Those two also count real losses and skipped creates, so they can't tell how
        # many counts a late claim may take back.
        self._missing: dict[str, int] = dict.fromkeys(self._group_by_pool, 0)
        # Fill members whose outcome is decided. A member is added once it is unable, handed out, or
        # dropped while Ready because its group or the quorum failed. It stays here if it later stops
        # being Ready, so a settled fill stays settled. A held member isn't added, since it may stop
        # being Ready and be handed out later. _unable and _dispatched overlap, so one set keeps the
        # count O(1).
        self._resolved: set[str] = set()
        self._group_outcomes: dict[str, GroupOutcome] = {}   # Each group's final outcome
        self._events_to_yield: deque[BatchEvent] = deque()  # Events events() hasn't returned yet; oldest first
        self._group_outcomes_to_yield: deque[GroupOutcome] = deque()  # Outcomes group_outcomes() hasn't returned yet; oldest first
        # Pools released after their group succeeded with members. pop_group_outcome() returns a
        # BatchError outcome in place of a success it hasn't returned yet, which spares
        # release_group() a queue scan.
        self._revoked_outcomes: set[str] = set()
        self._fill_expired = False
        # The quorum's result once it is decided, either the members it returns or the error it failed with.
        self._quorum_members: list[Member] | None = None
        self._quorum_error: Exception | None = None
        # Whether wait_for_quorum() has taken the quorum's result, after which releasing its members
        # can no longer take them back.
        self._quorum_delivered = False
        # Groups with fewer than min_ready held members, so the quorum is reached when this is empty.
        self._groups_short_of_quorum: set[str] = set(self._group_by_pool)
        # Claims the caller released, including fill creates it stopped, mapped to their pool. They are
        # gone from members(), are never handed out, and later watch events for them are ignored.
        # A claim stays here only while its pool or its place in _released_unseen is still needed.
        self._released: dict[str, str] = {}
        # Ordinals of released claims dropped from _released. A long-lived batch releases far more
        # claims than it holds, so keeping each name would grow without bound, while a late watch
        # event or a repeated release for any of them must still be recognised.
        self._released_settled = _OrdinalRanges()
        # Released claims the watch hasn't seen yet, such as a fill create still in flight when the
        # caller released its pool. If one lands later, the watch queues its delete.
        self._released_unseen: set[str] = set()
        self._released_count: dict[str, int] = dict.fromkeys(self._group_by_pool, 0)
        # Pools whose fill creates the caller stopped with release_group() or release_not_ready().
        self._fill_stopped_pools: set[str] = set()
        # Released claims whose delete hasn't succeeded yet, mapped to a monotonic sequence so an
        # older delete finishing after a retry recreated the claim leaves the new delete pending.
        self._pending_deletes: dict[str, int] = {}
        self._next_delete_seq = 0
        # Late claims the watch found for released pools, which the handle deletes in the background.
        self._watch_deletes: list[str] = []
        # The pool of each acquire() claim that isn't Ready yet, so release_group() can release it
        # before the watch has seen it.
        self._acquiring: dict[str, str] = {}
        self._acquiring_by_pool: dict[str, dict[str, None]] = {}
        # Count of acquire() calls per pool that have not reserved a claim ordinal yet, so
        # release_group() recognizes the pool during its first check or warm-credit refresh
        # without burning an ordinal.
        self._checking_acquires: Counter[str] = Counter()
        self._pool_release_seq: dict[str, int] = {}
        # Label-scoped release deletes in flight per pool, or under None for every pool. They would
        # also delete a claim acquire() created meanwhile, so acquire() waits for them to end, and
        # they cover the pool's pending deletes, so release_not_ready() leaves those to them.
        self._release_sweeps: Counter[str | None] = Counter()
        # Holds newly seen claims only while unreconciled (status: {} or AdoptionConflict), until
        # the controller writes their first warm or cold status, rather than while cold pods boot,
        # so steady-state size stays 0. BatchState tracks every new claim because it does not see
        # WarmCredit (and watch ADDED can arrive before POST returns), a paced create going cold
        # still defers the next acquire() refresh, and settling each claim's launch once keeps
        # later readiness flaps on older READY members from zeroing replenished credit.
        self._pending_launch: set[str] = set()
        # Deduplicates pools whose claims reported a cold start since the last drain: 0 or 1 pool
        # on a single upsert_claim(), and possibly several pools on a 410 resync_from_list().
        self._exhausted_pools: set[str] = set()

    def seed_from_claims(self, claim_objs: Sequence[dict[str, Any]]) -> None:
        """Reconstructs state from the batch's existing claims."""
        for claim_obj in claim_objs:
            self.upsert_claim(claim_obj)
        self._pending_launch.clear()
        self._exhausted_pools.clear()
        self._watch_deletes.clear()

    def take_watch_deletes(self) -> list[str]:
        """Returns and clears claims that arrived on the watch or re-list after their group's fill stopped."""
        names = self._watch_deletes
        self._watch_deletes = []
        return names

    def upsert_claim(self, claim_obj: dict[str, Any]) -> Member | None:
        """Derives a ``Member`` from a claim and inserts or updates it."""
        metadata = claim_obj.get("metadata") or {}
        claim_name = metadata.get("name", "")
        if self._is_released(claim_name):
            if claim_name in self._released_unseen:
                # Count the late claim's ordinal so a later acquire() never reuses its name.
                self._released_unseen.discard(claim_name)
                ordinal = parse_ordinal(self.batch_id, claim_name)
                if ordinal is not None:
                    self._next_ordinal = max(self._next_ordinal, ordinal + 1)
                if not metadata.get("deletionTimestamp"):
                    self._need_delete(claim_name)
                    self._watch_deletes.append(claim_name)
            self._settle_released(claim_name)
            return None
        ordinal = parse_ordinal(self.batch_id, claim_name)
        if ordinal is not None:
            self._next_ordinal = max(self._next_ordinal, ordinal + 1)
        annotations = metadata.get("annotations") or {}
        member = derive_member(claim_obj)
        previous = self._members.get(claim_name)
        if BATCH_GROUP_SIZE_ANNOTATION in annotations and BATCH_GROUP_MIN_READY_ANNOTATION in annotations:
            self._fill_claims.add(claim_name)
            if previous is None and self._is_fill(claim_name, member) and self._missing[member.warmpool]:
                # A create that timed out before the batch was re-attached landed later. Its claim takes
                # back one missing count, so the slot counts once, by its real state or as released.
                self._missing[member.warmpool] -= 1
                self._lost[member.warmpool] -= 1
                self._never_created -= 1
            if previous is None and self.fill_creates_released(member.warmpool):
                # A creator sent the claim before the caller stopped the fill, and it landed afterwards.
                # Queue a background delete unless the claim is already terminating.
                needs_delete = not metadata.get("deletionTimestamp")
                self.release_claim(claim_name, member.warmpool, needs_delete=needs_delete)
                if needs_delete:
                    self._watch_deletes.append(claim_name)
                return None
        # Settle each claim's initial warm-vs-cold launch once: leave _pending_launch as soon as
        # the controller writes a warm, terminal, or cold status so booting cold pods do not linger
        # in the set and later readiness flaps on older READY members cannot zero replenished credit.
        if claim_name and (previous is None or claim_name in self._pending_launch):
            if member.state is not MemberState.PENDING:
                self._pending_launch.discard(claim_name)
            elif member.reason in COLD_CLAIM_READY_REASONS:
                self._pending_launch.discard(claim_name)
                if member.warmpool:
                    self._exhausted_pools.add(member.warmpool)
            else:
                self._pending_launch.add(claim_name)
        self._put_member(claim_name, member)
        self._on_fill_change(claim_name, member)
        return member

    def _put_member(self, claim_name: str, member: Member) -> None:
        previous = self._members.get(claim_name)
        if previous is not None and previous.warmpool != member.warmpool:
            if (old_pool := self._members_by_pool.get(previous.warmpool)) is not None:
                old_pool.pop(claim_name, None)
                if not old_pool:
                    del self._members_by_pool[previous.warmpool]
        self._members[claim_name] = member
        self._members_by_pool.setdefault(member.warmpool, {})[claim_name] = member

    def _pop_member(self, claim_name: str) -> Member | None:
        member = self._members.pop(claim_name, None)
        if member is not None and (pool_members := self._members_by_pool.get(member.warmpool)) is not None:
            pool_members.pop(claim_name, None)
            if not pool_members:
                del self._members_by_pool[member.warmpool]
        return member

    def _put_acquiring(self, claim_name: str, warmpool: str) -> None:
        self._acquiring[claim_name] = warmpool
        self._acquiring_by_pool.setdefault(warmpool, {})[claim_name] = None

    def _pop_acquiring(self, claim_name: str) -> str | None:
        pool = self._acquiring.pop(claim_name, None)
        if pool is not None and (pool_acquiring := self._acquiring_by_pool.get(pool)) is not None:
            pool_acquiring.pop(claim_name, None)
            if not pool_acquiring:
                del self._acquiring_by_pool[pool]
        return pool

    def mark_lost(self, claim_name: str) -> Member | None:
        """Handles a lost claim (watch DELETED or missing on re-list).

        A member that already failed stays ``FAILED``, so its state keeps saying why it can't
        become Ready. A lost member drops its reason and message, which described the deleted
        claim's last Ready condition.
        """
        self._pending_launch.discard(claim_name)
        self._settle_released(claim_name)
        existing = self._members.get(claim_name)
        if existing is None:
            # Deleted before this handle ever saw an ADDED/MODIFIED event for it.
            return None
        update: dict[str, object] = {"pod_ips": (), "service_fqdn": None}
        if existing.state is not MemberState.FAILED:
            update.update(state=MemberState.LOST, reason=None, message=None)
        lost_member = existing.model_copy(update=update)
        self._put_member(claim_name, lost_member)
        self._on_fill_change(claim_name, lost_member)
        return lost_member

    def resync_from_list(self, claim_objs: Sequence[dict[str, Any]]) -> None:
        """Replaces the cache with a fresh list after a watch 410."""
        seen_names = set()
        for claim_obj in claim_objs:
            name = (claim_obj.get("metadata") or {}).get("name", "")
            seen_names.add(name)
            self.upsert_claim(claim_obj)
        missing = set(self._members.keys()) - seen_names
        for name in missing:
            self.mark_lost(name)

    def release_claim(self, claim_name: str, warmpool: str, *, needs_delete: bool = False) -> None:
        """Drops a claim the caller released, or a fill create it stopped, from the batch.

        A released fill member counts as unable to arrive, like a lost one, but emits no
        ``MEMBER_LOST``.
        """
        self._pending_launch.discard(claim_name)
        if needs_delete:
            self._released_unseen.discard(claim_name)
            self._need_delete(claim_name)
            if claim_name not in self._released and self._is_released(claim_name):
                # A pending delete is looked up by pool, which a settled claim no longer records.
                self._released[claim_name] = warmpool
        if self._is_released(claim_name):
            return
        self._released[claim_name] = warmpool
        member = self._pop_member(claim_name)
        if member is None and not needs_delete:
            self._released_unseen.add(claim_name)
        # Apart from acquire() claims, only a group's fill creates release a claim before the
        # watch sees it.
        fill = (
            claim_name not in self._acquiring
            and warmpool in self._group_by_pool
            and (member is None or self._is_fill(claim_name, member))
        )
        self._fill_claims.discard(claim_name)
        # Only fill members are counted per group, and a failed or lost one was counted already.
        if not fill or claim_name in self._unable:
            return
        self._unable.add(claim_name)
        self._resolved.add(claim_name)
        self._released_count[warmpool] += 1
        self._waiting[warmpool].pop(claim_name, None)
        if self._mode == ConsumerMode.GROUP:
            self._decide_group_outcome(warmpool)
        elif self._mode == ConsumerMode.QUORUM:
            self._check_quorum(warmpool)

    def release_member(self, claim_name: str) -> bool:
        """Releases one member, and returns whether its claim still needs deleting.

        Raises:
            ValueError: If the claim isn't a member of the batch and wasn't released before.
        """
        member = self._members.get(claim_name)
        if member is None:
            if self._is_released(claim_name):
                return claim_name in self._pending_deletes
            raise ValueError(f"'{claim_name}' is not a member of batch '{self.batch_id}'")
        self.release_claim(claim_name, member.warmpool)
        self._pop_acquiring(claim_name)
        needs_delete = bool(self._take_deletes([member]))
        self._settle_released(claim_name)
        return needs_delete

    def release_not_ready(self) -> list[str]:
        """Ends the fill and releases every fill member that isn't Ready and was never handed out.

        Returns the claims to delete, including those of earlier releases whose delete failed, but
        not those of a pool that a running label delete covers.
        """
        self._fill_stopped_pools.update(self._group_by_pool)
        released = [
            member for name, member in self._members.items()
            if self._is_fill(name, member)
            and member.state is not MemberState.READY and name not in self._dispatched
        ]
        for member in released:
            self.release_claim(member.claim_name, member.warmpool)
        self._take_deletes(released)
        for member in released:
            self._settle_released(member.claim_name)
        return [
            name for name in self._pending_deletes if not self.release_sweeping(self._released.get(name))
        ]

    def release_group(self, warmpool: str) -> list[str]:
        """Stops a pool's fill creates and releases every member from it, acquired ones included,
        along with its acquire() claims the watch hasn't seen yet. Returns the members' names, so the
        handle can close their connections. It deletes them by label, and their deletes stay pending
        until the handle notes that the label delete succeeded, so a delete by name, such as one from
        ``terminate()``, still runs if it fails.

        A successful group outcome with members not yet returned, or a reached quorum that
        ``wait_for_quorum()`` hasn't returned and that includes the pool's members, fails with
        ``BatchError`` instead. A quorum failed this way hands out none of its members, and drops
        the Ready members still queued for ``events()``.
        """
        self._fill_stopped_pools.add(warmpool)
        self._pool_release_seq[warmpool] = self._pool_release_seq.get(warmpool, 0) + 1
        members = list(self._members_by_pool.get(warmpool, {}).values())
        acquiring = list(self._acquiring_by_pool.get(warmpool, ()))
        for name in (*(m.claim_name for m in members), *acquiring):
            self.release_claim(name, warmpool)
        self._take_deletes(members)
        for member in members:
            self._settle_released(member.claim_name)
        # A decided result consumers haven't taken yet would still hand out the members released here.
        # A success with no members, from a min_ready of 0, hands out none, so it stands.
        outcome = self._group_outcomes.get(warmpool)
        if outcome is not None and outcome.error is None and outcome.members:
            self._revoked_outcomes.add(warmpool)
        # A reached quorum holds min_ready members of every group, so it holds this pool's if its
        # min_ready isn't 0.
        if self._quorum_members and not self._quorum_delivered and self._min_ready.get(warmpool, 0):
            # Like any failed quorum, it hands out none of its members, so the other pools' members
            # it held are no longer handed out and the Ready members still queued for events() are
            # dropped. Members events() already yielded stay handed out.
            self._dispatched.difference_update(m.claim_name for m in self._quorum_members)
            queued = self._events_to_yield
            self._events_to_yield = deque(e for e in queued if e.type is not BatchEventType.MEMBER_READY)
            self._dispatched.difference_update(
                e.member.claim_name for e in queued if e.type is BatchEventType.MEMBER_READY
            )
            self._quorum_members = None
            self._quorum_error = BatchError(f"warm pool '{warmpool}' was released before wait_for_quorum() returned")
        return [m.claim_name for m in members]

    def release_members(self) -> tuple[list[str], dict[str, int]]:
        """Stops all fill creates and releases every member across all pools in the batch,
        acquired ones included, along with acquire() claims the watch hasn't seen yet.
        Returns ``(acquiring_names, pending_delete_seqs)`` so the handle can wake in-flight acquires
        and clear member deletes once the batch-scoped deletecollection completes (while keeping
        them pending if deletecollection fails).
        """
        pools = (
            self._declared_pools
            | set(self._members_by_pool)
            | set(self._acquiring_by_pool)
            | set(self._checking_acquires)
        )
        acquiring = list(self._acquiring)
        # Sorted so a quorum this fails always names the same pool.
        for pool in sorted(pools):
            self.release_group(pool)
        return acquiring, dict(self._pending_deletes)

    def acquiring_in_pool(self, warmpool: str) -> list[str]:
        """Returns in-flight ``acquire()`` claim names for ``warmpool``."""
        return list(self._acquiring_by_pool.get(warmpool, ()))

    def has_pool(self, warmpool: str) -> bool:
        """Whether the batch has a group, a member, an ``acquire()`` in flight, or an earlier
        ``release_group()`` for ``warmpool``."""
        return (
            warmpool in self._declared_pools
            or warmpool in self._fill_stopped_pools
            or warmpool in self._members_by_pool
            or warmpool in self._acquiring_by_pool
            or warmpool in self._checking_acquires
        )

    def _need_delete(self, claim_name: str) -> None:
        """Marks ``claim_name`` as needing a delete from this point on."""
        # Bumping a per-claim sequence keeps a newer cleanup delete pending when an earlier
        # release_member() delete succeeded right before an in-flight create retry recreated
        # the claim (201 Created) and that earlier delete records its completion late.
        self._next_delete_seq += 1
        self._pending_deletes[claim_name] = self._next_delete_seq

    def pending_deletes_in_pool(self, warmpool: str) -> dict[str, int]:
        """Returns the pending deletes of ``warmpool``'s claims, with their delete sequences."""
        return {
            name: seq for name, seq in self._pending_deletes.items() if self._released.get(name) == warmpool
        }

    def start_release(self, warmpool: str | None) -> None:
        """Marks a label delete of ``warmpool``, or of every pool if ``None``, as running."""
        self._release_sweeps[warmpool] += 1

    def end_release(self, warmpool: str | None) -> None:
        """Clears a ``start_release()`` once its label delete ends, whether it succeeded or not."""
        remaining = self._release_sweeps[warmpool] - 1
        if remaining > 0:
            self._release_sweeps[warmpool] = remaining
        else:
            self._release_sweeps.pop(warmpool, None)

    def delete_seq(self, claim_name: str) -> int:
        """Returns the current delete sequence for ``claim_name``, or ``0`` if none is pending."""
        return self._pending_deletes.get(claim_name, 0)

    def _take_deletes(self, released: Sequence[Member]) -> list[str]:
        """Records which released members still have a claim to delete, and returns their names."""
        names = [
            m.claim_name for m in released
            # A lost member's claim is already gone, and a failed create's name may belong to a
            # claim this batch never created.
            if m.state is not MemberState.LOST and m.reason != CREATE_FAILED_REASON
        ]
        for name in names:
            self._need_delete(name)
        return names

    @property
    def next_ordinal(self) -> int:
        """The lowest ordinal no claim of the batch has taken."""
        return self._next_ordinal

    def enter_acquire(self, warmpool: str) -> int:
        """Marks an ``acquire()`` from ``warmpool`` as in flight before it takes an ordinal, and
        returns the pool's release sequence so ``release_group()`` can stop it.
        """
        self._checking_acquires[warmpool] += 1
        return self._pool_release_seq.get(warmpool, 0)

    def exit_acquire(self, warmpool: str) -> None:
        """Clears an ``enter_acquire()`` count once ``acquire()`` takes an ordinal or exits."""
        remaining = self._checking_acquires[warmpool] - 1
        if remaining > 0:
            self._checking_acquires[warmpool] = remaining
        else:
            self._checking_acquires.pop(warmpool, None)

    def release_sweeping(self, warmpool: str | None) -> bool:
        """Whether a label delete in flight covers ``warmpool``, so ``acquire()`` must not create a
        claim in it yet and ``release_not_ready()`` leaves its pending deletes to that delete.
        """
        return bool(self._release_sweeps[None] or self._release_sweeps[warmpool])

    def pool_release_seq(self, warmpool: str) -> int:
        """Returns how many times ``release_group()`` has released ``warmpool``."""
        return self._pool_release_seq.get(warmpool, 0)

    def start_acquire(self, warmpool: str) -> str:
        """Returns a ``<batch-id>-<ordinal>`` claim name with the next unused ordinal for an
        ``acquire()`` from ``warmpool``, which is in flight until it is Ready or dropped.
        """
        claim_name = f"{self.batch_id}-{self._next_ordinal}"
        self._next_ordinal += 1
        self._put_acquiring(claim_name, warmpool)
        return claim_name

    def acquired_member(self, claim_name: str) -> Member | None:
        """Returns a claim added by ``acquire()`` once it is Ready, or ``None`` while it is pending.

        Raises:
            TerminalMemberError: If the claim failed, or was deleted, before it was Ready.
            BatchError: If the caller released the member, or its pool, before it was Ready.
        """
        if self._is_released(claim_name):
            raise BatchError(f"acquired member '{claim_name}' was released before it was Ready")
        member = self._members.get(claim_name)
        if member is None or member.state is MemberState.PENDING:
            return None
        if member.state is MemberState.READY:
            self._pop_acquiring(claim_name)
            return member
        raise TerminalMemberError(member)

    def drop_acquired(self, claim_name: str, warmpool: str, created: bool, *, retried: bool = False) -> bool:
        """Drops a claim that ``acquire()`` didn't get Ready, so the batch never hands it out and
        ignores later watch events for it. Returns whether its claim still needs deleting, which it
        doesn't if it is already gone or its create failed. A claim the caller released needs it only
        if ``release_group()`` released it while ``acquire()`` was in flight, so its create may have
        landed after the label delete, or if ``acquire()`` sent a retry that may have landed after
        ``release_member()``.
        """
        self._pending_launch.discard(claim_name)
        was_acquiring = self._pop_acquiring(claim_name) is not None
        if self._is_released(claim_name):
            # A create in flight during release_group() (was_acquiring) can land after the
            # label delete, and a create retry (retried) can land after release_member()'s
            # name delete and recreate the claim, so both still need a follow-up delete.
            if created and (was_acquiring or retried):
                self._released_unseen.discard(claim_name)
                self._need_delete(claim_name)
                # A pending delete is looked up by pool, which a settled claim no longer records.
                self._released.setdefault(claim_name, warmpool)
                return True
            return False
        self._released[claim_name] = warmpool
        member = self._pop_member(claim_name)
        if not created:
            if member is None:
                self._released_unseen.add(claim_name)
            else:
                self._settle_released(claim_name)
            return False
        if member is None:
            # The create succeeded, but the watch hasn't seen the claim yet.
            self._need_delete(claim_name)
            return True
        needs_delete = bool(self._take_deletes([member]))
        self._settle_released(claim_name)
        return needs_delete

    def take_exhausted_pools(self) -> set[str]:
        """Drains pools that cold-starting claims triggered since the last call (0 or 1 on an event, or several on a 410 re-list)."""
        if not self._exhausted_pools:
            return set()
        pools = set(self._exhausted_pools)
        self._exhausted_pools.clear()
        return pools

    def note_deleted(self, claim_name: str, seq: int) -> None:
        """Records that a released claim's delete succeeded if ``seq`` is still its latest queued delete."""
        if self._pending_deletes.get(claim_name) == seq:
            del self._pending_deletes[claim_name]
            self._settle_released(claim_name)

    def _is_released(self, claim_name: str) -> bool:
        """Whether the caller released ``claim_name``, however long ago."""
        if claim_name in self._released:
            return True
        ordinal = parse_ordinal(self.batch_id, claim_name)
        return (
            ordinal is not None
            and ordinal in self._released_settled
            and claim_name == f"{self.batch_id}-{ordinal}"
        )

    def _settle_released(self, claim_name: str) -> None:
        """Keeps only the ordinal of a released claim that nothing needs by name any more.

        A pending delete needs the claim's pool, and a claim the watch hasn't seen needs its place
        in ``_released_unseen`` so a late create is deleted, so both stay in ``_released``.
        """
        if (
            claim_name not in self._released
            or claim_name in self._pending_deletes
            or claim_name in self._released_unseen
        ):
            return
        ordinal = parse_ordinal(self.batch_id, claim_name)
        # Only the name acquire() and the fill generate maps back from its ordinal. Another
        # spelling of the same number, such as zero padding, would settle a different claim.
        if ordinal is None or claim_name != f"{self.batch_id}-{ordinal}":
            return
        del self._released[claim_name]
        self._released_settled.add(ordinal)

    def fill_creates_released(self, warmpool: str, claim_name: str | None = None) -> bool:
        """Whether the caller stopped the group's fill creates, with ``release_group()`` or
        ``release_not_ready()``, or released ``claim_name``.
        """
        return (
            (claim_name is not None and self._is_released(claim_name))
            or warmpool in self._fill_stopped_pools
        )

    def members(self, warmpool: str | None = None) -> list[Member]:
        """Returns a snapshot of the batch's members, optionally filtered to one pool."""
        source = self._members if warmpool is None else self._members_by_pool.get(warmpool, {})
        items = [
            (ordinal_sort_key(parse_ordinal(self.batch_id, name)), member)
            for name, member in source.items()
        ]
        items.sort(key=itemgetter(0))
        return [m for _, m in items]

    def get_member(self, claim_name: str) -> Member | None:
        """Returns a single member."""
        return self._members.get(claim_name)

    def note_error(self, error: Exception) -> None:
        """Records a sticky error for ``err()``."""
        if self._error is None:
            self._error = error

    def error(self) -> Exception | None:
        return self._error

    def _is_fill(self, claim_name: str, member: Member) -> bool:
        """Whether a claim is one of the batch's initial claims (i.e. it carries the group annotations and its pool is known)."""
        return claim_name in self._fill_claims and member.warmpool in self._group_by_pool

    def _on_fill_change(self, claim_name: str, member: Member) -> None:
        """Updates the fill accounting for one changed member, queuing any events and group outcome."""
        if not self._is_fill(claim_name, member):
            return
        pool = member.warmpool
        if claim_name not in self._unable and member.state in (MemberState.FAILED, MemberState.LOST):
            self._unable.add(claim_name)
            self._resolved.add(claim_name)
            if member.state is MemberState.LOST:
                self._lost[pool] += 1
            else:
                self._failed[pool] += 1
            self._waiting[pool].pop(claim_name, None)
            event_type = (
                BatchEventType.MEMBER_LOST
                if member.state is MemberState.LOST
                else BatchEventType.MEMBER_FAILED
            )
            self._events_to_yield.append(BatchEvent(type=event_type, member=member))
        elif claim_name not in self._unable and member.state is MemberState.READY:
            if claim_name not in self._dispatched:
                self._route_ready_member(claim_name, pool)
        elif member.state is not MemberState.READY:
            # A member that handed out earlier stays handed out, while one that still waiting
            # is dropped until it is Ready again.
            self._waiting[pool].pop(claim_name, None)
        if self._mode == ConsumerMode.GROUP:
            self._decide_group_outcome(pool)
        elif self._mode == ConsumerMode.QUORUM:
            self._check_quorum(pool)

    def _route_ready_member(self, claim_name: str, pool: str) -> None:
        """Decides, then either hands a newly Ready member out, holds it until its group
        yields or the quorum is reached, or drops it if its group or the quorum failed.
        """
        match self._mode:
            case ConsumerMode.STREAM:
                self._dispatch(claim_name)
            case ConsumerMode.QUORUM:
                if self._quorum_members is not None:
                    self._dispatch(claim_name)
                elif self._quorum_error is None:
                    self._waiting[pool][claim_name] = None
                else:
                    # The quorum failed, so the member is dropped.
                    self._resolved.add(claim_name)
            case _:
                # In group mode, a group's Ready members are held until the group yields, so a
                # group that fails never hands out any of its members. Before any consumer is
                # called, every Ready member is held so it counts once the mode is set.
                outcome = self._group_outcomes.get(pool)
                if outcome is None:
                    self._waiting[pool][claim_name] = None
                elif outcome.error is None:
                    self._dispatch(claim_name)
                else:
                    # The group failed, so the member is dropped.
                    self._resolved.add(claim_name)

    def _dispatch(self, claim_name: str) -> None:
        """Hands a member out to ``events()`` as ``MEMBER_READY``."""
        self._dispatched.add(claim_name)
        self._resolved.add(claim_name)
        self._events_to_yield.append(
            BatchEvent(type=BatchEventType.MEMBER_READY, member=self._members[claim_name])
        )

    def _decide_group_outcome(self, pool: str) -> None:
        """Sets a group's outcome once it has ``min_ready`` held members, or can no longer get them."""
        if pool in self._group_outcomes:
            return
        min_ready = self._min_ready[pool]
        waiting = self._waiting[pool]
        if len(waiting) >= min_ready:
            names = list(waiting)
            waiting.clear()
            cohort = names[:min_ready]
            self._dispatched.update(cohort)
            self._resolved.update(cohort)
            self._set_group_outcome(GroupOutcome(warmpool=pool, members=[self._members[n] for n in cohort]))
            for name in names[min_ready:]:
                self._dispatch(name)
        elif (error := self._unreachable_error(pool)) is not None:
            self._resolved.update(waiting)
            waiting.clear()
            self._set_group_outcome(GroupOutcome(warmpool=pool, error=error))

    def _unreachable_error(self, pool: str) -> QuorumUnreachableError | None:
        """Returns the error for a group that can no longer get ``min_ready`` Ready members, or ``None``."""
        group = self._group_by_pool[pool]
        min_ready = self._min_ready[pool]
        unable = self._failed[pool] + self._lost[pool] + self._released_count[pool]
        if group.size - unable >= min_ready:
            return None
        return QuorumUnreachableError(
            warmpool=pool,
            size=group.size,
            min_ready=min_ready,
            failed=self._failed[pool],
            lost=self._lost[pool],
            released=self._released_count[pool],
        )

    def _set_group_outcome(self, outcome: GroupOutcome) -> None:
        """Records a group's outcome and queues it for ``group_outcomes()``."""
        self._group_outcomes[outcome.warmpool] = outcome
        self._group_outcomes_to_yield.append(outcome)

    def _time_out_undecided_groups(self) -> None:
        """Gives every group without an outcome a ``BatchTimeoutError``."""
        for pool in self._group_by_pool:
            if pool not in self._group_outcomes:
                self._resolved.update(self._waiting[pool])
                self._waiting[pool].clear()
                self._set_group_outcome(GroupOutcome(warmpool=pool, error=BatchTimeoutError("Group quorum timed out")))

    def _check_quorum(self, pool: str) -> None:
        """Reaches the quorum once every group has ``min_ready`` held members, or fails it once
        ``pool``'s group can no longer get them. Only ``pool``'s group changed, so only it is checked.
        """
        if self._quorum_members is not None or self._quorum_error is not None:
            return
        if len(self._waiting[pool]) < self._min_ready[pool]:
            self._groups_short_of_quorum.add(pool)
            if (error := self._unreachable_error(pool)) is not None:
                self.fail_quorum(error)
            return
        self._groups_short_of_quorum.discard(pool)
        if self._groups_short_of_quorum:
            return
        # The quorum returns exactly min_ready members per group. The rest are queued on events()
        # at the same moment, so they aren't delayed.
        quorum: list[str] = []
        extras: list[str] = []
        for pool_name, waiting in self._waiting.items():
            names = list(waiting)
            waiting.clear()
            min_ready = self._min_ready[pool_name]
            quorum.extend(names[:min_ready])
            extras.extend(names[min_ready:])
        self._dispatched.update(quorum)
        self._resolved.update(quorum)
        self._quorum_members = [self._members[n] for n in quorum]
        for name in extras:
            self._dispatch(name)

    def fail_quorum(self, error: Exception) -> tuple[list[Member], Exception | None]:
        """Fails the quorum if it isn't decided yet, and returns its result. No member is handed out
        afterwards, and every group counts as failed so that its remaining claims aren't created.
        """
        if self._quorum_members is None and self._quorum_error is None:
            self._quorum_error = error
            for waiting in self._waiting.values():
                self._resolved.update(waiting)
                waiting.clear()
        # The handle takes the lock again after its wait ends, so the watch may have reached the
        # quorum in between. That quorum stays reached, and the caller gets its members.
        return self._quorum_members or [], self._quorum_error

    def take_quorum_result(self) -> tuple[list[Member], Exception | None] | None:
        """Returns the quorum's members and the error it failed with, or ``None`` while it is undecided.
        ``wait_for_quorum()`` takes the result through this, so a decided result counts as returned.
        """
        if self._quorum_members is None and self._quorum_error is None:
            return None
        self._quorum_delivered = True
        return self._quorum_members or [], self._quorum_error

    def set_mode(self, mode: ConsumerMode) -> None:
        """Fixes how Ready members are handed out, on the first call of ``events()``
        (``ConsumerMode.STREAM``), ``group_outcomes()`` (``ConsumerMode.GROUP``), or
        ``wait_for_quorum()`` (``ConsumerMode.QUORUM``).

        Raises:
            BatchError: If ``group_outcomes()`` or ``wait_for_quorum()`` is called after a different
                consumer fixed the mode, or ``wait_for_quorum()`` is called a second time.
        """
        if self._mode is not None:
            # events() can join any mode, and group_outcomes() can be called again to continue.
            if mode == ConsumerMode.STREAM or mode == self._mode == ConsumerMode.GROUP:
                return
            if mode == self._mode == ConsumerMode.QUORUM:
                raise BatchError("wait_for_quorum() can only be called once")
            raise BatchError(f"{_CONSUMER_METHODS[mode]} can't be used after {_CONSUMER_METHODS[self._mode]}")
        self._mode = mode
        match mode:
            case ConsumerMode.STREAM:
                for waiting in self._waiting.values():
                    for name in waiting:
                        self._dispatch(name)
                    waiting.clear()
            case ConsumerMode.GROUP:
                for pool in self._group_by_pool:
                    self._decide_group_outcome(pool)
                if self._fill_expired:
                    self._time_out_undecided_groups()
            case ConsumerMode.QUORUM:
                for pool in self._group_by_pool:
                    self._check_quorum(pool)
                # With every group size 0 there is no fill to wait for, and no watch event would
                # ever decide the quorum, so it is reached with no members.
                if not self._group_by_pool:
                    self._quorum_members = []
                if self._fill_expired:
                    self.fail_quorum(BatchTimeoutError("Batch quorum timed out"))

    def record_create_failure(self, claim_name: str, warmpool: str, message: str) -> None:
        """Records a claim whose create failed as a terminal member with reason ``CreateFailed``."""
        if claim_name in self._members or self._is_released(claim_name):
            # The watch has already seen the claim, so an earlier attempt did create it, or the
            # caller has released it.
            return
        if self.fill_creates_released(warmpool):
            self.release_claim(claim_name, warmpool)
            return
        # Only the fill's creates are recorded here, and their claims would have carried the group
        # annotations.
        self._fill_claims.add(claim_name)
        member = Member(
            claim_name=claim_name,
            warmpool=warmpool,
            state=MemberState.FAILED,
            reason=CREATE_FAILED_REASON,
            message=message,
        )
        self._put_member(claim_name, member)
        self._on_fill_change(claim_name, member)

    def record_skipped_create(self) -> None:
        """Counts a fill claim that won't be created because its group failed, so the fill can settle."""
        self._never_created += 1

    def group_failed(self, warmpool: str) -> bool:
        """Whether the group's quorum, or the batch's quorum, failed, so its remaining claims shouldn't be created."""
        if self._mode == ConsumerMode.QUORUM:
            return self._quorum_error is not None
        outcome = self._group_outcomes.get(warmpool)
        return self._mode == ConsumerMode.GROUP and outcome is not None and outcome.error is not None

    def expire_fill(self) -> bool:
        """Ends the fill at its deadline. In group mode, every group without an outcome gets a
        ``BatchTimeoutError``, and in quorum mode, an undecided quorum fails with one.
        Members are left as they are.

        Returns ``False`` if the fill had already expired.
        """
        if self._fill_expired:
            return False
        self._fill_expired = True
        if self._mode == ConsumerMode.GROUP:
            self._time_out_undecided_groups()
        elif self._mode == ConsumerMode.QUORUM:
            self.fail_quorum(BatchTimeoutError("Batch quorum timed out"))
        return True

    def count_missing_fill_as_unable(self) -> None:
        """For a re-attached batch, counts each group's fill claims that don't exist as unable.
        The previous handle stopped creating before it detached, so such a claim can still appear only
        if a create that timed out landed anyway. ``upsert_claim`` then takes its count back.
        """
        seen: dict[str, int] = dict.fromkeys(self._group_by_pool, 0)
        for name, member in self._members.items():
            if self._is_fill(name, member):
                seen[member.warmpool] += 1
        for pool, group in self._group_by_pool.items():
            missing = max(0, group.size - seen[pool])
            self._missing[pool] += missing
            self._lost[pool] += missing
            self._never_created += missing

    def pop_event(self) -> BatchEvent | None:
        while self._events_to_yield:
            event = self._events_to_yield.popleft()
            # A member released after its MEMBER_READY was queued is not handed out.
            if event.type is BatchEventType.MEMBER_READY and self._is_released(event.member.claim_name):
                continue
            return event
        return None

    def pop_group_outcome(self) -> GroupOutcome | None:
        if not self._group_outcomes_to_yield:
            return None
        outcome = self._group_outcomes_to_yield.popleft()
        if outcome.warmpool in self._revoked_outcomes:
            outcome = self._group_outcomes[outcome.warmpool] = GroupOutcome(
                warmpool=outcome.warmpool,
                error=BatchError(f"warm pool '{outcome.warmpool}' was released before its group outcome was returned"),
            )
        return outcome

    def fill_settled(self) -> bool:
        """Whether every fill member's outcome is decided, or if the fill deadline has passed."""
        return self._fill_expired or len(self._resolved) + self._never_created >= self.size

    def events_done(self) -> bool:
        return self.fill_settled() and not self._events_to_yield

    def groups_done(self) -> bool:
        return (
            len(self._group_outcomes) == len(self._group_by_pool)
            and not self._group_outcomes_to_yield
        )
