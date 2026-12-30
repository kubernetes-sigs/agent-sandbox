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

import logging
import threading
import unittest
from types import SimpleNamespace
from urllib3.exceptions import ReadTimeoutError
import prometheus_client
from datetime import datetime, timezone
from unittest.mock import MagicMock, call, patch

from kubernetes.client import ApiException

from k8s_agent_sandbox.constants import (
    PODSNAPSHOT_API_GROUP,
    PODSNAPSHOT_API_VERSION,
    PODSNAPSHOT_NAME_ANNOTATION,
    PODSNAPSHOT_PLURAL,
    PODSNAPSHOT_POD_NAME_ANNOTATION,
    PODSNAPSHOTMANUALTRIGGER_PLURAL,
    SANDBOX_API_GROUP,
    SANDBOX_API_VERSION,
    SANDBOX_NAME_HASH_LABEL,
    SANDBOX_PLURAL_NAME,
)
from k8s_agent_sandbox.exceptions import SandboxClaimFailedError, SnapshotNotFoundError
from k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support import (
    ERROR_CODE,
    INTERNAL_ERROR_CODE,
    LIFECYCLE_BUSY_CODE,
    SUCCESS_CODE,
    RestorationResponse,
    SandboxWithSnapshotSupport,
)
from k8s_agent_sandbox.gke_extensions.snapshots.utils import (
    wait_for_pod_ready,
    wait_for_pod_termination,
    wait_for_sandbox_propagation,
    wait_for_snapshot_ready,
    wait_for_snapshot_to_be_completed,
)
from k8s_agent_sandbox.gke_extensions.snapshots.snapshot_engine import (
    DeleteSnapshotResult,
    ListSnapshotResult,
    SnapshotDetail,
    SnapshotFilter,
    SnapshotResponse,
)

logger = logging.getLogger(__name__)


class TestSandboxWithSnapshotSupport(unittest.TestCase):
    @patch("k8s_agent_sandbox.sandbox.SandboxConnector")
    @patch("k8s_agent_sandbox.sandbox.create_tracer_manager")
    @patch("k8s_agent_sandbox.sandbox.CommandExecutor")
    @patch("k8s_agent_sandbox.sandbox.Filesystem")
    def setUp(self, mock_fs, mock_ce, mock_ctm, mock_conn):
        logging.info(f"Starting {self._testMethodName}...")
        mock_ctm.return_value = (None, None)

        self.mock_k8s_helper = MagicMock()
        self.mock_k8s_helper.get_sandbox.return_value = {
            "status": {"selector": f"{SANDBOX_NAME_HASH_LABEL}=test-hash"}
        }

        # Create SandboxWithSnapshotSupport
        self.sandbox = SandboxWithSnapshotSupport(
            namespace="test-ns",
            k8s_helper=self.mock_k8s_helper,
            claim_name="test-claim",
            sandbox_id="test-id",
        )
        self.sandbox.get_pod_name = MagicMock(return_value="test-pod")
        # Access the underlying engine
        self.engine = self.sandbox.snapshots
        self.engine.get_pod_name_func = self.sandbox.get_pod_name

        self.engine.get_sandbox_name_hash_func = MagicMock(return_value="test-hash")

    def tearDown(self):
        logging.info(f"Finished {self._testMethodName}.")

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support.wait_for_pod_termination",
        return_value=True,
    )
    @patch.object(SandboxWithSnapshotSupport, "_restore_internal", return_value=RestorationResponse(
        success=True, restored_from_snapshot=True, snapshot_uid="snapshot",
    ))
    @patch.object(SandboxWithSnapshotSupport, "_get_latest_snapshot_uid", return_value="snapshot")
    @patch.object(SandboxWithSnapshotSupport, "is_suspended", side_effect=[False, True])
    def test_timeout_overrides_wait_timeout(self, mock_is_suspended, mock_latest, mock_restore, mock_wait):
        self.sandbox.suspend(snapshot_before_suspend=False, wait_timeout=30, timeout=60)
        self.sandbox.resume(wait_timeout=30, timeout=60)

        self.assertEqual(mock_wait.call_args.args[-1], 60)
        mock_restore.assert_called_once_with("snapshot", 60)

    def _assert_rejects_while_locked(self, call):
        """Runs call() on a worker while this thread holds the lifecycle lock.

        A regression to blocking acquire fails the join assertion instead of
        hanging pytest; the finally block always releases the fixture's lock.
        """
        self.sandbox._lifecycle_lock.acquire()
        result = {}

        def worker():
            try:
                result["resp"] = call()
            except BaseException as e:
                result["err"] = e

        t = threading.Thread(target=worker)
        try:
            t.start()
            t.join(timeout=5)
            self.assertFalse(t.is_alive(), "lifecycle call blocked on the held lock")
        finally:
            self.sandbox._lifecycle_lock.release()
            t.join(timeout=5)
        self.assertNotIn("err", result)
        resp = result["resp"]
        self.assertFalse(resp.success)
        self.assertIn("in progress", resp.error_reason)
        self.assertEqual(resp.error_code, LIFECYCLE_BUSY_CODE)
        self.assertNotEqual(resp.error_code, ERROR_CODE)

    def test_suspend_rejects_concurrent_lifecycle(self):
        with patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=True):
            with patch.object(self.sandbox, "_set_operating_mode") as mock_mode:
                self._assert_rejects_while_locked(lambda: self.sandbox.suspend())
                mock_mode.assert_not_called()

    def test_resume_rejects_concurrent_lifecycle(self):
        with patch.object(self.sandbox, "_restore_internal") as mock_restore:
            self._assert_rejects_while_locked(lambda: self.sandbox.resume())
            mock_restore.assert_not_called()

    def test_restore_rejects_concurrent_lifecycle(self):
        self._assert_rejects_while_locked(lambda: self.sandbox.restore("snapshot-uid"))

    def test_lifecycle_reads_carry_the_operation_budget(self):
        self.mock_k8s_helper.custom_objects_api.get_namespaced_custom_object.return_value = {
            "spec": {"operatingMode": "Suspended"}, "status": {},
        }
        resp = self.sandbox.suspend(snapshot_before_suspend=False, wait_timeout=30)
        self.assertTrue(resp.success)
        kwargs = (
            self.mock_k8s_helper.custom_objects_api.get_namespaced_custom_object.call_args.kwargs
        )
        self.assertEqual(kwargs["_request_timeout"], 30)

    def test_suspend_pod_path_reads_carry_the_operation_budget(self):
        self.mock_k8s_helper.core_v1_api.read_namespaced_pod.return_value = (
            SimpleNamespace(metadata=SimpleNamespace(uid="pod-uid"))
        )
        with patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=False), \
             patch.object(self.sandbox, "get_sandbox_name_hash", return_value="test-hash") as mock_hash, \
             patch.object(self.sandbox, "get_pod_name", return_value="test-pod") as mock_pod, \
             patch.object(self.sandbox, "_set_operating_mode"), \
             patch(
                 "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support.wait_for_pod_termination",
                 return_value=True,
             ):
            resp = self.sandbox.suspend(snapshot_before_suspend=False, wait_timeout=30)
        self.assertTrue(resp.success)
        mock_hash.assert_called_once_with(request_timeout=30)
        mock_pod.assert_called_once_with(request_timeout=30)
        self.assertEqual(
            self.mock_k8s_helper.core_v1_api.read_namespaced_pod.call_args.kwargs["_request_timeout"],
            30,
        )

    def test_suspend_pod_uid_lookup_timeout_returns_response(self):
        self.mock_k8s_helper.core_v1_api.read_namespaced_pod.side_effect = (
            ReadTimeoutError(None, "/pods", "read timed out")
        )
        with patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=False), \
             patch.object(self.sandbox, "get_sandbox_name_hash", return_value="test-hash"), \
             patch.object(self.sandbox, "get_pod_name", return_value="test-pod"), \
             patch.object(self.sandbox, "_set_operating_mode"):
            resp = self.sandbox.suspend(snapshot_before_suspend=False, wait_timeout=30)
        self.assertTrue(resp.success)
        self.assertFalse(self.sandbox._lifecycle_lock.locked())

    def test_suspend_pod_name_lookup_failure_returns_response(self):
        errors = (
            ReadTimeoutError(None, "/sandboxes", "read timed out"),
            ApiException(status=503),
        )
        for err in errors:
            with self.subTest(error=type(err).__name__):
                with patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=False), \
                     patch.object(self.sandbox, "get_sandbox_name_hash", return_value="test-hash"), \
                     patch.object(self.engine, "create") as mock_create, \
                     patch.object(self.sandbox, "get_pod_name", side_effect=err), \
                     patch.object(self.sandbox, "_set_operating_mode") as mock_mode:
                    resp = self.sandbox.suspend()
                self.assertFalse(resp.success)
                self.assertIsNone(resp.snapshot_response)
                mock_create.assert_not_called()
                mock_mode.assert_not_called()
                self.assertFalse(self.sandbox._lifecycle_lock.locked())

    def test_suspend_state_read_timeout_returns_failure(self):
        self.mock_k8s_helper.custom_objects_api.get_namespaced_custom_object.side_effect = (
            ReadTimeoutError(None, "/sandboxes", "read timed out")
        )
        with patch.object(self.sandbox, "get_sandbox_name_hash", return_value="test-hash"), \
             patch.object(self.sandbox, "get_pod_name", return_value="test-pod"), \
             patch.object(self.sandbox, "_set_operating_mode"), \
             patch(
                 "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support.wait_for_pod_termination",
                 return_value=True,
             ):
            resp = self.sandbox.suspend(snapshot_before_suspend=False)
        self.assertFalse(resp.success)
        self.assertIn("Failed to read sandbox state", resp.error_reason)
        self.assertFalse(self.sandbox._lifecycle_lock.locked())

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support.wait_for_pod_ready",
        return_value=True,
    )
    def test_resume_state_read_timeout_with_ready_pod_returns_failure(self, mock_ready):
        # The pod can stay ready while the Sandbox suspends; a state-read
        # timeout must not let resume report success without patching Running.
        self.mock_k8s_helper.custom_objects_api.get_namespaced_custom_object.side_effect = (
            ReadTimeoutError(None, "/sandboxes", "read timed out")
        )
        result = self.sandbox.resume()
        self.assertFalse(result.success)
        self.assertIn("Failed to read sandbox state", result.error_reason)
        self.assertFalse(self.sandbox._lifecycle_lock.locked())

    def test_restore_state_read_timeout_returns_failure(self):
        self.mock_k8s_helper.custom_objects_api.get_namespaced_custom_object.side_effect = (
            ReadTimeoutError(None, "/sandboxes", "read timed out")
        )
        with patch.object(SandboxWithSnapshotSupport, "_verify_snapshot_exists"):
            result = self.sandbox.restore("snap-uid")
        self.assertFalse(result.success)
        self.assertIn("Failed to read sandbox state", result.error_reason)
        self.assertFalse(self.sandbox._lifecycle_lock.locked())

    def test_request_timeout_params_are_int_typed(self):
        # kubernetes 34.x ignores a float _request_timeout; keep these int | None.
        from k8s_agent_sandbox.gke_extensions.snapshots import utils as snap_utils
        from k8s_agent_sandbox.gke_extensions.snapshots.snapshot_engine import SnapshotEngine
        targets = [
            SandboxWithSnapshotSupport.is_suspended,
            SandboxWithSnapshotSupport._is_restored_from_snapshot,
            SandboxWithSnapshotSupport._set_operating_mode,
            SandboxWithSnapshotSupport._get_latest_snapshot_uid,
            SandboxWithSnapshotSupport._verify_snapshot_exists,
            SnapshotEngine.list,
            snap_utils.check_pod_restored_from_snapshot,
        ]
        for fn in targets:
            self.assertEqual(fn.__annotations__["request_timeout"], int | None, fn.__qualname__)

    def test_lifecycle_lock_released_after_request_failure(self):
        ok_snapshot = SnapshotResponse(
            success=True, trigger_name="t", snapshot_uid="s",
            snapshot_timestamp="2026-01-01T00:00:00Z", error_reason="", error_code=0,
        )
        with patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=False), \
             patch.object(self.sandbox, "get_sandbox_name_hash", return_value="test-hash"), \
             patch.object(self.engine, "create", return_value=ok_snapshot), \
             patch.object(self.sandbox, "get_pod_name", return_value=None), \
             patch.object(self.sandbox, "_set_operating_mode", side_effect=RuntimeError("api down")):
            resp = self.sandbox.suspend()
        self.assertFalse(resp.success)
        self.assertFalse(self.sandbox._lifecycle_lock.locked())

    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=False)
    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support.wait_for_pod_ready",
        return_value=True,
    )
    def test_resume_already_running_waits_for_readiness(self, mock_ready, mock_is_suspended):
        result = self.sandbox.resume(wait_timeout=30)
        self.assertTrue(result.success)
        mock_ready.assert_called_once()
        self.assertEqual(mock_ready.call_args.args[-1], 30)

    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=False)
    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support.wait_for_pod_ready",
        return_value=False,
    )
    def test_resume_already_running_readiness_timeout(self, mock_ready, mock_is_suspended):
        result = self.sandbox.resume()
        self.assertFalse(result.success)
        self.assertIn("Timed out", result.error_reason)

    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=False)
    def test_resume_already_running_lookup_failure_returns_response(self, mock_is_suspended):
        self.sandbox.get_pod_name = MagicMock(
            side_effect=ApiException(status=503)
        )
        clock = {"now": 0.0}
        with patch(
            "k8s_agent_sandbox.gke_extensions.snapshots.utils.time.time",
            side_effect=lambda: clock["now"],
        ), patch(
            "k8s_agent_sandbox.gke_extensions.snapshots.utils.time.sleep",
            side_effect=lambda s: clock.__setitem__("now", clock["now"] + s),
        ):
            result = self.sandbox.resume(wait_timeout=10)
        self.assertFalse(result.success)
        self.assertIn("Timed out", result.error_reason)

    @staticmethod
    def _pod(phase):
        """A Pod in phase, whose Ready condition is True only when it is Running."""
        return SimpleNamespace(
            metadata=SimpleNamespace(deletion_timestamp=None),
            status=SimpleNamespace(phase=phase, conditions=[
                SimpleNamespace(type="Ready", status=str(phase == "Running")),
                SimpleNamespace(type="PodRestored", status="True", message="snap-1"),
            ]),
        )

    @staticmethod
    def _not_ready(reason, observed_generation=2, mode="Suspended"):
        """A generation 2 Sandbox that is not ready for reason."""
        return {
            "metadata": {"generation": 2},
            "spec": {"operatingMode": mode},
            "status": {"conditions": [{
                "type": "Ready", "status": "False", "reason": reason,
                "message": "details", "observedGeneration": observed_generation,
            }]},
        }

    def _patch_clock(self):
        """Replaces the clock of the snapshot waits. The returned advance() moves
        it forward, as sleeping does, and returns the time."""
        now = 0.0

        def advance(seconds=0):
            nonlocal now
            now += seconds
            return now

        for name in ("time", "sleep"):
            patcher = patch(f"k8s_agent_sandbox.gke_extensions.snapshots.utils.time.{name}", new=advance)
            patcher.start()
            self.addCleanup(patcher.stop)
        return advance

    def _wait_for_pod(self, method, sandbox, phases, timeout=4):
        """Calls resume() or restore() on sandbox while its Pod goes through phases,
        one for each poll. Returns the result and how long it waited."""
        self.mock_k8s_helper.get_sandbox.return_value = sandbox
        self.mock_k8s_helper.custom_objects_api.get_namespaced_custom_object.return_value = sandbox
        self.mock_k8s_helper.core_v1_api.read_namespaced_pod.side_effect = map(self._pod, phases)
        args = ("snap-1", timeout) if method == "restore" else (timeout,)
        clock = self._patch_clock()
        start = clock()
        with patch(
            "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support"
            ".wait_for_sandbox_propagation",
            return_value=True,
        ), patch.object(self.sandbox, "_get_latest_snapshot_uid", return_value="snap-1"), \
             patch.object(self.sandbox, "_verify_snapshot_exists"):
            return getattr(self.sandbox, method)(*args), clock() - start

    POD_WAITS = (("resume", "Running"), ("resume", "Suspended"), ("restore", "Suspended"))

    def test_pod_wait_fails_on_current_terminal_reason(self):
        for method, mode in self.POD_WAITS:
            with self.subTest(method=method, mode=mode):
                result, waited = self._wait_for_pod(
                    method, self._not_ready("PodFailed", mode=mode), ["Failed"] * 2,
                )
                self.assertFalse(result.success)
                self.assertIn("PodFailed: details", result.error_reason)
                self.assertEqual(waited, 2)

    def test_pod_wait_continues_past_a_replaced_pod(self):
        for method, mode in self.POD_WAITS:
            with self.subTest(method=method, mode=mode):
                # The Sandbox still reports the old Pod.
                result, waited = self._wait_for_pod(
                    method, self._not_ready("PodFailed", mode=mode),
                    ["Failed", "Pending", "Failed", "Running", "Running"], timeout=10,
                )
                self.assertTrue(result.success, result.error_reason)
                self.assertEqual(waited, 6)

    def test_pod_wait_continues_past_other_failures(self):
        for method, mode in self.POD_WAITS:
            for observed, reason in ((1, "PodFailed"), (2, "InvalidConfiguration")):
                with self.subTest(method=method, mode=mode, reason=reason):
                    result, waited = self._wait_for_pod(
                        method, self._not_ready(reason, observed, mode),
                        ["Failed", "Failed", "Running", "Running"],
                    )
                    self.assertTrue(result.success, result.error_reason)
                    self.assertEqual(waited, 4)

    def _wait_with_sandbox_reads(self, poll, read_sandbox, timeout):
        """Runs wait_for_pod_ready(). poll(now) returns the Pod phase, or None while
        the Pod is missing. Returns the outcome, when it came, and the poll times."""
        clock = self._patch_clock()
        polls = []

        def read_pod(*args, **kwargs):
            polls.append(clock())
            phase = poll(clock())
            if phase is None:
                raise ApiException(status=404)
            return self._pod(phase)

        self.mock_k8s_helper.core_v1_api.read_namespaced_pod.side_effect = read_pod
        self.mock_k8s_helper.get_sandbox.side_effect = lambda *args, **kwargs: read_sandbox(clock)
        try:
            outcome = wait_for_pod_ready(
                self.mock_k8s_helper, "test-ns", lambda _: "test-pod", timeout, sandbox_id="test-sandbox",
            )
        except SandboxClaimFailedError as e:
            outcome = e
        return outcome, clock(), polls

    def test_sandbox_reads_do_not_delay_pod_polls(self):
        def slow_read(clock):
            clock(1.5)
            raise ReadTimeoutError(None, "/sandboxes", "read timed out")

        ready, waited, polls = self._wait_with_sandbox_reads(
            lambda now: "Running" if now >= 4 else "Failed", slow_read, 10,
        )
        self.assertIs(ready, True)
        self.assertEqual(polls, [0, 2, 4])

    def test_pod_wait_checks_the_pod_at_the_deadline(self):
        def stalled_read(clock):
            clock(4)
            raise ReadTimeoutError(None, "/sandboxes", "read timed out")

        for ready_at, read_sandbox in ((4.5, lambda _: {}), (4.5, stalled_read)):
            with self.subTest(read_sandbox=read_sandbox):
                ready, waited, polls = self._wait_with_sandbox_reads(
                    lambda now: "Running" if now >= ready_at else "Failed", read_sandbox, 5,
                )
                self.assertIs(ready, True, polls)

    def test_pod_wait_reads_the_sandbox_only_when_the_pod_cannot_become_ready(self):
        not_ready = self._not_ready("DependenciesNotReady")
        for phase, sandbox_reads in (("Pending", 0), (None, 5), ("Failed", 5)):
            with self.subTest(phase=phase):
                self.mock_k8s_helper.get_sandbox.reset_mock()
                ready, waited, polls = self._wait_with_sandbox_reads(
                    lambda now: phase, lambda _: not_ready, 31,
                )
                self.assertIs(ready, False)
                self.assertEqual(waited, 31)
                self.assertEqual(len(polls), 17)
                self.assertEqual(self.mock_k8s_helper.get_sandbox.call_count, sandbox_reads)

    def test_pod_wait_spaces_out_slow_sandbox_reads(self):
        reads = []

        def slow_read(clock):
            started = clock()
            reads.append((started, clock(1.5)))
            return self._not_ready("PodFailed")

        error, _, polls = self._wait_with_sandbox_reads(lambda now: "Failed", slow_read, 10)
        self.assertIsInstance(error, SandboxClaimFailedError)
        self.assertEqual(polls, [0, 2])
        self.assertEqual(reads, [(0, 1.5), (3.5, 5)])

    def test_pod_wait_keeps_a_failure_across_a_failed_read(self):
        reads = [self._not_ready("SandboxExpired"), ApiException(status=503), self._not_ready("SandboxExpired")]

        def read_sandbox(clock):
            read = reads.pop(0)
            if isinstance(read, Exception):
                raise read
            return read

        error, waited, _ = self._wait_with_sandbox_reads(lambda now: None, read_sandbox, 31)
        self.assertIn("SandboxExpired: details", str(error))
        self.assertEqual(waited, 4)

    def test_resume_running_and_ready_reads_sandbox_once(self):
        self.sandbox._pod_name = "test-pod"
        result, waited = self._wait_for_pod(
            "resume", self._not_ready("InvalidConfiguration", mode="Running"), ["Running"],
        )
        self.assertTrue(result.success, result.error_reason)
        self.assertEqual(waited, 0)
        self.mock_k8s_helper.get_sandbox.assert_not_called()

    def test_resume_accepts_an_is_suspended_override(self):
        def is_suspended(request_timeout=None):
            return False

        with patch.object(self.sandbox, "is_suspended", new=is_suspended):
            result, _ = self._wait_for_pod(
                "resume", self._not_ready("DependenciesNotReady", mode="Running"), ["Running"],
            )
        self.assertTrue(result.success, result.error_reason)

    def test_snapshots_create_transport_timeout_returns_failure(self):
        self.mock_k8s_helper.custom_objects_api.create_namespaced_custom_object.side_effect = (
            ReadTimeoutError(None, "/triggers", "read timed out")
        )
        result = self.engine.create("test-trigger")
        self.assertFalse(result.success)
        self.assertEqual(result.error_code, ERROR_CODE)
        self.assertIn("Failed to create PodSnapshotManualTrigger", result.error_reason)

    def test_snapshots_create_transport_timeout_retains_trigger_for_cleanup(self):
        # The server may have created the trigger before the response timed out;
        # keep its name so delete_manual_triggers can reconcile it.
        self.mock_k8s_helper.custom_objects_api.create_namespaced_custom_object.side_effect = (
            ReadTimeoutError(None, "/triggers", "read timed out")
        )
        result = self.engine.create("test-trigger")
        self.assertFalse(result.success)
        self.assertIn(result.trigger_name, self.engine.created_manual_triggers)

    def test_snapshots_create_pod_name_lookup_failure_returns_failure(self):
        self.engine.get_pod_name_func = MagicMock(
            side_effect=ReadTimeoutError(None, "/sandboxes", "read timed out")
        )
        result = self.engine.create("test-trigger")
        self.assertFalse(result.success)
        self.mock_k8s_helper.custom_objects_api.create_namespaced_custom_object.assert_not_called()
        self.assertEqual(self.engine.created_manual_triggers, [])

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.snapshot_engine.wait_for_snapshot_to_be_completed",
        return_value=SimpleNamespace(snapshot_uid="s", snapshot_timestamp="ts"),
    )
    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.snapshot_engine.wait_for_snapshot_ready",
        return_value=True,
    )
    def test_snapshots_create_pod_name_lookup_carries_timeout(self, mock_ready, mock_wait):
        self.engine.get_pod_name_func = MagicMock(return_value="test-pod")
        self.mock_k8s_helper.custom_objects_api.create_namespaced_custom_object.return_value = {
            "metadata": {"resourceVersion": "1"}
        }
        result = self.engine.create("test-trigger", podsnapshot_timeout=45)
        self.assertTrue(result.success)
        self.engine.get_pod_name_func.assert_called_once_with(request_timeout=45)

    def test_snapshots_list_lookups_carry_timeout(self):
        self.engine.get_pod_name_func = MagicMock(return_value="test-pod")
        self.engine.get_sandbox_name_hash_func = MagicMock(return_value="test-hash")
        self.mock_k8s_helper.custom_objects_api.list_namespaced_custom_object.return_value = {
            "items": []
        }
        result = self.engine.list(request_timeout=30)
        self.assertTrue(result.success)
        self.engine.get_pod_name_func.assert_called_once_with(request_timeout=30)
        self.engine.get_sandbox_name_hash_func.assert_called_once_with(request_timeout=30)

    @patch("k8s_agent_sandbox.gke_extensions.snapshots.utils.watch.Watch")
    def test_snapshot_watch_carries_client_request_timeout(self, mock_watch_cls):
        # timeout_seconds is server-side; a network outage needs a client-side
        # read timeout so the watch cannot stall under the lifecycle lock.
        mock_watch = MagicMock()
        mock_watch_cls.return_value = mock_watch
        mock_watch.stream.return_value = iter([])
        with self.assertRaises(TimeoutError):
            wait_for_snapshot_to_be_completed(
                k8s_helper=self.mock_k8s_helper,
                namespace="test-ns",
                trigger_name="t",
                podsnapshot_timeout=30,
            )
        kwargs = mock_watch.stream.call_args.kwargs
        self.assertEqual(kwargs["timeout_seconds"], 30)
        self.assertEqual(kwargs["_request_timeout"], 40)

    def test_suspend_stalled_watch_returns_failure_and_releases_lock(self):
        with patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=False), \
             patch.object(self.sandbox, "get_sandbox_name_hash", return_value="test-hash"), \
             patch.object(self.sandbox, "get_pod_name", return_value="test-pod"), \
             patch(
                 "k8s_agent_sandbox.gke_extensions.snapshots.utils.watch.Watch"
             ) as mock_watch_cls:
            mock_watch_cls.return_value.stream.side_effect = (
                ReadTimeoutError(None, "/watch", "read timed out")
            )
            resp = self.sandbox.suspend()
        self.assertFalse(resp.success)
        self.assertIsNotNone(resp.snapshot_response)
        self.assertFalse(resp.snapshot_response.success)
        self.assertFalse(self.sandbox._lifecycle_lock.locked())

    def test_snapshots_create_api_rejection_not_retained_for_cleanup(self):
        self.mock_k8s_helper.custom_objects_api.create_namespaced_custom_object.side_effect = (
            ApiException(status=403)
        )
        result = self.engine.create("test-trigger")
        self.assertFalse(result.success)
        self.assertNotIn(result.trigger_name, self.engine.created_manual_triggers)

    def test_lifecycle_lock_released_after_suspend(self):
        with patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=True):
            resp = self.sandbox.suspend()
        self.assertTrue(resp.success)
        self.assertFalse(self.sandbox._lifecycle_lock.locked())

    def test_busy_rejection_does_not_suppress_inflight_latency(self):
        entered = threading.Event()
        release = threading.Event()
        ok = RestorationResponse(
            success=True, restored_from_snapshot=True, snapshot_uid="snapshot-uid",
        )

        worker_result = {}

        def slow_restore_internal(target, timeout):
            entered.set()
            # Watchdog: fail the test rather than return success if the main
            # thread never reaches the contention check.
            if not release.wait(timeout=30):
                raise AssertionError("watchdog expired before release")
            return ok

        def worker():
            try:
                worker_result["resp"] = self.sandbox.restore("snapshot-uid")
            except BaseException as e:
                worker_result["err"] = e

        metric = "sandbox_client_restore_latency_ms_count"
        with patch.object(SandboxWithSnapshotSupport, "_verify_snapshot_exists"), \
             patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=True), \
             patch(
                 "k8s_agent_sandbox.gke_extensions.snapshots."
                 "sandbox_with_snapshot_support.wait_for_sandbox_propagation",
                 return_value=True,
             ), \
             patch.object(
                 SandboxWithSnapshotSupport, "_restore_internal",
                 side_effect=slow_restore_internal,
             ):
            before_ok = prometheus_client.REGISTRY.get_sample_value(
                metric, labels={"status": "success"}) or 0.0
            before_fail = prometheus_client.REGISTRY.get_sample_value(
                metric, labels={"status": "failure"}) or 0.0
            worker = threading.Thread(target=worker)
            worker.start()
            try:
                self.assertTrue(entered.wait(timeout=5))
                busy = self.sandbox.restore("snapshot-uid")
                self.assertFalse(busy.success)
                self.assertIn("in progress", busy.error_reason)
            finally:
                release.set()
                worker.join(timeout=5)
            self.assertFalse(worker.is_alive(), "worker must exit before reading the histogram")
            self.assertNotIn("err", worker_result)
            self.assertTrue(worker_result["resp"].success)
            after_ok = prometheus_client.REGISTRY.get_sample_value(
                metric, labels={"status": "success"}) or 0.0
            after_fail = prometheus_client.REGISTRY.get_sample_value(
                metric, labels={"status": "failure"}) or 0.0
        # The in-flight restore records its sample; the busy rejection records none.
        self.assertEqual(after_ok - before_ok, 1.0)
        self.assertEqual(after_fail - before_fail, 0.0)

    @patch("k8s_agent_sandbox.gke_extensions.snapshots.utils.watch.Watch")
    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.snapshot_engine.wait_for_snapshot_ready",
        return_value=True,
    )
    def test_snapshots_create_success(self, mock_ready, mock_watch_cls):
        mock_watch = MagicMock()
        mock_watch_cls.return_value = mock_watch

        mock_event = {
            "type": "MODIFIED",
            "object": {
                "status": {
                    "conditions": [
                        {
                            "type": "Triggered",
                            "status": "True",
                            "reason": "Complete",
                            "lastTransitionTime": "2023-01-01T00:00:00Z",
                        }
                    ],
                    "snapshotCreated": {"name": "snapshot-uid"},
                }
            },
        }
        mock_watch.stream.return_value = [mock_event]

        mock_created_obj = {"metadata": {"resourceVersion": "123"}, "status": {}}
        self.mock_k8s_helper.custom_objects_api.create_namespaced_custom_object.return_value = mock_created_obj

        result = self.engine.create("test-trigger")

        self.sandbox.get_pod_name.assert_called_once()
        self.assertEqual(result.error_code, SUCCESS_CODE)
        self.assertTrue(result.success)
        self.assertEqual(result.snapshot_uid, "snapshot-uid")
        self.assertEqual(result.snapshot_timestamp, "2023-01-01T00:00:00Z")
        self.assertIn("test-trigger", result.trigger_name)

        self.mock_k8s_helper.custom_objects_api.create_namespaced_custom_object.assert_called_once()
        _, kwargs = (
            self.mock_k8s_helper.custom_objects_api.create_namespaced_custom_object.call_args
        )
        self.assertEqual(kwargs["group"], PODSNAPSHOT_API_GROUP)
        self.assertEqual(kwargs["body"]["spec"]["targetPod"], "test-pod")

        mock_watch.stream.assert_called_once()
        _, stream_kwargs = mock_watch.stream.call_args
        self.assertEqual(stream_kwargs.get("resource_version"), "123")

    @patch("k8s_agent_sandbox.gke_extensions.snapshots.utils.watch.Watch")
    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.snapshot_engine.wait_for_snapshot_ready",
        return_value=True,
    )
    def test_snapshots_create_processed_retry(self, mock_ready, mock_watch_cls):
        mock_watch = MagicMock()
        mock_watch_cls.return_value = mock_watch

        event_incomplete = {
            "type": "MODIFIED",
            "object": {
                "status": {
                    "conditions": [
                        {
                            "type": "Triggered",
                            "status": "False",
                            "reason": "Pending",
                        }
                    ]
                }
            },
        }
        event_complete = {
            "type": "MODIFIED",
            "object": {
                "status": {
                    "conditions": [
                        {
                            "type": "Triggered",
                            "status": "True",
                            "reason": "Complete",
                            "lastTransitionTime": "2023-01-01T00:00:00Z",
                        }
                    ],
                    "snapshotCreated": {"name": "snapshot-uid-retry"},
                }
            },
        }
        mock_watch.stream.return_value = [event_incomplete, event_complete]

        self.mock_k8s_helper.custom_objects_api.create_namespaced_custom_object.return_value = {
            "metadata": {"resourceVersion": "999"}
        }

        result = self.engine.create("test-retry")
        self.assertTrue(result.success)
        self.assertEqual(result.snapshot_uid, "snapshot-uid-retry")

    def _complete_trigger_event(self, uid):
        return {
            "type": "MODIFIED",
            "object": {
                "status": {
                    "conditions": [
                        {
                            "type": "Triggered",
                            "status": "True",
                            "reason": "Complete",
                            "lastTransitionTime": "2023-01-01T00:00:00Z",
                        }
                    ],
                    "snapshotCreated": {"name": uid},
                }
            },
        }

    @patch("k8s_agent_sandbox.gke_extensions.snapshots.utils.watch.Watch")
    def test_snapshots_create_waits_for_snapshot_ready(self, mock_watch_cls):
        # Complete only names the PodSnapshot; create must wait for its Ready
        # condition before reporting success (suspend terminates the pod next).
        mock_watch_cls.return_value.stream.return_value = [
            self._complete_trigger_event("snapshot-uid")
        ]
        self.mock_k8s_helper.custom_objects_api.create_namespaced_custom_object.return_value = {
            "metadata": {"resourceVersion": "1"}
        }
        self.mock_k8s_helper.custom_objects_api.get_namespaced_custom_object.side_effect = [
            {"status": {"conditions": [{"type": "Ready", "status": "False"}]}},
            {"status": {"conditions": [{"type": "Ready", "status": "True"}]}},
        ]
        clock = {"now": 0.0}
        with patch(
            "k8s_agent_sandbox.gke_extensions.snapshots.utils.time.time",
            side_effect=lambda: clock["now"],
        ), patch(
            "k8s_agent_sandbox.gke_extensions.snapshots.utils.time.sleep",
            side_effect=lambda s: clock.__setitem__("now", clock["now"] + s),
        ):
            result = self.engine.create("test-trigger", podsnapshot_timeout=30)
        self.assertTrue(result.success)
        self.assertEqual(result.snapshot_uid, "snapshot-uid")
        get_mock = self.mock_k8s_helper.custom_objects_api.get_namespaced_custom_object
        self.assertEqual(get_mock.call_count, 2)
        kwargs = get_mock.call_args.kwargs
        self.assertEqual(kwargs["name"], "snapshot-uid")
        self.assertIsInstance(kwargs["_request_timeout"], int)
        self.assertLessEqual(kwargs["_request_timeout"], 30)

    @patch("k8s_agent_sandbox.gke_extensions.snapshots.utils.watch.Watch")
    def test_snapshots_create_ready_timeout_returns_failure(self, mock_watch_cls):
        mock_watch_cls.return_value.stream.return_value = [
            self._complete_trigger_event("snapshot-uid")
        ]
        self.mock_k8s_helper.custom_objects_api.create_namespaced_custom_object.return_value = {
            "metadata": {"resourceVersion": "1"}
        }
        self.mock_k8s_helper.custom_objects_api.get_namespaced_custom_object.return_value = {
            "status": {"conditions": [{"type": "Ready", "status": "False"}]}
        }
        clock = {"now": 0.0}
        with patch(
            "k8s_agent_sandbox.gke_extensions.snapshots.utils.time.time",
            side_effect=lambda: clock["now"],
        ), patch(
            "k8s_agent_sandbox.gke_extensions.snapshots.utils.time.sleep",
            side_effect=lambda s: clock.__setitem__("now", clock["now"] + s),
        ):
            result = self.engine.create("test-trigger", podsnapshot_timeout=2)
        self.assertFalse(result.success)
        self.assertEqual(result.snapshot_uid, "snapshot-uid")
        self.assertIn("did not become ready", result.error_reason)

    def test_wait_for_snapshot_ready_retries_transient_errors(self):
        clock = {"now": 0.0}
        self.mock_k8s_helper.custom_objects_api.get_namespaced_custom_object.side_effect = [
            ApiException(status=404),
            ReadTimeoutError(None, "/snapshots", "read timed out"),
            {"status": {"conditions": [{"type": "Ready", "status": "True"}]}},
        ]
        with patch(
            "k8s_agent_sandbox.gke_extensions.snapshots.utils.time.time",
            side_effect=lambda: clock["now"],
        ), patch(
            "k8s_agent_sandbox.gke_extensions.snapshots.utils.time.sleep",
            side_effect=lambda s: clock.__setitem__("now", clock["now"] + s),
        ):
            ok = wait_for_snapshot_ready(self.mock_k8s_helper, "test-ns", "snap-uid", 10)
        self.assertTrue(ok)
        kwargs = (
            self.mock_k8s_helper.custom_objects_api.get_namespaced_custom_object.call_args.kwargs
        )
        self.assertIsInstance(kwargs["_request_timeout"], int)
        self.assertLessEqual(kwargs["_request_timeout"], 10)

    def test_wait_for_snapshot_ready_permanent_error_raises(self):
        self.mock_k8s_helper.custom_objects_api.get_namespaced_custom_object.side_effect = (
            ApiException(status=403)
        )
        with self.assertRaises(ApiException):
            wait_for_snapshot_ready(self.mock_k8s_helper, "test-ns", "snap-uid", 10)

    def test_wait_for_snapshot_ready_expiry_returns_false(self):
        self.mock_k8s_helper.custom_objects_api.get_namespaced_custom_object.return_value = {
            "status": {"conditions": [{"type": "Ready", "status": "False"}]}
        }
        clock = {"now": 0.0}
        with patch(
            "k8s_agent_sandbox.gke_extensions.snapshots.utils.time.time",
            side_effect=lambda: clock["now"],
        ), patch(
            "k8s_agent_sandbox.gke_extensions.snapshots.utils.time.sleep",
            side_effect=lambda s: clock.__setitem__("now", clock["now"] + s),
        ):
            ok = wait_for_snapshot_ready(self.mock_k8s_helper, "test-ns", "snap-uid", 2)
        self.assertFalse(ok)

    def test_snapshots_create_api_exception(self):
        self.mock_k8s_helper.custom_objects_api.create_namespaced_custom_object.side_effect = ApiException(
            "Create failed"
        )

        result = self.engine.create("test-trigger")

        self.assertFalse(result.success)
        self.assertEqual(result.error_code, 1)
        self.assertIn("Failed to create PodSnapshotManualTrigger", result.error_reason)

    @patch("k8s_agent_sandbox.gke_extensions.snapshots.utils.watch.Watch")
    def test_snapshots_create_timeout(self, mock_watch_cls):
        mock_watch = MagicMock()
        mock_watch_cls.return_value = mock_watch
        mock_watch.stream.return_value = []

        result = self.engine.create("test-trigger", podsnapshot_timeout=1)

        self.assertEqual(result.error_code, 1)
        self.assertFalse(result.success)
        self.assertIn("timed out", result.error_reason)

    @patch("k8s_agent_sandbox.gke_extensions.snapshots.utils.watch.Watch")
    def test_snapshots_create_watch_failure(self, mock_watch_cls):
        mock_watch = MagicMock()
        mock_watch_cls.return_value = mock_watch
        failure_event = {
            "type": "MODIFIED",
            "object": {
                "status": {
                    "conditions": [
                        {
                            "type": "Triggered",
                            "status": "False",
                            "reason": "Failed",
                            "message": "Snapshot failed due to timeout",
                        }
                    ]
                }
            },
        }
        mock_watch.stream.return_value = [failure_event]
        self.mock_k8s_helper.custom_objects_api.create_namespaced_custom_object.return_value = {
            "metadata": {"resourceVersion": "100"}
        }

        result = self.engine.create("test-trigger-fail")

        self.assertFalse(result.success)
        self.assertEqual(result.error_code, 1)
        self.assertIn(
            "Snapshot failed. Condition: Snapshot failed due to timeout",
            result.error_reason,
        )

    @patch("k8s_agent_sandbox.gke_extensions.snapshots.utils.watch.Watch")
    def test_snapshots_create_watch_error(self, mock_watch_cls):
        mock_watch = MagicMock()
        mock_watch_cls.return_value = mock_watch
        error_event = {
            "type": "ERROR",
            "object": {"code": 500, "message": "Internal Server Error"},
        }
        mock_watch.stream.return_value = [error_event]
        self.mock_k8s_helper.custom_objects_api.create_namespaced_custom_object.return_value = {
            "metadata": {"resourceVersion": "100"}
        }

        result = self.engine.create("test-trigger-error")

        self.assertFalse(result.success)
        self.assertEqual(result.error_code, 1)
        self.assertIn("Snapshot watch error:", result.error_reason)

    @patch("k8s_agent_sandbox.gke_extensions.snapshots.utils.watch.Watch")
    def test_snapshots_create_watch_deleted(self, mock_watch_cls):
        mock_watch = MagicMock()
        mock_watch_cls.return_value = mock_watch
        deleted_event = {"type": "DELETED", "object": {}}
        mock_watch.stream.return_value = [deleted_event]
        self.mock_k8s_helper.custom_objects_api.create_namespaced_custom_object.return_value = {
            "metadata": {"resourceVersion": "100"}
        }

        result = self.engine.create("test-trigger-deleted")

        self.assertFalse(result.success)
        self.assertEqual(result.error_code, 1)
        self.assertIn("was deleted", result.error_reason)

    @patch("k8s_agent_sandbox.gke_extensions.snapshots.utils.watch.Watch")
    def test_snapshots_create_generic_exception(self, mock_watch_cls):
        mock_watch = MagicMock()
        mock_watch_cls.return_value = mock_watch
        mock_watch.stream.side_effect = Exception("Something went wrong")
        self.mock_k8s_helper.custom_objects_api.create_namespaced_custom_object.return_value = {
            "metadata": {"resourceVersion": "100"}
        }

        result = self.engine.create("test-trigger-generic")

        self.assertFalse(result.success)
        self.assertEqual(result.error_code, 1)
        self.assertIn("Server error: Something went wrong", result.error_reason)

    def test_snapshots_create_invalid_name(self):
        self.mock_k8s_helper.custom_objects_api.create_namespaced_custom_object.side_effect = ApiException(
            "Invalid value: 'Test_Trigger'"
        )

        result = self.engine.create("Test_Trigger")

        self.assertFalse(result.success)
        self.assertEqual(result.error_code, 1)
        self.assertIn("Failed to create PodSnapshotManualTrigger", result.error_reason)
        self.assertIn("Invalid value", result.error_reason)

    def test_delete_manual_triggers(self):
        self.engine.created_manual_triggers = ["trigger-1", "trigger-2"]

        self.engine.delete_manual_triggers()

        self.assertEqual(
            self.mock_k8s_helper.custom_objects_api.delete_namespaced_custom_object.call_count,
            2,
        )

        calls = [
            call(
                group=PODSNAPSHOT_API_GROUP,
                version=PODSNAPSHOT_API_VERSION,
                namespace=self.sandbox.namespace,
                plural=PODSNAPSHOTMANUALTRIGGER_PLURAL,
                name="trigger-1",
            ),
            call(
                group=PODSNAPSHOT_API_GROUP,
                version=PODSNAPSHOT_API_VERSION,
                namespace=self.sandbox.namespace,
                plural=PODSNAPSHOTMANUALTRIGGER_PLURAL,
                name="trigger-2",
            ),
        ]
        self.mock_k8s_helper.custom_objects_api.delete_namespaced_custom_object.assert_has_calls(
            calls, any_order=True
        )
        self.assertEqual(len(self.engine.created_manual_triggers), 0)

    def test_is_restored_from_snapshot_success(self):
        """Test successful identification of restore from snapshot."""
        mock_pod = MagicMock()
        mock_condition = MagicMock()
        mock_condition.type = "PodRestored"
        mock_condition.status = "True"
        mock_condition.message = "Restored from snapshot test-uid"
        mock_pod.status.conditions = [mock_condition]

        self.mock_k8s_helper.core_v1_api.read_namespaced_pod.return_value = mock_pod

        result = self.sandbox._is_restored_from_snapshot("test-uid")

        self.assertTrue(result.success, result.error_reason)
        self.assertEqual(result.error_code, SUCCESS_CODE)
        self.mock_k8s_helper.core_v1_api.read_namespaced_pod.assert_called_once_with(
            "test-pod", "test-ns", _request_timeout=None
        )

    def test_is_restored_from_snapshot_empty_uid(self):
        """Test is_restored_from_snapshot with empty UID."""
        result = self.sandbox._is_restored_from_snapshot("")
        self.assertFalse(result.success)
        self.assertEqual(result.error_code, ERROR_CODE)
        self.assertIn("Snapshot UID cannot be empty", result.error_reason)

    def test_is_restored_from_snapshot_pending_or_failed(self):
        """Test is_restored_from_snapshot when PodRestored condition is not True."""
        mock_pod = MagicMock()
        mock_condition = MagicMock()
        mock_condition.type = "PodRestored"
        mock_condition.status = "False"
        mock_condition.reason = "FailedToRestore"
        mock_condition.message = "Snapshot not found"
        mock_pod.status.conditions = [mock_condition]

        self.mock_k8s_helper.core_v1_api.read_namespaced_pod.return_value = mock_pod

        result = self.sandbox._is_restored_from_snapshot("test-uid")

        self.assertFalse(result.success)
        self.assertEqual(result.error_code, ERROR_CODE)
        self.assertIn("Restore attempted but pending or failed", result.error_reason)
        self.assertIn("status: 'False'", result.error_reason)
        self.assertIn("reason: 'FailedToRestore'", result.error_reason)
        self.assertIn("message: 'Snapshot not found'", result.error_reason)

    def test_is_restored_from_snapshot_no_pod_name(self):
        """Test is_restored_from_snapshot when pod name is missing."""
        self.sandbox.get_pod_name.return_value = None
        result = self.sandbox._is_restored_from_snapshot("test-uid")
        self.assertFalse(result.success)
        self.assertEqual(result.error_code, ERROR_CODE)
        self.assertIn("Pod name not found", result.error_reason)

    def test_is_restored_from_snapshot_no_status(self):
        """Test is_restored_from_snapshot when pod status is None."""
        mock_pod = MagicMock()
        mock_pod.status = None
        self.mock_k8s_helper.core_v1_api.read_namespaced_pod.return_value = mock_pod

        result = self.sandbox._is_restored_from_snapshot("test-uid")
        self.assertFalse(result.success)
        self.assertEqual(result.error_code, ERROR_CODE)
        self.assertIn("Pod status or conditions not found", result.error_reason)

    def test_is_restored_from_snapshot_no_conditions(self):
        """Test is_restored_from_snapshot when pod has no conditions."""
        mock_pod = MagicMock()
        mock_pod.status.conditions = None
        self.mock_k8s_helper.core_v1_api.read_namespaced_pod.return_value = mock_pod

        result = self.sandbox._is_restored_from_snapshot("test-uid")
        self.assertFalse(result.success)
        self.assertEqual(result.error_code, ERROR_CODE)
        self.assertIn("Pod status or conditions not found", result.error_reason)

    def test_is_restored_from_snapshot_wrong_uid(self):
        """Test is_restored_from_snapshot when restored from a different snapshot."""
        mock_pod = MagicMock()
        mock_condition = MagicMock()
        mock_condition.type = "PodRestored"
        mock_condition.status = "True"
        mock_condition.message = "Restored from snapshot other-uid"
        mock_pod.status.conditions = [mock_condition]

        self.mock_k8s_helper.core_v1_api.read_namespaced_pod.return_value = mock_pod

        result = self.sandbox._is_restored_from_snapshot("test-uid")
        self.assertFalse(result.success)
        self.assertEqual(result.error_code, ERROR_CODE)
        self.assertIn("not restored from the given snapshot", result.error_reason)

    def test_is_restored_from_snapshot_not_restored(self):
        """Test is_restored_from_snapshot when not restored from any snapshot."""
        mock_pod = MagicMock()
        mock_condition = MagicMock()
        mock_condition.type = "PodScheduled"
        mock_condition.status = "True"
        mock_pod.status.conditions = [mock_condition]

        self.mock_k8s_helper.core_v1_api.read_namespaced_pod.return_value = mock_pod

        result = self.sandbox._is_restored_from_snapshot("test-uid")
        self.assertFalse(result.success)
        self.assertEqual(result.error_code, ERROR_CODE)
        self.assertIn("started as a fresh instance", result.error_reason)

    def test_is_restored_from_snapshot_api_exception(self):
        """Test is_restored_from_snapshot handling ApiException."""
        self.mock_k8s_helper.core_v1_api.read_namespaced_pod.side_effect = ApiException(
            status=500, reason="Internal Server Error"
        )

        result = self.sandbox._is_restored_from_snapshot("test-uid")
        self.assertFalse(result.success)
        self.assertEqual(result.error_code, ERROR_CODE)
        self.assertIn("Failed to check pod restore status", result.error_reason)

    def test_is_restored_from_snapshot_generic_exception(self):
        """
        Test is_restored_from_snapshot handling generic exception.
        A generic exception here could represent unexpected errors such as:
        - Network issues leading to aborted connections or timeouts (urllib3.exceptions or socket errors)
        - Deserialization issues when parsing the API response (e.g. ValueError or TypeError)
        - Threading/Async context errors within the underlying kubernetes client library
        """
        self.mock_k8s_helper.core_v1_api.read_namespaced_pod.side_effect = ValueError(
            "Deserialization error"
        )

        result = self.sandbox._is_restored_from_snapshot("test-uid")
        self.assertFalse(result.success)
        self.assertEqual(result.error_code, ERROR_CODE)
        self.assertIn("Unexpected error", result.error_reason)

    def test_snapshots_list_success(self):
        """Test list snapshots returning properly formatted objects."""
        mock_response = {
            "items": [
                {
                    "metadata": {
                        "name": "snap-1",
                        "uid": "uid-1",
                        "creationTimestamp": "2023-01-02T00:00:00Z",
                        "labels": {SANDBOX_NAME_HASH_LABEL: "test-hash"},
                        "annotations": {PODSNAPSHOT_POD_NAME_ANNOTATION: "test-pod"},
                    },
                    "status": {"conditions": [{"type": "Ready", "status": "True"}]},
                },
                {
                    "metadata": {
                        "name": "snap-2",
                        "uid": "uid-2",
                        "creationTimestamp": "2023-01-01T00:00:00Z",
                        "labels": {SANDBOX_NAME_HASH_LABEL: "test-hash"},
                        "annotations": {PODSNAPSHOT_POD_NAME_ANNOTATION: "test-pod"},
                    },
                    "status": {"conditions": [{"type": "Ready", "status": "True"}]},
                },
                {
                    "metadata": {
                        "name": "snap-not-ready",
                        "uid": "uid-3",
                        "creationTimestamp": "2023-01-03T00:00:00Z",
                    },
                    "status": {"conditions": [{"type": "Ready", "status": "False"}]},
                },
            ]
        }
        self.mock_k8s_helper.custom_objects_api.list_namespaced_custom_object.return_value = mock_response

        result = self.engine.list()

        self.assertTrue(result.success)
        self.assertEqual(len(result.snapshots), 2)
        # Verify it sorted by creationTimestamp newest first
        self.assertEqual(result.snapshots[0].snapshot_uid, "snap-1")
        self.assertEqual(result.snapshots[0].source_pod, "test-pod")
        self.assertEqual(result.snapshots[1].snapshot_uid, "snap-2")
        self.assertEqual(result.snapshots[1].source_pod, "test-pod")
        self.mock_k8s_helper.custom_objects_api.list_namespaced_custom_object.assert_called_once_with(
            group=PODSNAPSHOT_API_GROUP,
            version=PODSNAPSHOT_API_VERSION,
            namespace="test-ns",
            plural=PODSNAPSHOT_PLURAL,
            label_selector=f"{SANDBOX_NAME_HASH_LABEL}=test-hash",
            _request_timeout=None,
        )

    def test_snapshots_list_filter_empty(self):
        """Test list snapshots with filter_by={} includes non-ready snapshots."""
        mock_response = {
            "items": [
                {
                    "metadata": {
                        "name": "ready-snap",
                        "uid": "uid1",
                        "creationTimestamp": "2023-01-01T00:00:00Z",
                    },
                    "status": {"conditions": [{"type": "Ready", "status": "True"}]},
                },
                {
                    "metadata": {
                        "name": "not-ready-snap",
                        "uid": "uid2",
                        "creationTimestamp": "2023-01-02T00:00:00Z",
                    },
                    "status": {"conditions": [{"type": "Ready", "status": "False"}]},
                },
            ]
        }
        self.mock_k8s_helper.custom_objects_api.list_namespaced_custom_object.return_value = mock_response

        result = self.engine.list(filter_by={"ready_only": False})
        self.assertTrue(result.success)
        self.assertEqual(len(result.snapshots), 2)
        # Sorted by creationTimestamp descending
        self.assertEqual(result.snapshots[0].snapshot_uid, "not-ready-snap")
        self.assertEqual(result.snapshots[1].snapshot_uid, "ready-snap")

    def test_snapshots_list_filter_by_timestamp(self):
        """Test list snapshots filtering by created_after and created_before."""
        mock_response = {
            "items": [
                {
                    "metadata": {
                        "name": "snap-old",
                        "creationTimestamp": "2023-01-01T12:00:00Z",
                    },
                    "status": {"conditions": [{"type": "Ready", "status": "True"}]},
                },
                {
                    "metadata": {
                        "name": "snap-mid",
                        "creationTimestamp": "2023-01-02T12:00:00Z",
                    },
                    "status": {"conditions": [{"type": "Ready", "status": "True"}]},
                },
                {
                    "metadata": {
                        "name": "snap-new",
                        "creationTimestamp": "2023-01-03T12:00:00Z",
                    },
                    "status": {"conditions": [{"type": "Ready", "status": "True"}]},
                },
            ]
        }
        self.mock_k8s_helper.custom_objects_api.list_namespaced_custom_object.return_value = mock_response

        # Filter created_after "2023-01-02T00:00:00Z"
        result = self.engine.list(filter_by={"created_after": "2023-01-02T00:00:00Z"})
        self.assertTrue(result.success)
        self.assertEqual(len(result.snapshots), 2)
        self.assertEqual(result.snapshots[0].snapshot_uid, "snap-new")
        self.assertEqual(result.snapshots[1].snapshot_uid, "snap-mid")

        # Filter created_before "2023-01-02T23:59:59Z"
        result = self.engine.list(filter_by={"created_before": "2023-01-02T23:59:59Z"})
        self.assertTrue(result.success)
        self.assertEqual(len(result.snapshots), 2)
        self.assertEqual(result.snapshots[0].snapshot_uid, "snap-mid")
        self.assertEqual(result.snapshots[1].snapshot_uid, "snap-old")

        # Filter between both
        result = self.engine.list(
            filter_by={
                "created_after": "2023-01-02T00:00:00Z",
                "created_before": "2023-01-02T23:59:59Z",
            }
        )
        self.assertTrue(result.success)
        self.assertEqual(len(result.snapshots), 1)
        self.assertEqual(result.snapshots[0].snapshot_uid, "snap-mid")

    def test_snapshots_list_filter_timezone_normalization(self):
        """Test that SnapshotFilter normalizes naive datetimes and naive ISO strings to timezone-aware UTC."""
        # Test naive ISO string
        filter_naive_str = SnapshotFilter(created_after="2023-01-02T00:00:00")
        self.assertIsNotNone(filter_naive_str.created_after.tzinfo)
        self.assertEqual(filter_naive_str.created_after.tzinfo, timezone.utc)

        # Test naive datetime object
        naive_dt = datetime(2023, 1, 2, 0, 0, 0)
        filter_naive_dt = SnapshotFilter(created_after=naive_dt)
        self.assertIsNotNone(filter_naive_dt.created_after.tzinfo)
        self.assertEqual(filter_naive_dt.created_after.tzinfo, timezone.utc)

        # Test aware ISO string with Z
        filter_aware_str_z = SnapshotFilter(created_after="2023-01-02T00:00:00Z")
        self.assertIsNotNone(filter_aware_str_z.created_after.tzinfo)
        self.assertEqual(filter_aware_str_z.created_after.tzinfo, timezone.utc)

        # Test aware datetime object (e.g. UTC)
        aware_dt = datetime(2023, 1, 2, 0, 0, 0, tzinfo=timezone.utc)
        filter_aware_dt = SnapshotFilter(created_after=aware_dt)
        self.assertIsNotNone(filter_aware_dt.created_after.tzinfo)
        self.assertEqual(filter_aware_dt.created_after.tzinfo, timezone.utc)

    def test_snapshots_list_filter_incorrect_arguments(self):
        """Test list snapshots with a incorrect arguments for filter_by."""
        mock_response = {
            "items": [
                {
                    "metadata": {
                        "name": "ready-snap",
                        "uid": "uid1",
                        "creationTimestamp": "2023-01-01T00:00:00Z",
                    },
                    "status": {"conditions": [{"type": "Ready", "status": "True"}]},
                },
                {
                    "metadata": {
                        "name": "not-ready-snap",
                        "uid": "uid2",
                        "creationTimestamp": "2023-01-02T00:00:00Z",
                    },
                    "status": {"conditions": [{"type": "Ready", "status": "False"}]},
                },
            ]
        }
        self.mock_k8s_helper.custom_objects_api.list_namespaced_custom_object.return_value = mock_response

        # Passing a random dict should fail because extra fields are forbidden.
        result = self.engine.list(filter_by={"random_key": "random_value"})
        self.assertFalse(result.success)
        self.assertEqual(len(result.snapshots), 0)
        self.assertIn("Invalid filter parameters", result.error_reason)

    def test_snapshots_list_none_timestamp(self):
        """Test list snapshots doesn't crash when creationTimestamp is None."""
        mock_response = {
            "items": [
                {
                    "metadata": {
                        "name": "snap-1",
                        "uid": "uid-1",
                        "creationTimestamp": None,  # Test Case: None
                        "labels": {SANDBOX_NAME_HASH_LABEL: "test-hash"},
                        "annotations": {PODSNAPSHOT_POD_NAME_ANNOTATION: "test-pod"},
                    },
                    "status": {"conditions": [{"type": "Ready", "status": "True"}]},
                },
                {
                    "metadata": {
                        "name": "snap-2",
                        "uid": "uid-2",
                        "creationTimestamp": "2023-01-01T00:00:00Z",
                        "labels": {SANDBOX_NAME_HASH_LABEL: "test-hash"},
                        "annotations": {PODSNAPSHOT_POD_NAME_ANNOTATION: "test-pod"},
                    },
                    "status": {"conditions": [{"type": "Ready", "status": "True"}]},
                },
            ]
        }
        self.mock_k8s_helper.custom_objects_api.list_namespaced_custom_object.return_value = mock_response

        result = self.engine.list()

        self.assertTrue(result.success)
        self.assertEqual(len(result.snapshots), 2)
        # Verify it sorted correctly even with None (None/empty string should come last in reverse sort)
        self.assertEqual(result.snapshots[0].snapshot_uid, "snap-2")
        self.assertEqual(result.snapshots[1].snapshot_uid, "snap-1")

    def test_snapshots_list_invalid_timestamp_warning(self):
        """Test list snapshots doesn't crash but logs a warning when creationTimestamp is invalid."""
        mock_response = {
            "items": [
                {
                    "metadata": {
                        "name": "snap-1",
                        "uid": "uid-1",
                        "creationTimestamp": "invalid-iso-string",
                        "labels": {SANDBOX_NAME_HASH_LABEL: "test-hash"},
                        "annotations": {PODSNAPSHOT_POD_NAME_ANNOTATION: "test-pod"},
                    },
                    "status": {"conditions": [{"type": "Ready", "status": "True"}]},
                },
            ]
        }
        self.mock_k8s_helper.custom_objects_api.list_namespaced_custom_object.return_value = mock_response

        with self.assertLogs(
            "k8s_agent_sandbox.gke_extensions.snapshots.snapshot_engine",
            level="WARNING",
        ) as log:
            result = self.engine.list()

        self.assertTrue(result.success)
        self.assertEqual(len(result.snapshots), 1)
        self.assertEqual(result.snapshots[0].snapshot_uid, "snap-1")
        self.assertTrue(
            any(
                "Invalid creationTimestamp format 'invalid-iso-string'" in line
                for line in log.output
            )
        )

    def test_snapshots_list_invalid_timestamp_skipped_by_filter(self):
        """Test that list snapshots with filters skips snapshots with invalid creationTimestamp and logs a warning."""
        mock_response = {
            "items": [
                {
                    "metadata": {
                        "name": "snap-1",
                        "uid": "uid-1",
                        "creationTimestamp": "invalid-iso-string",
                        "labels": {SANDBOX_NAME_HASH_LABEL: "test-hash"},
                        "annotations": {PODSNAPSHOT_POD_NAME_ANNOTATION: "test-pod"},
                    },
                    "status": {"conditions": [{"type": "Ready", "status": "True"}]},
                },
            ]
        }
        self.mock_k8s_helper.custom_objects_api.list_namespaced_custom_object.return_value = mock_response

        with self.assertLogs(
            "k8s_agent_sandbox.gke_extensions.snapshots.snapshot_engine",
            level="WARNING",
        ) as log:
            result = self.engine.list(
                filter_by={"created_after": "2023-01-01T00:00:00Z"}
            )

        self.assertTrue(result.success)
        self.assertEqual(len(result.snapshots), 0)
        self.assertTrue(
            any(
                "Invalid creationTimestamp format 'invalid-iso-string'" in line
                for line in log.output
            )
        )

    def test_snapshots_list_no_results(self):
        """Test list snapshots returns successfully with empty list if none found."""
        self.mock_k8s_helper.custom_objects_api.list_namespaced_custom_object.return_value = {
            "items": []
        }
        result = self.engine.list()
        self.assertTrue(result.success)
        self.assertEqual(len(result.snapshots), 0)
        self.mock_k8s_helper.custom_objects_api.list_namespaced_custom_object.assert_called_once_with(
            group=PODSNAPSHOT_API_GROUP,
            version=PODSNAPSHOT_API_VERSION,
            namespace="test-ns",
            plural=PODSNAPSHOT_PLURAL,
            label_selector=f"{SANDBOX_NAME_HASH_LABEL}=test-hash",
            _request_timeout=None,
        )

    def test_snapshots_list_with_combined_selector_while_suspended(self):
        self.mock_k8s_helper.get_sandbox.return_value = {
            "metadata": {"name": "test-id"},
            "spec": {"operatingMode": "Suspended"},
            "status": {"selector": "agents.x-k8s.io/sandbox-name-hash=44efc045,agents.x-k8s.io/sandbox-uid=sandbox-uid"},
        }
        self.engine.get_sandbox_name_hash_func = self.sandbox.get_sandbox_name_hash
        self.mock_k8s_helper.custom_objects_api.list_namespaced_custom_object.return_value = {
            "items": []
        }

        result = self.engine.list()

        self.assertTrue(result.success)
        self.mock_k8s_helper.custom_objects_api.list_namespaced_custom_object.assert_called_once_with(
            group=PODSNAPSHOT_API_GROUP,
            version=PODSNAPSHOT_API_VERSION,
            namespace="test-ns",
            plural=PODSNAPSHOT_PLURAL,
            label_selector=f"{SANDBOX_NAME_HASH_LABEL}=44efc045",
            _request_timeout=None,
        )
        self.mock_k8s_helper.core_v1_api.read_namespaced_pod.assert_not_called()

    def test_snapshots_list_no_pod_name(self):
        """Test list snapshots fails when pod name is missing."""
        self.sandbox.get_pod_name.return_value = None
        result = self.engine.list()
        self.assertFalse(result.success)
        self.assertEqual(result.error_code, ERROR_CODE)
        self.assertIn("Pod name not found", result.error_reason)

    def test_snapshots_list_no_sandbox_name_hash(self):
        """Test list snapshots fails when sandbox name hash is missing."""
        self.engine.get_sandbox_name_hash_func.return_value = None
        result = self.engine.list()
        self.assertFalse(result.success)
        self.assertEqual(result.error_code, ERROR_CODE)
        self.assertIn("Sandbox name hash not found", result.error_reason)

    def test_snapshots_list_api_exception(self):
        self.mock_k8s_helper.custom_objects_api.list_namespaced_custom_object.side_effect = ApiException(
            500, "Internal Server Error"
        )
        result = self.engine.list()
        self.assertFalse(result.success)
        self.assertIn("Failed to list PodSnapshots", result.error_reason)

    def test_snapshots_list_generic_exception(self):
        self.mock_k8s_helper.custom_objects_api.list_namespaced_custom_object.side_effect = ValueError(
            "Unexpected"
        )
        result = self.engine.list()
        self.assertFalse(result.success)
        self.assertIn("Unexpected error", result.error_reason)

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.snapshot_engine.wait_for_snapshot_deletion"
    )
    def test_snapshots_delete_uid_provided(self, mock_wait):
        """Test delete snapshots when a specific snapshot UID is provided."""
        self.mock_k8s_helper.custom_objects_api.delete_namespaced_custom_object.return_value = {}

        result = self.engine.delete(snapshot_uid="target-snap")
        self.assertTrue(result.success)
        self.assertEqual(result.deleted_snapshots, ["target-snap"])
        self.mock_k8s_helper.custom_objects_api.delete_namespaced_custom_object.assert_called_once_with(
            group=PODSNAPSHOT_API_GROUP,
            version=PODSNAPSHOT_API_VERSION,
            namespace="test-ns",
            plural=PODSNAPSHOT_PLURAL,
            name="target-snap",
        )
        mock_wait.assert_called_once_with(
            k8s_helper=self.mock_k8s_helper,
            namespace="test-ns",
            snapshot_uid="target-snap",
            resource_version=None,
            timeout=180,
        )

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.snapshot_engine.wait_for_snapshot_deletion"
    )
    def test_snapshots_delete_with_list(self, mock_wait):
        """Test delete snapshots fetching list of snapshots when uid is not provided."""

        with patch.object(self.engine, "list") as mock_list:
            mock_list.return_value = ListSnapshotResult(
                success=True,
                snapshots=[
                    SnapshotDetail(
                        snapshot_uid="snap-a",
                        source_pod="test-pod",
                        creation_timestamp="2023-01-01T00:00:00Z",
                        status="Ready",
                    )
                ],
                error_reason="",
                error_code=SUCCESS_CODE,
            )
            self.mock_k8s_helper.custom_objects_api.delete_namespaced_custom_object.return_value = {}

            result = self.engine.delete_all()

            self.assertTrue(result.success)
            self.assertEqual(result.deleted_snapshots, ["snap-a"])
            mock_list.assert_called_once_with(
                filter_by={
                    "ready_only": False,
                    "created_after": None,
                    "created_before": None,
                }
            )
            self.mock_k8s_helper.custom_objects_api.delete_namespaced_custom_object.assert_called_once_with(
                group=PODSNAPSHOT_API_GROUP,
                version=PODSNAPSHOT_API_VERSION,
                namespace="test-ns",
                plural=PODSNAPSHOT_PLURAL,
                name="snap-a",
            )
            mock_wait.assert_called_once_with(
                k8s_helper=self.mock_k8s_helper,
                namespace="test-ns",
                snapshot_uid="snap-a",
                resource_version=None,
                timeout=180,
            )

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.snapshot_engine.wait_for_snapshot_deletion"
    )
    def test_snapshots_delete_api_exception(self, mock_wait):
        """Test delete snapshots gracefully handling failure on one of the items."""
        self.mock_k8s_helper.custom_objects_api.delete_namespaced_custom_object.side_effect = ApiException(
            500, "Internal error"
        )
        result = self.engine.delete(snapshot_uid="target-snap")
        self.assertFalse(result.success)
        self.assertEqual(result.deleted_snapshots, [])
        self.assertIn("Failed to delete PodSnapshot", result.error_reason)

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.snapshot_engine.wait_for_snapshot_deletion"
    )
    def test_snapshots_delete_partial_failure(self, mock_wait):
        """Test delete snapshots continuing loop and aggregating errors on partial failure."""

        # Mock list to return 3 snapshots
        with patch.object(self.engine, "list") as mock_list:
            mock_list.return_value = ListSnapshotResult(
                success=True,
                snapshots=[
                    SnapshotDetail(
                        snapshot_uid="snap-1",
                        source_pod="pod",
                        creation_timestamp="ts",
                        status="Ready",
                    ),
                    SnapshotDetail(
                        snapshot_uid="snap-2",
                        source_pod="pod",
                        creation_timestamp="ts",
                        status="Ready",
                    ),
                    SnapshotDetail(
                        snapshot_uid="snap-3",
                        source_pod="pod",
                        creation_timestamp="ts",
                        status="Ready",
                    ),
                ],
                error_reason="",
                error_code=0,
            )

            # Mock delete calls:
            # snap-1: Success
            # snap-2: ApiException (500)
            # snap-3: Success
            def mock_delete(group, version, namespace, plural, name):
                if name == "snap-2":
                    raise ApiException(500, "Internal error")
                return {}

            self.mock_k8s_helper.custom_objects_api.delete_namespaced_custom_object.side_effect = mock_delete

            result = self.engine.delete_all()

            self.assertFalse(result.success)
            self.assertEqual(result.deleted_snapshots, ["snap-1", "snap-3"])
            self.assertIn("Failed to delete PodSnapshot 'snap-2'", result.error_reason)
            self.assertEqual(
                self.mock_k8s_helper.custom_objects_api.delete_namespaced_custom_object.call_count,
                3,
            )
            # Verify wait was called for successful deletions
            self.assertEqual(mock_wait.call_count, 2)
            mock_wait.assert_has_calls(
                [
                    call(
                        k8s_helper=self.mock_k8s_helper,
                        namespace="test-ns",
                        snapshot_uid="snap-1",
                        resource_version=None,
                        timeout=180,
                    ),
                    call(
                        k8s_helper=self.mock_k8s_helper,
                        namespace="test-ns",
                        snapshot_uid="snap-3",
                        resource_version=None,
                        timeout=180,
                    ),
                ],
                any_order=True,
            )

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.snapshot_engine.wait_for_snapshot_deletion"
    )
    def test_snapshots_delete_generic_exception(self, mock_wait):
        """Test delete snapshots handling generic Exception during deletion."""
        self.mock_k8s_helper.custom_objects_api.delete_namespaced_custom_object.side_effect = Exception(
            "Generic error"
        )

        result = self.engine.delete(snapshot_uid="target-snap")
        self.assertFalse(result.success)
        self.assertIn("Unexpected error deleting PodSnapshot", result.error_reason)

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.snapshot_engine.wait_for_snapshot_deletion"
    )
    def test_snapshots_delete_api_exception_404(self, mock_wait):
        """Test delete snapshots interpreting 404 as successful (already deleted)."""
        self.mock_k8s_helper.custom_objects_api.delete_namespaced_custom_object.side_effect = ApiException(
            404, "Not Found"
        )
        result = self.engine.delete(snapshot_uid="target-snap")
        self.assertTrue(result.success)
        self.assertEqual(result.deleted_snapshots, [])
        mock_wait.assert_not_called()

    def test_snapshots_delete_list_fail(self):
        """Test delete snapshots returning early false if list query fails."""
        with patch.object(self.engine, "list") as mock_list:
            mock_list.return_value = ListSnapshotResult(
                success=False,
                snapshots=[],
                error_reason="Could not connect",
                error_code=ERROR_CODE,
            )
            result = self.engine.delete_all()
            self.assertFalse(result.success)
            self.assertIn(
                "Failed to list snapshots before deletion", result.error_reason
            )
            self.assertEqual(result.deleted_snapshots, [])

    def test_snapshots_delete_all(self):
        """Test delete_all calls _execute_deletion with scope='global'."""
        with patch.object(self.engine, "_execute_deletion") as mock_execute:
            mock_execute.return_value = DeleteSnapshotResult(
                success=True,
                deleted_snapshots=["snap-x"],
                error_reason="",
                error_code=0,
            )
            self.engine.delete_all()
            mock_execute.assert_called_once_with(scope="global", timeout=180)

    def test_snapshots_delete_all_by_created_after(self):
        """Test delete_all with created_after strategy."""
        with patch.object(self.engine, "_execute_deletion") as mock_execute:
            mock_execute.return_value = DeleteSnapshotResult(
                success=True,
                deleted_snapshots=["snap-x"],
                error_reason="",
                error_code=0,
            )
            self.engine.delete_all(
                delete_by="created_after", timestamp="2023-01-01T00:00:00Z"
            )
            mock_execute.assert_called_once_with(
                scope="global",
                created_after="2023-01-01T00:00:00Z",
                timeout=180,
            )

    def test_snapshots_delete_all_by_created_before(self):
        """Test delete_all with created_before strategy."""
        with patch.object(self.engine, "_execute_deletion") as mock_execute:
            mock_execute.return_value = DeleteSnapshotResult(
                success=True,
                deleted_snapshots=["snap-x"],
                error_reason="",
                error_code=0,
            )
            self.engine.delete_all(
                delete_by="created_before", timestamp="2023-01-02T00:00:00Z"
            )
            mock_execute.assert_called_once_with(
                scope="global",
                created_before="2023-01-02T00:00:00Z",
                timeout=180,
            )

    def test_snapshots_delete_all_by_all_strategy(self):
        """Test delete_all(delete_by='all') executes normally."""
        with patch.object(self.engine, "_execute_deletion") as mock_execute:
            mock_execute.return_value = DeleteSnapshotResult(
                success=True,
                deleted_snapshots=["snap-x"],
                error_reason="",
                error_code=0,
            )
            self.engine.delete_all(delete_by="all")
            mock_execute.assert_called_once_with(
                scope="global",
                timeout=180,
            )

    def test_snapshots_delete_all_invalid_strategy(self):
        """Test delete_all raises ValueError for strategies other than expected literals."""
        with self.assertRaises(ValueError) as context:
            self.engine.delete_all(delete_by="invalid")
        self.assertIn(
            "Unsupported deletion strategy: invalid",
            str(context.exception),
        )

    def test_snapshots_delete_empty_fails(self):
        """Test delete raises TypeError if snapshot_uid is missing."""
        with self.assertRaises(TypeError):
            self.engine.delete()

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.snapshot_engine.wait_for_snapshot_deletion"
    )
    def test_snapshots_delete_timeout(self, mock_wait):
        """Test delete snapshots handling timeout in wait."""
        mock_wait.return_value = False

        self.mock_k8s_helper.custom_objects_api.delete_namespaced_custom_object.return_value = {}

        result = self.engine.delete(snapshot_uid="target-snap")

        self.assertFalse(result.success)
        self.assertEqual(result.deleted_snapshots, [])
        self.assertIn("Timed out waiting for confirmation", result.error_reason)

    def test_snapshots_delete_all_no_snapshots_found(self):
        """Test delete_all returns success when no snapshots are found."""
        with patch.object(self.engine, "list") as mock_list:
            mock_list.return_value = ListSnapshotResult(
                success=True,
                snapshots=[],
                error_reason="",
                error_code=0,
            )

            result = self.engine.delete_all()

            self.assertTrue(result.success)
            self.assertEqual(result.deleted_snapshots, [])

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support.wait_for_pod_termination"
    )
    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=False)
    def test_suspend_success(self, mock_is_suspended, mock_wait):
        """Test suspend successfully takes a snapshot and scales down."""
        mock_wait.return_value = True
        self.sandbox._pod_name = "test-pod"
        with patch.object(self.engine, "create") as mock_create:
            mock_create.return_value = SnapshotResponse(
                success=True,
                trigger_name="test-trigger",
                snapshot_uid="uid-123",
                snapshot_timestamp="2023-01-01T00:00:00Z",
                error_reason="",
                error_code=0,
            )

            before_count = prometheus_client.REGISTRY.get_sample_value('sandbox_client_suspend_latency_ms_count', labels={'status': 'success'}) or 0.0
            result = self.sandbox.suspend(snapshot_before_suspend=True)

            after_count = prometheus_client.REGISTRY.get_sample_value('sandbox_client_suspend_latency_ms_count', labels={'status': 'success'}) or 0.0
            self.assertEqual(after_count, before_count + 1.0)
            self.assertTrue(result.success)
            self.mock_k8s_helper.custom_objects_api.patch_namespaced_custom_object.assert_called_once_with(
                group=SANDBOX_API_GROUP,
                version=SANDBOX_API_VERSION,
                namespace=self.sandbox.namespace,
                plural=SANDBOX_PLURAL_NAME,
                name=self.sandbox.sandbox_id,
                body={"spec": {"operatingMode": "Suspended"}},
                _request_timeout=180,
            )
            self.sandbox.connector.close.assert_called_once()
            self.assertIsNone(self.sandbox._pod_name)

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support.wait_for_pod_termination"
    )
    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=False)
    def test_suspend_without_snapshot(self, mock_is_suspended, mock_wait):
        """Test suspend successfully scales down without taking a snapshot."""
        mock_wait.return_value = True
        self.sandbox._pod_name = "test-pod"
        result = self.sandbox.suspend(snapshot_before_suspend=False)

        self.assertTrue(result.success)
        self.assertIsNone(result.snapshot_response)
        self.mock_k8s_helper.custom_objects_api.patch_namespaced_custom_object.assert_called_once()
        self.sandbox.connector.close.assert_called_once()
        self.assertIsNone(self.sandbox._pod_name)

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support.wait_for_pod_termination"
    )
    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=False)
    def test_suspend_no_pod_to_wait_returns_success(self, mock_is_suspended, mock_wait):
        """Test suspend succeeds without waiting when no current pod is known."""
        self.sandbox.get_pod_name.return_value = None

        result = self.sandbox.suspend(snapshot_before_suspend=False)

        self.assertTrue(result.success)
        self.assertEqual(result.error_code, SUCCESS_CODE)
        self.assertIsNone(result.snapshot_response)
        mock_wait.assert_not_called()
        self.mock_k8s_helper.core_v1_api.read_namespaced_pod.assert_not_called()
        self.mock_k8s_helper.custom_objects_api.patch_namespaced_custom_object.assert_called_once()
        self.sandbox.connector.close.assert_called_once()
        self.assertIsNone(self.sandbox._pod_name)

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support.wait_for_pod_termination"
    )
    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=False)
    def test_suspend_connector_close_exception(self, mock_is_suspended, mock_wait):
        """Test suspend does not crash if connector close raises an exception."""
        mock_wait.return_value = True
        self.sandbox._pod_name = "test-pod"
        self.sandbox.connector.close.side_effect = Exception("Mock Close Exception")

        result = self.sandbox.suspend(snapshot_before_suspend=False)

        self.assertTrue(result.success)
        self.assertIsNone(result.snapshot_response)
        self.sandbox.connector.close.assert_called_once()
        self.assertIsNone(self.sandbox._pod_name)

    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=False)
    def test_suspend_pod_not_there(self, mock_is_suspended):
        """Scenario 1: What happens if pod is not there when suspending."""
        # If the pod is not there, the snapshot creation fails.
        # We simulate the snapshot failure and assert that the scale down does not occur.
        with patch.object(self.engine, "create") as mock_create:
            mock_create.return_value = SnapshotResponse(
                success=False,
                trigger_name="test-trigger",
                snapshot_uid=None,
                snapshot_timestamp=None,
                error_reason="Pod not found",
                error_code=1,
            )

            result = self.sandbox.suspend(snapshot_before_suspend=True)

            self.assertFalse(result.success)
            self.assertIn("Pod not found", result.error_reason)
            # Ensure we don't scale down the replica state if the snapshot fails
            self.mock_k8s_helper.custom_objects_api.patch_namespaced_custom_object.assert_not_called()

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support.wait_for_pod_ready"
    )
    @patch.object(SandboxWithSnapshotSupport, "is_suspended")
    def test_resume_pod_already_exists(self, mock_is_suspended, mock_wait):
        """Scenario 2: What happens if pod is there before resume call."""
        mock_wait.return_value = True
        mock_is_suspended.return_value = True
        with patch.object(self.engine, "list") as mock_list:
            mock_list.return_value = ListSnapshotResult(
                success=True, snapshots=[], error_reason="", error_code=0
            )
            self.mock_k8s_helper.custom_objects_api.patch_namespaced_custom_object.return_value = {
                "status": "patched"
            }

            before_count = prometheus_client.REGISTRY.get_sample_value('sandbox_client_resume_latency_ms_count', labels={'status': 'success'}) or 0.0
            result = self.sandbox.resume()

            after_count = prometheus_client.REGISTRY.get_sample_value('sandbox_client_resume_latency_ms_count', labels={'status': 'success'}) or 0.0
            self.assertEqual(after_count, before_count + 1.0)
            self.assertTrue(result.success)
            self.assertFalse(result.restored_from_snapshot)
            self.mock_k8s_helper.custom_objects_api.patch_namespaced_custom_object.assert_called_once_with(
                group=SANDBOX_API_GROUP,
                version=SANDBOX_API_VERSION,
                namespace=self.sandbox.namespace,
                plural=SANDBOX_PLURAL_NAME,
                name=self.sandbox.sandbox_id,
                body={"spec": {"operatingMode": "Running"}},
                _request_timeout=180,
            )

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support.wait_for_pod_ready"
    )
    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=True)
    def test_resume_connector_close_exception(self, mock_is_suspended, mock_wait):
        """Test resume does not crash if connector close raises an exception during restore."""
        mock_wait.return_value = True
        self.sandbox.connector.close.side_effect = Exception("Mock Close Exception")
        with patch.object(self.engine, "list") as mock_list:
            mock_list.return_value = ListSnapshotResult(
                success=True, snapshots=[], error_reason="", error_code=0
            )
            self.mock_k8s_helper.custom_objects_api.patch_namespaced_custom_object.return_value = {
                "status": "patched"
            }

            result = self.sandbox.resume()

            self.assertTrue(result.success)
            self.assertFalse(result.restored_from_snapshot)
            self.sandbox.connector.close.assert_called_once()

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support.wait_for_pod_termination"
    )
    @patch.object(SandboxWithSnapshotSupport, "is_suspended")
    def test_suspend_multiple_calls(self, mock_is_suspended, mock_wait):
        """Scenario 3: What happens when multiple calls are made to suspend before resuming."""
        mock_wait.return_value = True
        mock_is_suspended.side_effect = [False, True]
        with patch.object(self.engine, "create") as mock_create:
            mock_create.return_value = SnapshotResponse(
                success=True,
                trigger_name="test-trigger",
                snapshot_uid="uid-123",
                snapshot_timestamp="2023-01-01T00:00:00Z",
                error_reason="",
                error_code=0,
            )

            self.sandbox.suspend(snapshot_before_suspend=True)
            self.sandbox.suspend(snapshot_before_suspend=True)

            # Suspend APIs are called only
            # Second suspend returns success early
            self.assertEqual(mock_create.call_count, 1)
            self.assertEqual(
                self.mock_k8s_helper.custom_objects_api.patch_namespaced_custom_object.call_count,
                1,
            )
            self.sandbox.connector.close.assert_called_once()

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support.wait_for_pod_ready"
    )
    @patch.object(SandboxWithSnapshotSupport, "is_suspended")
    def test_resume_not_restored_from_snapshot(self, mock_is_suspended, mock_wait):
        """Scenario 4: What happens if the pod is not restored from snapshot on resume."""
        mock_wait.return_value = True
        mock_is_suspended.return_value = True
        with patch.object(self.engine, "list") as mock_list:
            mock_list.return_value = ListSnapshotResult(
                success=True,
                snapshots=[
                    SnapshotDetail(
                        snapshot_uid="uid-123",
                        source_pod="p",
                        creation_timestamp="ts",
                        status="Ready",
                    )
                ],
                error_reason="",
                error_code=0,
            )
            self.mock_k8s_helper.custom_objects_api.patch_namespaced_custom_object.return_value = {
                "status": "patched"
            }

            mock_pod = MagicMock()
            mock_condition_ready = MagicMock()
            mock_condition_ready.type = "Ready"
            mock_condition_ready.status = "True"
            mock_pod.status.conditions = [mock_condition_ready]
            mock_pod.metadata.deletion_timestamp = None
            self.mock_k8s_helper.core_v1_api.read_namespaced_pod.return_value = mock_pod

            result = self.sandbox.resume(wait_timeout=2)

            self.assertFalse(result.success)
            self.assertFalse(result.restored_from_snapshot)
            self.assertIn("started as a fresh instance", result.error_reason)

    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=False)
    def test_suspend_api_exception(self, mock_is_suspended):
        """Test suspend raises exception when custom object patch API call fails."""
        self.sandbox._pod_name = "test-pod"
        with patch.object(self.engine, "create") as mock_create:
            mock_create.return_value = SnapshotResponse(
                success=True,
                trigger_name="test-trigger",
                snapshot_uid="uid-123",
                snapshot_timestamp="2023-01-01T00:00:00Z",
                error_reason="",
                error_code=0,
            )
            self.mock_k8s_helper.custom_objects_api.patch_namespaced_custom_object.side_effect = ApiException(
                "Failed"
            )

            result = self.sandbox.suspend()
            self.assertFalse(result.success)
            self.assertIn("Failed", result.error_reason)
            self.sandbox.connector.close.assert_not_called()
            self.assertEqual(self.sandbox._pod_name, "test-pod")

    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=True)
    def test_resume_api_exception(self, mock_is_suspended):
        """Test resume raises exception when custom object patch API call fails."""
        with patch.object(
            self.sandbox, "_get_latest_snapshot_uid", return_value="uid-123"
        ):
            self.mock_k8s_helper.custom_objects_api.patch_namespaced_custom_object.side_effect = ApiException(
                "Failed"
            )

            result = self.sandbox.resume()
            self.assertFalse(result.success)
            self.assertIn("Failed", result.error_reason)

    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=True)
    def test_resume_get_snapshot_uid_failure(self, mock_is_suspended):
        """Test resume handles failure when retrieving latest snapshot UID."""
        with patch.object(
            self.sandbox,
            "_get_latest_snapshot_uid",
            side_effect=RuntimeError("List error"),
        ):
            result = self.sandbox.resume()
            self.assertFalse(result.success)
            self.assertIn(
                "Failed to get latest snapshot UID: List error", result.error_reason
            )
            self.mock_k8s_helper.custom_objects_api.patch_namespaced_custom_object.assert_not_called()

    def test_get_latest_snapshot_uid_list_failure(self):
        """Test _get_latest_snapshot_uid raises RuntimeError when list fails."""
        with patch.object(self.engine, "list") as mock_list:
            mock_list.return_value = ListSnapshotResult(
                success=False, snapshots=[], error_reason="List failed", error_code=1
            )
            with self.assertRaises(RuntimeError) as context:
                self.sandbox._get_latest_snapshot_uid()
            self.assertIn(
                "Snapshot list request failed: List failed", str(context.exception)
            )

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support.wait_for_pod_ready"
    )
    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=True)
    def test_resume_timeout(self, mock_is_suspended, mock_wait):
        """Test resume times out when wait_for_pod_ready expires."""
        mock_wait.return_value = False
        with patch.object(self.engine, "list") as mock_list:
            mock_list.return_value = ListSnapshotResult(
                success=True,
                snapshots=[
                    SnapshotDetail(
                        snapshot_uid="uid-123",
                        source_pod="p",
                        creation_timestamp="ts",
                        status="Ready",
                    )
                ],
                error_reason="",
                error_code=0,
            )
            self.mock_k8s_helper.custom_objects_api.patch_namespaced_custom_object.return_value = {
                "status": "patched"
            }

            result = self.sandbox.resume(wait_timeout=1)

            self.assertFalse(result.success)
            self.assertFalse(result.restored_from_snapshot)
            self.assertEqual(result.snapshot_uid, "uid-123")
            self.assertIn("Timed out", result.error_reason)

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support.wait_for_pod_termination"
    )
    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=False)
    def test_suspend_timeout(self, mock_is_suspended, mock_wait):
        """Test suspend times out when wait_for_pod_termination expires."""
        mock_wait.return_value = False
        self.sandbox._pod_name = "test-pod"
        with patch.object(self.engine, "create") as mock_create:
            mock_create.return_value = SnapshotResponse(
                success=True,
                trigger_name="test-trigger",
                snapshot_uid="uid-123",
                snapshot_timestamp="2023-01-01T00:00:00Z",
                error_reason="",
                error_code=0,
            )

            result = self.sandbox.suspend(wait_timeout=1)

            self.assertFalse(result.success)
            self.assertIn("Timed out", result.error_reason)
            self.sandbox.connector.close.assert_called_once()
            self.assertIsNone(self.sandbox._pod_name)

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support.wait_for_pod_termination",
        return_value=True,
    )
    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=False)
    def test_suspend_with_combined_selector(self, mock_is_suspended, mock_wait):
        self.mock_k8s_helper.get_sandbox.return_value = {
            "metadata": {"name": "test-id"},
            "status": {"selector": "agents.x-k8s.io/sandbox-name-hash=44efc045,agents.x-k8s.io/sandbox-uid=sandbox-uid"},
        }
        with patch.object(self.engine, "create") as mock_create:
            mock_create.return_value = SnapshotResponse(
                success=True, trigger_name="suspend-test-id", snapshot_uid="snapshot-uid",
                snapshot_timestamp="2023-01-01T00:00:00Z", error_reason="", error_code=0,
            )
            for snapshot_before_suspend in (False, True):
                with self.subTest(snapshot_before_suspend=snapshot_before_suspend):
                    self.sandbox._sandbox_name_hash = None
                    result = self.sandbox.suspend(snapshot_before_suspend=snapshot_before_suspend)
                    self.assertTrue(result.success, result.error_reason)
                    self.assertEqual(self.sandbox._sandbox_name_hash, "44efc045")
                    self.mock_k8s_helper.custom_objects_api.patch_namespaced_custom_object.assert_called_with(
                        group=SANDBOX_API_GROUP,
                        version=SANDBOX_API_VERSION,
                        namespace="test-ns",
                        plural=SANDBOX_PLURAL_NAME,
                        name="test-id",
                        body={"spec": {"operatingMode": "Suspended"}},
                        _request_timeout=180,
                    )
            mock_create.assert_called_once_with("suspend-test-id")

    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=False)
    def test_suspend_missing_name_hash(self, mock_is_suspended):
        """Test suspend fails gracefully when sandbox name hash is missing/not found."""
        self.sandbox._sandbox_name_hash = None
        self.mock_k8s_helper.get_sandbox.return_value = {}  # No selector info in status

        result = self.sandbox.suspend(snapshot_before_suspend=False)

        self.assertFalse(result.success)
        self.assertIn("Failed to resolve sandbox name hash", result.error_reason)
        self.mock_k8s_helper.custom_objects_api.patch_namespaced_custom_object.assert_not_called()

    def test_is_suspended_true(self):
        self.mock_k8s_helper.custom_objects_api.get_namespaced_custom_object.return_value = {
            "spec": {"operatingMode": "Suspended"},
            "status": {},
        }
        self.assertTrue(self.sandbox.is_suspended())

    def test_is_suspended_false(self):
        self.mock_k8s_helper.custom_objects_api.get_namespaced_custom_object.return_value = {
            "spec": {"operatingMode": "Running"},
            "status": {"podIPs": ["10.0.0.1"]},
        }
        self.assertFalse(self.sandbox.is_suspended())

    def test_get_sandbox_name_hash_success(self):
        """Test get_sandbox_name_hash reads from status.selector and caches it."""
        # Reset mock from calls made during eager fetch in Sandbox __init__
        self.mock_k8s_helper.get_sandbox.reset_mock()
        self.sandbox._sandbox_name_hash = None

        self.mock_k8s_helper.get_sandbox.return_value = {
            "status": {"selector": f"{SANDBOX_NAME_HASH_LABEL}=test-hash-value"}
        }

        # First call should fetch from K8s
        res1 = self.sandbox.get_sandbox_name_hash()
        self.assertEqual(res1, "test-hash-value")
        self.mock_k8s_helper.get_sandbox.assert_called_once_with(
            "test-id", "test-ns", _request_timeout=None
        )

        # Second call should use cache
        self.mock_k8s_helper.get_sandbox.reset_mock()
        res2 = self.sandbox.get_sandbox_name_hash()
        self.assertEqual(res2, "test-hash-value")
        self.mock_k8s_helper.get_sandbox.assert_not_called()

    def test_get_sandbox_name_hash_not_found(self):
        """Test get_sandbox_name_hash returns None when not found."""
        self.sandbox._sandbox_name_hash = None
        self.mock_k8s_helper.get_sandbox.return_value = {}

        res = self.sandbox.get_sandbox_name_hash()
        self.assertIsNone(res)

    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=False)
    def test_restore_fails_when_running(self, mock_is_suspended):
        self.mock_k8s_helper.custom_objects_api.list_namespaced_custom_object.return_value = {
            "items": [
                {
                    "metadata": {
                        "name": "snap-uid-123",
                        "uid": "uid-123",
                        "creationTimestamp": "2023-01-01T00:00:00Z",
                    },
                    "status": {"conditions": [{"type": "Ready", "status": "True"}]},
                }
            ]
        }

        result = self.sandbox.restore(snapshot_uid="snap-uid-123")

        self.assertFalse(result.success)
        self.assertIn(
            "Sandbox is currently running and cannot be restored.", result.error_reason
        )

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support.wait_for_sandbox_propagation",
        return_value=True,
    )
    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=True)
    @patch.object(SandboxWithSnapshotSupport, "_restore_internal")
    def test_restore_success_suspended(
        self, mock_restore_internal, mock_is_suspended, mock_propagate
    ):
        self.sandbox.connector.close = MagicMock()

        mock_restore_internal.return_value = RestorationResponse(
            success=True,
            restored_from_snapshot=True,
            snapshot_uid="snap-uid-123",
            error_reason="",
            error_code=0,
        )
        self.mock_k8s_helper.custom_objects_api.list_namespaced_custom_object.return_value = {
            "items": [
                {
                    "metadata": {
                        "name": "snap-uid-123",
                        "uid": "uid-123",
                        "creationTimestamp": "2023-01-01T00:00:00Z",
                    },
                    "status": {"conditions": [{"type": "Ready", "status": "True"}]},
                }
            ]
        }

        before_count = prometheus_client.REGISTRY.get_sample_value('sandbox_client_restore_latency_ms_count', labels={'status': 'success'}) or 0.0
        result = self.sandbox.restore(snapshot_uid="snap-uid-123")
        
        after_count = prometheus_client.REGISTRY.get_sample_value('sandbox_client_restore_latency_ms_count', labels={'status': 'success'}) or 0.0
        self.assertEqual(after_count, before_count + 1.0)
        self.assertTrue(result.success)
        self.assertEqual(result.snapshot_uid, "snap-uid-123")
        self.mock_k8s_helper.patch_sandbox_claim.assert_called_once_with(
            "test-claim",
            "test-ns",
            {
                "spec": {
                    "additionalPodMetadata": {
                        "annotations": {PODSNAPSHOT_NAME_ANNOTATION: "snap-uid-123"}
                    }
                }
            },
            _request_timeout=180,
        )
        mock_restore_internal.assert_called_once_with("snap-uid-123", 180)

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support.wait_for_sandbox_propagation",
        return_value=False,
    )
    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=True)
    def test_restore_propagation_timeout(self, mock_is_suspended, mock_propagate):
        """Test restore returns failure when propagation times out."""
        self.mock_k8s_helper.custom_objects_api.list_namespaced_custom_object.return_value = {
            "items": [
                {
                    "metadata": {"name": "snap-uid-123"},
                    "status": {"conditions": [{"type": "Ready", "status": "True"}]},
                }
            ]
        }

        result = self.sandbox.restore(snapshot_uid="snap-uid-123")

        self.assertFalse(result.success)
        self.assertEqual(result.error_code, INTERNAL_ERROR_CODE)
        self.assertIn(
            "Internal Error: Timed out waiting for sandbox restoration",
            result.error_reason,
        )

    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=True)
    def test_restore_patch_exception(self, mock_is_suspended):
        """Test restore returns failure when patch_sandbox_claim raises an exception."""
        self.mock_k8s_helper.custom_objects_api.list_namespaced_custom_object.return_value = {
            "items": [
                {
                    "metadata": {"name": "snap-uid-123"},
                    "status": {"conditions": [{"type": "Ready", "status": "True"}]},
                }
            ]
        }
        self.mock_k8s_helper.patch_sandbox_claim.side_effect = Exception("Patch failed")

        result = self.sandbox.restore(snapshot_uid="snap-uid-123")

        self.assertFalse(result.success)
        self.assertEqual(result.error_code, ERROR_CODE)
        self.assertIn("Unexpected error: Patch failed", result.error_reason)

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support.wait_for_sandbox_propagation",
        return_value=True,
    )
    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=True)
    @patch.object(SandboxWithSnapshotSupport, "_restore_internal")
    def test_resume_success_with_propagation(
        self, mock_restore_internal, mock_is_suspended, mock_propagate
    ):
        """Test resume successfully patches SandboxClaim and waits for propagation."""
        self.sandbox.connector.close = MagicMock()
        mock_restore_internal.return_value = RestorationResponse(
            success=True,
            restored_from_snapshot=True,
            snapshot_uid="snap-uid-123",
            error_reason="",
            error_code=0,
        )
        with patch.object(
            self.sandbox, "_get_latest_snapshot_uid", return_value="snap-uid-123"
        ):
            result = self.sandbox.resume()

            self.assertTrue(result.success)
            self.mock_k8s_helper.patch_sandbox_claim.assert_called_once_with(
                "test-claim",
                "test-ns",
                {
                    "spec": {
                        "additionalPodMetadata": {
                            "annotations": {PODSNAPSHOT_NAME_ANNOTATION: None}
                        }
                    }
                },
                _request_timeout=180,
            )
            mock_propagate.assert_called_once_with(
                self.mock_k8s_helper, "test-ns", "test-id", None
            )
            mock_restore_internal.assert_called_once_with("snap-uid-123", 180)

    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=True)
    def test_resume_patch_exception(self, mock_is_suspended):
        """Test resume returns failure when patch_sandbox_claim raises an exception."""
        self.mock_k8s_helper.patch_sandbox_claim.side_effect = Exception("Patch failed")
        with patch.object(
            self.sandbox, "_get_latest_snapshot_uid", return_value="snap-uid-123"
        ):
            result = self.sandbox.resume()

            self.assertFalse(result.success)
            self.assertEqual(result.error_code, ERROR_CODE)
            self.assertIn(
                "Failed to clean up restore annotation before resuming: Patch failed",
                result.error_reason,
            )
            self.mock_k8s_helper.custom_objects_api.patch_namespaced_custom_object.assert_not_called()

    @patch(
        "k8s_agent_sandbox.gke_extensions.snapshots.sandbox_with_snapshot_support.wait_for_sandbox_propagation",
        return_value=False,
    )
    @patch.object(SandboxWithSnapshotSupport, "is_suspended", return_value=True)
    def test_resume_propagation_timeout(self, mock_is_suspended, mock_propagate):
        """Test resume returns failure when propagation times out."""
        with patch.object(
            self.sandbox, "_get_latest_snapshot_uid", return_value="snap-uid-123"
        ):
            result = self.sandbox.resume()

            self.assertFalse(result.success)
            self.assertEqual(result.error_code, INTERNAL_ERROR_CODE)
            self.assertIn(
                "Internal Error: Timed out waiting for restore annotation cleanup",
                result.error_reason,
            )
            self.mock_k8s_helper.custom_objects_api.patch_namespaced_custom_object.assert_not_called()

    def test_restore_fails_when_snapshot_does_not_exist(self):
        """Test restore returns failure cleanly when snapshot does not exist."""
        self.mock_k8s_helper.custom_objects_api.list_namespaced_custom_object.return_value = {
            "items": []
        }

        result = self.sandbox.restore(snapshot_uid="non-existent-snap")

        self.assertFalse(result.success)
        self.assertEqual(result.error_code, ERROR_CODE)
        self.assertIn(
            "Snapshot 'non-existent-snap' does not exist for this sandbox.",
            result.error_reason,
        )
        self.mock_k8s_helper.patch_sandbox_claim.assert_not_called()

    def test_verify_snapshot_exists_raises_exception(self):
        """Test _verify_snapshot_exists raises SnapshotNotFoundError when snapshot does not exist."""
        self.mock_k8s_helper.custom_objects_api.list_namespaced_custom_object.return_value = {
            "items": []
        }
        with self.assertRaises(SnapshotNotFoundError) as context:
            self.sandbox._verify_snapshot_exists("non-existent-snap")
        self.assertIn(
            "Snapshot 'non-existent-snap' does not exist for this sandbox.",
            str(context.exception),
        )


if __name__ == "__main__":
    unittest.main()


class TestWaitLoopTimeouts(unittest.TestCase):
    """Transport timeouts are retried within the loop budget, then expire."""

    def _clock(self):
        clock = {"now": 0.0}
        return (
            patch(
                "k8s_agent_sandbox.gke_extensions.snapshots.utils.time.time",
                side_effect=lambda: clock["now"],
            ),
            patch(
                "k8s_agent_sandbox.gke_extensions.snapshots.utils.time.sleep",
                side_effect=lambda s: clock.__setitem__("now", clock["now"] + s),
            ),
        )

    def test_pod_termination_retries_transport_timeout_within_budget(self):
        timeouts = []
        pod = SimpleNamespace(metadata=SimpleNamespace(uid="new"))

        def read(name, ns, _request_timeout=None):
            timeouts.append(_request_timeout)
            if len(timeouts) == 1:
                raise ReadTimeoutError(None, "/pods", "read timed out")
            return pod

        helper = MagicMock()
        helper.core_v1_api.read_namespaced_pod.side_effect = read
        t, sl = self._clock()
        with t, sl:
            ok = wait_for_pod_termination(helper, "ns", "pod", "old", timeout=10)
        self.assertTrue(ok)
        self.assertEqual(len(timeouts), 2)
        # kubernetes 34.x ignores float timeouts; the value must be an int.
        self.assertTrue(all(isinstance(v, int) and 0 < v <= 10 for v in timeouts))
        self.assertLess(timeouts[1], timeouts[0])

    def test_pod_termination_expires_after_transport_timeouts(self):
        helper = MagicMock()
        helper.core_v1_api.read_namespaced_pod.side_effect = ReadTimeoutError(
            None, "/pods", "read timed out"
        )
        t, sl = self._clock()
        with t, sl:
            ok = wait_for_pod_termination(helper, "ns", "pod", "old", timeout=10)
        self.assertFalse(ok)

    def test_pod_ready_retries_transport_timeout_within_budget(self):
        timeouts = []
        pod = SimpleNamespace(
            metadata=SimpleNamespace(deletion_timestamp=None),
            status=SimpleNamespace(conditions=[SimpleNamespace(type="Ready", status="True")]),
        )

        def read(name, ns, _request_timeout=None):
            timeouts.append(_request_timeout)
            if len(timeouts) == 1:
                raise ReadTimeoutError(None, "/pods", "read timed out")
            return pod

        helper = MagicMock()
        helper.core_v1_api.read_namespaced_pod.side_effect = read
        t, sl = self._clock()
        with t, sl:
            ok = wait_for_pod_ready(helper, "ns", lambda rt: "pod", timeout=10)
        self.assertTrue(ok)
        self.assertEqual(len(timeouts), 2)
        self.assertLess(timeouts[1], timeouts[0])

    def test_pod_ready_retries_pod_name_lookup_failure(self):
        calls = []
        pod = SimpleNamespace(
            metadata=SimpleNamespace(deletion_timestamp=None),
            status=SimpleNamespace(conditions=[SimpleNamespace(type="Ready", status="True")]),
        )

        def get_name(rt):
            calls.append(rt)
            if len(calls) == 1:
                raise ApiException(status=503)
            return "pod"

        helper = MagicMock()
        helper.core_v1_api.read_namespaced_pod.return_value = pod
        t, sl = self._clock()
        with t, sl:
            ok = wait_for_pod_ready(helper, "ns", get_name, timeout=10)
        self.assertTrue(ok)
        self.assertEqual(len(calls), 2)
        # The lookup receives the remaining budget as a supported int.
        self.assertTrue(all(isinstance(v, int) and 0 < v <= 10 for v in calls))
        self.assertLess(calls[1], calls[0])

    def test_propagation_retries_transport_timeout_within_budget(self):
        timeouts = []

        def get_sandbox(name, ns, _request_timeout=None):
            timeouts.append(_request_timeout)
            if len(timeouts) == 1:
                raise ReadTimeoutError(None, "/sandboxes", "read timed out")
            return {
                "spec": {"podTemplate": {"metadata": {"annotations": {
                    PODSNAPSHOT_NAME_ANNOTATION: "snap-1",
                }}}}
            }

        helper = MagicMock()
        helper.get_sandbox.side_effect = get_sandbox
        t, sl = self._clock()
        with t, sl:
            ok = wait_for_sandbox_propagation(helper, "ns", "sb", "snap-1", timeout=10)
        self.assertTrue(ok)
        self.assertEqual(len(timeouts), 2)
        self.assertLess(timeouts[1], timeouts[0])
