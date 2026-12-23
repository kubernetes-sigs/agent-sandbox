#!/usr/bin/env python3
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

"""Unit tests for the runner that the kind-based CI jobs share."""

import importlib.util
import os
import subprocess
import sys
import unittest
from importlib.machinery import SourceFileLoader
from unittest import mock

_REPO_ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__)))))
sys.path.insert(0, _REPO_ROOT)

# Import the module rather than the class. pytest treats a class named
# TestRunner in this namespace as a test case.
from dev.ci.shared import runner

EXPORT_COMMAND = ["kind", "export", "logs", "/artifacts/kind-logs", "--name", "test-cluster"]


def _completed(returncode):
    return subprocess.CompletedProcess([], returncode)


def _load_job(path):
    """Load an extensionless job script under dev/ci as a module."""
    loader = SourceFileLoader(os.path.basename(path).replace("-", "_"),
                              os.path.join(_REPO_ROOT, "dev", "ci", path))
    module = importlib.util.module_from_spec(
        importlib.util.spec_from_loader(loader.name, loader))
    loader.exec_module(module)
    return module


class RunnerTest(unittest.TestCase):
    def setUp(self):
        env = mock.patch.dict(os.environ, {"ARTIFACTS": "/artifacts", "IMAGE_TAG": "test"})
        env.start()
        self.addCleanup(env.stop)

    def _run_job(self, job, setup=0, tests=0, export=0):
        """Run a job whose steps return the given exit codes.

        Return the exit code of the job and the commands that it ran.
        """
        with mock.patch.object(job, "setup_cluster", return_value=_completed(setup)), \
             mock.patch.object(job, "run_tests", return_value=_completed(tests)), \
             mock.patch.object(subprocess, "run", return_value=_completed(export)) as run, \
             mock.patch.object(sys, "argv", ["job"]), \
             self.assertRaises(SystemExit) as caught:
            job.main()
        return caught.exception.code, [call.args[0] for call in run.call_args_list]

    def _new_job(self):
        return runner.TestRunner("test-cluster", "job under test")

    def test_setup_failure_exports_cluster_logs(self):
        self.assertEqual(self._run_job(self._new_job(), setup=3), (3, [EXPORT_COMMAND]))

    def test_test_failure_exports_cluster_logs(self):
        self.assertEqual(self._run_job(self._new_job(), tests=4), (4, [EXPORT_COMMAND]))

    def test_exception_exports_cluster_logs(self):
        for step in ("setup_cluster", "run_tests", "copy_artifacts"):
            job = self._new_job()
            with self.subTest(step=step), \
                 mock.patch.object(job, "setup_cluster", return_value=_completed(0)), \
                 mock.patch.object(job, "run_tests", return_value=_completed(0)), \
                 mock.patch.object(job, step, side_effect=RuntimeError), \
                 mock.patch.object(subprocess, "run", return_value=_completed(0)) as run, \
                 mock.patch.object(sys, "argv", ["job"]):
                with self.assertRaises(RuntimeError):
                    job.main()
                self.assertEqual([call.args[0] for call in run.call_args_list], [EXPORT_COMMAND])

    def test_success_does_not_export_cluster_logs(self):
        self.assertEqual(self._run_job(self._new_job()), (0, []))

    def test_failed_export_keeps_the_original_exit_code(self):
        self.assertEqual(self._run_job(self._new_job(), setup=3, export=1), (3, [EXPORT_COMMAND]))

    def test_missing_kind_keeps_the_original_exit_code(self):
        job = self._new_job()
        with mock.patch.object(job, "setup_cluster", return_value=_completed(3)), \
             mock.patch.object(subprocess, "run", side_effect=FileNotFoundError("kind")), \
             mock.patch.object(sys, "argv", ["job"]), \
             self.assertRaises(SystemExit) as caught:
            job.main()
        self.assertEqual(caught.exception.code, 3)

    def test_job_with_a_real_credential_does_not_export_cluster_logs(self):
        job = _load_job("presubmits/test-e2e-gemini-cu-sandbox").GeminiCUSandboxTestRunner()
        self.assertEqual(self._run_job(job, setup=1), (1, []))
        self.assertEqual(self._run_job(job, tests=1), (1, []))


if __name__ == "__main__":
    unittest.main()
