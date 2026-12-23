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

"""Unit tests for flake-report — red-run classification and infra counting."""

import importlib.util
import json
import os
import subprocess
import sys
import unittest
from importlib.machinery import SourceFileLoader
from unittest import mock

# Load the extensionless flake-report script via importlib (same pattern as
# dev/tools/latest_published_tag_test.py).
_SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, _SCRIPT_DIR)

_SCRIPT_PATH = os.path.join(_SCRIPT_DIR, "flake-report")
_loader = SourceFileLoader("flake_report", _SCRIPT_PATH)
_spec = importlib.util.spec_from_loader("flake_report", _loader)
flake_report = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(flake_report)


def artifacts(**files):
    """fetch_artifact stand-in serving canned finished.json etc. per name."""
    data = {name.replace("_", "-") + ".json": value for name, value in files.items()}
    return data.get


def failed_fetch(status):
    # Prow records a working directory before the command in clone-records.json.
    return {"failed": True, "commands": [{
        "command": "PWD=/src  git fetch --filter=blob:none origin --tags --prune",
        "output": "fatal: unable to access 'https://github.com/org/repo.git/': "
                  f"The requested URL returned error: {status}\n",
        "error": "exit status 128",
    }]}


class ClassifyRedRunTest(unittest.TestCase):
    def test_aborted_run_is_not_a_failure(self):
        cls = flake_report.classify_red_run(
            False, False, artifacts(finished={"result": "ABORTED"}))
        self.assertEqual(cls, "aborted")

    def test_aborted_wins_even_with_junit_errors(self):
        # A run cancelled mid-flight can leave junit "errors" behind; the
        # tests it killed must not be tallied as flakes.
        cls = flake_report.classify_red_run(
            True, True, artifacts(finished={"result": "ABORTED"}))
        self.assertEqual(cls, "aborted")

    def test_lowercase_aborted_from_crier_is_not_infra(self):
        # crier writes a lowercase "aborted" result when the pod died before
        # podutils uploaded finished.json; those runs must not count as infra.
        cls = flake_report.classify_red_run(
            False, False, artifacts(finished={"result": "aborted"}))
        self.assertEqual(cls, "aborted")

    def test_failing_testcase_is_a_test_failure(self):
        cls = flake_report.classify_red_run(
            True, True,
            artifacts(finished={"result": "FAILURE", "revision": "abc"}))
        self.assertEqual(cls, "test_failure")

    def test_junit_with_no_failing_testcase_is_pretest_breakage(self):
        # mypy/vet/compile gates fail after junit was written: the job goes
        # red with a clean junit — the PR's own breakage, not infra.
        cls = flake_report.classify_red_run(
            False, True,
            artifacts(finished={"result": "FAILURE", "revision": "abc"}))
        self.assertEqual(cls, "pretest_failure")

    def test_clone_merge_conflict_is_a_clone_failure(self):
        cls = flake_report.classify_red_run(
            False, False,
            artifacts(
                finished={"result": "FAILURE"},
                clone_records=[
                    {"refs": {"repo": ""}},
                    {"refs": {"repo": "agent-sandbox"}, "failed": True,
                     "commands": [{"command": "git merge --no-ff abc",
                                   "output": "CONFLICT (content): Merge "
                                             "conflict in examples/README.md\n"
                                             "Automatic merge failed",
                                   "error": "exit status 1"}]},
                ],
            ))
        self.assertEqual(cls, "clone_failure")

    def test_clone_failed_without_conflict_is_infra(self):
        # clonerefs also sets failed=true on network/ref-fetch errors; only
        # a verified merge conflict may be blamed on a stale PR.
        cls = flake_report.classify_red_run(
            False, False,
            artifacts(
                finished={"result": "FAILURE"},
                clone_records=[
                    {"refs": {"repo": "agent-sandbox"}, "failed": True,
                     "commands": [{"command": "git fetch origin",
                                   "output": "",
                                   "error": "connection timed out"}]},
                ],
            ))
        self.assertEqual(cls, "infra")

    def test_missing_clone_records_with_no_revision_stays_infra(self):
        # Without clone-records.json the cause cannot be proven benign.
        cls = flake_report.classify_red_run(
            False, False, artifacts(finished={"result": "FAILURE"}))
        self.assertEqual(cls, "infra")

    def test_fetch_server_error_is_separate_from_a_merge_conflict(self):
        for status in (502, 503, 504):
            with self.subTest(status=status):
                fetch = artifacts(clone_records=[failed_fetch(status)])
                self.assertEqual(flake_report.classify_red_run(False, False, fetch),
                                 "clone_fetch_failure")

    def test_only_a_failed_fetch_with_a_server_error_qualifies(self):
        other = failed_fetch(503)
        other["commands"][-1]["command"] = "git fetch-pack origin"
        recovered = failed_fetch(503)
        recovered["commands"].append({"command": "git checkout main",
                                      "error": "unknown revision"})
        for record in (failed_fetch(404), other, recovered):
            with self.subTest(record=record):
                fetch = artifacts(clone_records=[record])
                self.assertEqual(flake_report.classify_red_run(False, False, fetch),
                                 "infra")

    def test_fetch_server_error_does_not_mask_another_clone_failure(self):
        conflict = {"failed": True, "commands": [{"output": "Automatic merge failed"}]}
        for other, expected in ((failed_fetch(404), "infra"), (conflict, "clone_failure")):
            with self.subTest(expected=expected):
                fetch = artifacts(clone_records=[failed_fetch(503), other])
                self.assertEqual(flake_report.classify_red_run(False, False, fetch),
                                 expected)

    def test_no_junit_clean_clone_is_infra(self):
        cls = flake_report.classify_red_run(
            False, False,
            artifacts(
                finished={"result": "FAILURE", "revision": "abc"},
                clone_records=[{"refs": {"repo": "agent-sandbox"}}],
            ))
        self.assertEqual(cls, "infra")

    def test_autogen_gate_failure_is_pretest_breakage(self):
        # presubmit-test-autogen-up-to-date writes no junit, so a PR with
        # stale generated files is a red column with a clean clone; the
        # gate's error line in the build log marks it as the PR's breakage.
        data = artifacts(
            finished={"result": "FAILURE", "revision": "abc"},
            clone_records=[{"refs": {"repo": "agent-sandbox"}}],
        )

        def fetch(name):
            if name == "build-log.txt":
                return ("Full diff:\n M docs/go_sdk_reference.md\n"
                        "ERROR: Generated files out-of-date. Please run "
                        "'dev/tools/fix-api-docs' and update your PR.\n")
            return data(name)

        self.assertEqual(flake_report.classify_red_run(False, False, fetch),
                         "pretest_failure")

    def test_build_log_without_gate_marker_stays_infra(self):
        data = artifacts(
            finished={"result": "FAILURE", "revision": "abc"},
            clone_records=[{"refs": {"repo": "agent-sandbox"}}],
        )

        def fetch(name):
            if name == "build-log.txt":
                return "Error: wait time exceeded during validation\n"
            return data(name)

        self.assertEqual(flake_report.classify_red_run(False, False, fetch), "infra")

    def test_unreachable_build_log_is_unknown_not_infra(self):
        data = artifacts(
            finished={"result": "FAILURE", "revision": "abc"},
            clone_records=[{"refs": {"repo": "agent-sandbox"}}],
        )

        def fetch(name):
            if name == "build-log.txt":
                raise flake_report.FetchUnavailable("down")
            return data(name)

        self.assertEqual(flake_report.classify_red_run(False, False, fetch), "unknown")

    def _image_build_failure_fetch(self):
        data = artifacts(
            finished={"result": "FAILURE", "revision": "abc"},
            clone_records=[{"refs": {"repo": "agent-sandbox"}}],
        )

        def fetch(name):
            if name == "build-log.txt":
                return ("--- Found Dockerfile at: ./examples/python-runtime-sandbox/Dockerfile\n"
                        "--- Service Name: python-runtime-sandbox\n"
                        "error: linker `cc` not found\n"
                        "ERROR: failed to build 1 of 6 image(s): "
                        "['python-runtime-sandbox']\n")
            return data(name)
        return fetch

    def test_image_build_broken_by_the_pr_is_pretest_breakage(self):
        # A dependency bump that breaks an image's own Dockerfile fails the
        # e2e lane before junit exists; the PR touched that image's directory.
        cls = flake_report.classify_red_run(
            False, False, self._image_build_failure_fetch(),
            changed_files=lambda: ["examples/python-runtime-sandbox/Dockerfile"])
        self.assertEqual(cls, "pretest_failure")

    def test_image_build_failure_in_an_untouched_image_stays_infra(self):
        # A registry or module-proxy error breaks an image the PR never
        # changed: that is infrastructure.
        cls = flake_report.classify_red_run(
            False, False, self._image_build_failure_fetch(),
            changed_files=lambda: ["clients/go/sandbox/files.go"])
        self.assertEqual(cls, "infra")

    def test_image_build_failure_with_unknown_pr_files_stays_infra(self):
        fetch = self._image_build_failure_fetch()
        self.assertEqual(
            flake_report.classify_red_run(False, False, fetch, changed_files=lambda: None),
            "infra")
        self.assertEqual(flake_report.classify_red_run(False, False, fetch), "infra")

    def test_same_named_directory_elsewhere_is_not_the_image(self):
        # Only files under the image's Dockerfile directory can break its
        # build; docs that share the image's name cannot.
        cls = flake_report.classify_red_run(
            False, False, self._image_build_failure_fetch(),
            changed_files=lambda: ["docs/python-runtime-sandbox/README.md"])
        self.assertEqual(cls, "infra")

    def test_every_failed_image_must_be_touched_by_the_pr(self):
        log = ("--- Found Dockerfile at: ./sandbox-router/Dockerfile\n"
               "--- Service Name: sandbox-router-go\n"
               "--- Found Dockerfile at: ./examples/x/Dockerfile\n"
               "--- Service Name: x\n"
               "--- Found Dockerfile at: ./Dockerfile\n"
               "--- Service Name: agent-sandbox-controller\n")
        both = flake_report.failed_image_dirs(
            log + "ERROR: failed to build 2 of 6 image(s): ['sandbox-router-go', 'x']")
        self.assertEqual(both, ["sandbox-router", "examples/x"])
        self.assertTrue(flake_report.pr_touches_images(
            ["sandbox-router/main.go", "examples/x/req.txt"], both))
        self.assertFalse(flake_report.pr_touches_images(["sandbox-router/main.go"], both))
        # The root Dockerfile's directory holds every file, and an image the
        # log does not locate has no directory: neither proves PR breakage.
        unprovable = flake_report.failed_image_dirs(
            log + "ERROR: failed to build 2 of 6 image(s): "
                  "['agent-sandbox-controller', 'missing']")
        self.assertEqual(unprovable, [".", None])
        self.assertFalse(flake_report.pr_touches_images(["Dockerfile"], unprovable[:1]))
        self.assertFalse(flake_report.pr_touches_images(["missing/a"], unprovable[1:]))

    def test_missing_artifacts_stay_infra(self):
        # When the run dir has no finished.json or clone-records.json we
        # cannot prove a benign cause; keep the conservative verdict.
        cls = flake_report.classify_red_run(False, False, lambda name: None)
        self.assertEqual(cls, "infra")

    def test_unreachable_artifacts_are_unknown_not_infra(self):
        # A DNS or connection failure says nothing about the run, so it must
        # not be filed as an infra failure (or mistaken for a non-aborted
        # run).
        def unreachable(name):
            raise flake_report.FetchUnavailable("dns")
        self.assertEqual(flake_report.classify_red_run(False, False, unreachable), "unknown")

        def finished_ok_clone_unreachable(name):
            if name == "finished.json":
                return {"result": "FAILURE"}
            raise flake_report.FetchUnavailable("dns")
        self.assertEqual(
            flake_report.classify_red_run(False, False, finished_ok_clone_unreachable),
            "unknown")

    def test_clone_records_not_fetched_when_junit_present(self):
        fetched = []

        def fetch(name):
            fetched.append(name)
            return {"result": "FAILURE", "revision": "abc"} \
                if name == "finished.json" else None

        flake_report.classify_red_run(False, True, fetch)
        self.assertEqual(fetched, ["finished.json"])


class ColumnBuildIdTest(unittest.TestCase):
    def test_takes_last_segment_when_id_carries_a_name_prefix(self):
        # Live dashboards emit '\ue000<build-id>', but be robust to a
        # '<name>\ue000<build-id>' layout too: the build ID is always last.
        self.assertEqual(
            flake_report.column_build_id(["job\ue000123"], 0), "123")

    def test_strips_testgrid_id_prefix(self):
        self.assertEqual(
            flake_report.column_build_id(["\ue0002098490053683580928"], 0),
            "2098490053683580928")

    def test_missing_or_empty_columns(self):
        self.assertIsNone(flake_report.column_build_id([], 0))
        self.assertIsNone(flake_report.column_build_id([""], 0))
        self.assertIsNone(flake_report.column_build_id(["\ue000"], 0))


class MakeArtifactFetcherTest(unittest.TestCase):
    def test_fetch_text_retries_transient_curl_failures(self):
        calls = []

        def fake_run(cmd, capture_output, text):
            calls.append(cmd[-1])
            rc = 6 if len(calls) < 3 else 0
            return subprocess.CompletedProcess(cmd, rc, stdout="body", stderr="dns")
        with mock.patch.object(flake_report.subprocess, "run", fake_run), \
             mock.patch.object(flake_report.time, "sleep") as sleep:
            self.assertEqual(flake_report.fetch_text("https://x/y"), "body")
        self.assertEqual(len(calls), 3)
        self.assertEqual(sleep.call_count, 2)

    def test_fetch_text_gives_up_as_unavailable_after_the_attempts(self):
        def fake_run(cmd, capture_output, text):
            return subprocess.CompletedProcess(cmd, 7, stdout="", stderr="connect")
        with mock.patch.object(flake_report.subprocess, "run", fake_run), \
             mock.patch.object(flake_report.time, "sleep"):
            with self.assertRaises(flake_report.FetchUnavailable):
                flake_report.fetch_text("https://x/y")

    def test_fetch_text_does_not_retry_an_http_error(self):
        calls = []

        def fake_run(cmd, capture_output, text):
            calls.append(cmd)
            return subprocess.CompletedProcess(cmd, 22, stdout="", stderr="404")
        with mock.patch.object(flake_report.subprocess, "run", fake_run), \
             mock.patch.object(flake_report.time, "sleep") as sleep:
            with self.assertRaises(RuntimeError) as ctx:
                flake_report.fetch_text("https://x/y")
        self.assertNotIsInstance(ctx.exception, flake_report.FetchUnavailable)
        self.assertEqual(len(calls), 1)
        sleep.assert_not_called()

    def test_resolves_pr_logs_directory_pointer(self):
        urls = []

        def fake_fetch_text(url):
            urls.append(url)
            return "gs://bucket/pr-logs/pull/org_repo/1/job/123\n"

        def fake_fetch_json(url):
            urls.append(url)
            return {"result": "FAILURE"}

        with mock.patch.object(flake_report, "fetch_text", fake_fetch_text), \
             mock.patch.object(flake_report, "fetch_json", fake_fetch_json):
            fetch = flake_report.make_artifact_fetcher(
                "bucket/pr-logs/directory/job", "123")
            self.assertEqual(fetch("finished.json"), {"result": "FAILURE"})
            # The pointer is cached: a second artifact costs one fetch.
            fetch("clone-records.json")
        self.assertEqual(urls, [
            "https://storage.googleapis.com/bucket/pr-logs/directory/job/123.txt",
            "https://storage.googleapis.com/bucket/pr-logs/pull/org_repo/1/job/123/finished.json",
            "https://storage.googleapis.com/bucket/pr-logs/pull/org_repo/1/job/123/clone-records.json",
        ])

    def test_periodic_logs_path_needs_no_pointer(self):
        urls = []

        def fake_fetch_json(url):
            urls.append(url)
            return {"result": "ABORTED"}

        with mock.patch.object(flake_report, "fetch_json", fake_fetch_json):
            fetch = flake_report.make_artifact_fetcher("bucket/logs/job", "456")
            self.assertEqual(fetch("finished.json"), {"result": "ABORTED"})
        self.assertEqual(
            urls, ["https://storage.googleapis.com/bucket/logs/job/456/finished.json"])

    def test_returns_none_without_build_id_or_on_fetch_error(self):
        fetch = flake_report.make_artifact_fetcher("bucket/logs/job", None)
        self.assertIsNone(fetch("finished.json"))

        def no_fetch(url):
            raise AssertionError(f"unexpected fetch of {url}")

        # Resolving the run dir directly must not look up a pointer file
        # for a missing build id or an empty query either.
        with mock.patch.object(flake_report, "fetch_text", no_fetch):
            fetch = flake_report.make_artifact_fetcher(
                "bucket/pr-logs/directory/job", None)
            self.assertIsNone(fetch.resolved_dir())
            fetch = flake_report.make_artifact_fetcher("", "123")
            self.assertIsNone(fetch.resolved_dir())

        def boom(url):
            raise RuntimeError("404")

        with mock.patch.object(flake_report, "fetch_json", boom):
            fetch = flake_report.make_artifact_fetcher("bucket/logs/job", "456")
            self.assertIsNone(fetch("finished.json"))


def rle(values):
    return [{"value": v, "count": 1} for v in values]


class AnalyzeTabTest(unittest.TestCase):
    """analyze_tab with a canned TestGrid table and canned GCS artifacts.

    Six columns, newest first:
      0: aborted run that also left junit errors behind
      1: stale-PR clone failure (no junit)
      2: pre-test PR breakage (junit present, nothing failed, job red)
      3: true infra failure (no junit, clone fine)
      4: real test failure of TestA
      5: green run (TestA passed on a bare retest of column 4's PR)
    """

    TABLE = {
        "query": "kubernetes-ci-logs/pr-logs/directory/job",
        "changelists": ["b0", "b1", "b2", "b3", "b4", "b4"],
        "column_ids": ["\ue000b0", "\ue000b1", "\ue000b2",
                       "\ue000b3", "\ue000b4", "\ue000b5"],
        "timestamps": [600, 500, 400, 300, 200, 100],
        "tests": [
            {"name": "job.Overall", "statuses": rle([12, 12, 12, 12, 12, 1])},
            {"name": "job.Pod", "statuses": rle([12, 12, 12, 12, 12, 1])},
            {"name": "pkg.TestA", "statuses": rle([12, 0, 1, 0, 12, 1])},
            {"name": "pkg.TestB", "statuses": rle([0, 0, 1, 0, 1, 1])},
        ],
    }

    ARTIFACTS = {
        "b0": {"finished.json": {"result": "ABORTED"}},
        "b1": {"finished.json": {"result": "FAILURE"},
               "clone-records.json": [
                   {"failed": True,
                    "commands": [{"output": "Automatic merge failed"}]}]},
        "b2": {"finished.json": {"result": "FAILURE", "revision": "abc"}},
        "b3": {"finished.json": {"result": "FAILURE", "revision": "abc"},
               "clone-records.json": [{"failed": False}]},
        "b4": {"finished.json": {"result": "FAILURE", "revision": "abc"}},
    }

    def analyze(self):
        def fake_fetcher(gcs_query, build_id):
            return lambda name: self.ARTIFACTS.get(build_id, {}).get(name)

        with mock.patch.object(flake_report, "fetch_json",
                               return_value=self.TABLE), \
             mock.patch.object(flake_report, "make_artifact_fetcher",
                               fake_fetcher):
            return flake_report.analyze_tab("dash", "tab", 6)[:3]

    def test_red_runs_split_into_causes(self):
        _, _, infra = self.analyze()
        self.assertEqual(infra["red_runs"], 5)
        self.assertEqual(infra["infra_runs"], 1)
        self.assertEqual(infra["aborted_runs"], 1)
        self.assertEqual(infra["clone_failures"], 1)
        self.assertEqual(infra["pretest_failures"], 1)
        self.assertEqual(infra["total_runs"], 6)
        # The only infra column is 3.
        self.assertEqual(infra["last_failure_ts"], 300)
        # Existing consumers of --json rely on these keys.
        self.assertLessEqual(
            {"tab", "red_runs", "infra_runs", "total_runs",
             "last_failure_ts", "job_history"},
            set(infra))

    def test_aborted_junit_errors_do_not_count_as_flakes(self):
        flaky, consistent, _ = self.analyze()
        self.assertEqual(consistent, [])
        (finding,) = flaky
        self.assertEqual(finding["test"], "pkg.TestA")
        # Column 0 failed inside an aborted run and must not be tallied:
        # only column 4 counts, and the newest real failure is at ts=200.
        self.assertEqual(finding["fails"], 1)
        self.assertEqual(finding["last_failure_ts"], 200)
        self.assertEqual(finding["retest_flips"], 1)

    def test_aborted_pass_does_not_create_a_retest_flip(self):
        # TestP fails on changelist c1 and "passes" only inside the aborted
        # rerun of the same changelist; that pass must not count as a flip.
        table = {
            "query": "kubernetes-ci-logs/pr-logs/directory/job",
            "changelists": ["c1", "c1", "c2"],
            "column_ids": ["\ue000a0", "\ue000a1", "\ue000a2"],
            "timestamps": [300, 200, 100],
            "tests": [
                {"name": "job.Overall", "statuses": rle([12, 12, 1])},
                {"name": "pkg.TestP", "statuses": rle([1, 12, 1])},
                {"name": "pkg.TestQ", "statuses": rle([13, 1, 1])},
            ],
        }
        art = {"a0": {"finished.json": {"result": "ABORTED"}},
               "a1": {"finished.json": {"result": "FAILURE",
                                        "revision": "abc"}}}

        def fake_fetcher(gcs_query, build_id):
            return lambda name: art.get(build_id, {}).get(name)

        with mock.patch.object(flake_report, "fetch_json",
                               return_value=table), \
             mock.patch.object(flake_report, "make_artifact_fetcher",
                               fake_fetcher):
            flaky, consistent, _, _, _ = flake_report.analyze_tab("dash", "tab", 3)
        findings = {f["test"]: f for f in flaky + consistent}
        # TestP: one real failure on a single changelist. Before the fix the
        # aborted rerun's pass counted as a retest flip, promoting it to a
        # reported flake; now it is correctly treated as that PR's own bug.
        self.assertNotIn("pkg.TestP", findings)
        # TestQ: its only flaky cell sits in the aborted column, so it must
        # not be reported at all.
        self.assertNotIn("pkg.TestQ", findings)

    def test_flaky_cell_is_a_test_story_not_pretest_breakage(self):
        # FLAKY_STATUS records a real failure (failed, then passed on a
        # rerun of the same column); a red run whose only failure is a
        # flaky cell must not be reported as pre-test PR breakage.
        table = {
            "query": "kubernetes-ci-logs/pr-logs/directory/job",
            "changelists": ["f0", "f1"],
            "column_ids": ["\ue000f0", "\ue000f1"],
            "timestamps": [200, 100],
            "tests": [
                {"name": "job.Overall", "statuses": rle([12, 1])},
                {"name": "pkg.TestF", "statuses": rle([13, 1])},
            ],
        }
        art = {"f0": {"finished.json": {"result": "FAILURE",
                                        "revision": "abc"}}}

        def fake_fetcher(gcs_query, build_id):
            return lambda name: art.get(build_id, {}).get(name)

        with mock.patch.object(flake_report, "fetch_json",
                               return_value=table), \
             mock.patch.object(flake_report, "make_artifact_fetcher",
                               fake_fetcher):
            _, _, infra, _, _ = flake_report.analyze_tab("dash", "tab", 2)
        self.assertEqual(infra["pretest_failures"], 0)
        self.assertEqual(infra["infra_runs"], 0)

    def test_tab_with_only_job_level_rows_is_not_classified(self):
        # The real row shape of presubmit-test-autogen-up-to-date: the job
        # writes no junit, so TestGrid serves only the Overall and Pod rows.
        # Such a tab reports no infra entry and costs no artifact fetch.
        table = {
            "query": "kubernetes-ci-logs/pr-logs/directory/presubmit-test-autogen-up-to-date",
            "changelists": ["g0", "g1"],
            "column_ids": ["\ue000g0", "\ue000g1"],
            "timestamps": [200, 100],
            "tests": [
                {"name": "presubmit-test-autogen-up-to-date.Overall",
                 "statuses": rle([12, 1])},
                {"name": "presubmit-test-autogen-up-to-date.Pod",
                 "statuses": rle([1, 1])},
            ],
        }
        fetched = []

        def fake_fetcher(gcs_query, build_id):
            return lambda name: fetched.append((build_id, name))

        with mock.patch.object(flake_report, "fetch_json",
                               return_value=table), \
             mock.patch.object(flake_report, "make_artifact_fetcher",
                               fake_fetcher):
            result = flake_report.analyze_tab("dash", "tab", 2)
        self.assertEqual(result, ([], [], None, [], []))
        self.assertEqual(fetched, [])

    def test_gate_failure_on_a_tab_with_a_test_row_is_pretest_breakage(self):
        # When TestGrid also serves a test row for the gate's tab, red runs
        # are classified: the run whose build log ends with the gate's error
        # is the PR's breakage, and the run with no such line stays infra.
        table = {
            "query": "kubernetes-ci-logs/pr-logs/directory/presubmit-test-autogen-up-to-date",
            "changelists": ["g0", "g1", "g2"],
            "column_ids": ["\ue000g0", "\ue000g1", "\ue000g2"],
            "timestamps": [300, 200, 100],
            "tests": [
                {"name": "presubmit-test-autogen-up-to-date.Overall",
                 "statuses": rle([12, 12, 1])},
                {"name": "presubmit-test-autogen-up-to-date.Pod",
                 "statuses": rle([1, 1, 1])},
                {"name": "pkg.TestStray", "statuses": rle([0, 0, 1])},
            ],
        }
        finished = {"result": "FAILURE", "revision": "abc"}
        clone = [{"refs": {"repo": "agent-sandbox"}}]
        art = {
            "g0": {"finished.json": finished, "clone-records.json": clone,
                   "build-log.txt": "ERROR: Generated files out-of-date. "
                                    "Please run 'dev/tools/fix-api-docs'\n"},
            "g1": {"finished.json": finished, "clone-records.json": clone,
                   "build-log.txt": "signal: killed\n"},
        }

        def fake_fetcher(gcs_query, build_id):
            return lambda name: art.get(build_id, {}).get(name)

        with mock.patch.object(flake_report, "fetch_json",
                               return_value=table), \
             mock.patch.object(flake_report, "make_artifact_fetcher",
                               fake_fetcher):
            _, _, infra, _, _ = flake_report.analyze_tab("dash", "tab", 3)
        self.assertEqual(
            (infra["red_runs"], infra["pretest_failures"], infra["infra_runs"]),
            (2, 1, 1))

    def test_render_report_calls_out_benign_red_runs(self):
        flaky, consistent, infra = self.analyze()
        report = flake_report.render_report("dash", flaky, consistent, [infra], 6)
        self.assertIn("1 red run(s) were stale-PR clone failures (rebase needed)",
                      report)
        self.assertIn("pre-test PR breakage", report)
        self.assertIn("were aborted", report)
        self.assertIn("1 of 5 red runs", report)

    def test_fetch_outage_does_not_file_an_infra_issue_or_suggest_rebasing(self):
        # Replace the only infra failure with a failed fetch, and the stale
        # PR with a canceled run so there is no reason to suggest a rebase.
        replacement = {
            "b1": {"finished.json": {"result": "ABORTED"}},
            "b3": {"clone-records.json": [failed_fetch(503)]},
        }
        with mock.patch.dict(self.ARTIFACTS, replacement):
            _, _, infra = self.analyze()
        self.assertEqual(infra["infra_runs"], 0)
        self.assertEqual(infra["last_failure_ts"], 0)
        self.assertEqual(infra["clone_fetch_failures"], 1)
        report = flake_report.render_report("dash", [], [], [infra], 6)
        self.assertIn("1 red run(s) failed during git fetch", report)
        self.assertNotIn("rebase needed", report)
        with mock.patch.object(flake_report, "list_issues", return_value=[]):
            self.assertEqual(flake_report.update_issues("org/repo", [], [infra],
                                                       dry_run=True), [])


class ShouldSkipForClosedTest(unittest.TestCase):
    # 2026-01-02T00:00:00Z in ms since epoch.
    CLOSED_AT = "2026-01-02T00:00:00Z"
    CLOSED_MS = 1767312000000

    def test_skips_when_last_failure_predates_close(self):
        self.assertTrue(flake_report.should_skip_for_closed(
            self.CLOSED_AT, self.CLOSED_MS - 1))

    def test_skips_when_last_failure_equals_close(self):
        # A failure at the close instant was visible to the closer.
        self.assertTrue(flake_report.should_skip_for_closed(
            self.CLOSED_AT, self.CLOSED_MS))

    def test_files_when_failure_is_newer_than_close(self):
        self.assertFalse(flake_report.should_skip_for_closed(
            self.CLOSED_AT, self.CLOSED_MS + 1))

    def test_files_when_close_time_missing_or_unparsable(self):
        # Without a provable close time the tool must not suppress.
        self.assertFalse(flake_report.should_skip_for_closed(None, 100))
        self.assertFalse(flake_report.should_skip_for_closed("", 100))
        self.assertFalse(flake_report.should_skip_for_closed("garbage", 100))


class FindClosedIssueTest(unittest.TestCase):
    MARKER = "<!-- flake-report:test=pkg.TestA -->"

    def test_matches_marker_only_not_title(self):
        issues = [
            {"number": 1, "title": "[FLAKE] TestA (tab)", "body": "no marker",
             "closedAt": "2026-01-05T00:00:00Z"},
            {"number": 2, "body": f"{self.MARKER}\nbody",
             "closedAt": "2026-01-01T00:00:00Z"},
        ]
        self.assertEqual(
            flake_report.find_closed_issue(issues, self.MARKER)["number"], 2)

    def test_picks_most_recently_closed_match(self):
        issues = [
            {"number": 1, "body": f"{self.MARKER}",
             "closedAt": "2026-01-01T00:00:00Z"},
            {"number": 2, "body": f"{self.MARKER}",
             "closedAt": "2026-02-01T00:00:00Z"},
        ]
        self.assertEqual(
            flake_report.find_closed_issue(issues, self.MARKER)["number"], 2)

    def test_none_when_no_match(self):
        self.assertIsNone(flake_report.find_closed_issue([], self.MARKER))


class UpdateIssuesClosedDedupTest(unittest.TestCase):
    """update_issues with a stubbed gh: closed issues suppress re-filing
    until a failure newer than the close appears."""

    CLOSED_AT = "2026-01-02T00:00:00Z"
    CLOSED_MS = 1767312000000

    def gh_stub(self, closed_issues):
        calls = []

        def fake_gh(*args, input_text=None):
            calls.append(args)
            if args[:2] == ("issue", "list"):
                state = args[args.index("--state") + 1]
                return json.dumps(closed_issues if state == "closed" else [])
            return ""

        return fake_gh, calls

    def flaky_finding(self, last_failure_ts):
        return {
            "test": "pkg.TestA", "short": "TestA", "tabs": ["tab"],
            "fails": 3, "passes": 7, "retest_flips": 1, "flaky_cells": 0,
            "distinct_changelists": 3, "last_failure_ts": last_failure_ts,
            "job_histories": ["https://prow.k8s.io/job-history/x"],
        }

    def infra_finding(self, last_failure_ts):
        return {
            "tab": "tab", "red_runs": 4, "infra_runs": 2, "aborted_runs": 0,
            "clone_failures": 0, "pretest_failures": 0, "total_runs": 9,
            "last_failure_ts": last_failure_ts,
            "job_history": "https://prow.k8s.io/job-history/x",
        }

    def closed_issue(self, marker):
        return [{"number": 42, "body": f"{marker}\nold body",
                 "closedAt": self.CLOSED_AT}]

    def test_closed_issue_suppresses_refile_of_stale_failures(self):
        marker = "<!-- flake-report:test=pkg.TestA -->"
        fake_gh, calls = self.gh_stub(self.closed_issue(marker))
        with mock.patch.object(flake_report, "gh", fake_gh):
            actions = flake_report.update_issues(
                "org/repo", [self.flaky_finding(self.CLOSED_MS - 1000)],
                [], dry_run=False)
        self.assertEqual(
            actions,
            ["skip (closed #42, no failures since close): TestA"])
        self.assertNotIn("create", {c[1] for c in calls})

    def test_newer_failure_refiles_and_links_prior_issue(self):
        marker = "<!-- flake-report:test=pkg.TestA -->"
        fake_gh, calls = self.gh_stub(self.closed_issue(marker))
        with mock.patch.object(flake_report, "gh", fake_gh):
            actions = flake_report.update_issues(
                "org/repo", [self.flaky_finding(self.CLOSED_MS + 1000)],
                [], dry_run=False)
        self.assertEqual(actions, ["create: [FLAKE] TestA"])
        (create,) = [c for c in calls if c[:2] == ("issue", "create")]
        body = create[create.index("--body") + 1]
        self.assertIn("Previously tracked in #42", body)
        self.assertIn(marker, body)

    def test_no_closed_match_files_as_before(self):
        fake_gh, calls = self.gh_stub([])
        with mock.patch.object(flake_report, "gh", fake_gh):
            actions = flake_report.update_issues(
                "org/repo", [self.flaky_finding(500)], [], dry_run=False)
        self.assertEqual(actions, ["create: [FLAKE] TestA"])
        (create,) = [c for c in calls if c[:2] == ("issue", "create")]
        self.assertNotIn("Previously tracked", create[create.index("--body") + 1])

    def test_infra_issue_not_filed_when_runs_are_unclassified(self):
        fake_gh, calls = self.gh_stub([])
        finding = dict(self.infra_finding(900), unknown_runs=2)
        with mock.patch.object(flake_report, "gh", fake_gh):
            actions = flake_report.update_issues("o/r", [], [finding], dry_run=False)
        self.assertEqual(actions, [
            "skip (2 red run(s) unclassified, artifacts unreachable): infra tab"])
        self.assertEqual([c for c in calls if c[1] in ("create", "edit")], [])

    def test_infra_closed_issue_suppresses_refile(self):
        marker = "<!-- flake-report:infra-tab=tab -->"
        fake_gh, calls = self.gh_stub(self.closed_issue(marker))
        with mock.patch.object(flake_report, "gh", fake_gh):
            actions = flake_report.update_issues(
                "org/repo", [], [self.infra_finding(self.CLOSED_MS - 1000)],
                dry_run=False)
        self.assertEqual(
            actions,
            ["skip (closed #42, no failures since close): infra tab"])
        self.assertNotIn("create", {c[1] for c in calls})

    def test_infra_newer_failure_refiles_with_lineage(self):
        marker = "<!-- flake-report:infra-tab=tab -->"
        fake_gh, calls = self.gh_stub(self.closed_issue(marker))
        with mock.patch.object(flake_report, "gh", fake_gh):
            actions = flake_report.update_issues(
                "org/repo", [], [self.infra_finding(self.CLOSED_MS + 1000)],
                dry_run=False)
        self.assertEqual(
            actions,
            ["create: [FLAKE] tab: infra failures before tests ran"])
        (create,) = [c for c in calls if c[:2] == ("issue", "create")]
        self.assertIn("Previously tracked in #42",
                      create[create.index("--body") + 1])

    def test_open_issue_still_takes_precedence_over_closed(self):
        # An open issue for the marker means the closed-issue logic never
        # runs: the open issue is updated (or skipped) exactly as before.
        marker = "<!-- flake-report:test=pkg.TestA -->"
        open_issue = [{
            "number": 7, "title": "[FLAKE] TestA (tab)",
            "body": f"{marker}\n<!-- last-reported-failure=1 -->",
        }]
        calls = []

        def fake_gh(*args, input_text=None):
            calls.append(args)
            if args[:2] == ("issue", "list"):
                state = args[args.index("--state") + 1]
                return json.dumps(
                    self.closed_issue(marker) if state == "closed"
                    else open_issue)
            return ""

        with mock.patch.object(flake_report, "gh", fake_gh):
            actions = flake_report.update_issues(
                "org/repo", [self.flaky_finding(self.CLOSED_MS - 1000)],
                [], dry_run=False)
        self.assertEqual(actions, ["update #7: TestA"])


if __name__ == "__main__":
    unittest.main()


class FalsePositiveFilterTest(unittest.TestCase):
    """The filters that keep breakage, not flakiness, out of flake counts."""

    QUERY = "kubernetes-ci-logs/pr-logs/directory/job"

    def analyze(self, table, artifacts, pr_files=None, dirs=None):
        fetched = []

        def fake_fetcher(gcs_query, build_id):
            def fetch(name):
                fetched.append((build_id, name))
                return artifacts.get(build_id, {}).get(name)
            fetch.resolved_dir = lambda: (dirs or {}).get(build_id)
            return fetch

        with mock.patch.object(flake_report, "fetch_json", return_value=table), \
             mock.patch.object(flake_report, "make_artifact_fetcher", fake_fetcher):
            result = flake_report.analyze_tab("dash", "tab", 10, pr_files)
        return result, fetched

    def test_unreachable_artifacts_exclude_the_column_everywhere(self):
        # Column 0 is red with TestA failing but its artifacts cannot be
        # fetched; column 1 is a real infra run. Column 0 must neither count
        # as infra nor make TestA look flaky (it may have been aborted).
        table = {
            "query": self.QUERY,
            "changelists": ["b0", "b1", "b2", "b3"],
            "column_ids": ["b0", "b1", "b2", "b3"],
            "timestamps": [400, 300, 200, 100],
            "tests": [
                {"name": "job.Overall", "statuses": rle([12, 12, 1, 1])},
                {"name": "pkg.TestA", "statuses": rle([12, 0, 1, 1])},
            ],
        }
        artifacts = {"b1": {"finished.json": {"result": "FAILURE", "revision": "x"},
                            "clone-records.json": [{"failed": False}]}}

        def fake_fetcher(gcs_query, build_id):
            def fetch(name):
                if build_id == "b0":
                    raise flake_report.FetchUnavailable("dns")
                return artifacts.get(build_id, {}).get(name)
            fetch.resolved_dir = lambda: None
            return fetch
        with mock.patch.object(flake_report, "fetch_json", return_value=table), \
             mock.patch.object(flake_report, "make_artifact_fetcher", fake_fetcher):
            flaky, consistent, infra, pr_local, _ = flake_report.analyze_tab("dash", "tab", 4)
        self.assertEqual((flaky, consistent, pr_local), ([], [], []))
        self.assertEqual((infra["infra_runs"], infra["unknown_runs"], infra["red_runs"]), (1, 1, 2))
        report = flake_report.render_report("dash", [], [], [infra], 4)
        self.assertIn("1 red run(s) could not be classified", report)

    def test_aborted_run_with_green_overall_does_not_count(self):
        # Column 0: run aborted mid-suite; Overall never went red but TestA
        # carries the junit error. Column 1: clean pass with no failing cell
        # (must not cost an artifact fetch). Column 2: a real failure.
        table = {
            "query": self.QUERY,
            "changelists": ["b0", "b1", "b2"],
            "column_ids": ["b0", "b1", "b2"],
            "timestamps": [300, 200, 100],
            "tests": [
                {"name": "job.Overall", "statuses": rle([1, 1, 12])},
                {"name": "pkg.TestA", "statuses": rle([12, 1, 12])},
            ],
        }
        artifacts = {"b0": {"finished.json": {"result": "aborted"}},
                     "b2": {"finished.json": {"result": "FAILURE", "revision": "x"}}}
        (flaky, consistent, infra, pr_local, _), fetched = self.analyze(table, artifacts)
        self.assertEqual(flaky, [])
        # One failing column on one changelist with a pass in the window is
        # neither flaky nor consistent; nothing is reported.
        self.assertEqual(consistent, [])
        self.assertEqual(pr_local, [])
        self.assertNotIn("b1", {b for b, _ in fetched})
        # Infra accounting still counts only red-Overall columns.
        self.assertEqual(infra["red_runs"], 1)
        self.assertEqual(infra["aborted_runs"], 0)

    def test_suite_wide_failure_is_excluded_per_suite(self):
        # 80 Go rows and 10 pytest rows. Column 0 fails every pytest row
        # (100% of that suite, 11% of the lane); column 1 fails 2 Go rows.
        # Columns 2-3 are green so the Go rows look flaky across two PRs.
        go = [{"name": f"pkg.TestGo{i}", "statuses": rle([1, 12 if i < 2 else 1, 1, 1])}
              for i in range(80)]
        py = [{"name": f"pytest.test_py{i}", "statuses": rle([12, 1, 1, 1])}
              for i in range(10)]
        table = {
            "query": self.QUERY,
            "changelists": ["b0", "b1", "b2", "b3"],
            "column_ids": ["b0", "b1", "b2", "b3"],
            "timestamps": [400, 300, 200, 100],
            "tests": [{"name": "job.Overall", "statuses": rle([12, 12, 1, 1])}] + go + py,
        }
        artifacts = {b: {"finished.json": {"result": "FAILURE", "revision": "x"}}
                     for b in ("b0", "b1")}
        dirs = {"b0": "https://x/pr-logs/pull/o_r/10/job/b0",
                "b1": "https://x/pr-logs/pull/o_r/11/job/b1"}
        (flaky, consistent, _, pr_local, _), _ = self.analyze(table, artifacts, dirs=dirs)
        names = {f["test"] for f in flaky}
        self.assertFalse(any(n.startswith("pytest.") for n in names), names)
        self.assertEqual(consistent, [])
        self.assertEqual(pr_local, [])
        # The Go rows failing in column 1 only ever failed on one PR, so
        # they are not flaky either; but they were counted (not excluded).
        self.assertEqual(names, set())

    def test_setup_errors_across_a_suite_are_a_harness_failure(self):
        # Three pytest rows, two of which fail in column 0 with fixture
        # setup errors; under the size threshold, but the messages say the
        # harness broke, not the tests.
        table = {
            "query": self.QUERY,
            "changelists": ["b0", "b1", "b2"],
            "column_ids": ["b0", "b1", "b2"],
            "timestamps": [300, 200, 100],
            "tests": [
                {"name": "job.Overall", "statuses": rle([12, 1, 1])},
                {"name": "pytest.test_a", "statuses": rle([12, 1, 1]),
                 "messages": ['failed on setup with "TimeoutError"', "", ""]},
                {"name": "pytest.test_b", "statuses": rle([12, 1, 1]),
                 "messages": ['failed on setup with "TimeoutError"', "", ""]},
                {"name": "pytest.test_c", "statuses": rle([1, 1, 1])},
            ],
        }
        artifacts = {"b0": {"finished.json": {"result": "FAILURE", "revision": "x"}}}
        (flaky, consistent, _, pr_local, _), _ = self.analyze(table, artifacts)
        self.assertEqual((flaky, consistent, pr_local), ([], [], []))

    def test_pr_touching_test_sources_is_not_a_flake(self):
        table = {
            "query": self.QUERY,
            "changelists": ["b0", "b1", "b2", "b3", "b4"],
            "column_ids": ["b0", "b1", "b2", "b3", "b4"],
            "timestamps": [500, 400, 300, 200, 100],
            "tests": [
                {"name": "job.Overall", "statuses": rle([12, 12, 1, 1, 1])},
                {"name": "pytest.test_x", "statuses": rle([12, 12, 1, 1, 1])},
            ],
        }
        artifacts = {b: {"finished.json": {"result": "FAILURE", "revision": "x"}}
                     for b in ("b0", "b1")}
        dirs = {"b0": "https://x/pr-logs/pull/o_r/4242/job/b0",
                "b1": "https://x/pr-logs/pull/o_r/4343/job/b1"}
        calls = []

        def pr_files(pr):
            calls.append(pr)
            return {"4242": ["test/e2e/clients/python/conftest.py"],
                    "4343": ["README.md"]}[pr]

        (flaky, consistent, _, pr_local, _), _ = self.analyze(
            table, artifacts, pr_files=pr_files, dirs=dirs)
        # 4242 touched the harness: excluded. 4343 did not: counted. One
        # genuine failure on one PR with a pass is not flaky.
        self.assertEqual(flaky, [])
        self.assertEqual(consistent, [])
        self.assertEqual(pr_local, [])
        self.assertEqual(sorted(calls), ["4242", "4343"])

        # Both PRs touching the harness: everything is PR-local.
        (flaky, consistent, _, pr_local, _), _ = self.analyze(
            table, artifacts, dirs=dirs,
            pr_files=lambda pr: ["test/e2e/clients/python/conftest.py"])
        self.assertEqual(flaky, [])
        self.assertEqual([p["reason"] for p in pr_local], ["pr-touches-test-sources"])
        self.assertEqual(pr_local[0]["runs"], 2)

        # Without a lookup (--no-pr-files) both failures count and two
        # distinct PRs make it flaky; the counter stays at zero.
        (flaky, _, _, _, _), _ = self.analyze(table, artifacts, dirs=dirs)
        (finding,) = flaky
        self.assertEqual(finding["self_regression_cols"], 0)
        self.assertEqual(finding["distinct_changelists"], 2)

    def test_pytest_failure_in_an_integration_suite_is_pr_local(self):
        # A pytest test lives in an integration, example or dev tooling
        # suite as often as in the SDK; a PR adding a failing test there is
        # its own regression, not main-wide breakage (2026-10-31: two stacked
        # PRs adding clients/integrations/harbor were reported as
        # consistently failing).
        table = {
            "query": self.QUERY,
            "changelists": ["b0", "b1", "b2"],
            "column_ids": ["b0", "b1", "b2"],
            "timestamps": [300, 200, 100],
            "tests": [
                {"name": "job.Overall", "statuses": rle([12, 12, 1])},
                {"name": "pytest.test_start_exec_files_stop_lifecycle",
                 "statuses": rle([12, 12, 1])},
            ],
        }
        artifacts = {b: {"finished.json": {"result": "FAILURE", "revision": "x"}}
                     for b in ("b0", "b1")}
        dirs = {"b0": "https://x/pr-logs/pull/o_r/2125/job/b0",
                "b1": "https://x/pr-logs/pull/o_r/2126/job/b1"}
        files = {"2125": ["clients/integrations/harbor/tests/unit/test_environment.py"],
                 "2126": ["examples/harbor/README.md"]}
        (flaky, consistent, _, pr_local, _), _ = self.analyze(
            table, artifacts, dirs=dirs, pr_files=lambda pr: files[pr])
        self.assertEqual(flaky, [])
        self.assertEqual(consistent, [])
        self.assertEqual([p["reason"] for p in pr_local], ["pr-touches-test-sources"])
        self.assertEqual(pr_local[0]["runs"], 2)

    def test_distinct_changelists_counts_prs_not_builds(self):
        # Three pushes of the same PR each failed TestA; a fourth column
        # from another PR passed. Build IDs differ, the PR does not.
        table = {
            "query": self.QUERY,
            "changelists": ["b0", "b1", "b2", "b3"],
            "column_ids": ["b0", "b1", "b2", "b3"],
            "timestamps": [400, 300, 200, 100],
            "tests": [
                {"name": "job.Overall", "statuses": rle([12, 12, 12, 1])},
                {"name": "pkg.TestA", "statuses": rle([12, 12, 12, 1])},
                {"name": "pkg.TestB", "statuses": rle([1, 1, 1, 1])},
            ],
        }
        artifacts = {b: {"finished.json": {"result": "FAILURE", "revision": "x"}}
                     for b in ("b0", "b1", "b2")}
        dirs = {b: "https://x/pr-logs/pull/o_r/77/job/" + b for b in ("b0", "b1", "b2")}
        (flaky, consistent, _, pr_local, _), _ = self.analyze(table, artifacts, dirs=dirs)
        self.assertEqual(flaky, [])
        # Three pushes of one PR: PR-local, not "failing at head", even
        # though the test passed on another PR earlier in the window.
        self.assertEqual(consistent, [])
        self.assertEqual([(p["test"], p["reason"]) for p in pr_local],
                         [("pkg.TestA", "failing-only-on-one-pr")])

    def test_outage_columns_do_not_count_as_consecutive_failures(self):
        # Columns 0-2 are lane-wide outages (every row fails); only column 3
        # is a genuine single-PR failure of TestA, and column 4 passed. The
        # outages must not make TestA look consistently failing at head.
        rows = [{"name": f"pkg.Test{c}", "statuses": rle([12, 12, 12, 1, 1])}
                for c in "BCD"]
        table = {
            "query": self.QUERY,
            "changelists": ["b0", "b1", "b2", "b3", "b4"],
            "column_ids": ["b0", "b1", "b2", "b3", "b4"],
            "timestamps": [500, 400, 300, 200, 100],
            "tests": [
                {"name": "job.Overall", "statuses": rle([12, 12, 12, 12, 1])},
                {"name": "pkg.TestA", "statuses": rle([12, 12, 12, 12, 1])},
            ] + rows,
        }
        artifacts = {b: {"finished.json": {"result": "FAILURE", "revision": "x"}}
                     for b in ("b0", "b1", "b2", "b3")}
        dirs = {b: f"https://x/pr-logs/pull/o_r/{n}/job/{b}"
                for n, b in enumerate(("b0", "b1", "b2", "b3"), start=1)}
        (flaky, consistent, _, pr_local, _), _ = self.analyze(table, artifacts, dirs=dirs)
        self.assertEqual(flaky, [])
        # The three outage columns span three PRs, so the lane itself is
        # reported as broken. TestA is not.
        self.assertEqual([f["test"] for f in consistent], ["tab.Overall"])
        self.assertEqual(pr_local, [])

    def breakage_table(self, statuses):
        ids = [f"b{i}" for i in range(len(statuses))]
        table = {
            "query": self.QUERY,
            "changelists": ids,
            "column_ids": ids,
            "timestamps": [100 * (len(ids) - i) for i in range(len(ids))],
            "tests": [
                {"name": "job.Overall",
                 "statuses": rle([12 if s == 12 else 1 for s in statuses])},
                {"name": "pytest.test_capabilities", "statuses": rle(statuses)},
                {"name": "pytest.test_other", "statuses": rle([1] * len(ids))},
            ],
        }
        artifacts = {b: {"finished.json": {"result": "FAILURE", "revision": "x"}}
                     for b, s in zip(ids, statuses) if s == 12}
        return table, artifacts, ids

    def test_breakage_at_head_survives_the_self_regression_filter(self):
        # 2026-12-03: a dependency release broke one pytest test on every PR.
        # Each failing PR changed something under examples/ or clients/, so
        # the self-regression filter dropped the columns one PR at a time
        # and reported the one that was left as that PR's own bug.
        table, artifacts, ids = self.breakage_table([12, 12, 12, 12, 1, 1])
        dirs = {b: f"https://x/pr-logs/pull/o_r/{n}/job/{b}"
                for b, n in zip(ids, (10, 11, 12, 10, 13, 14))}
        files = {"10": ["examples/a/README.md"], "11": ["clients/python/x.py"],
                 "12": ["examples/b/README.md"], "13": ["README.md"],
                 "14": ["README.md"]}
        (flaky, consistent, _, pr_local, _), _ = self.analyze(
            table, artifacts, dirs=dirs, pr_files=lambda pr: files[pr])
        self.assertEqual(flaky, [])
        self.assertEqual(pr_local, [])
        (finding,) = consistent
        self.assertEqual(finding["test"], "pytest.test_capabilities")
        self.assertEqual(finding["distinct_changelists"], 3)
        self.assertEqual(finding["self_regression_cols"], 0)

    def test_a_fix_in_flight_does_not_end_breakage_at_head(self):
        # The PR that fixes the test passes while main is still broken for
        # every other PR. Its pass is the newest result in one case and sits
        # inside the streak in the other.
        for statuses, prs in (
                ([1, 12, 12, 12, 1], (99, 10, 11, 12, 13)),
                ([12, 1, 12, 12, 1], (10, 99, 11, 12, 13))):
            table, artifacts, ids = self.breakage_table(statuses)
            dirs = {b: f"https://x/pr-logs/pull/o_r/{n}/job/{b}"
                    for b, n in zip(ids, prs)}
            files = {"99": ["clients/integrations/harbor/tests/unit/test_environment.py"]}
            (flaky, consistent, _, pr_local, recovered), _ = self.analyze(
                table, artifacts, dirs=dirs,
                pr_files=lambda pr: files.get(pr, ["examples/a/README.md"]))
            self.assertEqual([f["test"] for f in consistent],
                             ["pytest.test_capabilities"], statuses)
            self.assertEqual((flaky, pr_local, recovered), ([], [], []), statuses)

        # After the fix merges, other PRs pass too. The breakage is listed
        # as recovered, and the fix PR's pass inside the streak still does
        # not split it. The newest passing PR changes examples/, which does
        # not make it the fix.
        table, artifacts, ids = self.breakage_table([1, 1, 12, 1, 12, 12, 1])
        dirs = {b: f"https://x/pr-logs/pull/o_r/{n}/job/{b}"
                for b, n in zip(ids, (20, 21, 10, 99, 11, 12, 13))}
        (flaky, consistent, _, pr_local, recovered), _ = self.analyze(
            table, artifacts, dirs=dirs,
            pr_files=lambda pr: files.get(pr, ["examples/a/README.md"]))
        self.assertEqual((flaky, consistent, pr_local), ([], [], []))
        (finding,) = recovered
        self.assertEqual((finding["test"], finding["distinct_changelists"]),
                         ("pytest.test_capabilities", 3))

        # Two passes of the fix PR inside the streak do not thin the
        # breakage window into a flake.
        table, artifacts, ids = self.breakage_table([1, 1, 12, 1, 12, 1, 12, 1])
        dirs = {b: f"https://x/pr-logs/pull/o_r/{n}/job/{b}"
                for b, n in zip(ids, (20, 21, 10, 99, 11, 99, 12, 13))}
        (flaky, consistent, _, pr_local, recovered), _ = self.analyze(
            table, artifacts, dirs=dirs,
            pr_files=lambda pr: files.get(pr, ["examples/a/README.md"]))
        self.assertEqual((flaky, consistent, pr_local), ([], [], []))
        self.assertEqual([f["test"] for f in recovered],
                         ["pytest.test_capabilities"])

        # One unrelated older failure does not turn the cleared breakage
        # into a flake. PR 17 leaves the test's tree alone, so the
        # self-regression filter keeps its failure.
        table, artifacts, ids = self.breakage_table(
            [1, 1, 12, 12, 12, 1, 1, 1, 1, 12, 1])
        dirs = {b: f"https://x/pr-logs/pull/o_r/{n}/job/{b}"
                for b, n in zip(ids, (20, 21, 10, 11, 12, 13, 14, 15, 16, 17, 18))}
        files = {"17": ["docs/a.md"]}
        (flaky, consistent, _, pr_local, recovered), _ = self.analyze(
            table, artifacts, dirs=dirs,
            pr_files=lambda pr: files.get(pr, ["examples/a/README.md"]))
        self.assertEqual((flaky, consistent, pr_local), ([], [], []))
        self.assertEqual([f["test"] for f in recovered],
                         ["pytest.test_capabilities"])
        # Two older failures of that one PR change nothing. Older failures
        # on two PRs, or on PRs that cannot be resolved, get the usual flake
        # check.
        statuses = [1, 1, 12, 12, 12, 1, 1, 12, 1, 1, 12, 1]
        files = {"17": ["docs/a.md"], "19": ["docs/a.md"]}
        for older, expected in (((17, 17), "recovered"), ((17, 19), "flaky"),
                                ((None, None), "flaky")):
            table, artifacts, ids = self.breakage_table(statuses)
            prs = (20, 21, 10, 11, 12, 13, 14, older[0], 15, 16, older[1], 18)
            dirs = {b: f"https://x/pr-logs/pull/o_r/{n}/job/{b}"
                    for b, n in zip(ids, prs) if n is not None}
            (flaky, _, _, _, recovered), _ = self.analyze(
                table, artifacts, dirs=dirs,
                pr_files=lambda pr: files.get(pr, ["examples/a/README.md"]))
            got = {"flaky": [f["test"] for f in flaky],
                   "recovered": [f["test"] for f in recovered]}
            self.assertEqual(got[expected], ["pytest.test_capabilities"], older)
            self.assertEqual(sum(map(len, got.values())), 1, older)

    def test_failures_older_than_the_streak_are_still_filtered(self):
        # Three PRs fail at head. Before that, PR 14 failed twice on its
        # own change, with an unrelated PR passing in between.
        table, artifacts, ids = self.breakage_table([12, 12, 12, 1, 12, 1, 12, 1])
        dirs = {b: f"https://x/pr-logs/pull/o_r/{n}/job/{b}"
                for b, n in zip(ids, (10, 11, 12, 20, 14, 21, 14, 22))}
        files = {"20": ["README.md"], "21": ["README.md"], "22": ["README.md"]}
        (_, consistent, _, _, _), _ = self.analyze(
            table, artifacts, dirs=dirs,
            pr_files=lambda pr: files.get(pr, ["examples/a/x.py"]))
        (finding,) = consistent
        self.assertEqual((finding["distinct_changelists"],
                          finding["self_regression_cols"]), (3, 2))

    def test_a_pass_on_an_unrelated_pr_ends_the_streak(self):
        # Same shape, but the passing PR does not touch the test's tree, so
        # the test is not broken at head and the filter applies as before.
        table, artifacts, ids = self.breakage_table([12, 1, 12, 12, 1])
        dirs = {b: f"https://x/pr-logs/pull/o_r/{n}/job/{b}"
                for b, n in zip(ids, (10, 99, 11, 12, 13))}
        files = {"99": ["README.md"]}
        (flaky, consistent, _, pr_local, _), _ = self.analyze(
            table, artifacts, dirs=dirs,
            pr_files=lambda pr: files.get(pr, ["examples/a/README.md"]))
        self.assertEqual(consistent, [])
        self.assertEqual(flaky, [])
        self.assertEqual([p["reason"] for p in pr_local], ["pr-touches-test-sources"])

    def test_a_new_test_failing_on_a_stack_of_prs_stays_pr_local(self):
        # Three stacked PRs add the same failing test. It never passed, so
        # it is not breakage at head however many PRs carry it.
        table, artifacts, ids = self.breakage_table([12, 12, 12, 0, 0])
        dirs = {b: f"https://x/pr-logs/pull/o_r/{n}/job/{b}"
                for b, n in zip(ids, (10, 11, 12, 13, 14))}
        (flaky, consistent, _, pr_local, _), _ = self.analyze(
            table, artifacts, dirs=dirs,
            pr_files=lambda pr: ["clients/integrations/new/tests/test_new.py"])
        self.assertEqual((flaky, consistent), ([], []))
        self.assertEqual([(p["reason"], p["runs"]) for p in pr_local],
                         [("pr-touches-test-sources", 3)])

    def test_flaky_cell_follows_the_same_exclusions_as_a_failure(self):
        # 2026-12-04: test_health_check exists in two pytest suites. A
        # dependency release failed one copy and 81 other tests in each run,
        # TestGrid merged the two copies into a flaky cell, and the report
        # filed the test as a flake with failures "across 0 PR(s)".
        broken = [{"name": f"pytest.test_api{i}", "statuses": rle([12, 12, 1, 1])}
                  for i in range(25)]
        healthy = [{"name": f"pytest.test_sdk{i}", "statuses": rle([1, 1, 1, 1])}
                   for i in range(400)]
        table = {
            "query": self.QUERY,
            "changelists": ["b0", "b1", "b2", "b3"],
            "column_ids": ["b0", "b1", "b2", "b3"],
            "timestamps": [400, 300, 200, 100],
            "tests": [
                {"name": "job.Overall", "statuses": rle([12, 12, 1, 1])},
                {"name": "pytest.test_health_check", "statuses": rle([13, 13, 1, 1])},
            ] + broken + healthy,
        }
        artifacts = {b: {"finished.json": {"result": "FAILURE", "revision": "x"}}
                     for b in ("b0", "b1")}
        dirs = {"b0": "https://x/pr-logs/pull/o_r/10/job/b0",
                "b1": "https://x/pr-logs/pull/o_r/11/job/b1"}
        # 25 failing tests are far below a quarter of the 426 pytest rows.
        # They are still a broken suite, so both columns are excluded and
        # the flaky cells in them do not count, although they span two PRs.
        (flaky, consistent, _, pr_local, _), _ = self.analyze(
            table, artifacts, dirs=dirs, pr_files=lambda pr: ["README.md"])
        self.assertEqual((flaky, consistent, pr_local), ([], [], []))
        # Without the pytest threshold the columns count, and the cells are
        # reported.
        with mock.patch.object(flake_report, "PYTEST_MASS_FAILURE_TESTS", 10**6):
            (flaky, _, _, _, _), _ = self.analyze(
                table, artifacts, dirs=dirs, pr_files=lambda pr: ["README.md"])
        self.assertIn("pytest.test_health_check", {f["test"] for f in flaky})

    def test_pytest_mass_failure_counts_tests_not_parametrized_cases(self):
        # One parametrized test with 25 cases fails on two PRs and passes on
        # three others. That is one flaky test, not a broken suite.
        cases = [{"name": f"pytest.test_param[case{i}]", "statuses": rle([12, 1, 12, 1, 1])}
                 for i in range(25)]
        healthy = [{"name": f"pytest.test_sdk{i}", "statuses": rle([1, 1, 1, 1, 1])}
                   for i in range(400)]
        table = {
            "query": self.QUERY,
            "changelists": ["b0", "b1", "b2", "b3", "b4"],
            "column_ids": ["b0", "b1", "b2", "b3", "b4"],
            "timestamps": [500, 400, 300, 200, 100],
            "tests": [{"name": "job.Overall", "statuses": rle([12, 1, 12, 1, 1])}]
            + cases + healthy,
        }
        artifacts = {b: {"finished.json": {"result": "FAILURE", "revision": "x"}}
                     for b in ("b0", "b2")}
        dirs = {"b0": "https://x/pr-logs/pull/o_r/10/job/b0",
                "b2": "https://x/pr-logs/pull/o_r/11/job/b2"}
        (flaky, consistent, _, _, _), _ = self.analyze(table, artifacts, dirs=dirs)
        self.assertEqual(len(flaky), 25)
        self.assertEqual(consistent, [])

    def test_go_subtests_are_not_a_pytest_mass_failure(self):
        # A Go test with 20 subtests fails on two PRs in a package of 121
        # rows. The pytest threshold does not apply to Go packages.
        subtests = [{"name": f"pkg.TestBig/case{i}", "statuses": rle([12, 1, 12, 1, 1])}
                    for i in range(20)]
        others = [{"name": f"pkg.TestOther{i}", "statuses": rle([1, 1, 1, 1, 1])}
                  for i in range(100)]
        table = {
            "query": self.QUERY,
            "changelists": ["b0", "b1", "b2", "b3", "b4"],
            "column_ids": ["b0", "b1", "b2", "b3", "b4"],
            "timestamps": [500, 400, 300, 200, 100],
            "tests": [{"name": "job.Overall", "statuses": rle([12, 1, 12, 1, 1])},
                      {"name": "pkg.TestBig", "statuses": rle([12, 1, 12, 1, 1])}]
            + subtests + others,
        }
        artifacts = {b: {"finished.json": {"result": "FAILURE", "revision": "x"}}
                     for b in ("b0", "b2")}
        dirs = {"b0": "https://x/pr-logs/pull/o_r/10/job/b0",
                "b2": "https://x/pr-logs/pull/o_r/11/job/b2"}
        (flaky, consistent, _, _, _), _ = self.analyze(table, artifacts, dirs=dirs)
        self.assertEqual([f["test"] for f in flaky], ["pkg.TestBig"])
        self.assertEqual(consistent, [])

    def test_flaky_cell_on_one_pr_is_not_a_flake(self):
        table = {
            "query": self.QUERY,
            "changelists": ["b0", "b1", "b2", "b3"],
            "column_ids": ["b0", "b1", "b2", "b3"],
            "timestamps": [400, 300, 200, 100],
            "tests": [
                {"name": "job.Overall", "statuses": rle([12, 1, 12, 1])},
                {"name": "pkg.TestF", "statuses": rle([13, 1, 13, 1])},
                {"name": "pkg.TestG", "statuses": rle([1, 1, 1, 1])},
            ],
        }
        artifacts = {b: {"finished.json": {"result": "FAILURE", "revision": "x"}}
                     for b in ("b0", "b2")}
        one_pr = {b: f"https://x/pr-logs/pull/o_r/7/job/{b}" for b in ("b0", "b2")}
        (flaky, _, _, pr_local, _), _ = self.analyze(table, artifacts, dirs=one_pr)
        self.assertEqual(flaky, [])
        self.assertEqual([(p["test"], p["reason"], p["runs"]) for p in pr_local],
                         [("pkg.TestF", "failing-only-on-one-pr", 2)])
        # The same cells on two PRs are a flake, and both PRs are counted.
        two_prs = {"b0": "https://x/pr-logs/pull/o_r/7/job/b0",
                   "b2": "https://x/pr-logs/pull/o_r/8/job/b2"}
        (flaky, _, _, _, _), _ = self.analyze(table, artifacts, dirs=two_prs)
        (finding,) = flaky
        self.assertEqual((finding["flaky_cells"], finding["distinct_changelists"]), (2, 2))
        # A flaky cell on a PR that changes the test's package is PR-local.
        (flaky, _, _, pr_local, _), _ = self.analyze(
            table, artifacts, dirs=two_prs, pr_files=lambda pr: ["pkg/f_test.go"])
        self.assertEqual(flaky, [])
        self.assertEqual([(p["test"], p["runs"]) for p in pr_local], [("pkg.TestF", 2)])

    def test_flaky_cell_on_an_unresolved_presubmit_run_is_not_a_flake(self):
        # The PR of the run cannot be resolved. That does not make a
        # presubmit tab a periodic one.
        table = {
            "query": self.QUERY,
            "changelists": ["b0", "b1", "b2", "b3"],
            "column_ids": ["b0", "b1", "b2", "b3"],
            "timestamps": [400, 300, 200, 100],
            "tests": [
                {"name": "job.Overall", "statuses": rle([12, 1, 1, 1])},
                {"name": "pkg.TestF", "statuses": rle([13, 1, 1, 1])},
                {"name": "pkg.TestG", "statuses": rle([1, 1, 1, 1])},
            ],
        }
        artifacts = {"b0": {"finished.json": {"result": "FAILURE", "revision": "x"}}}
        (flaky, _, _, _, _), _ = self.analyze(table, artifacts)
        self.assertEqual(flaky, [])

    def test_flaky_cell_on_a_periodic_tab_is_a_flake(self):
        # Periodic columns have no PR and no changelist. A test that failed
        # and then passed in one run of main is a flake.
        table = {
            "query": "kubernetes-ci-logs/logs/periodic-job",
            "changelists": ["", "", "", ""],
            "column_ids": ["b0", "b1", "b2", "b3"],
            "timestamps": [400, 300, 200, 100],
            "tests": [
                {"name": "job.Overall", "statuses": rle([12, 1, 1, 1])},
                {"name": "pkg.TestF", "statuses": rle([13, 1, 1, 1])},
                {"name": "pkg.TestG", "statuses": rle([1, 1, 1, 1])},
            ],
        }
        artifacts = {"b0": {"finished.json": {"result": "FAILURE", "revision": "x"}}}
        (flaky, _, _, _, _), _ = self.analyze(table, artifacts)
        self.assertEqual([f["test"] for f in flaky], ["pkg.TestF"])

    def test_intermittent_failure_is_not_breakage_at_head(self):
        # The test fails on three PRs and passes on three others in between.
        # Every PR changes something under examples/, so each pass looks
        # like a change to the test's tree. Only one PR can be the fix in
        # flight, so the streak ends at the second passing PR.
        table, artifacts, ids = self.breakage_table([12, 1, 12, 1, 12, 1, 1])
        dirs = {b: f"https://x/pr-logs/pull/o_r/{n}/job/{b}"
                for b, n in zip(ids, (10, 20, 11, 21, 12, 22, 23))}
        (flaky, consistent, _, pr_local, _), _ = self.analyze(
            table, artifacts, dirs=dirs, pr_files=lambda pr: ["examples/a/x.py"])
        self.assertEqual(consistent, [])
        self.assertEqual(flaky, [])
        self.assertEqual([p["reason"] for p in pr_local], ["pr-touches-test-sources"])

    def test_suite_failing_on_three_prs_is_reported_as_a_broken_job(self):
        # 2026-12-04: a dependency release failed 82 tests of three example
        # suites on every PR. Each such column is excluded from the per-test
        # rules, so the outage has to be reported at the job level.
        def table_for(overall, prs):
            ids = [f"b{i}" for i in range(len(overall))]
            rows = [{"name": f"pytest.test_api{i}",
                     "statuses": rle([12 if o == 12 else 1 for o in overall])}
                    for i in range(25)]
            healthy = [{"name": f"pytest.test_sdk{i}", "statuses": rle([1] * len(ids))}
                       for i in range(400)]
            table = {
                "query": self.QUERY,
                "changelists": ids,
                "column_ids": ids,
                "timestamps": [100 * (len(ids) - i) for i in range(len(ids))],
                "tests": [{"name": "job.Overall", "statuses": rle(overall)}]
                + rows + healthy,
            }
            artifacts = {b: {"finished.json": {"result": "FAILURE", "revision": "x"}}
                         for b, o in zip(ids, overall) if o == 12}
            dirs = {b: f"https://x/pr-logs/pull/o_r/{n}/job/{b}"
                    for b, n in zip(ids, prs)}
            return table, artifacts, dirs

        table, artifacts, dirs = table_for([12, 12, 12, 12, 1], (5, 6, 7, 5, 8))
        (flaky, consistent, _, pr_local, recovered), _ = self.analyze(
            table, artifacts, dirs=dirs, pr_files=lambda pr: ["examples/a/x.py"])
        self.assertEqual((flaky, pr_local, recovered), ([], [], []))
        (finding,) = consistent
        self.assertEqual((finding["job"], finding["fails"], finding["mass_failure_prs"]),
                         ("breakage", 4, 3))
        body = flake_report.issue_body_for_job(finding, "<!-- m -->", "o/r")
        self.assertEqual(finding["suite"], "pytest")
        self.assertIn("The whole `pytest` test suite failed on 3 unrelated PRs", body)
        self.assertIn("**Tests failing across unrelated PRs, detected by", body)
        self.assertIn("| Failing runs | 4 |", body)
        report = flake_report.render_report("dash", [], [finding], [], 5)
        self.assertIn(
            "the whole `pytest` test suite failed in 4 run(s) across 3 PRs", report)

        # Two PRs are still each PR's own breakage.
        table, artifacts, dirs = table_for([12, 12, 12, 1], (5, 6, 5, 8))
        (_, consistent, _, _, recovered), _ = self.analyze(table, artifacts, dirs=dirs)
        self.assertEqual((consistent, recovered), ([], []))

        # Passing runs of one PR that failed the suite earlier are the fix
        # in flight, at the head of the window or inside the outage. Main is
        # still broken.
        for overall, prs in (([1, 1, 12, 12, 12, 1], (7, 7, 5, 6, 7, 8)),
                             ([12, 1, 12, 12, 1, 1], (5, 7, 6, 7, 8, 4))):
            table, artifacts, dirs = table_for(overall, prs)
            (_, consistent, _, _, recovered), _ = self.analyze(
                table, artifacts, dirs=dirs)
            self.assertEqual([f["job"] for f in consistent], ["breakage"], overall)
            self.assertEqual(recovered, [], overall)

        # Passing runs of two PRs mean the outage has cleared.
        table, artifacts, dirs = table_for([1, 1, 12, 12, 12, 1], (9, 10, 5, 6, 7, 8))
        (_, consistent, _, _, recovered), _ = self.analyze(table, artifacts, dirs=dirs)
        self.assertEqual(consistent, [])
        self.assertEqual([f["job"] for f in recovered], ["recovered"])

        # So does a cleared outage that is followed by one PR's own failure.
        table, artifacts, dirs = table_for(
            [12, 1, 1, 12, 12, 12, 1], (1, 9, 10, 5, 6, 7, 8))
        (_, consistent, _, _, recovered), _ = self.analyze(table, artifacts, dirs=dirs)
        self.assertEqual(consistent, [])
        self.assertEqual([(f["job"], f["fails"]) for f in recovered], [("recovered", 3)])

        # Three PRs that each break the suite, with a different PR passing
        # after each one, are three PRs' own failures.
        table, artifacts, dirs = table_for(
            [12, 1, 12, 1, 12, 1], (5, 9, 6, 10, 7, 11))
        (_, consistent, _, _, recovered), _ = self.analyze(table, artifacts, dirs=dirs)
        self.assertEqual((consistent, recovered), ([], []))

    def test_a_run_that_fails_one_test_ends_a_suite_outage(self):
        # PRs 1, 3 and 4 each broke the suite. PR 2 ran in between and failed
        # one unrelated test, so the suite itself worked on main.
        ids = [f"b{i}" for i in range(5)]
        rows = [{"name": f"pytest.test_api{i}", "statuses": rle([12, 1, 12, 12, 1])}
                for i in range(25)]
        table = {
            "query": self.QUERY,
            "changelists": ids,
            "column_ids": ids,
            "timestamps": [500, 400, 300, 200, 100],
            "tests": [{"name": "job.Overall", "statuses": rle([12, 12, 12, 12, 1])},
                      {"name": "pytest.test_single", "statuses": rle([1, 12, 1, 1, 1])}]
            + rows + [{"name": f"pytest.test_sdk{i}", "statuses": rle([1] * 5)}
                      for i in range(400)],
        }
        artifacts = {b: {"finished.json": {"result": "FAILURE", "revision": "x"}}
                     for b in ids[:4]}
        dirs = {b: f"https://x/pr-logs/pull/o_r/{n}/job/{b}"
                for b, n in zip(ids, (1, 2, 3, 4, 5))}
        (_, consistent, _, _, recovered), _ = self.analyze(table, artifacts, dirs=dirs)
        self.assertEqual([f for f in consistent + recovered if f.get("job")], [])

    def test_a_run_without_the_suite_does_not_end_its_outage(self):
        # PRs 1, 3 and 4 each broke the vitest file. PR 2 failed one Go test
        # and produced no vitest results, so it says nothing about the file.
        # When PR 2's run does have vitest results, the file worked on main.
        def analyze(vitest_in_pr2):
            ids = [f"b{i}" for i in range(5)]
            vitest = [12, vitest_in_pr2, 12, 12, 1]
            table = {
                "query": self.QUERY,
                "changelists": ids,
                "column_ids": ids,
                "timestamps": [500, 400, 300, 200, 100],
                "tests": [{"name": "job.Overall", "statuses": rle([12, 12, 12, 12, 1])},
                          {"name": "pkg/a.TestSingle", "statuses": rle([1, 12, 1, 1, 1])}]
                + [{"name": f"src/api.test.ts.case{i}", "statuses": rle(vitest)}
                   for i in range(25)]
                + [{"name": f"pkg/a.Test{i}", "statuses": rle([1] * 5)}
                   for i in range(400)],
            }
            artifacts = {b: {"finished.json": {"result": "FAILURE", "revision": "x"}}
                         for b in ids[:4]}
            dirs = {b: f"https://x/pr-logs/pull/o_r/{n}/job/{b}"
                    for b, n in zip(ids, (1, 2, 3, 4, 5))}
            (_, consistent, _, _, recovered), _ = self.analyze(table, artifacts, dirs=dirs)
            return [f["job"] for f in consistent + recovered if f.get("job")]

        self.assertEqual(analyze(0), ["breakage"])
        self.assertEqual(analyze(1), [])

    def test_suite_outages_are_judged_per_suite(self):
        # Three PRs each break a different Go package. No suite failed on
        # three PRs, so the lane is not broken. The same package failing on
        # three PRs is.
        def analyze(broken_pkg_of_col):
            ids = [f"b{i}" for i in range(4)]
            rows = []
            for pkg in ("a", "b", "c"):
                for t in range(8):
                    rows.append({"name": f"pkg/{pkg}.Test{t}", "statuses": rle(
                        [12 if broken_pkg_of_col[c] in (pkg, "*") else 1
                         for c in range(3)] + [1])})
            table = {
                "query": self.QUERY,
                "changelists": ids,
                "column_ids": ids,
                "timestamps": [400, 300, 200, 100],
                "tests": [{"name": "job.Overall", "statuses": rle([12, 12, 12, 1])}]
                + rows + [{"name": f"pkg/d.Test{t}", "statuses": rle(
                    [12 if broken_pkg_of_col[c] == "*" else 1 for c in range(3)] + [1])}
                    for t in range(80)],
            }
            artifacts = {b: {"finished.json": {"result": "FAILURE", "revision": "x"}}
                         for b in ids[:3]}
            dirs = {b: f"https://x/pr-logs/pull/o_r/{n}/job/{b}"
                    for b, n in zip(ids, (1, 2, 3, 4))}
            (_, consistent, _, _, recovered), _ = self.analyze(table, artifacts, dirs=dirs)
            return [f["job"] for f in consistent + recovered if f.get("job")]

        self.assertEqual(analyze(["a", "b", "c"]), [])
        self.assertEqual(analyze(["a", "a", "a"]), ["breakage"])
        # A run where every package failed is a failure of package a too.
        self.assertEqual(analyze(["a", "*", "a"]), ["breakage"])

    def test_an_aborted_green_run_is_not_a_pass_of_the_suite(self):
        # PR 1's newest run was aborted with a green Overall. It must not
        # look like PR 1 fixing itself, which would clear the outage.
        ids = [f"b{i}" for i in range(5)]
        rows = [{"name": f"pytest.test_api{i}", "statuses": rle([12, 12, 12, 12, 1])}
                for i in range(25)]
        table = {
            "query": self.QUERY,
            "changelists": ids,
            "column_ids": ids,
            "timestamps": [500, 400, 300, 200, 100],
            "tests": [{"name": "job.Overall", "statuses": rle([1, 12, 12, 12, 1])}]
            + rows + [{"name": f"pytest.test_sdk{i}", "statuses": rle([1] * 5)}
                      for i in range(400)],
        }
        artifacts = {b: {"finished.json": {"result": "FAILURE", "revision": "x"}}
                     for b in ids[1:4]}
        artifacts["b0"] = {"finished.json": {"result": "ABORTED"}}
        dirs = {b: f"https://x/pr-logs/pull/o_r/{n}/job/{b}"
                for b, n in zip(ids, (1, 1, 2, 3, 4))}
        (_, consistent, _, _, recovered), _ = self.analyze(table, artifacts, dirs=dirs)
        self.assertEqual([(f["job"], f["fails"]) for f in consistent], [("breakage", 3)])
        self.assertEqual(recovered, [])

    def test_one_suite_failure_does_not_resolve_the_passing_runs(self):
        # Finding the PR of a column costs a GCS lookup. One PR's own suite
        # failure must not trigger that for every green run in the window.
        rows = [{"name": f"pytest.test_api{i}", "statuses": rle([1, 1, 1, 1, 1, 12])}
                for i in range(25)]
        ids = [f"b{i}" for i in range(6)]
        table = {
            "query": self.QUERY,
            "changelists": ids,
            "column_ids": ids,
            "timestamps": [600, 500, 400, 300, 200, 100],
            "tests": [{"name": "job.Overall", "statuses": rle([1, 1, 1, 1, 1, 12])}]
            + rows + [{"name": f"pytest.test_sdk{i}", "statuses": rle([1] * 6)}
                      for i in range(400)],
        }
        resolved = []

        def fake_fetcher(gcs_query, build_id):
            def fetch(name):
                return {"finished.json": {"result": "FAILURE", "revision": "x"}}.get(name)

            def resolved_dir():
                resolved.append(build_id)
                return f"https://x/pr-logs/pull/o_r/7/job/{build_id}"
            fetch.resolved_dir = resolved_dir
            return fetch

        with mock.patch.object(flake_report, "fetch_json", return_value=table), \
             mock.patch.object(flake_report, "make_artifact_fetcher", fake_fetcher):
            _, consistent, _, _, recovered = flake_report.analyze_tab("dash", "tab", 6)
        self.assertEqual((consistent, recovered), ([], []))
        self.assertEqual(set(resolved), {"b5"})

    def test_a_tab_reports_one_open_breakage(self):
        # Pre-test failures on three PRs and suite failures on three other
        # PRs are both open. update_issues keeps one issue per tab, so the
        # tab gets one breakage finding: the one that failed last.
        ids = [f"b{i}" for i in range(7)]
        rows = [{"name": f"pytest.test_api{i}", "statuses": rle([12, 12, 12, 0, 0, 0, 1])}
                for i in range(25)]
        table = {
            "query": self.QUERY,
            "changelists": ids,
            "column_ids": ids,
            "timestamps": [100 * (7 - i) for i in range(7)],
            "tests": [{"name": "job.Overall", "statuses": rle([12] * 6 + [1])}]
            + rows + [{"name": f"pytest.test_sdk{i}",
                       "statuses": rle([1, 1, 1, 0, 0, 0, 1])} for i in range(400)],
        }
        artifacts = {b: {"finished.json": {"result": "FAILURE", "revision": "x"},
                         "clone-records.json": [{"failed": False}],
                         "build-log.txt": "ERROR: Generated files out-of-date"}
                     for b in ids[:6]}
        dirs = {b: f"https://x/pr-logs/pull/o_r/{n}/job/{b}"
                for b, n in zip(ids, (1, 2, 3, 4, 5, 6, 7))}
        (_, consistent, infra, _, _), _ = self.analyze(table, artifacts, dirs=dirs)
        self.assertEqual(infra["pretest_failures"], 3)
        (finding,) = [f for f in consistent if f.get("job")]
        self.assertEqual((finding["mass_failure_prs"], finding["last_failure_ts"]), (3, 700))

    def test_a_pass_in_a_broken_column_still_counts_for_the_test(self):
        # test_capabilities failed at head and was fixed. The runs after the
        # fix all fall in columns where another suite is broken. Its passes
        # there show that it has recovered.
        broken = [{"name": f"pytest.test_api{i}", "statuses": rle([12, 12, 12, 1, 1, 1, 1])}
                  for i in range(25)]
        ids = [f"b{i}" for i in range(7)]
        table = {
            "query": self.QUERY,
            "changelists": ids,
            "column_ids": ids,
            "timestamps": [100 * (7 - i) for i in range(7)],
            "tests": [
                {"name": "job.Overall", "statuses": rle([12, 12, 12, 12, 12, 12, 1])},
                {"name": "pytest.test_capabilities",
                 "statuses": rle([1, 1, 1, 12, 12, 12, 1])},
            ] + broken + [{"name": f"pytest.test_sdk{i}", "statuses": rle([1] * 7)}
                          for i in range(400)],
        }
        artifacts = {b: {"finished.json": {"result": "FAILURE", "revision": "x"}}
                     for b in ids[:6]}
        dirs = {b: f"https://x/pr-logs/pull/o_r/{n}/job/{b}"
                for b, n in zip(ids, (1, 2, 3, 4, 5, 6, 7))}
        (flaky, consistent, _, _, recovered), _ = self.analyze(table, artifacts, dirs=dirs)
        self.assertEqual(flaky, [])
        self.assertEqual([f["test"] for f in consistent], ["tab.Overall"])
        self.assertEqual([f["test"] for f in recovered], ["pytest.test_capabilities"])

    def test_consistent_requires_history(self):
        table = {
            "query": self.QUERY,
            "changelists": ["b0", "b1", "b2"],
            "column_ids": ["b0", "b1", "b2"],
            "timestamps": [300, 200, 100],
            "tests": [
                {"name": "job.Overall", "statuses": rle([12, 12, 1])},
                # Failing at head across two PRs, never passed: breakage.
                {"name": "pkg.TestBroken", "statuses": rle([12, 12, 0])},
                # Exists only on one PR's run: that PR's new test.
                {"name": "pkg.TestNew", "statuses": rle([12, 0, 0])},
            ],
        }
        artifacts = {b: {"finished.json": {"result": "FAILURE", "revision": "x"}}
                     for b in ("b0", "b1")}
        dirs = {"b0": "https://x/pr-logs/pull/o_r/1/job/b0",
                "b1": "https://x/pr-logs/pull/o_r/2/job/b1"}
        (flaky, consistent, _, pr_local, _), _ = self.analyze(table, artifacts, dirs=dirs)
        self.assertEqual([f["test"] for f in consistent], ["pkg.TestBroken"])
        self.assertEqual([p["test"] for p in pr_local], ["pkg.TestNew"])
        report = flake_report.render_report("dash", flaky, consistent, [], 3, pr_local)
        self.assertIn("PR-local failures", report)
        self.assertIn("pkg.TestNew", report)

    def analyze_breakage(self, statuses, changelists=None):
        """TestA fails wherever statuses is 12 (newest column first), each
        failing run on its own PR; TestB always passes."""
        ids = [f"b{i}" for i in range(len(statuses))]
        table = {
            "query": self.QUERY,
            "changelists": changelists or ids,
            "column_ids": ids,
            "timestamps": [100 * (len(ids) - i) for i in range(len(ids))],
            "tests": [
                {"name": "job.Overall", "statuses": rle(statuses)},
                {"name": "pkg.TestA", "statuses": rle(statuses)},
                {"name": "pkg.TestB", "statuses": rle([1] * len(ids))},
            ],
        }
        artifacts = {b: {"finished.json": {"result": "FAILURE", "revision": "x"}}
                     for b, s in zip(ids, statuses) if s == 12}
        dirs = {b: f"https://x/pr-logs/pull/o_r/{n}/job/{b}"
                for n, b in enumerate(ids)}
        result, _ = self.analyze(table, artifacts, dirs=dirs)
        return result

    def test_cleared_breakage_window_is_not_a_flake(self):
        # Five PRs failed TestA until a fix landed; the PR carrying the fix
        # passed mid-window (column 5). Passes outnumber failures overall,
        # but inside the window failures dominate.
        flaky, consistent, _, _, recovered = self.analyze_breakage(
            [1, 1, 1, 12, 12, 1, 12, 12, 12, 1, 1])
        self.assertEqual((flaky, consistent), ([], []))
        (finding,) = recovered
        self.assertEqual(
            (finding["test"], finding["fails"], finding["distinct_changelists"]),
            ("pkg.TestA", 5, 5))
        report = flake_report.render_report(
            "dash", flaky, consistent, [], 11, recovered=recovered)
        self.assertIn("Recovered breakage", report)
        self.assertIn("pkg.TestA", report)

    def test_failures_interleaved_with_passes_stay_flaky(self):
        flaky, _, _, _, recovered = self.analyze_breakage(
            [1, 1, 1, 12, 1, 12, 1, 12, 1])
        self.assertEqual([f["test"] for f in flaky], ["pkg.TestA"])
        self.assertEqual(recovered, [])

    def test_newest_result_failing_is_not_recovered(self):
        flaky, _, _, _, recovered = self.analyze_breakage(
            [12, 1, 12, 12, 12, 12, 1, 1, 1, 1, 1])
        self.assertEqual([f["test"] for f in flaky], ["pkg.TestA"])
        self.assertEqual(recovered, [])

    def test_one_pass_after_the_failures_is_recovered(self):
        flaky, _, _, _, recovered = self.analyze_breakage([1, 12, 12, 1, 1])
        self.assertEqual(flaky, [])
        self.assertEqual([f["test"] for f in recovered], ["pkg.TestA"])

    def test_recovered_breakage_is_reported_without_a_pass_majority(self):
        flaky, _, _, _, recovered = self.analyze_breakage(
            [1, 1, 1, 12, 12, 12, 12, 1])
        self.assertEqual(flaky, [])
        self.assertEqual([f["test"] for f in recovered], ["pkg.TestA"])

    def test_retest_flip_stays_flaky_even_when_the_window_cleared(self):
        # Changelist c1 failed in column 3 and passed on a bare retest in
        # column 1: a definite flake, whatever shape the failures take.
        flaky, _, _, _, recovered = self.analyze_breakage(
            [1, 1, 1, 12, 12, 12, 1, 1],
            changelists=["c0", "c1", "c2", "c1", "c4", "c5", "c6", "c7"])
        self.assertEqual([f["test"] for f in flaky], ["pkg.TestA"])
        self.assertEqual(recovered, [])


class OutageRuleTest(unittest.TestCase):
    """find_suite_outage and breakage_at_head_streak on bare columns.

    Each run is "P" or "F" with the PR it ran on, newest first."""

    def suite_outage(self, runs):
        prs = [pr for _, pr in runs]
        result = flake_report.find_suite_outage(
            range(len(runs)), lambda i: runs[i][0] == "P",
            lambda i: runs[i][0] == "F", lambda i: prs[i])
        return result and (result[0], result[2])

    def test_suite_outage_tolerates_a_few_passes_of_one_pr(self):
        # PR 3 failed first and now carries the fix. It passes at the head
        # and inside the stretch.
        runs = [("P", 3), ("F", 1), ("P", 3), ("F", 2), ("F", 3), ("P", 8)]
        self.assertEqual(self.suite_outage(runs), ([1, 3, 4], False))

    def test_suite_outage_ends_at_a_pass_of_a_pr_that_never_failed(self):
        # PR 9 is a healthy PR, so its pass shows that main works. The
        # failures on both sides of it are each PR's own.
        runs = [("F", 5), ("P", 9), ("F", 6), ("F", 7)]
        self.assertIsNone(self.suite_outage(runs))
        # A pass that is older than the PR's newest failure is not a fix.
        runs = [("F", 9), ("F", 5), ("P", 9), ("F", 6), ("F", 7)]
        self.assertIsNone(self.suite_outage(runs))
        # Neither is a pass whose PR failed before another PR's pass.
        runs = [("F", 1), ("P", 9), ("F", 2), ("F", 3), ("P", 8), ("F", 9)]
        self.assertIsNone(self.suite_outage(runs))

    def test_suite_outage_fails_closed_on_unknown_prs(self):
        # Passing runs whose PR cannot be resolved are not one PR's fix.
        runs = [("P", None), ("F", 1), ("P", None), ("F", 2), ("P", None),
                ("F", 3), ("P", None)]
        self.assertIsNone(self.suite_outage(runs))

    def test_suite_outage_bounds_the_passes_of_the_one_pr(self):
        # A quiet tab: PR 9 passes over and over between three PRs that each
        # broke their own suite.
        runs = ([("P", 9), ("F", 1)] + [("P", 9)] * 10 + [("F", 2)]
                + [("P", 9)] * 10 + [("F", 3), ("P", 9)])
        self.assertIsNone(self.suite_outage(runs))

    def test_suite_outage_stays_open_when_a_failing_pr_fixes_itself(self):
        # PR 3 failed in the stretch and then passed. Its author may have
        # pinned a dependency on that branch, so main is still broken.
        runs = [("P", 3), ("F", 3), ("F", 2), ("F", 1), ("P", 9), ("P", 8)]
        self.assertEqual(self.suite_outage(runs), ([1, 2, 3], False))
        # A pass of a second PR clears the outage.
        self.assertEqual(self.suite_outage([("P", 4)] + runs), ([2, 3, 4], True))

    def test_suite_outage_ends_at_a_second_passing_pr(self):
        runs = [("P", 8), ("F", 1), ("P", 9), ("F", 2), ("F", 3)]
        self.assertIsNone(self.suite_outage(runs))

    def test_cleared_suite_outage_keeps_its_own_fix_pr(self):
        # PRs 8 and 9 passed after the outage. PR 3 carried the fix and
        # passed inside the stretch.
        runs = [("P", 8), ("P", 9), ("F", 1), ("P", 3), ("F", 2), ("F", 3)]
        self.assertEqual(self.suite_outage(runs), ([2, 4, 5], True))
        # PR 9 used up its passes at the head, so its passes between three
        # PRs that each broke their own suite still end the stretch.
        runs = [("P", 9)] * 4 + [("F", 1), ("P", 9), ("F", 2), ("P", 9), ("F", 3)]
        self.assertIsNone(self.suite_outage(runs))

    def streak(self, runs, own=()):
        prs = [pr for _, pr in runs]
        fails = [i for i, (r, _) in enumerate(runs) if r == "F"]
        passes = [i for i, (r, _) in enumerate(runs) if r == "P"]
        return flake_report.breakage_at_head_streak(
            fails, passes, lambda i: prs[i], lambda i: prs[i] in own)

    def test_streak_leaves_older_failures_out(self):
        # PR 8 passed, so the streak is the three newest failures. PR 4's
        # older failures are not part of it.
        runs = [("F", 1), ("F", 2), ("F", 3), ("P", 8), ("F", 4), ("P", 9), ("F", 4)]
        self.assertEqual(self.streak(runs), ([0, 1, 2], set()))

    def test_streak_ignores_a_few_head_passes_of_the_fix_pr_only(self):
        runs = [("P", 9), ("P", 9), ("F", 1), ("F", 2), ("F", 3), ("P", 8)]
        self.assertEqual(self.streak(runs, own={9}), ([2, 3, 4], {0, 1}))
        # The same PR passing more often than a fix in flight would.
        runs = [("P", 9)] * 4 + runs[2:]
        self.assertEqual(self.streak(runs, own={9}), ([4, 5, 6], set()))
        # A head pass on a PR that leaves the test's tree alone.
        runs = [("P", 9), ("F", 1), ("F", 2), ("F", 3), ("P", 8)]
        self.assertEqual(self.streak(runs), ([1, 2, 3], set()))

    def test_streak_needs_three_resolved_prs(self):
        runs = [("F", 1), ("F", 2), ("F", None), ("P", 8)]
        self.assertIsNone(self.streak(runs))
        # A failure on an unknown PR does not veto three known ones.
        runs = [("F", 1), ("F", None), ("F", 2), ("F", 3), ("P", 8)]
        self.assertEqual(self.streak(runs), ([0, 1, 2, 3], set()))


class PretestOutageTest(unittest.TestCase):
    """Pre-test failures on several unrelated PRs are a broken main."""

    QUERY = "kubernetes-ci-logs/pr-logs/directory/job"

    def analyze(self, statuses, prs):
        ids = [f"b{i}" for i in range(len(statuses))]
        table = {
            "query": self.QUERY,
            "changelists": ids,
            "column_ids": ids,
            "timestamps": [100 * (len(ids) - i) for i in range(len(ids))],
            "tests": [
                {"name": "job.Overall", "statuses": rle(statuses)},
                {"name": "pkg.TestA", "statuses": rle([1] * len(ids))},
            ],
        }

        def fake_fetcher(gcs_query, build_id):
            def fetch(name):
                return {"finished.json": {"result": "FAILURE"}}.get(name)
            fetch.resolved_dir = lambda: (
                f"gs://b/pr-logs/pull/o_r/{prs[ids.index(build_id)]}/job/{build_id}/")
            return fetch

        with mock.patch.object(flake_report, "fetch_json", return_value=table), \
             mock.patch.object(flake_report, "make_artifact_fetcher", fake_fetcher):
            return flake_report.analyze_tab("dash", "job", len(ids))

    def test_three_prs_without_a_pass_are_consistently_failing(self):
        _, consistent, _, _, recovered = self.analyze(
            [12, 12, 12, 12, 1], [5, 6, 7, 5, 8])
        (finding,) = consistent
        self.assertEqual(finding["fails"], 4)
        self.assertEqual(finding["pretest_prs"], 3)
        self.assertEqual(finding["last_failure_ts"], 500)
        self.assertEqual(finding["first_failure_ts"], 200)
        self.assertEqual(recovered, [])

    def test_two_prs_stay_author_actionable(self):
        _, consistent, _, _, recovered = self.analyze(
            [12, 12, 12, 1], [5, 6, 5, 8])
        self.assertEqual(consistent, [])
        self.assertEqual(recovered, [])

    def test_a_pass_between_failures_splits_the_outage(self):
        _, consistent, _, _, recovered = self.analyze(
            [12, 12, 1, 12, 12, 1], [5, 6, 7, 8, 9, 10])
        self.assertEqual(consistent, [])
        self.assertEqual(recovered, [])

    def test_cleared_outage_is_recovered(self):
        _, consistent, _, _, recovered = self.analyze(
            [1, 12, 12, 12, 1], [5, 6, 7, 8, 9])
        self.assertEqual(consistent, [])
        (finding,) = recovered
        self.assertEqual(finding["distinct_changelists"], 3)

    def test_outage_issue_names_the_prs_not_a_commit(self):
        _, (finding,), _, _, _ = self.analyze([12, 12, 12, 1], [5, 6, 7, 8])
        body = flake_report.issue_body_for_job(finding, "<!-- m -->", "o/r")
        self.assertIn("3 distinct PRs", body)
        self.assertNotIn("writes no per-test results", body)
        report = flake_report.render_report("dash", [], [finding], [], 4)
        self.assertIn("across 3 PRs", report)


class JobBreakageTest(unittest.TestCase):
    """Junit-less postsubmit and periodic tabs: a job whose newest completed
    runs all failed is reported on its Overall row alone."""

    POST_QUERY = "kubernetes-ci-logs/logs/post-agent-sandbox-push-images"
    PRE_QUERY = "kubernetes-ci-logs/pr-logs/directory/pull-agent-sandbox-lint"

    def table(self, query, statuses):
        ids = [f"b{i}" for i in range(len(statuses))]
        return {
            "query": query,
            "changelists": ids,
            "column_ids": ids,
            "timestamps": [100 * (len(ids) - i) for i in range(len(ids))],
            "tests": [
                {"name": "job.Overall", "statuses": rle(statuses)},
                {"name": "job.Pod", "statuses": rle([1] * len(ids))},
            ],
        }

    def analyze(self, table, artifacts=None):
        fetched = []

        def fake_fetcher(gcs_query, build_id):
            def fetch(name):
                fetched.append((build_id, name))
                return (artifacts or {}).get(build_id, {}).get(name)
            return fetch

        with mock.patch.object(flake_report, "fetch_json", return_value=table), \
             mock.patch.object(flake_report, "make_artifact_fetcher", fake_fetcher):
            result = flake_report.analyze_tab("dash", "post-agent-sandbox-push-images", 10)
        return result, fetched

    def test_postsubmit_failing_at_head_is_consistently_failing(self):
        # Four runs still in flight, then four failures, then passes: the
        # streak started at column 7, whose commit is the first bad one.
        statuses = [4, 4, 4, 4, 12, 12, 12, 12, 1, 1]
        artifacts = {f"b{i}": {"finished.json": {"result": "FAILURE",
                                                  "timestamp": 1000 + i},
                               "started.json": {"repo-commit": f"sha{i}"}}
                     for i in range(4, 8)}
        (flaky, consistent, infra, pr_local, recovered), fetched = self.analyze(
            self.table(self.POST_QUERY, statuses), artifacts)
        self.assertEqual((flaky, infra, pr_local, recovered), ([], None, [], []))
        (finding,) = consistent
        self.assertTrue(finding["job"])
        self.assertEqual(finding["tab"], "post-agent-sandbox-push-images")
        self.assertEqual(finding["fails"], 4)
        self.assertEqual(finding["first_failing_commit"], "sha7")
        self.assertEqual(finding["first_failure_ts"], 300)
        # The last failure is timed by when the run finished, not when its
        # column started, so a run that ends after an issue closes counts.
        self.assertEqual(finding["last_failure_ts"], 1004 * 1000)
        self.assertIn("job-history/gs/" + self.POST_QUERY, finding["job_history"])
        # Only the recent failures (aborted check) and the streak's first
        # run cost an artifact fetch.
        self.assertEqual({b for b, _ in fetched}, {"b4", "b5", "b6", "b7"})

    def test_junit_less_presubmit_is_not_reported(self):
        # A lint tab goes red for the PR's own change; three red PRs in a row
        # say nothing about main.
        (_, consistent, infra, _, _), _ = self.analyze(
            self.table(self.PRE_QUERY, [12, 12, 12, 1]))
        self.assertEqual((consistent, infra), ([], None))

    def test_newest_run_passing_clears_the_breakage(self):
        (_, consistent, _, _, _), _ = self.analyze(
            self.table(self.POST_QUERY, [1, 12, 12, 12, 1]))
        self.assertEqual(consistent, [])

    def test_one_failed_run_is_not_a_breakage(self):
        # A new job with a single completed run has no history to judge.
        (_, consistent, _, _, _), _ = self.analyze(
            self.table(self.POST_QUERY, [4, 12]))
        self.assertEqual(consistent, [])

    def test_two_failed_runs_are_enough_when_that_is_all_there_is(self):
        (_, consistent, _, _, _), _ = self.analyze(
            self.table(self.POST_QUERY, [12, 12]),
            {"b1": {"started.json": {"repo-commit": "x"}}})
        self.assertEqual([c["first_failing_commit"] for c in consistent], ["x"])

    def test_periodic_revision_is_a_branch_name_not_a_commit(self):
        # Periodic runs report revision "main" in finished.json; the SHA
        # lives in started.json repo-commit. Without started.json the
        # report says unknown rather than linking to commit/main.
        table = self.table("kubernetes-ci-logs/logs/periodic-benchmarks-kops-gcp-cilium",
                           [12, 12, 12])
        artifacts = {f"b{i}": {"finished.json": {"result": "FAILURE", "revision": "main"},
                               "started.json": {"repo-commit": "0d94fc0bd96c"}}
                     for i in range(3)}
        (_, consistent, _, _, _), _ = self.analyze(table, artifacts)
        self.assertEqual(consistent[0]["first_failing_commit"], "0d94fc0bd96c")
        del artifacts["b2"]["started.json"]
        (_, consistent, _, _, _), _ = self.analyze(table, artifacts)
        self.assertEqual(consistent[0]["first_failing_commit"], "")
        # A SHA-shaped finished.json revision still counts (postsubmits).
        artifacts["b2"]["finished.json"]["revision"] = "68db6831c7ad"
        (_, consistent, _, _, _), _ = self.analyze(table, artifacts)
        self.assertEqual(consistent[0]["first_failing_commit"], "68db6831c7ad")

    def test_intermittent_failures_make_the_job_flaky(self):
        # Two failures spread among passes is a flaky job, filed as
        # kind/flake; it is not a breakage because the newest run passed.
        statuses = [1, 12, 1, 1, 12, 1, 1]
        artifacts = {"b1": {"finished.json": {"result": "FAILURE", "timestamp": 2000}},
                     "b4": {"finished.json": {"result": "FAILURE", "timestamp": 1500}}}
        (flaky, consistent, _, _, _), _ = self.analyze(
            self.table(self.POST_QUERY, statuses), artifacts)
        self.assertEqual(consistent, [])
        (finding,) = flaky
        self.assertEqual((finding["job"], finding["fails"], finding["passes"],
                          finding["last_failure_ts"], finding["distinct_changelists"]),
                         ("flaky", 2, 5, 2000 * 1000, 2))
        report = flake_report.render_report("dash", flaky, [], [], 7)
        self.assertIn("`post-agent-sandbox-push-images` (job): 2 of 7 completed "
                      "runs failed", report)

    def test_fixed_job_breakage_is_recovered_not_flaky(self):
        # Four failures in a row that have since cleared are the history of
        # a breakage, not a flake, so no kind/flake issue follows the
        # kind/failing-test one.
        statuses = [1, 1, 12, 12, 12, 12, 1, 1]
        artifacts = {f"b{i}": {"finished.json": {"result": "FAILURE", "timestamp": 1000 + i}}
                     for i in range(2, 6)}
        (flaky, consistent, _, _, recovered), _ = self.analyze(
            self.table(self.POST_QUERY, statuses), artifacts)
        self.assertEqual((flaky, consistent), ([], []))
        (finding,) = recovered
        self.assertEqual((finding["job"], finding["fails"]), ("recovered", 4))
        report = flake_report.render_report("dash", [], [], [], 8, recovered=recovered)
        self.assertIn("## Recovered breakage", report)
        self.assertIn("post-agent-sandbox-push-images", report)

    def test_one_intermittent_failure_or_an_aborted_run_is_not_flaky(self):
        (flaky, _, _, _, _), _ = self.analyze(
            self.table(self.POST_QUERY, [1, 12, 1, 1]),
            {"b1": {"finished.json": {"result": "FAILURE"}}})
        self.assertEqual(flaky, [])
        (flaky, _, _, _, _), _ = self.analyze(
            self.table(self.POST_QUERY, [1, 12, 1, 12, 1]),
            {"b1": {"finished.json": {"result": "ABORTED"}},
             "b3": {"finished.json": {"result": "FAILURE"}}})
        self.assertEqual(flaky, [])

    def test_aborted_run_does_not_count_as_a_failure(self):
        # Column 0 was cancelled; the two completed runs before it passed.
        (_, consistent, _, _, _), _ = self.analyze(
            self.table(self.POST_QUERY, [12, 1, 1, 12]),
            {"b0": {"finished.json": {"result": "ABORTED"}}})
        self.assertEqual(consistent, [])

    def test_aborted_runs_inside_the_streak_are_skipped(self):
        # Columns 1 and 3 were cancelled: they neither end the streak nor
        # count as failures, and the first failing run is column 4's.
        statuses = [12, 12, 12, 12, 12, 1]
        artifacts = {
            "b0": {"finished.json": {"result": "FAILURE"}, "started.json": {"repo-commit": "sha0"}},
            "b1": {"finished.json": {"result": "ABORTED"}, "started.json": {"repo-commit": "sha1"}},
            "b2": {"finished.json": {"result": "FAILURE"}, "started.json": {"repo-commit": "sha2"}},
            "b3": {"finished.json": {"result": "ABORTED"}, "started.json": {"repo-commit": "sha3"}},
            "b4": {"finished.json": {"result": "FAILURE"}, "started.json": {"repo-commit": "sha4"}},
        }
        (_, consistent, _, _, _), fetched = self.analyze(
            self.table(self.POST_QUERY, statuses), artifacts)
        (finding,) = consistent
        self.assertEqual((finding["fails"], finding["first_failing_commit"],
                          finding["first_failure_ts"], finding["last_failure_ts"]),
                         (3, "sha4", 200, 600))
        # One finished.json per column, shared by the recent and streak scans.
        self.assertEqual(len(fetched), len(set(fetched)))

    def test_tab_with_test_rows_uses_the_per_test_rules(self):
        # Periodic e2e tabs report per-test rows; their red runs are already
        # handled by the per-test and infra accounting, not the job rule.
        # Here the cluster never came up, so no test ran in any column.
        table = self.table(self.POST_QUERY, [12, 12, 12])
        table["tests"].append({"name": "pkg.TestA", "statuses": rle([0, 0, 0])})
        artifacts = {f"b{i}": {"finished.json": {"result": "FAILURE", "revision": "x"},
                               "clone-records.json": [{"failed": False}]}
                     for i in range(3)}
        (_, consistent, infra, _, _), _ = self.analyze(table, artifacts)
        self.assertEqual(consistent, [])
        self.assertEqual(infra["infra_runs"], 3)

    def test_is_presubmit_tab(self):
        self.assertTrue(flake_report.is_presubmit_tab(self.PRE_QUERY, "x"))
        self.assertFalse(flake_report.is_presubmit_tab(self.POST_QUERY, "x"))
        self.assertTrue(flake_report.is_presubmit_tab("", "presubmit-agent-sandbox-lint"))
        self.assertFalse(flake_report.is_presubmit_tab("", "post-agent-sandbox-push-images"))
        self.assertFalse(flake_report.is_presubmit_tab("", "periodic-agent-sandbox-e2e"))

    def test_render_report_lists_the_job(self):
        finding = {
            "job": True, "tab": "post-agent-sandbox-push-images",
            "test": "post-agent-sandbox-push-images.Overall",
            "short": "post-agent-sandbox-push-images", "fails": 4,
            "first_failure_ts": 1793668500000, "first_failing_commit": "31ee0e90aa2c7a62",
            "last_failure_ts": 1793672100000,
            "job_history": "https://prow.k8s.io/job-history/x",
        }
        report = flake_report.render_report("dash", [], [finding], [], 30)
        self.assertIn("## Consistently failing", report)
        self.assertIn("`post-agent-sandbox-push-images` (job): every run since "
                      "2026-11-03 01:15 UTC failed (4 run(s), first failing commit "
                      "31ee0e90aa2c) — see https://prow.k8s.io/job-history/x", report)


class UpdateIssuesJobBreakageTest(unittest.TestCase):
    """Broken jobs are filed as kind/failing-test, deduplicated by marker."""

    MARKER = "<!-- flake-report:job=post-agent-sandbox-push-images -->"

    def finding(self, last_failure_ts=600):
        return {
            "job": True, "tab": "post-agent-sandbox-push-images",
            "test": "post-agent-sandbox-push-images.Overall",
            "short": "post-agent-sandbox-push-images", "fails": 4,
            "first_failure_ts": 300, "first_failing_commit": "31ee0e90aa2c7a62",
            "last_failure_ts": last_failure_ts,
            "job_history": "https://prow.k8s.io/job-history/x",
        }

    def gh_stub(self, issues_by_label):
        calls = []

        def fake_gh(*args, input_text=None):
            calls.append(args)
            if args[:2] == ("issue", "list"):
                label = args[args.index("--label") + 1]
                state = args[args.index("--state") + 1]
                return json.dumps(issues_by_label.get((label, state), []))
            return ""

        return fake_gh, calls

    def test_files_a_failing_test_issue_with_commit_and_history(self):
        fake_gh, calls = self.gh_stub({})
        with mock.patch.object(flake_report, "gh", fake_gh):
            actions = flake_report.update_issues(
                "o/r", [], [], dry_run=False, breakages=[self.finding()])
        self.assertEqual(actions, [
            "create: [FAILING] post-agent-sandbox-push-images: job fails on every recent run"])
        (create,) = [c for c in calls if c[:2] == ("issue", "create")]
        self.assertEqual(create[create.index("--label") + 1], "kind/failing-test")
        body = create[create.index("--body") + 1]
        self.assertIn(self.MARKER, body)
        self.assertIn("https://github.com/o/r/commit/31ee0e90aa2c7a62", body)
        self.assertIn("https://prow.k8s.io/job-history/x", body)
        self.assertIn("/kind failing-test", body)
        self.assertIn("last-reported-failure=600", body)
        # Dedup looks at kind/failing-test issues, not kind/flake ones.
        self.assertIn(("kind/failing-test", "open"),
                      {(c[c.index("--label") + 1], c[c.index("--state") + 1])
                       for c in calls if c[:2] == ("issue", "list")})

    def test_refreshes_only_on_newer_failures(self):
        existing = [{"number": 7, "title": "t",
                     "body": f"{self.MARKER}\n<!-- last-reported-failure=600 -->"}]
        fake_gh, calls = self.gh_stub({("kind/failing-test", "open"): existing})
        with mock.patch.object(flake_report, "gh", fake_gh):
            actions = flake_report.update_issues(
                "o/r", [], [], dry_run=False, breakages=[self.finding(600)])
            self.assertEqual(actions, ["skip #7 (no new failures): job post-agent-sandbox-push-images"])
            actions = flake_report.update_issues(
                "o/r", [], [], dry_run=False, breakages=[self.finding(700)])
        self.assertEqual(actions, ["update #7: job post-agent-sandbox-push-images"])
        (edit,) = [c for c in calls if c[:2] == ("issue", "edit")]
        self.assertEqual(edit[2], "7")
        self.assertNotIn("issue", {c[0] for c in calls if c[1] == "create"})

    def test_closed_issue_suppresses_refile_until_a_newer_failure(self):
        closed = [{"number": 9, "body": self.MARKER, "closedAt": "2026-01-02T00:00:00Z"}]
        closed_ms = 1767312000000
        fake_gh, calls = self.gh_stub({("kind/failing-test", "closed"): closed})
        with mock.patch.object(flake_report, "gh", fake_gh):
            actions = flake_report.update_issues(
                "o/r", [], [], dry_run=True, breakages=[self.finding(closed_ms)])
            self.assertEqual(actions, [
                "skip (closed #9, no failures since close): job post-agent-sandbox-push-images"])
            actions = flake_report.update_issues(
                "o/r", [], [], dry_run=True, breakages=[self.finding(closed_ms + 1)])
        self.assertEqual(actions, [
            "create: [FAILING] post-agent-sandbox-push-images: job fails on every recent run"])

    def job_flake(self, last_failure_ts=600):
        return {
            "job": "flaky", "tab": "post-agent-sandbox-push-images",
            "test": "post-agent-sandbox-push-images.Overall",
            "short": "post-agent-sandbox-push-images", "fails": 8, "passes": 28,
            "distinct_changelists": 8, "retest_flips": 0, "flaky_cells": 0,
            "self_regression_cols": 0, "last_failure_ts": last_failure_ts,
            "job_history": "https://prow.k8s.io/job-history/x",
            "tabs": ["post-agent-sandbox-push-images"],
            "job_histories": ["https://prow.k8s.io/job-history/x"],
        }

    def test_flaky_job_is_filed_as_kind_flake_with_job_wording(self):
        fake_gh, calls = self.gh_stub({})
        with mock.patch.object(flake_report, "gh", fake_gh):
            actions = flake_report.update_issues(
                "o/r", [self.job_flake()], [], dry_run=False)
        self.assertEqual(actions, [
            "create: [FLAKE] post-agent-sandbox-push-images: job fails intermittently"])
        (create,) = [c for c in calls if c[:2] == ("issue", "create")]
        self.assertEqual(create[create.index("--label") + 1], "kind/flake")
        body = create[create.index("--body") + 1]
        self.assertIn("<!-- flake-report:job-flake=post-agent-sandbox-push-images -->", body)
        self.assertIn("8 of 36 completed", body)
        self.assertNotIn("retest flip", body)
        self.assertNotIn("runner.py", body)

    def test_flaky_job_defers_to_a_manually_filed_issue_naming_the_tab(self):
        existing = [{"number": 2192, "body": "no marker",
                     "title": "post-agent-sandbox-push-images is flaky and a failure "
                              "skips the promoted images"}]
        fake_gh, calls = self.gh_stub({("kind/flake", "open"): existing})
        with mock.patch.object(flake_report, "gh", fake_gh):
            actions = flake_report.update_issues(
                "o/r", [self.job_flake()], [], dry_run=False)
        self.assertEqual(actions, ["skip #2192 (manually filed): post-agent-sandbox-push-images"])
        self.assertEqual([c for c in calls if c[1] in ("create", "edit")], [])

    def test_manual_match_needs_the_whole_tab_name_and_no_marker(self):
        # "periodic-x" must not claim the issue for "periodic-x-large", and
        # an issue the tool filed for another tab (it carries a marker) is
        # never mistaken for a hand-filed one.
        existing = [
            {"number": 1, "body": "", "title": "periodic-x-large keeps failing"},
            {"number": 2, "body": "<!-- flake-report:job-flake=periodic-x-large -->",
             "title": "[FLAKE] periodic-x: job fails intermittently"},
        ]
        self.assertIsNone(flake_report.find_manual_job_issue(existing, "periodic-x"))
        self.assertEqual(flake_report.find_manual_job_issue(
            existing, "periodic-x-large")["number"], 1)
        self.assertEqual(flake_report.find_manual_job_issue(
            [{"number": 3, "body": "", "title": "post-x is flaky (post-x)"}], "post-x")["number"], 3)
        # A hand-filed per-test flake issue that names the tab as the place
        # the test flakes is not the job's issue, but a hand-written job
        # title in the [FLAKE] form still is.
        self.assertIsNone(flake_report.find_manual_job_issue(
            [{"number": 4, "body": "", "title": "[FLAKE] TestFoo (post-x)"}], "post-x"))
        self.assertEqual(flake_report.find_manual_job_issue(
            [{"number": 6, "body": "", "title": "[FLAKE] Push images job (post-x)"}],
            "post-x")["number"], 6)
        self.assertEqual(flake_report.find_manual_job_issue(
            [{"number": 5, "body": "", "title": "[FLAKE] post-x: job fails intermittently"}],
            "post-x")["number"], 5)

    def test_no_breakages_means_no_failing_test_lookup(self):
        fake_gh, calls = self.gh_stub({})
        with mock.patch.object(flake_report, "gh", fake_gh):
            flake_report.update_issues("o/r", [], [], dry_run=True)
        self.assertEqual(len(calls), 2)


class HelperTest(unittest.TestCase):
    def test_suite_of(self):
        self.assertEqual(flake_report.suite_of("pytest.test_x"), "pytest")
        self.assertEqual(flake_report.suite_of(
            "src/__tests__/tunnel.test.ts.PodTunnel > relays bytes"),
            "src/__tests__/tunnel.test.ts")
        self.assertEqual(flake_report.suite_of(
            "test-e2e-typescript-sdk.test.ts.Sandbox > creates"),
            "test-e2e-typescript-sdk.test.ts")
        self.assertEqual(flake_report.suite_of(
            "sigs.k8s.io/agent-sandbox/test/e2e/extensions.TestFoo/sub"),
            "sigs.k8s.io/agent-sandbox/test/e2e/extensions")
        self.assertEqual(flake_report.suite_of("pkg.TestA"), "pkg")
        self.assertEqual(flake_report.suite_of("weird"), "other")

    def test_test_source_paths(self):
        self.assertIn("test/e2e/clients/python/",
                      flake_report.test_source_paths("pytest.test_x"))
        # SDK implementation changes break tests in any vitest file, so the
        # whole SDK tree counts, not just the test's own file.
        ts = flake_report.test_source_paths("src/__tests__/tunnel.test.ts.PodTunnel > x")
        self.assertTrue(flake_report.touches(
            ["clients/typescript/agentic-sandbox-client/src/tunnel.ts"], ts))
        self.assertTrue(flake_report.touches(
            ["test/e2e/clients/typescript/framework/helpers.ts"], ts))
        self.assertFalse(flake_report.touches(["clients/python/x.py"], ts))
        self.assertEqual(flake_report.test_source_paths(
            "sigs.k8s.io/agent-sandbox/test/e2e/extensions.TestFoo"),
            ["test/e2e/extensions/"])
        self.assertEqual(flake_report.test_source_paths("weird"), [])

    def test_touches(self):
        self.assertTrue(flake_report.touches(["test/e2e/clients/python/conftest.py"],
                                             ["test/e2e/clients/python/"]))
        self.assertTrue(flake_report.touches(["a/b.ts"], ["a/b.ts"]))
        self.assertFalse(flake_report.touches(["README.md"], ["test/e2e/clients/python/"]))
        self.assertFalse(flake_report.touches(None, ["x/"]))

    def test_pr_number_from_dir(self):
        self.assertEqual(flake_report.pr_number_from_dir(
            "https://storage.googleapis.com/kubernetes-ci-logs/pr-logs/pull/"
            "kubernetes-sigs_agent-sandbox/1827/presubmit-agent-sandbox-test-e2e/210"),
            "1827")
        self.assertIsNone(flake_report.pr_number_from_dir(
            "https://storage.googleapis.com/kubernetes-ci-logs/logs/periodic/210"))
        self.assertIsNone(flake_report.pr_number_from_dir(None))

    def test_align_messages(self):
        # Aligned when lengths match.
        self.assertEqual(flake_report.align_messages([12, 1, 0], ["a", "", "c"]),
                         {0: "a", 2: "c"})
        # Compressed to non-empty cells otherwise.
        self.assertEqual(flake_report.align_messages([0, 12, 0, 1], ["x", "y"]),
                         {1: "x", 3: "y"})
        self.assertEqual(flake_report.align_messages([12, 12], None), {})

    def test_make_pr_files_lookup_caches_and_tolerates_failure(self):
        calls = []

        def fake_gh(*args, input_text=None):
            calls.append(args)
            if "9" in args:
                raise RuntimeError("boom")
            return "a.py\nb.py\n"

        with mock.patch.object(flake_report, "gh", fake_gh):
            lookup = flake_report.make_pr_files_lookup("o/r")
            self.assertEqual(lookup("8"), ["a.py", "b.py"])
            self.assertEqual(lookup("8"), ["a.py", "b.py"])
            self.assertIsNone(lookup("9"))
        self.assertEqual(len(calls), 2)

    def test_make_pr_files_lookup_without_gh_binary(self):
        # Report-only mode on a machine without gh: the lookup must degrade
        # to "unknown", not raise and skip the tab.
        with mock.patch.object(flake_report, "gh",
                               side_effect=FileNotFoundError("gh")):
            lookup = flake_report.make_pr_files_lookup("o/r")
            self.assertIsNone(lookup("8"))
