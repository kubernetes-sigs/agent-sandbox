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

"""Unit tests for push-helm-chart."""

import argparse
import contextlib
import hashlib
import importlib.util
import io
import os
import subprocess
import sys
import tarfile
import tempfile
import unittest
from importlib.machinery import SourceFileLoader
from unittest import mock

_SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, _SCRIPT_DIR)

_loader = SourceFileLoader(
    "push_helm_chart", os.path.join(_SCRIPT_DIR, "push-helm-chart")
)
_spec = importlib.util.spec_from_loader("push_helm_chart", _loader)
push_helm_chart = importlib.util.module_from_spec(_spec)
_loader.exec_module(push_helm_chart)

_REPO_ROOT = os.path.normpath(os.path.join(_SCRIPT_DIR, "..", ".."))
_REAL_CHART_DIRS = [os.path.join(_REPO_ROOT, "helm"), os.path.join(_REPO_ROOT, "sandbox-router/helm")]


def _fake_git_tags(tags):
    def _run(cmd, **kwargs):
        assert cmd[:3] == ["git", "tag", "--points-at"]
        return subprocess.CompletedProcess(cmd, 0, stdout="\n".join(tags), stderr="")
    return _run


class TestParseChartName(unittest.TestCase):

    def test_parses_name(self):
        contents = "apiVersion: v2\nname: agent-sandbox\nversion: 0.1.2\n"
        self.assertEqual("agent-sandbox", push_helm_chart.parse_chart_name(contents))

    def test_requires_name(self):
        with self.assertRaises(ValueError):
            push_helm_chart.parse_chart_name("version: 0.1.2\n")


class TestFindHeadReleaseTags(unittest.TestCase):

    def test_stable_tag_on_head_is_detected(self):
        with mock.patch.object(push_helm_chart.subprocess, "run", _fake_git_tags(["v1.2.3"])):
            self.assertEqual(["v1.2.3"], push_helm_chart.find_head_release_tags("/repo"))

    def test_no_tag_on_head_returns_empty_list(self):
        with mock.patch.object(push_helm_chart.subprocess, "run", _fake_git_tags([])):
            self.assertEqual([], push_helm_chart.find_head_release_tags("/repo"))

    def test_prerelease_tag_on_head_is_ignored(self):
        with mock.patch.object(push_helm_chart.subprocess, "run", _fake_git_tags(["v1.2.3-rc1", "v1.2.3rc1"])):
            self.assertEqual([], push_helm_chart.find_head_release_tags("/repo"))

    def test_multiple_stable_tags_on_head_are_returned_sorted(self):
        with mock.patch.object(push_helm_chart.subprocess, "run", _fake_git_tags(["v1.2.4", "v1.2.3"])):
            self.assertEqual(["v1.2.3", "v1.2.4"], push_helm_chart.find_head_release_tags("/repo"))


class TestCheckReleaseTag(unittest.TestCase):

    def test_tag_must_resolve_to_head(self):
        with mock.patch.object(push_helm_chart.subprocess, "run", side_effect=[
            subprocess.CompletedProcess([], 0, stdout="abc\n"),
            subprocess.CompletedProcess([], 0, stdout="abc\n"),
        ]) as run:
            push_helm_chart.check_release_tag("v1.2.3", "/repo")
        self.assertEqual(
            ["git", "rev-parse", "--verify", "refs/tags/v1.2.3^{commit}"],
            run.call_args_list[1].args[0],
        )

    def test_mismatched_tag_is_rejected(self):
        with mock.patch.object(push_helm_chart.subprocess, "run", side_effect=[
            subprocess.CompletedProcess([], 0, stdout="abc\n"),
            subprocess.CompletedProcess([], 0, stdout="def\n"),
        ]):
            with self.assertRaisesRegex(ValueError, "does not point at HEAD"):
                push_helm_chart.check_release_tag("v1.2.3", "/repo")

    def test_missing_tag_includes_git_stderr(self):
        with mock.patch.object(push_helm_chart.subprocess, "run", side_effect=[
            subprocess.CompletedProcess([], 0, stdout="abc\n"),
            subprocess.CalledProcessError(128, ["git"], stderr="fatal: Needed a single revision\n"),
        ]):
            with self.assertRaisesRegex(ValueError, "could not be resolved: fatal: Needed a single revision"):
                push_helm_chart.check_release_tag("v9.9.9", "/repo")


class TestCheckChartSource(unittest.TestCase):

    def test_clean_repository_chart_is_accepted(self):
        with mock.patch.object(
            push_helm_chart.subprocess,
            "run",
            return_value=subprocess.CompletedProcess([], 0, stdout=""),
        ) as run:
            push_helm_chart.check_chart_source("/repo", "sandbox-router/helm")
        self.assertEqual(
            ["git", "status", "--porcelain", "--untracked-files=all", "--ignored", "--", "sandbox-router/helm/"],
            run.call_args.args[0],
        )

    def test_dirty_or_extra_chart_files_are_rejected(self):
        for status in (" M helm/values.yaml", "M  helm/values.yaml",
                       "?? helm/extra.txt", "!! helm/ignored.txt"):
            with self.subTest(status=status):
                with mock.patch.object(
                    push_helm_chart.subprocess,
                    "run",
                    return_value=subprocess.CompletedProcess([], 0, stdout=status + "\n"),
                ):
                    with self.assertRaisesRegex(ValueError, "local changes or extra files"):
                        push_helm_chart.check_chart_source("/repo", "helm")


class TestOciRef(unittest.TestCase):

    PREFIX = "us-central1-docker.pkg.dev/k8s-staging-images/agent-sandbox"

    def test_registry_host(self):
        self.assertEqual(
            "us-central1-docker.pkg.dev",
            push_helm_chart.registry_host(self.PREFIX),
        )

    def test_oci_charts_repo(self):
        self.assertEqual(
            f"oci://{self.PREFIX}/charts",
            push_helm_chart.oci_charts_repo(self.PREFIX),
        )

    @mock.patch.object(push_helm_chart.subprocess, "check_call")
    def test_package_chart_passes_version_and_app_version(self, mock_call):
        push_helm_chart.package_chart(
            "/repo", "/repo/helm", "/tmp/out",
            chart_version="0.3.10", app_version="v0.3.10",
            helm_bin="/bin/helm",
        )
        cmd = mock_call.call_args[0][0]
        self.assertEqual(
            ["/bin/helm", "package", "/repo/helm", "--destination", "/tmp/out",
             "--version", "0.3.10", "--app-version", "v0.3.10"],
            cmd,
        )

    @mock.patch.object(push_helm_chart.subprocess, "check_call")
    def test_push_chart_passes_charts_repo_without_chart_name(self, mock_call):
        push_helm_chart.push_chart(
            "/repo", "/tmp/out", self.PREFIX, "agent-sandbox", "0.3.10",
            helm_bin="/bin/helm",
        )
        cmd = mock_call.call_args[0][0]
        self.assertEqual(
            ["/bin/helm", "push", "/tmp/out/agent-sandbox-0.3.10.tgz",
             f"oci://{self.PREFIX}/charts"],
            cmd,
        )

    @mock.patch.object(push_helm_chart.time, "sleep")
    @mock.patch.object(push_helm_chart.subprocess, "check_call")
    def test_push_chart_retries_on_transient_failure(self, mock_call, mock_sleep):
        mock_call.side_effect = [
            subprocess.CalledProcessError(1, ["helm", "push"]),
            None,
        ]
        push_helm_chart.push_chart(
            "/repo", "/tmp/out", self.PREFIX, "agent-sandbox", "0.3.10",
            helm_bin="/bin/helm",
        )
        self.assertEqual(2, mock_call.call_count)
        mock_sleep.assert_called_once_with(2.0)


class TestEnsureHelm(unittest.TestCase):

    def _make_helm_tarball(self, os_name, arch, payload):
        buf = io.BytesIO()
        with tarfile.open(fileobj=buf, mode="w:gz") as tf:
            info = tarfile.TarInfo(name=f"{os_name}-{arch}/helm")
            info.size = len(payload)
            info.mode = 0o755
            tf.addfile(info, io.BytesIO(payload))
        return buf.getvalue()

    def test_respects_helm_bin_env(self):
        with mock.patch.dict(os.environ, {"HELM_BIN": "/custom/helm"}):
            self.assertEqual("/custom/helm", push_helm_chart.ensure_helm("/repo"))

    def test_downloads_verifies_and_extracts_pinned_helm(self):
        payload = b"#!/bin/sh\necho helm\n"
        tarball = self._make_helm_tarball("linux", "amd64", payload)
        sha = hashlib.sha256(tarball).hexdigest()

        resp = mock.MagicMock()
        resp.__enter__.return_value = resp
        resp.read.return_value = tarball

        with tempfile.TemporaryDirectory() as repo_root, \
             mock.patch.dict(os.environ, {}, clear=True), \
             mock.patch.object(push_helm_chart, "host_platform", return_value=("linux", "amd64")), \
             mock.patch.dict(push_helm_chart.HELM_SHA256, {("linux", "amd64"): sha}), \
             mock.patch.object(push_helm_chart.urllib.request, "urlopen", return_value=resp) as mock_open:
            helm_path = push_helm_chart.ensure_helm(repo_root)
            self.assertTrue(os.path.isfile(helm_path))
            self.assertTrue(os.access(helm_path, os.X_OK))
            with open(helm_path, "rb") as f:
                self.assertEqual(payload, f.read())
            self.assertEqual(1, mock_open.call_count)

            self.assertEqual(helm_path, push_helm_chart.ensure_helm(repo_root))
            self.assertEqual(1, mock_open.call_count)

    def test_rejects_checksum_mismatch(self):
        tarball = self._make_helm_tarball("linux", "amd64", b"bad")
        resp = mock.MagicMock()
        resp.__enter__.return_value = resp
        resp.read.return_value = tarball

        with tempfile.TemporaryDirectory() as repo_root, \
             mock.patch.dict(os.environ, {}, clear=True), \
             mock.patch.object(push_helm_chart, "host_platform", return_value=("linux", "amd64")), \
             mock.patch.dict(push_helm_chart.HELM_SHA256, {("linux", "amd64"): "0" * 64}), \
             mock.patch.object(push_helm_chart.urllib.request, "urlopen", return_value=resp):
            with self.assertRaises(RuntimeError):
                push_helm_chart.ensure_helm(repo_root)
            expected_path = os.path.join(
                repo_root, "dev", "tools", "tmp",
                f"helm-{push_helm_chart.HELM_VERSION}-linux-amd64", "helm",
            )
            self.assertFalse(os.path.exists(expected_path))


def _make_args(**overrides):
    defaults = dict(
        image_prefix=None,
        tag=None,
        push=False,
    )
    defaults.update(overrides)
    return argparse.Namespace(**defaults)


class TestMain(unittest.TestCase):

    def setUp(self):
        for name in ("check_release_tag", "check_chart_source",
                     "configure_gcloud_for_registry"):
            patcher = mock.patch.object(push_helm_chart, name)
            setattr(self, name, patcher.start())
            self.addCleanup(patcher.stop)

    def test_non_release_head_skips_without_downloading_helm(self):
        with mock.patch.object(push_helm_chart, "find_head_release_tags", return_value=[]), \
             mock.patch.object(push_helm_chart, "ensure_helm") as ensure_helm, \
             mock.patch.object(push_helm_chart, "package_chart") as package, \
             mock.patch.object(push_helm_chart, "push_chart") as push:
            code = push_helm_chart.main(_make_args(push=True))
        self.assertEqual(0, code)
        ensure_helm.assert_not_called()
        package.assert_not_called()
        push.assert_not_called()

    def test_multiple_stable_tags_on_head_logs_once_without_contradiction(self):
        stdout, stderr = io.StringIO(), io.StringIO()
        with mock.patch.object(push_helm_chart, "find_head_release_tags", return_value=["v1.2.3", "v1.2.4"]), \
             mock.patch.object(push_helm_chart, "ensure_helm") as ensure_helm, \
             contextlib.redirect_stdout(stdout), \
             contextlib.redirect_stderr(stderr):
            code = push_helm_chart.main(_make_args(push=True))
        self.assertEqual(0, code)
        ensure_helm.assert_not_called()
        self.assertIn("multiple stable release tags", stderr.getvalue())
        self.assertEqual("", stdout.getvalue())

    def test_empty_tag_falls_back_to_head_tag_detection(self):
        with mock.patch.object(push_helm_chart, "find_head_release_tags", return_value=["v1.2.3"]), \
             mock.patch.object(push_helm_chart, "ensure_helm", return_value="/bin/helm"), \
             mock.patch.object(push_helm_chart, "package_chart") as package, \
             mock.patch.object(push_helm_chart, "push_chart"):
            code = push_helm_chart.main(_make_args(tag="", push=False))
        self.assertEqual(0, code)
        self.assertEqual("1.2.3", package.call_args.kwargs["chart_version"])

    def test_non_stable_tag_skips_without_downloading_helm(self):
        for ref in ("main", "v1.2.3-rc1", "v1.2.3rc1", "v1.2.3.post1", "v20261102-v1.2.3"):
            with self.subTest(ref=ref):
                with mock.patch.object(push_helm_chart, "ensure_helm") as ensure_helm, \
                     mock.patch.object(push_helm_chart, "package_chart") as package, \
                     mock.patch.object(push_helm_chart, "push_chart") as push:
                    code = push_helm_chart.main(_make_args(tag=ref, push=True))
                self.assertEqual(0, code)
                ensure_helm.assert_not_called()
                package.assert_not_called()
                push.assert_not_called()

    def test_stable_tag_dry_run_packages_without_pushing_or_git_checks(self):
        with mock.patch.object(push_helm_chart, "ensure_helm", return_value="/bin/helm"), \
             mock.patch.object(push_helm_chart, "package_chart") as package, \
             mock.patch.object(push_helm_chart, "push_chart") as push:
            code = push_helm_chart.main(_make_args(tag="v1.2.3", push=False))

        self.assertEqual(0, code)
        self.check_release_tag.assert_not_called()
        self.check_chart_source.assert_not_called()
        self.assertEqual(_REAL_CHART_DIRS, [c.args[1] for c in package.call_args_list])
        for call in package.call_args_list:
            self.assertEqual("1.2.3", call.kwargs["chart_version"])
            self.assertEqual("v1.2.3", call.kwargs["app_version"])
        self.assertFalse(os.path.exists(package.call_args.args[2]))
        push.assert_not_called()
        self.configure_gcloud_for_registry.assert_not_called()

    def test_stable_tag_push_validates_and_pushes(self):
        with mock.patch.object(push_helm_chart, "ensure_helm", return_value="/bin/helm"), \
             mock.patch.object(push_helm_chart, "package_chart") as package, \
             mock.patch.object(push_helm_chart, "push_chart") as push:
            code = push_helm_chart.main(_make_args(tag="v1.2.3", push=True))

        self.assertEqual(0, code)
        self.check_release_tag.assert_called_once_with("v1.2.3", _REPO_ROOT)
        self.assertEqual(
            [mock.call(_REPO_ROOT, "helm"), mock.call(_REPO_ROOT, "sandbox-router/helm")],
            self.check_chart_source.call_args_list,
        )
        self.assertEqual(_REAL_CHART_DIRS, [c.args[1] for c in package.call_args_list])
        for call in package.call_args_list:
            self.assertEqual("1.2.3", call.kwargs["chart_version"])
            self.assertEqual("v1.2.3", call.kwargs["app_version"])
        self.configure_gcloud_for_registry.assert_called_once_with(
            push_helm_chart.DEFAULT_IMAGE_PREFIX
        )
        self.assertEqual(
            [("agent-sandbox", "1.2.3"), ("sandbox-router", "1.2.3")],
            [c.args[3:5] for c in push.call_args_list],
        )

    def test_published_names_match_chart_yaml(self):
        for artifact, source in push_helm_chart.utils.CHARTS_TO_PROMOTE.items():
            with self.subTest(artifact=artifact):
                with open(os.path.join(_REPO_ROOT, source, "Chart.yaml")) as f:
                    name = push_helm_chart.parse_chart_name(f.read())
                self.assertEqual(f"charts/{name}", artifact)

    def test_packaging_failure_blocks_every_push(self):
        failure = subprocess.CalledProcessError(1, ["helm", "package"])
        with mock.patch.object(push_helm_chart, "ensure_helm", return_value="/bin/helm"), \
             mock.patch.object(push_helm_chart, "package_chart", side_effect=[None, failure]), \
             mock.patch.object(push_helm_chart, "push_chart") as push:
            with self.assertRaises(subprocess.CalledProcessError):
                push_helm_chart.main(_make_args(tag="v1.2.3", push=True))
        push.assert_not_called()

    def test_dirty_chart_blocks_push_before_packaging(self):
        self.check_chart_source.side_effect = ValueError("dirty chart")
        with mock.patch.object(push_helm_chart, "ensure_helm") as ensure_helm, \
             mock.patch.object(push_helm_chart, "package_chart") as package, \
             mock.patch.object(push_helm_chart, "push_chart") as push:
            with self.assertRaisesRegex(SystemExit, "ERROR: dirty chart"):
                push_helm_chart.main(_make_args(tag="v1.2.3", push=True))
        ensure_helm.assert_not_called()
        package.assert_not_called()
        push.assert_not_called()

    def test_mismatched_tag_blocks_push_before_packaging(self):
        self.check_release_tag.side_effect = ValueError("tag mismatch")
        with mock.patch.object(push_helm_chart, "ensure_helm") as ensure_helm, \
             mock.patch.object(push_helm_chart, "package_chart") as package, \
             mock.patch.object(push_helm_chart, "push_chart") as push:
            with self.assertRaisesRegex(SystemExit, "ERROR: tag mismatch"):
                push_helm_chart.main(_make_args(tag="v1.2.3", push=True))
        ensure_helm.assert_not_called()
        package.assert_not_called()
        push.assert_not_called()


class TestParser(unittest.TestCase):

    def test_defaults_with_empty_environment(self):
        with mock.patch.dict(os.environ, {}, clear=True):
            args = push_helm_chart.make_parser().parse_args([])
            self.assertIsNone(args.image_prefix)
            self.assertIsNone(args.tag)
            self.assertFalse(args.push)


if __name__ == "__main__":
    unittest.main()
