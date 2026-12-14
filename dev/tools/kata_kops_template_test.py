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

import importlib.util
import subprocess
import unittest
from copy import deepcopy
from pathlib import Path
from unittest import mock
from urllib.error import HTTPError

_MODULE_PATH = (
    Path(__file__).resolve().parents[1] / "ci" / "shared" / "kata_kops_template.py"
)
_SPEC = importlib.util.spec_from_file_location("kata_kops_template", _MODULE_PATH)
kata_kops_template = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(kata_kops_template)

BASE = "https://compute.googleapis.com/compute/v1/projects/test-project/global"
SOURCE_NAME = "nodes-test"
KATA_NAME = "kata-nodes-test"
DESCRIPTION = "Kata nested virtualization for nodes-test (source ID 123)"


class KataKopsTemplateTest(unittest.TestCase):
    def http_error(self, code):
        error = HTTPError(BASE, code, "test error", {}, None)
        self.addCleanup(error.close)
        return error

    def setUp(self):
        self.source = {
            "name": SOURCE_NAME,
            "id": "123",
            "properties": {
                "machineType": "n2-standard-8",
                "metadata": {
                    "fingerprint": "old-metadata",
                    "items": [{"key": "cluster-name", "value": "sandbox-kata-test"}],
                },
                "tags": {"fingerprint": "old-tags", "items": ["kops-worker"]},
                "advancedMachineFeatures": {"threadsPerCore": 2},
            },
        }

    def test_clones_template_and_waits_for_creation(self):
        self.source["properties"]["networkInterfaces"] = [
            {"network": "net-a", "fingerprint": "old-nic"},
            {"network": "net-b", "fingerprint": "other-nic"},
        ]
        with (
            mock.patch.object(
                kata_kops_template,
                "compute_request",
                side_effect=[
                    self.source,
                    self.http_error(404),
                    {"name": "create-kata-template", "status": "PENDING"},
                    {"status": "DONE"},
                ],
            ) as request,
            mock.patch.object(kata_kops_template.time, "sleep"),
        ):
            self.assertEqual(
                kata_kops_template.ensure_nested_template(
                    "test-project", "token", SOURCE_NAME
                ),
                KATA_NAME,
            )

        self.assertEqual(
            request.call_args_list,
            [
                mock.call(BASE, "token", "instanceTemplates/nodes-test"),
                mock.call(BASE, "token", "instanceTemplates/kata-nodes-test"),
                mock.call(
                    BASE,
                    "token",
                    "instanceTemplates",
                    {
                        "name": KATA_NAME,
                        "description": DESCRIPTION,
                        "properties": {
                            "machineType": "n2-standard-8",
                            "networkInterfaces": [
                                {"network": "net-a"},
                                {"network": "net-b"},
                            ],
                            "metadata": {
                                "items": [
                                    {
                                        "key": "cluster-name",
                                        "value": "sandbox-kata-test",
                                    }
                                ],
                            },
                            "tags": {"items": ["kops-worker"]},
                            "advancedMachineFeatures": {
                                "threadsPerCore": 2,
                                "enableNestedVirtualization": True,
                            },
                        },
                    },
                ),
                mock.call(BASE, "token", "operations/create-kata-template"),
            ],
        )

    def test_reuses_template_with_nested_virtualization_enabled(self):
        source = {
            "properties": {
                "advancedMachineFeatures": {"enableNestedVirtualization": True}
            },
        }
        with mock.patch.object(
            kata_kops_template, "compute_request", return_value=source
        ) as request:
            self.assertEqual(
                kata_kops_template.ensure_nested_template(
                    "test-project", "token", SOURCE_NAME
                ),
                SOURCE_NAME,
            )
        request.assert_called_once_with(BASE, "token", "instanceTemplates/nodes-test")

    def assert_reused(self, existing):
        with mock.patch.object(
            kata_kops_template, "compute_request", side_effect=[self.source, existing]
        ) as request:
            self.assertEqual(
                kata_kops_template.ensure_nested_template(
                    "test-project", "token", SOURCE_NAME
                ),
                KATA_NAME,
            )
        self.assertEqual(request.call_count, 2)

    def test_reuses_kata_template_after_an_interrupted_rollout(self):
        self.source["properties"]["metadata"]["items"].append(
            {"key": "startup-script", "value": "bootstrap"}
        )
        self.source["properties"]["tags"]["items"].append("cluster")
        existing = {
            "description": DESCRIPTION,
            "properties": {
                "machineType": "n2-standard-8",
                "metadata": {
                    "fingerprint": "new-metadata",
                    "items": [
                        {"key": "startup-script", "value": "bootstrap"},
                        {"key": "cluster-name", "value": "sandbox-kata-test"},
                    ],
                },
                "tags": {
                    "fingerprint": "new-tags",
                    "items": ["cluster", "kops-worker"],
                },
                "advancedMachineFeatures": {
                    "threadsPerCore": 2,
                    "enableNestedVirtualization": True,
                },
            },
        }
        self.assert_reused(existing)

    def test_reuses_template_with_new_nic_fingerprints_and_reordered_scopes(self):
        source = self.source["properties"]
        source["networkInterfaces"] = [
            {"network": "net-a", "fingerprint": "old"},
            {"network": "net-b", "fingerprint": "other"},
        ]
        source["serviceAccounts"] = [
            {"email": "default", "scopes": ["monitoring", "logging-write"]}
        ]
        properties = deepcopy(source)
        properties["advancedMachineFeatures"]["enableNestedVirtualization"] = True
        properties["networkInterfaces"][0]["fingerprint"] = "new"
        del properties["networkInterfaces"][1]["fingerprint"]
        properties["serviceAccounts"][0]["scopes"].reverse()
        self.assert_reused({"description": DESCRIPTION, "properties": properties})

    def test_stops_when_template_creation_fails(self):
        with (
            mock.patch.object(
                kata_kops_template,
                "compute_request",
                side_effect=[
                    self.source,
                    self.http_error(404),
                    {
                        "name": "create-kata-template",
                        "status": "DONE",
                        "error": {"errors": [{"code": "QUOTA_EXCEEDED"}]},
                    },
                ],
            ),
            self.assertRaisesRegex(RuntimeError, "QUOTA_EXCEEDED"),
        ):
            kata_kops_template.ensure_nested_template(
                "test-project", "token", SOURCE_NAME
            )

    def assert_rejected(self, description=DESCRIPTION, **overrides):
        properties = {
            **self.source["properties"],
            "advancedMachineFeatures": {
                "threadsPerCore": 2,
                "enableNestedVirtualization": True,
            },
            **overrides,
        }
        existing = {"description": description, "properties": properties}
        with (
            mock.patch.object(
                kata_kops_template,
                "compute_request",
                side_effect=[self.source, existing],
            ) as request,
            self.assertRaisesRegex(RuntimeError, "different configuration"),
        ):
            kata_kops_template.ensure_nested_template(
                "test-project", "token", SOURCE_NAME
            )
        self.assertEqual(request.call_count, 2)

    def test_rejects_a_copy_of_a_previous_source_with_the_same_name(self):
        self.source["id"] = "456"
        self.assert_rejected()

    def test_rejects_a_copy_without_a_source_id(self):
        self.assert_rejected(description="Kata nested virtualization for nodes-test")

    def test_rejects_matching_description_with_different_properties(self):
        self.assert_rejected(machineType="e2-standard-4")
        self.assert_rejected(
            metadata={"items": [{"key": "cluster-name", "value": "old"}]}
        )
        self.assert_rejected(advancedMachineFeatures={"threadsPerCore": 2})

    def test_rejects_different_networks_or_service_account_permissions(self):
        self.source["properties"]["networkInterfaces"] = [
            {"network": "net-a"},
            {"network": "net-b"},
        ]
        self.source["properties"]["serviceAccounts"] = [
            {"email": "default", "scopes": ["monitoring"]}
        ]
        self.assert_rejected(
            networkInterfaces=[{"network": "net-b"}, {"network": "net-a"}]
        )
        self.assert_rejected(
            networkInterfaces=[{"network": "net-a"}, {"network": "net-c"}]
        )
        self.assert_rejected(
            serviceAccounts=[
                {"email": "default", "scopes": ["monitoring", "logging-write"]}
            ]
        )
        self.assert_rejected(
            serviceAccounts=[{"email": "other", "scopes": ["monitoring"]}]
        )

    def test_propagates_permission_errors_without_attempting_creation(self):
        with (
            mock.patch.object(
                kata_kops_template,
                "compute_request",
                side_effect=[self.source, self.http_error(403)],
            ) as request,
            self.assertRaises(HTTPError),
        ):
            kata_kops_template.ensure_nested_template(
                "test-project", "token", SOURCE_NAME
            )
        self.assertEqual(request.call_count, 2)


class KataWorkerRolloutTest(unittest.TestCase):
    def run_installer(
        self,
        current=SOURCE_NAME,
        update_status=0,
        first_wait=0,
        wait_status=0,
        last_wait=0,
    ):
        # Exercise the real installer up to the KVM probe without cloud access.
        stubs = r"""
# Unset Bash's timer so the test controls elapsed seconds without sleeping.
unset SECONDS
SECONDS=0
gcloud() {
  echo "$*" >&2
  case "$4" in
    describe) echo "global/instanceTemplates/$CURRENT" ;;
    rolling-action) return "$UPDATE_STATUS" ;;
    wait-until) ;;
    list-instances) printf 'worker-1\nworker-2\n' ;;
    *) exit 1 ;;
  esac
}
python3() {
  [[ "$2" == test-project && "$3" == "$CURRENT" ]] || exit 1
  echo kata-nodes-test
}
timeout() {
  local deadline=$((SECONDS + ${1%s}))
  printf 'timeout %s ' "$1" >&2
  shift
  "$@" || return $?
  if (( SECONDS > deadline )); then return 124; fi
}
kubectl() {
  echo "kubectl $*" >&2
  case "$2" in
    --for=create)
      # kubectl returns an aggregate NotFound if multiple nodes are missing.
      [[ $# == 5 ]] || return 1
      if [[ "$3" == node/worker-1 ]]; then
        SECONDS=$((SECONDS + FIRST_WAIT))
        return "$WAIT_STATUS"
      fi
      SECONDS=$((SECONDS + LAST_WAIT))
      ;;
    --for=condition=Ready) exit 0 ;;
    *) exit 1 ;;
  esac
}
source "$@"
"""
        return subprocess.run(
            [
                "bash",
                "-c",
                stubs,
                "test",
                _MODULE_PATH.with_name("install-kata-kops"),
                "--project",
                "test-project",
                "--zone",
                "us-central1-b",
                "--cluster-name",
                "sandbox-kata.test",
            ],
            env={
                "CURRENT": current,
                "UPDATE_STATUS": str(update_status),
                "FIRST_WAIT": str(first_wait),
                "LAST_WAIT": str(last_wait),
                "WAIT_STATUS": str(wait_status),
            },
            check=False,
            capture_output=True,
            text=True,
            timeout=10,
        )

    def test_rolls_out_in_fallback_zone_then_waits_for_replacement_nodes(self):
        result = self.run_installer()
        self.assertEqual(result.returncode, 0, result.stderr)
        describe, update, target, stable, instances, first, second, ready = (
            result.stderr.splitlines()
        )
        for command in (describe, update, target, stable, instances):
            self.assertIn("b-nodes-us-central1-b-sandbox-kata-test", command)
            self.assertIn("--zone=us-central1-b", command)
        self.assertIn("rolling-action start-update", update)
        self.assertIn("--version=template=kata-nodes-test", update)
        self.assertIn("--version-target-reached", target)
        self.assertIn("--stable", stable)
        self.assertIn("list-instances", instances)
        self.assertIn("wait --for=create node/worker-1 --timeout=", first)
        self.assertIn("wait --for=create node/worker-2 --timeout=", second)
        self.assertIn("wait --for=condition=Ready node/worker-1 node/worker-2", ready)

    def test_registration_waits_share_one_deadline(self):
        result = self.run_installer(first_wait=120)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(
            "timeout 300s kubectl wait --for=create node/worker-1 --timeout=300s --request-timeout=300s",
            result.stderr,
        )
        self.assertIn(
            "timeout 180s kubectl wait --for=create node/worker-2 --timeout=180s --request-timeout=180s",
            result.stderr,
        )

    def test_slow_last_worker_cannot_exceed_the_remaining_second(self):
        result = self.run_installer(first_wait=299, last_wait=2)
        self.assertEqual(result.returncode, 124, result.stderr)
        self.assertIn(
            "timeout 1s kubectl wait --for=create node/worker-2 --timeout=1s --request-timeout=1s",
            result.stderr,
        )
        self.assertNotIn("--for=condition=Ready", result.stderr)

    def test_registration_error_stops_before_the_next_worker(self):
        result = self.run_installer(wait_status=17)
        self.assertEqual(result.returncode, 17, result.stderr)
        self.assertNotIn("--for=create node/worker-2", result.stderr)
        self.assertNotIn("--for=condition=Ready", result.stderr)

    def test_exhausted_registration_deadline_stops_before_readiness(self):
        result = self.run_installer(first_wait=300)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("worker-2", result.stderr)
        self.assertNotIn("--for=create node/worker-2", result.stderr)
        self.assertNotIn("--for=condition=Ready", result.stderr)

    def test_retry_waits_for_existing_rollout_without_replacing_workers_again(self):
        result = self.run_installer(current=KATA_NAME)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertNotIn("start-update", result.stderr)
        self.assertIn("--version-target-reached", result.stderr)
        self.assertIn("--for=condition=Ready", result.stderr)

    def test_stops_when_update_fails(self):
        result = self.run_installer(update_status=42)
        self.assertEqual(result.returncode, 42, result.stderr)
        self.assertNotIn("wait-until", result.stderr)
        self.assertNotIn("kubectl", result.stderr)
