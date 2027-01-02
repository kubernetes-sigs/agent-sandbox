# Copyright 2027 The Kubernetes Authors.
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

import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
RUN = ROOT / "test/benchmarks/scenarios/benchmarks-kops-gcp-kata/run"
LIFECYCLE = Path("dev/ci/shared/kops-gcp-lifecycle.sh")


# Keep the real cluster creation and apply functions. Stop at the first
# update, when kOps would create the workers in GCE.
STUBS = """
UNIQUE_SUFFIX=test
kops_install_tools() { echo "version $KOPS_VERSION"; }
kops_acquire_project() { PROJECT_ID=test; }
kops_register_cleanup() { :; }
kops_setup_images() { :; }
kops_create_bucket() { :; }
kops() {
    echo "$*"
    case "$*" in
        *spec.nestedVirtualization*) return "${EDIT_STATUS:-0}" ;;
        "update cluster "*) exit 0 ;;
    esac
}
"""


class KataKopsTest(unittest.TestCase):
    def run_scenario(self, **env):
        # The shared lifecycle script recreates .build under the Git root.
        with tempfile.TemporaryDirectory() as tmp:
            env["PATH"] = "/usr/bin:/bin"
            subprocess.run(["git", "init", "-q"], cwd=tmp, env=env, check=True)
            lifecycle = Path(tmp) / LIFECYCLE
            lifecycle.parent.mkdir(parents=True)
            lifecycle.write_text((ROOT / LIFECYCLE).read_text() + STUBS)
            return subprocess.run(
                ["bash", str(RUN)],
                cwd=tmp,
                env=env,
                check=False,
                capture_output=True,
                text=True,
                timeout=10,
            )

    def test_enable_nested_virtualization_before_first_update(self):
        result = self.run_scenario()
        self.assertEqual(result.returncode, 0, result.stderr)
        lines = result.stdout.splitlines()
        self.assertIn("version v1.37.0-beta.1.0.20261213085618-ba6f59768c18", lines)
        edits = [line for line in lines if "nestedVirtualization" in line]
        worker = "edit instancegroup --name sandbox-kata-test nodes-us-central1-a"
        self.assertEqual(edits, [f"{worker} --set spec.nestedVirtualization=true"])
        self.assertEqual(lines[-1], "update cluster --name sandbox-kata-test --yes")

    def test_failed_worker_edit_stops_before_apply(self):
        result = self.run_scenario(KOPS_VERSION="custom", EDIT_STATUS="42")
        self.assertIn("version custom", result.stdout)
        self.assertEqual(result.returncode, 42, result.stderr)
        self.assertNotIn("update cluster", result.stdout)

    def run_installer(self, kvm_result):
        with tempfile.TemporaryDirectory() as tmp:
            # Record calls even when the installer redirects output or ignores errors.
            stub = Path(tmp) / "stub"
            stub.write_text("""#!/bin/bash
echo "${0##*/} $*" >> calls
case "${0##*/} $*" in
    "kubectl logs kvm-check") echo "$KVM_RESULT" ;;
    "gcloud "*) exit 1 ;;
esac
""")
            stub.chmod(0o755)
            for name in ("kubectl", "helm", "gcloud"):
                (Path(tmp) / name).symlink_to(stub)
            result = subprocess.run(
                [
                    "bash",
                    str(ROOT / "dev/ci/shared/install-kata-kops"),
                    "--cluster-name",
                    "sandbox-kata-test",
                    "--zone",
                    "us-central1-a",
                    "--project",
                    "test",
                ],
                cwd=tmp,
                env={"PATH": f"{tmp}:/usr/bin:/bin", "KVM_RESULT": kvm_result},
                check=False,
                capture_output=True,
                text=True,
                timeout=10,
            )
            calls = (Path(tmp) / "calls").read_text()
            self.assertNotIn("gcloud ", calls)
            return result, calls

    def test_installer_checks_kvm_without_modifying_workers(self):
        result, calls = self.run_installer("KVM_OK")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertRegex(calls, r"(?s)kubectl logs kvm-check.*helm install ")

    def test_installer_stops_before_helm_without_kvm(self):
        result, calls = self.run_installer("KVM_MISSING")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("kubectl logs kvm-check", calls)
        self.assertNotIn("helm ", calls)
