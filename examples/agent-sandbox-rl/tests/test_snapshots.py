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

"""Tests for the GKE Pod Snapshot primitives (handle methods, fleet wrappers,
acquire pin, client construction). Everything runs against fakes that mimic the
SDK extension's result objects — no cluster, no kubeconfig."""

import sys
import types
from unittest.mock import MagicMock

import pytest

from agent_sandbox_rl import (
    ClusterRegistry,
    FleetConfig,
    SandboxFleet,
    SnapshotError,
    SnapshotsUnavailable,
    constants,
)
from agent_sandbox_rl import snapshots as snap
from agent_sandbox_rl import handles as handles_mod
from agent_sandbox_rl.exceptions import FleetError
from agent_sandbox_rl.handles import SandboxHandle
from agent_sandbox_rl.preflight import PreflightReport
from agent_sandbox_rl.sources import Task

PIN = constants.PODSNAPSHOT_NAME_ANNOTATION


@pytest.fixture(autouse=True)
def _stub_preflight(monkeypatch):
  def ok(cluster, **kw):
    r = PreflightReport(cluster.name)
    r.add("stub", True)
    return r
  monkeypatch.setattr("agent_sandbox_rl.preflight.preflight_cluster", ok)


def _ok(**kw):
  return types.SimpleNamespace(success=True, error_reason="", **kw)


def _fail(reason):
  return types.SimpleNamespace(success=False, error_reason=reason)


class FakeEngine:
  """Mimics the extension's SnapshotEngine result contract."""

  def __init__(self):
    self.created, self.deleted, self.deleted_all = [], [], 0

  def create(self, trigger_name, podsnapshot_timeout=180):
    self.created.append((trigger_name, podsnapshot_timeout))
    return _ok(snapshot_uid=f"uid-{len(self.created)}", trigger_name=trigger_name)

  def list(self, filter_by=None):
    return _ok(snapshots=[types.SimpleNamespace(snapshot_uid="uid-1", status="Ready")])

  def delete(self, snapshot_uid, timeout=180):
    self.deleted.append((snapshot_uid, timeout))
    return _ok(deleted_snapshots=[snapshot_uid])

  def delete_all(self, delete_by="all", timestamp=None, timeout=180):
    self.deleted_all += 1
    return _ok(deleted_snapshots=["uid-1"])


class FakeSnapSandbox:
  """Mimics SandboxWithSnapshotSupport: result objects, new pod on resume."""

  def __init__(self):
    self.claim_name, self.sandbox_id = "claim-1", "sb-1"
    self.snapshots = FakeEngine()
    self._suspended, self._pod = False, 1
    self.calls, self.fail_next = [], None

  def get_pod_name(self):
    return f"pod-{self._pod}"

  def get_pod_ip(self):
    return f"10.0.0.{self._pod}"

  def is_suspended(self):
    return self._suspended

  def _maybe_fail(self):
    if self.fail_next:
      reason, self.fail_next = self.fail_next, None
      return _fail(reason)
    return None

  def suspend(self, snapshot_before_suspend=True, wait_timeout=180):
    self.calls.append(("suspend", snapshot_before_suspend, wait_timeout))
    if (f := self._maybe_fail()) is not None:
      return f
    self._suspended = True
    sr = _ok(snapshot_uid="uid-s") if snapshot_before_suspend else None
    return _ok(snapshot_response=sr)

  def resume(self, wait_timeout=180):
    self.calls.append(("resume", wait_timeout))
    if (f := self._maybe_fail()) is not None:
      return f
    self._suspended, self._pod = False, self._pod + 1
    return _ok(restored_from_snapshot=True, snapshot_uid="uid-s")

  def restore(self, snapshot_uid, sandbox_ready_timeout=180):
    self.calls.append(("restore", snapshot_uid, sandbox_ready_timeout))
    if (f := self._maybe_fail()) is not None:
      return f
    self._suspended, self._pod = False, self._pod + 1
    return _ok(restored_from_snapshot=True, snapshot_uid=snapshot_uid)

  def terminate(self):
    self.calls.append(("terminate",))
    if self.fail_next == "terminate":
      self.fail_next = None
      raise RuntimeError("apiserver unavailable")
    self.snapshots = None          # the real SDK drops its engine on terminate


class FakeSession:
  def __init__(self):
    self.is_open, self.closed = True, 0

  def close(self):
    self.is_open, self.closed = False, self.closed + 1


def _handle(sandbox=None, cluster=None):
  return SandboxHandle(
      task=Task(id="t", image="img", metadata={}), cluster_name="c",
      claim_name="claim-1", sandbox_id="sb-1", pod_name="pod-1", hostname="sb-1",
      pod_ip="10.0.0.1", sandbox=sandbox if sandbox is not None else FakeSnapSandbox(),
      _cluster=cluster or types.SimpleNamespace(namespace="ns"))


# ------------------------------------------------------------------ handle


def test_snapshot_returns_uid_and_names_trigger_after_sandbox():
  h = _handle()
  assert h.snapshot() == "uid-1"
  assert h.sandbox.snapshots.created == [("snap-sb-1", 180)]
  assert h.snapshot("pristine", timeout=30) == "uid-2"
  assert h.sandbox.snapshots.created[-1] == ("pristine", 30)


def test_suspend_forwards_flags_closes_session_and_returns_uid():
  h = _handle()
  s = FakeSession()
  h._session = s
  assert h.suspend(timeout=60) == "uid-s"
  assert h.sandbox.calls == [("suspend", True, 60)]
  assert s.closed == 1 and h._session is None   # stream bound to the deleted pod
  assert h.is_suspended


def test_suspend_without_snapshot_returns_none():
  h = _handle()
  assert h.suspend(snapshot=False) is None
  assert h.sandbox.calls == [("suspend", False, 180)]


def test_failure_raises_snapshot_error_with_reason():
  h = _handle()
  h.sandbox.fail_next = "PodSnapshotPolicy not found"
  with pytest.raises(SnapshotError, match="suspend failed: PodSnapshotPolicy not found"):
    h.suspend()
  assert not h.is_suspended                      # a failed suspend never reads as parked


def test_resume_refreshes_pod_identity_and_drops_session():
  h = _handle()
  h.suspend()
  h._session = FakeSession()                     # e.g. re-opened by a careless caller
  assert h.resume(timeout=90) is True
  assert h.sandbox.calls[-1] == ("resume", 90)
  assert h.pod_name == "pod-2" and h.pod_ip == "10.0.0.2"     # new pod
  assert h.hostname == "sb-1" and h.sandbox_id == "sb-1"      # stable identity
  assert h._session is None


def test_restore_pins_uid_and_refreshes():
  h = _handle()
  h.suspend()
  h.restore("uid-7", timeout=45)
  assert h.sandbox.calls[-1] == ("restore", "uid-7", 45)
  assert h.pod_name == "pod-2"


def test_list_and_delete_snapshots():
  h = _handle()
  assert [s.snapshot_uid for s in h.list_snapshots()] == ["uid-1"]
  h.delete_snapshot("uid-1", timeout=10)
  assert h.sandbox.snapshots.deleted == [("uid-1", 10)]
  h.delete_snapshots()
  assert h.sandbox.snapshots.deleted_all == 1


def test_plain_sandbox_raises_snapshots_unavailable():
  plain = types.SimpleNamespace(claim_name="c", sandbox_id="s",
                                get_pod_name=lambda: "p", get_pod_ip=lambda: None)
  h = _handle(sandbox=plain)
  for call in (h.snapshot, h.suspend, h.resume, lambda: h.restore("u"),
               h.list_snapshots, h.delete_snapshots):
    with pytest.raises(SnapshotsUnavailable, match="ClusterConfig\\(snapshots=True\\)"):
      call()
  with pytest.raises(SnapshotsUnavailable):
    h.is_suspended  # noqa: B018 — property access is the call under test


def test_refresh_raises_when_the_new_pod_name_cannot_be_read(monkeypatch):
  monkeypatch.setattr(handles_mod, "_REFRESH_BACKOFF_S", 0)
  h = _handle()
  tries = []
  def down():
    tries.append(1)
    raise RuntimeError("api down")
  h.sandbox.get_pod_name = down
  with pytest.raises(FleetError, match="Call refresh\\(\\) again"):
    h.refresh()
  assert len(tries) == handles_mod._REFRESH_ATTEMPTS
  assert h.pod_name == "pod-1"          # unchanged, and the error says so


def test_refresh_retries_a_transient_failure_and_an_empty_name(monkeypatch):
  monkeypatch.setattr(handles_mod, "_REFRESH_BACKOFF_S", 0)
  h = _handle()
  answers = iter([RuntimeError("blip"), "", "pod-9"])
  def flaky():
    a = next(answers)
    if isinstance(a, Exception):
      raise a
    return a
  h.sandbox.get_pod_name = flaky
  h.refresh()
  assert h.pod_name == "pod-9"


# ------------------------------------------------------------------- fleet


def _fleet(registry, **cfg):
  return SandboxFleet(FleetConfig(**cfg), registry=registry)


def test_acquire_pins_snapshot_uid_via_pod_annotations(make_cluster):
  c = make_cluster("solo")
  f = _fleet(ClusterRegistry([c]))
  f.load_tasks(["img"])
  f.acquire(f.tasks[0], snapshot_uid="uid-9", pod_annotations={"x": "y"})
  kw = c.sandbox_client.create_sandbox.call_args.kwargs
  assert kw["pod_annotations"] == {"x": "y", PIN: "uid-9"}
  assert kw["labels"]                                # existing kwargs untouched


def test_acquire_without_pin_passes_no_pod_annotations(make_cluster):
  c = make_cluster("solo")
  f = _fleet(ClusterRegistry([c]))
  f.load_tasks(["img"])
  f.acquire(f.tasks[0])
  assert "pod_annotations" not in c.sandbox_client.create_sandbox.call_args.kwargs


def test_fleet_wrappers_time_phases_and_count_restores(make_cluster):
  c = make_cluster("solo")
  f = _fleet(ClusterRegistry([c]))
  f.load_tasks(["img"])
  h = f.acquire(f.tasks[0])
  h.sandbox = FakeSnapSandbox()
  with f._obs.run("test") as rep:
    assert f.snapshot(h, "pre") == "uid-1"
    assert f.suspend(h, timeout=30) == "uid-s"
    assert f.resume(h) is True
    f.suspend(h, snapshot=False)
    f.restore(h, "uid-1")
  assert {"snapshot", "suspend", "resume", "restore"} <= set(rep.phases)
  assert rep.phases["suspend"][0] == 2
  assert rep.snap_restored == 2 and rep.snap_cold == 0
  assert rep.to_dict()["snapshots"] == {"restored": 2, "cold": 0}
  assert "snapshot resumes: restored=2 cold=0" in rep.summary()
  assert h.pod_name == "pod-3"                       # refreshed after each new pod


def test_release_deletes_snapshots_only_when_asked(make_cluster):
  c = make_cluster("solo")
  f = _fleet(ClusterRegistry([c]))
  f.load_tasks(["img", "img"])
  keep, drop = f.acquire(f.tasks[0]), f.acquire(f.tasks[1])
  keep.sandbox, drop.sandbox = FakeSnapSandbox(), FakeSnapSandbox()
  keep_engine, drop_engine = keep.sandbox.snapshots, drop.sandbox.snapshots
  _snapshots_by_label(c, ["uid-1"])
  f.release(keep)
  assert keep_engine.deleted == [] and ("terminate",) in keep.sandbox.calls
  # delete by uid only after the claim is gone (terminate dropped the engine)
  order = []
  real_delete = drop_engine.delete
  drop_engine.delete = lambda uid, timeout=180: (
      order.append(("delete", ("terminate",) in drop.sandbox.calls)), real_delete(uid, timeout))[1]
  f.release(drop, delete_snapshots=True)
  assert drop_engine.deleted == [("uid-1", 180)] and drop_engine.deleted_all == 0
  assert order == [("delete", True)]
  assert f.handles() == []
  # PodSnapshotPolicy groups by name hash alone. The Sandbox selector also has a UID.
  kw = c.custom_api.list_namespaced_custom_object.call_args.kwargs
  assert kw["label_selector"] == "agents.x-k8s.io/sandbox-name-hash=abcd"
  assert kw["_request_timeout"] == (3, 10)
  assert c.custom_api.get_namespaced_custom_object.call_args.kwargs["_request_timeout"] == (3, 10)


def test_failed_release_keeps_the_snapshots(make_cluster):
  c = make_cluster("solo")
  f = _fleet(ClusterRegistry([c]))
  f.load_tasks(["img"])
  h = f.acquire(f.tasks[0])
  h.sandbox = FakeSnapSandbox()
  engine = h.sandbox.snapshots
  _snapshots_by_label(c, ["uid-1"])
  h.sandbox.fail_next = "terminate"
  with pytest.raises(RuntimeError, match="apiserver unavailable"):
    f.release(h, delete_snapshots=True)
  assert engine.deleted == [] and engine.deleted_all == 0
  assert h in f.handles()                       # back for the retry


def test_release_snapshot_cleanup_failure_does_not_block_release(make_cluster, caplog):
  c = make_cluster("solo")
  f = _fleet(ClusterRegistry([c]))
  f.load_tasks(["img"])
  h = f.acquire(f.tasks[0])
  h.sandbox = FakeSnapSandbox()
  _snapshots_by_label(c, ["uid-1"])
  h.sandbox.snapshots.delete = lambda uid, timeout=180: _fail("bucket gone")
  f.release(h, delete_snapshots=True)
  assert ("terminate",) in h.sandbox.calls
  assert f.handles() == []
  assert any("could not delete snapshot uid-1" in r.message for r in caplog.records)


def test_release_snapshot_list_failure_keeps_them_and_still_releases(make_cluster, caplog):
  c = make_cluster("solo")
  f = _fleet(ClusterRegistry([c]))
  f.load_tasks(["img"])
  h = f.acquire(f.tasks[0])
  h.sandbox = FakeSnapSandbox()
  engine = h.sandbox.snapshots
  c.custom_api.get_namespaced_custom_object.side_effect = RuntimeError("apiserver slow")
  f.release(h, delete_snapshots=True)
  assert ("terminate",) in h.sandbox.calls and engine.deleted == []
  assert any("could not list snapshots" in r.message for r in caplog.records)


def test_release_keeps_snapshots_when_the_sandbox_has_no_selector_yet(make_cluster, caplog):
  c = make_cluster("solo")
  f = _fleet(ClusterRegistry([c]))
  f.load_tasks(["img"])
  h = f.acquire(f.tasks[0])
  h.sandbox = FakeSnapSandbox()
  f.release(h, delete_snapshots=True)            # conftest default: no status.selector
  assert h.sandbox.snapshots is None and f.handles() == []
  assert any("could not list snapshots" in r.message for r in caplog.records)
  c.custom_api.list_namespaced_custom_object.assert_not_called()


def _snapshots_by_label(c, uids, selector=("agents.x-k8s.io/sandbox-uid=current,"
                                         "agents.x-k8s.io/sandbox-name-hash=abcd")):
  c.custom_api.get_namespaced_custom_object.return_value = {
      "metadata": {"uid": "current", "creationTimestamp": "2026-08-02T00:00:00Z"},
      "status": {"selector": selector}}
  c.custom_api.list_namespaced_custom_object.return_value = {
      "items": [{"metadata": {"name": u, "creationTimestamp": "2026-08-03T00:00:00Z",
                              "labels": {constants.SANDBOX_NAME_HASH_LABEL: "abcd"}}}
                for u in uids]}


def test_snapshot_cleanup_skips_another_sandbox_uid(make_cluster):
  c = make_cluster("solo")
  f = _fleet(ClusterRegistry([c]))
  _snapshots_by_label(c, ["ours", "previous", "hash-only"])
  items = c.custom_api.list_namespaced_custom_object.return_value["items"]
  items[0]["metadata"]["labels"][constants.SANDBOX_UID_LABEL] = "current"
  items[1]["metadata"]["labels"][constants.SANDBOX_UID_LABEL] = "old"
  assert f._snapshot_uids_by_label(types.SimpleNamespace(sandbox_id="sb"), c) == [
      "ours", "hash-only"]


def test_snapshot_cleanup_requires_newer_hash_only_snapshots(make_cluster):
  c = make_cluster("solo")
  f = _fleet(ClusterRegistry([c]))
  _snapshots_by_label(c, ["old", "same", "unknown", "new"],
                      selector="agents.x-k8s.io/sandbox-name-hash=abcd")
  items = c.custom_api.list_namespaced_custom_object.return_value["items"]
  items[0]["metadata"]["creationTimestamp"] = "2026-08-01T00:00:00Z"
  items[1]["metadata"]["creationTimestamp"] = "2026-08-02T00:00:00+00:00"
  del items[2]["metadata"]["creationTimestamp"]
  assert f._snapshot_uids_by_label(types.SimpleNamespace(sandbox_id="sb"), c) == ["new"]


def test_snapshot_cleanup_requires_the_name_hash(make_cluster):
  c = make_cluster("solo")
  f = _fleet(ClusterRegistry([c]))
  _snapshots_by_label(c, ["other"], selector="agents.x-k8s.io/sandbox-uid=current")
  with pytest.raises(FleetError, match="status.selector"):
    f._snapshot_uids_by_label(types.SimpleNamespace(sandbox_id="sb"), c)
  c.custom_api.list_namespaced_custom_object.assert_not_called()


def _pod_restored(message):
  cond = types.SimpleNamespace(type="PodRestored", status="True", message=message)
  return types.SimpleNamespace(status=types.SimpleNamespace(conditions=[cond]))


def test_acquire_reports_an_unapplied_pin_on_the_handle(make_cluster, caplog):
  c = make_cluster("solo")
  f = _fleet(ClusterRegistry([c]))
  f.load_tasks(["img"])
  # adopted warm pod: fresh start, no PodRestored condition
  c.core_api.read_namespaced_pod.return_value = types.SimpleNamespace(
      status=types.SimpleNamespace(conditions=[]))
  with caplog.at_level("INFO"):
    h = f.acquire(f.tasks[0], snapshot_uid="uid-9")
  assert h.pending_snapshot_uid == "uid-9"
  assert any("pin to snapshot uid-9 is not applied" in r.message for r in caplog.records)
  # the next pod applies it: resume clears the marker
  h.sandbox = FakeSnapSandbox()
  f.suspend(h)
  f.resume(h)
  assert h.pending_snapshot_uid is None


def test_acquire_pin_applied_on_a_cold_start_leaves_no_marker(make_cluster):
  c = make_cluster("solo")
  f = _fleet(ClusterRegistry([c]))
  f.load_tasks(["img"])
  c.core_api.read_namespaced_pod.return_value = _pod_restored("restored from PodSnapshot uid-9")
  h = f.acquire(f.tasks[0], snapshot_uid="uid-9")
  assert h.pending_snapshot_uid is None
  f.acquire(f.tasks[0])                                  # no pin: no pod read
  assert c.core_api.read_namespaced_pod.call_count == 1


def test_suspend_frees_the_claim_slot_and_resume_takes_it_back(make_cluster):
  c = make_cluster("solo")
  f = _fleet(ClusterRegistry([c]), max_live_sandboxes=1)
  f.load_tasks(["img", "img"])
  h = f.acquire(f.tasks[0])
  h.sandbox = FakeSnapSandbox()
  assert f._claims_reserved == 1 and c.active_claims == 1
  f.suspend(h)
  assert f._claims_reserved == 0 and c.active_claims == 0
  f.suspend(h)                                           # idempotent: no double free
  assert f._claims_reserved == 0 and c.active_claims == 0
  # the freed slot is real: another claim fits under the cap while h is parked
  other = f.acquire(f.tasks[1])
  assert f._claims_reserved == 1
  from agent_sandbox_rl import FleetOvercommitError
  with pytest.raises(FleetOvercommitError, match="stays suspended"):
    f.resume(h)                                          # cap reached, sandbox untouched
  assert ("resume", 180) not in h.sandbox.calls and h._slot_released
  f.release(other)
  assert f.resume(h) is True
  assert f._claims_reserved == 1 and c.active_claims == 1 and not h._slot_released
  f.release(h)
  assert f._claims_reserved == 0 and c.active_claims == 0


def test_release_of_a_suspended_handle_does_not_free_the_slot_twice(make_cluster):
  c = make_cluster("solo")
  f = _fleet(ClusterRegistry([c]))
  f.load_tasks(["img", "img"])
  parked, live = f.acquire(f.tasks[0]), f.acquire(f.tasks[1])
  parked.sandbox = FakeSnapSandbox()
  f.suspend(parked)
  assert f._claims_reserved == 1 and c.active_claims == 1
  f.release(parked)
  assert f._claims_reserved == 1 and c.active_claims == 1   # live still counted
  f.release(live)
  assert f._claims_reserved == 0 and c.active_claims == 0


def test_failed_resume_gives_the_slot_back(make_cluster):
  c = make_cluster("solo")
  f = _fleet(ClusterRegistry([c]))
  f.load_tasks(["img"])
  h = f.acquire(f.tasks[0])
  h.sandbox = FakeSnapSandbox()
  f.suspend(h)
  h.sandbox.fail_next = "node pool exhausted"
  with pytest.raises(SnapshotError, match="resume failed"):
    f.resume(h)
  assert f._claims_reserved == 0 and c.active_claims == 0 and h._slot_released
  h.sandbox.fail_next = "snapshot missing"
  with pytest.raises(SnapshotError, match="restore failed"):
    f.restore(h, "uid-1")
  assert f._claims_reserved == 0 and h._slot_released
  f.restore(h, "uid-1")
  assert f._claims_reserved == 1 and c.active_claims == 1 and not h._slot_released


def test_handle_level_suspend_keeps_the_slot(make_cluster):
  # The bare handle method cannot reach the fleet's counters; documented.
  c = make_cluster("solo")
  f = _fleet(ClusterRegistry([c]))
  f.load_tasks(["img"])
  h = f.acquire(f.tasks[0])
  h.sandbox = FakeSnapSandbox()
  h.suspend()
  assert f._claims_reserved == 1 and c.active_claims == 1
  f.release(h)
  assert f._claims_reserved == 0 and c.active_claims == 0


# --------------------------------------------------------------- restore status


def _pod_with(conditions):
  return types.SimpleNamespace(status=types.SimpleNamespace(conditions=conditions))


def test_pod_restore_status_reads_condition():
  core = MagicMock()
  core.read_namespaced_pod.return_value = _pod_with([
      types.SimpleNamespace(type="Ready", status="True", message=""),
      types.SimpleNamespace(type="PodRestored", status="True",
                            message="restored from snapshot uid-42"),
  ])
  st = snap.pod_restore_status(core, "pod", "ns")
  assert st.restored is True
  assert st.from_snapshot("uid-42") and not st.from_snapshot("uid-1")
  assert not st.from_snapshot("uid-4")               # prefix of uid-42 must not match
  assert not st.from_snapshot("id-42")               # nor a suffix
  assert st.from_snapshot()                          # no uid → any restore counts
  st2 = snap.RestoreStatus(True, "PodSnapshot golden-v1-20260903-ab12 restored (uid=x.y)")
  assert st2.from_snapshot("golden-v1-20260903-ab12") and st2.from_snapshot("x.y")
  assert not st2.from_snapshot("golden-v1")


def test_pod_restore_status_fresh_and_unreadable():
  core = MagicMock()
  core.read_namespaced_pod.return_value = _pod_with([])
  assert snap.pod_restore_status(core, "pod", "ns").restored is False
  core.read_namespaced_pod.side_effect = RuntimeError("403")
  st = snap.pod_restore_status(core, "pod", "ns")
  assert st.restored is None and "403" in st.message and not st.from_snapshot()


# ------------------------------------------------------------------ client


class _FakeBaseClient:
  """Stands in for the SDK SandboxClient: records kwargs, sets an ambient helper."""

  def __init__(self, **kwargs):
    self.init_kwargs = kwargs
    self.k8s_helper = "ambient-helper"


class _FakeExtClient(_FakeBaseClient):
  """Stands in for PodSnapshotSandboxClient: checks the CRD via self.k8s_helper."""

  def __init__(self, *a, **kw):  # the stock ctor would check too early — must be bypassed
    raise AssertionError("stock PodSnapshotSandboxClient.__init__ must not run")

  def _check_snapshot_crd_installed(self):
    self.k8s_helper.checked += 1
    return self.k8s_helper.crd_ok


@pytest.fixture
def fake_sdk(monkeypatch):
  import k8s_agent_sandbox
  monkeypatch.setattr(k8s_agent_sandbox, "SandboxClient", _FakeBaseClient)
  mod = types.ModuleType("k8s_agent_sandbox.gke_extensions.snapshots")
  mod.PodSnapshotSandboxClient = _FakeExtClient
  monkeypatch.setitem(sys.modules, "k8s_agent_sandbox.gke_extensions.snapshots", mod)


def _helper(crd_ok):
  return types.SimpleNamespace(crd_ok=crd_ok, checked=0)


def test_build_snapshot_client_injects_helper_before_crd_check(fake_sdk):
  helper = _helper(True)
  c = snap.build_snapshot_client(helper, tracer_config="tc")
  assert c.k8s_helper is helper                     # not the ambient one
  assert helper.checked == 1                        # checked against THIS cluster
  assert c.init_kwargs == {"tracer_config": "tc"}
  assert snap.build_snapshot_client(_helper(True)).init_kwargs == {}
  assert snap.build_snapshot_client(
      _helper(True), api_client="api").init_kwargs == {"api_client": "api"}


def test_build_snapshot_client_fails_clearly_without_crd(fake_sdk):
  with pytest.raises(SnapshotsUnavailable, match="PodSnapshot CRD"):
    snap.build_snapshot_client(_helper(False))


def test_build_snapshot_client_without_extension(monkeypatch):
  monkeypatch.setitem(sys.modules, "k8s_agent_sandbox.gke_extensions.snapshots", None)
  with pytest.raises(SnapshotsUnavailable, match="gke_extensions.snapshots"):
    snap.build_snapshot_client(_helper(True))


def test_cluster_builds_snapshot_client_when_configured(monkeypatch):
  from agent_sandbox_rl import Cluster, ClusterConfig
  helper = _helper(True)
  monkeypatch.setattr(Cluster, "k8s_helper", property(lambda self: helper))
  built = {}

  def fake_build(k8s_helper, *, tracer_config=None, api_client=None):
    built["helper"], built["tracer"] = k8s_helper, tracer_config
    built["api_client"] = api_client
    return "snapshot-client"
  monkeypatch.setattr(snap, "build_snapshot_client", fake_build)
  c = Cluster(ClusterConfig(name="gke", snapshots=True), api_client=MagicMock())
  assert c.sandbox_client == "snapshot-client"
  assert built == {"helper": helper, "tracer": None, "api_client": c.api_client}
  assert c.sandbox_client == "snapshot-client"      # cached


def test_cluster_default_client_path_unchanged(monkeypatch):
  from agent_sandbox_rl import Cluster, ClusterConfig
  import k8s_agent_sandbox
  monkeypatch.setattr(Cluster, "k8s_helper", property(lambda self: "helper"))
  monkeypatch.setattr(k8s_agent_sandbox, "SandboxClient", _FakeBaseClient)
  c = Cluster(ClusterConfig(name="plain"), api_client=MagicMock())
  assert isinstance(c.sandbox_client, _FakeBaseClient)
  assert c.sandbox_client.k8s_helper == "helper"


# ------------------------------------------------------------- review gaps


def test_cold_resume_is_counted(make_cluster):
  c = make_cluster("solo")
  f = _fleet(ClusterRegistry([c]))
  f.load_tasks(["img"])
  h = f.acquire(f.tasks[0])
  h.sandbox = FakeSnapSandbox()
  h.sandbox.resume = lambda wait_timeout=180: _ok(restored_from_snapshot=False,
                                                  snapshot_uid=None)
  with f._obs.run("test") as rep:
    assert f.resume(h) is False
  assert (rep.snap_restored, rep.snap_cold) == (0, 1)


def test_closed_sandbox_engine_raises_unavailable():
  h = _handle()
  h.sandbox.snapshots = None                   # the extension clears it on terminate()
  with pytest.raises(SnapshotsUnavailable, match="no snapshot engine"):
    h.snapshot()
  with pytest.raises(SnapshotsUnavailable, match="no snapshot engine"):
    h.list_snapshots()


def test_fleet_preflight_forwards_cluster_snapshot_flag(make_cluster, monkeypatch):
  seen = {}

  def capture(cluster, **kw):
    seen[cluster.name] = kw.get("snapshots")
    r = PreflightReport(cluster.name)
    r.add("stub", True)
    return r
  monkeypatch.setattr("agent_sandbox_rl.preflight.preflight_cluster", capture)
  snap_c, plain_c = make_cluster("snap"), make_cluster("plain")
  snap_c.config.snapshots = True
  f = _fleet(ClusterRegistry([snap_c, plain_c]))
  f.load_tasks(["img"])
  f.preflight()
  assert seen == {"snap": True, "plain": False}


def test_recording_sets_report_around_primitives(make_cluster):
  c = make_cluster("solo")
  f = _fleet(ClusterRegistry([c]))
  f.load_tasks(["img"])
  assert f.report is None
  with f.recording("demo") as rep:
    h = f.acquire(f.tasks[0])
    f.release(h)
    assert f.report is rep
  assert rep.strategy == "demo" and rep.claims == 1
  assert {"claim", "release"} <= set(rep.phases)
  assert rep.total_s >= 0


async def test_async_fleet_mirrors_snapshot_wrappers(make_cluster):
  from agent_sandbox_rl import AsyncSandboxFleet
  c = make_cluster("solo")
  af = AsyncSandboxFleet(FleetConfig(), registry=ClusterRegistry([c]))
  try:
    af._fleet.load_tasks(["img"])
    h = await af.acquire(af._fleet.tasks[0], snapshot_uid="uid-a",
                         pod_annotations={"k": "v"})
    kw = c.sandbox_client.create_sandbox.call_args.kwargs
    assert kw["pod_annotations"] == {"k": "v", PIN: "uid-a"}
    h.sandbox = FakeSnapSandbox()
    engine = h.sandbox.snapshots        # terminate() drops it, as in the SDK
    _snapshots_by_label(c, ["uid-1"])
    with af._fleet.recording("async") as rep:
      assert await af.snapshot(h, "pre") == "uid-1"
      assert await af.suspend(h, timeout=30) == "uid-s"
      assert await af.resume(h) is True
      await af.suspend(h, snapshot=False)
      await af.restore(h, "uid-1", timeout=45)
      await af.release(h, delete_snapshots=True)
    assert h.sandbox.calls[-2:] == [("restore", "uid-1", 45), ("terminate",)]
    assert engine.deleted == [("uid-1", 180)]  # by uid, after the release
    assert rep.snap_restored == 2
    assert {"snapshot", "suspend", "resume", "restore"} <= set(rep.phases)
    assert af.handles() == []
  finally:
    af.close()
