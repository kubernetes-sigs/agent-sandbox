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

"""Unit tests for dev/tools/tag-promote-images."""

import contextlib
import importlib.util
import io
import itertools
import os
import subprocess
import sys
import tempfile
import textwrap
import unittest
from importlib.machinery import SourceFileLoader
from unittest import mock
import yaml

_TOOLS_DIR = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, _TOOLS_DIR)
_TAG_PROMOTE_PATH = os.path.join(_TOOLS_DIR, "tag-promote-images")
_loader = SourceFileLoader("tag_promote_images", _TAG_PROMOTE_PATH)
_spec = importlib.util.spec_from_loader("tag_promote_images", _loader)
tag_promote = importlib.util.module_from_spec(_spec)
_loader.exec_module(tag_promote)

_IMAGE = "sandboxd"
_IMAGE_PATH = f"{tag_promote.STAGING_REPO_BASE}/{_IMAGE}"
_DIGEST = "sha256:" + "a1" * 32

# The commands that tag-promote-images runs, as argument tuples.
_GH_VERSION = ("gh", "--version")
_GH_AUTH_STATUS = ("gh", "auth", "status")
_CRANE_VERSION = ("crane", "version")
_CRANE_LS = ("crane", "ls", _IMAGE_PATH)

# `crane ls` prints one tag per line. This is the shape of a staging repository
# before and after the image build of git tag v1.0.11 is pushed.
_TAGS_BEFORE_BUILD = (
    "buildcache\n"
    "latest-main\n"
    "v20261105-v1.0.10\n"
    "v20261105-v1.0.10-1-ga6c8be8\n"
    "v20261105-v1.0.10-1-ga6c8be8-main\n"
    "v20261105-v1.0.10-main\n"
    "v20261106-v1.0.10\n"
    "v20261106-v1.0.10-main\n"
)
_TAGS_AFTER_BUILD = _TAGS_BEFORE_BUILD + (
    "v20261112-v1.0.11\n"
    "v20261112-v1.0.11-main\n"
)


def _crane_digest(staging_tag):
    """Returns the `crane digest` command for a staging tag of the test image."""
    return ("crane", "digest", f"{_IMAGE_PATH}:{staging_tag}")


def _ok(stdout=""):
    """A scripted command result: exit code 0 with the given stdout."""
    return (0, stdout, "")


def _fail(stderr="", returncode=1, stdout=""):
    """A scripted command result: non-zero exit code with the given stderr."""
    return (returncode, stdout, stderr)


class _FakeCli:
    """Stands in for subprocess.run, so that no real command runs.

    Records each command in `commands`. A command that is not scripted, or that
    runs more often than scripted, fails the test. This also proves that no
    other tool (for example gcloud) is called.
    """

    def __init__(self):
        self.commands = []
        self._results = {}

    def script(self, results_by_command):
        """Sets the results of each command, consumed in order, one per call.

        A result is an (exit code, stdout, stderr) tuple or an exception to raise.
        """
        self._results = {
            tuple(command): list(results)
            for command, results in results_by_command.items()
        }

    def programs(self):
        """Returns the set of executables that were called."""
        return {command[0] for command in self.commands}

    def __call__(self, cmd, **kwargs):
        command = tuple(cmd)
        self.commands.append(command)
        pending = self._results.get(command)
        if not pending:
            raise AssertionError(f"Unexpected command: {' '.join(command)}")
        result = pending.pop(0)
        if isinstance(result, BaseException):
            raise result
        returncode, stdout, stderr = result
        if kwargs.get("check") and returncode != 0:
            raise subprocess.CalledProcessError(returncode, cmd, output=stdout, stderr=stderr)
        return subprocess.CompletedProcess(cmd, returncode, stdout=stdout, stderr=stderr)


class _FakeCliTestCase(unittest.TestCase):
    """Base class: no real commands, no real sleeping, and captured output."""

    def setUp(self):
        patches = contextlib.ExitStack()
        self.addCleanup(patches.close)
        self.cli = _FakeCli()
        patches.enter_context(mock.patch.object(tag_promote.subprocess, "run", self.cli))
        self.sleep = patches.enter_context(mock.patch.object(tag_promote.time, "sleep"))
        self.stdout = patches.enter_context(contextlib.redirect_stdout(io.StringIO()))


def _wait_messages(mock_print):
    """Returns the print() calls that report polling progress."""
    return [
        call
        for call in mock_print.call_args_list
        if call.args and "Still waiting" in call.args[0]
    ]


class TagPromoteImagesListTest(unittest.TestCase):
    """Tests that IMAGES_TO_PROMOTE contains the expected images."""

    def test_images_to_promote_contains_required_images(self):
        expected = [
            "agent-sandbox-controller",
            "chrome-sandbox",
            "python-runtime-sandbox",
            "sandbox-router-go",
            "sandboxd",
        ]
        self.assertEqual(tag_promote.IMAGES_TO_PROMOTE, expected)


class UpdateImagesYamlTest(unittest.TestCase):
    """Tests updating images.yaml with new digests."""

    def setUp(self):
        self._temp_files = []

    def tearDown(self):
        for f in self._temp_files:
            if os.path.exists(f):
                os.unlink(f)

    def _write_temp_yaml(self, content):
        tmp = tempfile.NamedTemporaryFile(mode="w", suffix=".yaml", delete=False)
        tmp.write(textwrap.dedent(content))
        tmp.close()
        self._temp_files.append(tmp.name)
        return tmp.name

    def test_update_images_yaml_inserts_digests(self):
        sample_yaml = """
        images:
          - name: agent-sandbox-controller
            dmap:
              "sha256:old1": ["v0.1.0"]
          - name: chrome-sandbox
            dmap:
              "sha256:old2": ["v0.1.0"]
          - name: python-runtime-sandbox
            dmap:
              "sha256:old3": ["v0.1.0"]
          - name: sandbox-router-go
            dmap:
              "sha256:old4": ["v0.1.0"]
        """
        yaml_path = self._write_temp_yaml(sample_yaml)
        collected_digests = {
            "agent-sandbox-controller": "sha256:new1",
            "chrome-sandbox": "sha256:new2",
            "python-runtime-sandbox": "sha256:new3",
            "sandbox-router-go": "sha256:new4",
        }

        tag_promote.update_images_yaml(yaml_path, "v0.2.0", collected_digests)

        with open(yaml_path, "r") as f:
            content = f.read()

        self.assertIn('"sha256:new1": ["v0.2.0"]', content)
        self.assertIn('"sha256:new2": ["v0.2.0"]', content)
        self.assertIn('"sha256:new3": ["v0.2.0"]', content)
        self.assertIn('"sha256:new4": ["v0.2.0"]', content)
        # Old entries should be preserved
        self.assertIn('"sha256:old1": ["v0.1.0"]', content)

    def test_update_images_yaml_replaces_duplicate_tag(self):
        sample_yaml = """
        images:
          - name: sandbox-router-go
            dmap:
              "sha256:old_v2": ["v0.2.0"]
        """
        yaml_path = self._write_temp_yaml(sample_yaml)
        collected_digests = {
            "sandbox-router-go": "sha256:new_v2",
        }

        tag_promote.update_images_yaml(yaml_path, "v0.2.0", collected_digests)

        with open(yaml_path, "r") as f:
            content = f.read()

        self.assertIn('"sha256:new_v2": ["v0.2.0"]', content)
        self.assertNotIn('"sha256:old_v2": ["v0.2.0"]', content)

    def test_update_images_yaml_appends_missing_image_block(self):
        sample_yaml = """
        images:
          - name: agent-sandbox-controller
            dmap:
              "sha256:old1": ["v0.1.0"]
          - name: chrome-sandbox
            dmap:
              "sha256:old2": ["v0.1.0"]
          - name: python-runtime-sandbox
            dmap:
              "sha256:old3": ["v0.1.0"]
        """
        yaml_path = self._write_temp_yaml(sample_yaml)
        collected_digests = {
            "agent-sandbox-controller": "sha256:new1",
            "chrome-sandbox": "sha256:new2",
            "python-runtime-sandbox": "sha256:new3",
            "sandbox-router-go": "sha256:new4",
        }

        tag_promote.update_images_yaml(yaml_path, "v1.0.0", collected_digests)

        with open(yaml_path, "r") as f:
            content = f.read()

        self.assertIn('"sha256:new1": ["v1.0.0"]', content)
        self.assertIn('"sha256:new2": ["v1.0.0"]', content)
        self.assertIn('"sha256:new3": ["v1.0.0"]', content)
        self.assertIn("- name: sandbox-router-go", content)
        self.assertIn('"sha256:new4": ["v1.0.0"]', content)

    def test_update_images_yaml_appends_missing_image_block_top_level(self):
        sample_yaml = """- name: agent-sandbox-controller
  dmap:
    "sha256:old1": ["v0.1.0"]
- name: chrome-sandbox
  dmap:
    "sha256:old2": ["v0.1.0"]
"""
        yaml_path = self._write_temp_yaml(sample_yaml)
        collected_digests = {
            "agent-sandbox-controller": "sha256:new1",
            "chrome-sandbox": "sha256:new2",
            "sandbox-router-go": "sha256:new4",
        }

        tag_promote.update_images_yaml(yaml_path, "v1.0.0", collected_digests)

        with open(yaml_path, "r") as f:
            content = f.read()

        self.assertIn("- name: sandbox-router-go\n  dmap:\n    \"sha256:new4\": [\"v1.0.0\"]", content)

    def test_update_images_yaml_fails_when_digest_is_none(self):
        sample_yaml = """- name: agent-sandbox-controller
  dmap:
    "sha256:old1": ["v0.1.0"]
"""
        yaml_path = self._write_temp_yaml(sample_yaml)
        collected_digests = {
            "agent-sandbox-controller": None,
        }

        with self.assertRaises(SystemExit) as cm:
            tag_promote.update_images_yaml(yaml_path, "v1.0.0", collected_digests)
        self.assertEqual(cm.exception.code, 1)

    def test_update_images_yaml_appends_to_empty_wrapped_images_manifest(self):
        sample_yaml = """images:\n"""
        yaml_path = self._write_temp_yaml(sample_yaml)
        collected_digests = {
            "sandbox-router-go": "sha256:new4",
        }

        tag_promote.update_images_yaml(yaml_path, "v1.0.0", collected_digests)

        with open(yaml_path, "r") as f:
            content = f.read()

        self.assertIn("images:\n  - name: sandbox-router-go\n    dmap:\n      \"sha256:new4\": [\"v1.0.0\"]", content)
        parsed = yaml.safe_load(content)
        self.assertEqual(
            parsed,
            {
                "images": [
                    {
                        "name": "sandbox-router-go",
                        "dmap": {
                            "sha256:new4": ["v1.0.0"],
                        },
                    }
                ]
            },
        )

    def test_update_images_yaml_fails_when_existing_block_missing_dmap(self):
        sample_yaml = """- name: sandbox-router-go
  some_other_field: val
"""
        yaml_path = self._write_temp_yaml(sample_yaml)
        collected_digests = {
            "sandbox-router-go": "sha256:new4",
        }

        with self.assertRaises(SystemExit) as cm:
            tag_promote.update_images_yaml(yaml_path, "v1.0.0", collected_digests)
        self.assertEqual(cm.exception.code, 1)

        # Ensure duplicate block was not appended
        with open(yaml_path, "r") as f:
            content = f.read()
        self.assertEqual(content.count("- name: sandbox-router-go"), 1)

    def test_update_images_yaml_appends_to_flow_style_empty_images_manifest(self):
        sample_yaml = """images: []\n"""
        yaml_path = self._write_temp_yaml(sample_yaml)
        collected_digests = {
            "sandbox-router-go": "sha256:new4",
        }

        tag_promote.update_images_yaml(yaml_path, "v1.0.0", collected_digests)

        with open(yaml_path, "r") as f:
            content = f.read()

        parsed = yaml.safe_load(content)
        self.assertEqual(
            parsed,
            {
                "images": [
                    {
                        "name": "sandbox-router-go",
                        "dmap": {
                            "sha256:new4": ["v1.0.0"],
                        },
                    }
                ]
            },
        )

    def test_update_images_yaml_exact_name_matching_prevents_prefix_collision(self):
        sample_yaml = """- name: sandbox-router-go
  dmap:
    "sha256:old_go": ["v0.1.0"]
- name: sandbox-router
  dmap:
    "sha256:old_router": ["v0.1.0"]
"""
        yaml_path = self._write_temp_yaml(sample_yaml)
        collected_digests = {
            "sandbox-router": "sha256:new_router",
            "sandbox-router-go": "sha256:new_go",
        }

        tag_promote.update_images_yaml(yaml_path, "v1.0.0", collected_digests)

        with open(yaml_path, "r") as f:
            content = f.read()

        parsed = yaml.safe_load(content)
        self.assertEqual(
            parsed,
            [
                {
                    "name": "sandbox-router-go",
                    "dmap": {
                        "sha256:new_go": ["v1.0.0"],
                        "sha256:old_go": ["v0.1.0"],
                    },
                },
                {
                    "name": "sandbox-router",
                    "dmap": {
                        "sha256:new_router": ["v1.0.0"],
                        "sha256:old_router": ["v0.1.0"],
                    },
                },
            ],
        )

    def test_parse_image_name(self):
        self.assertEqual(tag_promote.parse_image_name("- name: my-image"), "my-image")
        self.assertEqual(tag_promote.parse_image_name("  - name: my-image"), "my-image")
        self.assertEqual(tag_promote.parse_image_name("- name: 'my-image'"), "my-image")
        self.assertEqual(tag_promote.parse_image_name('- name: "my-image"'), "my-image")
        self.assertEqual(tag_promote.parse_image_name("- name: my-image # comment"), "my-image")
        self.assertIsNone(tag_promote.parse_image_name("- name:"))
        self.assertIsNone(tag_promote.parse_image_name("# - name: commented"))
        self.assertIsNone(tag_promote.parse_image_name("images: []"))


class StagingTagSelectionTest(unittest.TestCase):
    """Tests which staging tag is selected for a git tag."""

    def test_accepts_staging_tag_of_git_tag(self):
        self.assertEqual(
            tag_promote.select_latest_staging_tag(["v20261203-v0.1.0-main"], "v0.1.0"),
            "v20261203-v0.1.0-main",
        )

    def test_rejects_tags_that_are_not_a_full_match(self):
        rejected = [
            "v20261203-v0x1y0-main",  # The dots of the git tag are literal.
            "v20261203-v0.1.0",  # No -main suffix.
            "v20261203-v0.1.0-main-extra",
            "xv20261203-v0.1.0-main",
            "v2026120-v0.1.0-main",  # 7-digit date.
            "v202612030-v0.1.0-main",  # 9-digit date.
            "v20261203-v0.1.0.post1-main",
            "v20261203-v0.1.0-3-gabc1234-main",  # Build of a later commit.
            "v20261203-v0.1.10-main",
            "latest-main",
            "v20261203-v0.1.0-main\n",
            "v\uff12\uff10\uff12\uff16\uff11\uff12\uff10\uff13-v0.1.0-main",  # Non-ASCII digits.
            "",
        ]
        for staging_tag in rejected:
            with self.subTest(staging_tag=staging_tag):
                self.assertIsNone(
                    tag_promote.select_latest_staging_tag([staging_tag], "v0.1.0")
                )

    def test_git_tag_with_regex_characters_matches_literally(self):
        # Without escaping, "+" is a quantifier and this tag does not match itself.
        self.assertEqual(
            tag_promote.select_latest_staging_tag(
                ["v20261203-v0.1.0+rc.1-main"], "v0.1.0+rc.1"
            ),
            "v20261203-v0.1.0+rc.1-main",
        )

    def test_newest_build_date_wins_in_any_input_order(self):
        staging_tags = [
            "v20251231-v1.0.10-main",
            "v20261105-v1.0.10-main",
            "v20261106-v1.0.10-main",
        ]
        for ordering in itertools.permutations(staging_tags):
            with self.subTest(ordering=ordering):
                self.assertEqual(
                    tag_promote.select_latest_staging_tag(list(ordering), "v1.0.10"),
                    "v20261106-v1.0.10-main",
                )

    def test_ignores_newer_builds_of_other_releases(self):
        self.assertEqual(
            tag_promote.select_latest_staging_tag(_TAGS_AFTER_BUILD.splitlines(), "v1.0.10"),
            "v20261106-v1.0.10-main",
        )

    def test_returns_none_for_empty_tag_list(self):
        self.assertIsNone(tag_promote.select_latest_staging_tag([], "v1.0.11"))

    def test_returns_none_when_no_tag_matches(self):
        self.assertIsNone(
            tag_promote.select_latest_staging_tag(_TAGS_BEFORE_BUILD.splitlines(), "v1.0.11")
        )

    def test_returns_none_for_git_tag_that_is_a_prefix_of_another_release(self):
        self.assertIsNone(
            tag_promote.select_latest_staging_tag(_TAGS_AFTER_BUILD.splitlines(), "v1.0.1")
        )


class GetLatestDigestTest(_FakeCliTestCase):
    """Tests polling the staging registry with crane."""

    def test_returns_digest_of_newest_staging_tag(self):
        self.cli.script({
            _CRANE_LS: [_ok(
                "v20261106-v1.0.10-main\n"
                "latest-main\n"
                "v20261105-v1.0.10-main\n"
                "v20261112-v1.0.11-main\n"
            )],
            _crane_digest("v20261106-v1.0.10-main"): [_ok(_DIGEST + "\n")],
        })

        digest = tag_promote.get_latest_digest(_IMAGE, "v1.0.10")

        self.assertEqual(digest, _DIGEST)
        # These are the only commands: gcloud is not called.
        self.assertEqual(
            self.cli.commands,
            [_CRANE_LS, _crane_digest("v20261106-v1.0.10-main")],
        )
        self.sleep.assert_not_called()

    def test_polls_every_60_seconds_until_staging_tag_appears(self):
        self.cli.script({
            _CRANE_LS: [_ok(_TAGS_BEFORE_BUILD), _ok(_TAGS_BEFORE_BUILD), _ok(_TAGS_AFTER_BUILD)],
            _crane_digest("v20261112-v1.0.11-main"): [_ok(_DIGEST)],
        })

        with mock.patch.object(tag_promote, "print", create=True) as mock_print:
            digest = tag_promote.get_latest_digest(_IMAGE, "v1.0.11")

        self.assertEqual(digest, _DIGEST)
        self.assertEqual(self.sleep.call_args_list, [mock.call(60), mock.call(60)])
        self.assertEqual(
            _wait_messages(mock_print),
            [
                mock.call("   [Wait: 1m] Still waiting...", flush=True),
                mock.call("   [Wait: 2m] Still waiting...", flush=True),
            ],
        )

    def test_sleeps_before_it_reports_the_wait(self):
        self.cli.script({
            _CRANE_LS: [_ok(_TAGS_BEFORE_BUILD), _ok(_TAGS_AFTER_BUILD)],
            _crane_digest("v20261112-v1.0.11-main"): [_ok(_DIGEST)],
        })
        timeline = mock.Mock()
        timeline.attach_mock(self.sleep, "sleep")

        with mock.patch.object(tag_promote, "print", create=True) as mock_print:
            timeline.attach_mock(mock_print, "print")
            tag_promote.get_latest_digest(_IMAGE, "v1.0.11")

        self.assertLess(
            timeline.mock_calls.index(mock.call.sleep(60)),
            timeline.mock_calls.index(
                mock.call.print("   [Wait: 1m] Still waiting...", flush=True)
            ),
        )

    def test_returns_none_after_90_polls_without_staging_tag(self):
        self.cli.script({_CRANE_LS: [_ok(_TAGS_BEFORE_BUILD)] * 90})

        with mock.patch.object(tag_promote, "print", create=True) as mock_print:
            digest = tag_promote.get_latest_digest(_IMAGE, "v1.0.11")

        self.assertIsNone(digest)
        self.assertEqual(self.cli.commands, [_CRANE_LS] * 90)
        self.assertEqual(self.sleep.call_args_list, [mock.call(60)] * 90)
        self.assertEqual(
            _wait_messages(mock_print),
            [
                mock.call(f"   [Wait: {minute}m] Still waiting...", flush=True)
                for minute in range(1, 91)
            ],
        )

    def test_retries_when_crane_ls_fails(self):
        self.cli.script({
            _CRANE_LS: [
                _fail("Error: fetching tags: unexpected status code 503 Service Unavailable"),
                _ok(_TAGS_AFTER_BUILD),
            ],
            _crane_digest("v20261112-v1.0.11-main"): [_ok(_DIGEST)],
        })

        digest = tag_promote.get_latest_digest(_IMAGE, "v1.0.11")

        self.assertEqual(digest, _DIGEST)
        self.assertEqual(self.sleep.call_args_list, [mock.call(60)])

    def test_ignores_the_output_of_a_failed_crane_ls(self):
        # A partial tag list from a failed call must not select a build.
        self.cli.script({
            _CRANE_LS: [
                _fail("Error: unexpected EOF", stdout="v20261105-v1.0.10-main\n"),
                _ok(_TAGS_BEFORE_BUILD),
            ],
            _crane_digest("v20261106-v1.0.10-main"): [_ok(_DIGEST)],
        })

        digest = tag_promote.get_latest_digest(_IMAGE, "v1.0.10")

        self.assertEqual(digest, _DIGEST)
        self.assertEqual(self.sleep.call_args_list, [mock.call(60)])
        self.assertIn(
            "'crane ls' failed, will retry: Error: unexpected EOF",
            self.stdout.getvalue(),
        )

    def test_ignores_the_output_of_a_failed_crane_digest(self):
        stale_digest = "sha256:" + "b2" * 32
        self.cli.script({
            _CRANE_LS: [_ok(_TAGS_AFTER_BUILD), _ok(_TAGS_AFTER_BUILD)],
            _crane_digest("v20261112-v1.0.11-main"): [
                _fail("Error: unexpected EOF", stdout=stale_digest),
                _ok(_DIGEST),
            ],
        })

        digest = tag_promote.get_latest_digest(_IMAGE, "v1.0.11")

        self.assertEqual(digest, _DIGEST)
        self.assertIn(
            "'crane digest' failed, will retry: Error: unexpected EOF",
            self.stdout.getvalue(),
        )

    def test_exits_when_crane_cannot_be_started_during_the_poll(self):
        # A retry does not fix a missing binary, so this must not poll 90 times.
        self.cli.script({
            _CRANE_LS: [FileNotFoundError(2, "No such file or directory", "crane")],
        })

        with self.assertRaises(SystemExit) as cm:
            tag_promote.get_latest_digest(_IMAGE, "v1.0.11")

        self.assertEqual(cm.exception.code, 1)
        self.assertIn("Cannot run 'crane'", self.stdout.getvalue())
        self.sleep.assert_not_called()

    def test_retries_when_tag_list_is_empty(self):
        self.cli.script({
            _CRANE_LS: [_ok(""), _ok(_TAGS_AFTER_BUILD)],
            _crane_digest("v20261112-v1.0.11-main"): [_ok(_DIGEST)],
        })

        digest = tag_promote.get_latest_digest(_IMAGE, "v1.0.11")

        self.assertEqual(digest, _DIGEST)
        self.assertEqual(self.sleep.call_args_list, [mock.call(60)])

    def test_retries_when_crane_digest_fails(self):
        self.cli.script({
            _CRANE_LS: [_ok(_TAGS_AFTER_BUILD), _ok(_TAGS_AFTER_BUILD)],
            _crane_digest("v20261112-v1.0.11-main"): [
                _fail("Error: MANIFEST_UNKNOWN: manifest unknown"),
                _ok(_DIGEST),
            ],
        })

        digest = tag_promote.get_latest_digest(_IMAGE, "v1.0.11")

        self.assertEqual(digest, _DIGEST)
        self.assertEqual(self.sleep.call_args_list, [mock.call(60)])

    def test_run_crane_uses_empty_temp_docker_config_and_timeout(self):
        observed = {}

        def fake_run(cmd, **kwargs):
            env = kwargs["env"]
            docker_config = env["DOCKER_CONFIG"]
            observed["cmd"] = cmd
            observed["timeout"] = kwargs["timeout"]
            observed["docker_config"] = docker_config
            observed["is_dir"] = os.path.isdir(docker_config)
            observed["contents"] = os.listdir(docker_config)
            return subprocess.CompletedProcess(cmd, 0, stdout=_DIGEST + "\n", stderr="")

        with mock.patch.dict(os.environ, {"DOCKER_CONFIG": "/some/existing/config"}), mock.patch.object(
            tag_promote.subprocess, "run", side_effect=fake_run
        ):
            output = tag_promote.run_crane(["digest", f"{_IMAGE_PATH}:v20261112-v1.0.11-main"])
            self.assertEqual(os.environ["DOCKER_CONFIG"], "/some/existing/config")

        self.assertEqual(output, _DIGEST)
        self.assertEqual(observed["timeout"], tag_promote.CRANE_TIMEOUT_SECONDS)
        self.assertNotEqual(observed["docker_config"], "/some/existing/config")
        self.assertTrue(observed["is_dir"])
        self.assertEqual(observed["contents"], [])
        self.assertFalse(os.path.exists(observed["docker_config"]))

    def test_retries_when_crane_ls_times_out(self):
        self.cli.script({
            _CRANE_LS: [
                subprocess.TimeoutExpired(
                    list(_CRANE_LS), timeout=tag_promote.CRANE_TIMEOUT_SECONDS
                ),
                _ok(_TAGS_AFTER_BUILD),
            ],
            _crane_digest("v20261112-v1.0.11-main"): [_ok(_DIGEST)],
        })

        digest = tag_promote.get_latest_digest(_IMAGE, "v1.0.11")

        self.assertEqual(digest, _DIGEST)
        self.assertEqual(self.sleep.call_args_list, [mock.call(60)])
        self.assertIn(
            f"'crane ls' timed out after {tag_promote.CRANE_TIMEOUT_SECONDS}s, will retry.",
            self.stdout.getvalue(),
        )

    def test_retries_when_crane_digest_times_out(self):
        self.cli.script({
            _CRANE_LS: [_ok(_TAGS_AFTER_BUILD), _ok(_TAGS_AFTER_BUILD)],
            _crane_digest("v20261112-v1.0.11-main"): [
                subprocess.TimeoutExpired(
                    list(_crane_digest("v20261112-v1.0.11-main")),
                    timeout=tag_promote.CRANE_TIMEOUT_SECONDS,
                ),
                _ok(_DIGEST),
            ],
        })

        digest = tag_promote.get_latest_digest(_IMAGE, "v1.0.11")

        self.assertEqual(digest, _DIGEST)
        self.assertEqual(self.sleep.call_args_list, [mock.call(60)])
        self.assertIn(
            f"'crane digest' timed out after {tag_promote.CRANE_TIMEOUT_SECONDS}s, will retry.",
            self.stdout.getvalue(),
        )

    def test_retries_when_crane_digest_output_is_not_a_sha256_digest(self):
        malformed_outputs = [
            "",
            "not a digest",
            "sha256:abc123",  # Too short.
            "sha256:" + "a" * 65,  # Too long.
            "sha256:" + "A1" * 32,  # Uppercase hex.
            "sha256:" + "g1" * 32,  # Not hex.
            "sha512:" + "a1" * 32,
            _DIGEST + " extra",
            _DIGEST + "\n" + _DIGEST,
        ]
        self.cli.script({
            _CRANE_LS: [_ok(_TAGS_AFTER_BUILD)] * 10,
            _crane_digest("v20261112-v1.0.11-main"): (
                [_ok(output) for output in malformed_outputs] + [_ok(_DIGEST)]
            ),
        })

        digest = tag_promote.get_latest_digest(_IMAGE, "v1.0.11")

        self.assertEqual(digest, _DIGEST)
        self.assertEqual(self.sleep.call_args_list, [mock.call(60)] * 9)


class CheckEnvironmentTest(_FakeCliTestCase):
    """Tests the checks of the required command-line tools."""

    def test_passes_when_gh_and_crane_work(self):
        self.cli.script({
            _GH_VERSION: [_ok("gh version 2.83.0")],
            _GH_AUTH_STATUS: [_ok("Logged in to github.com")],
            _CRANE_VERSION: [_ok("v0.22.1")],
        })

        tag_promote.check_environment()

        self.assertCountEqual(self.cli.commands, [_GH_VERSION, _GH_AUTH_STATUS, _CRANE_VERSION])
        self.assertEqual(self.cli.programs(), {"gh", "crane"})

    def test_exits_when_crane_is_not_installed(self):
        self.cli.script({
            _GH_VERSION: [_ok("gh version 2.83.0")],
            _GH_AUTH_STATUS: [_ok("Logged in to github.com")],
            _CRANE_VERSION: [FileNotFoundError(2, "No such file or directory", "crane")],
        })

        with self.assertRaises(SystemExit) as cm:
            tag_promote.check_environment(only_tagging=False)

        self.assertEqual(cm.exception.code, 1)
        self.assertIn("crane", self.stdout.getvalue())

    def test_exits_when_crane_version_fails(self):
        self.cli.script({
            _GH_VERSION: [_ok("gh version 2.83.0")],
            _GH_AUTH_STATUS: [_ok("Logged in to github.com")],
            _CRANE_VERSION: [_fail("Error: unknown command")],
        })

        with self.assertRaises(SystemExit) as cm:
            tag_promote.check_environment(only_tagging=False)

        self.assertEqual(cm.exception.code, 1)
        self.assertIn("crane", self.stdout.getvalue())

    def test_only_tagging_does_not_check_crane(self):
        # crane is not scripted: a call to it fails the test.
        self.cli.script({
            _GH_VERSION: [_ok("gh version 2.83.0")],
            _GH_AUTH_STATUS: [_ok("Logged in to github.com")],
        })

        tag_promote.check_environment(only_tagging=True)

        self.assertCountEqual(self.cli.commands, [_GH_VERSION, _GH_AUTH_STATUS])

    def test_exits_when_gh_version_fails(self):
        self.cli.script({_GH_VERSION: [_fail("gh: command failed")]})

        with self.assertRaises(SystemExit) as cm:
            tag_promote.check_environment(only_tagging=False)

        self.assertEqual(cm.exception.code, 1)
        self.assertEqual(self.cli.commands, [_GH_VERSION])
        self.assertIn("'gh' CLI not found", self.stdout.getvalue())

    def test_exits_when_gh_is_not_authenticated(self):
        self.cli.script({
            _GH_VERSION: [_ok("gh version 2.83.0")],
            _GH_AUTH_STATUS: [_fail("You are not logged into any GitHub hosts.")],
        })

        with self.assertRaises(SystemExit) as cm:
            tag_promote.check_environment(only_tagging=False)

        self.assertEqual(cm.exception.code, 1)
        self.assertEqual(self.cli.commands, [_GH_VERSION, _GH_AUTH_STATUS])
        self.assertIn("Not logged in to GitHub", self.stdout.getvalue())

    def test_only_tagging_exits_when_gh_is_not_authenticated(self):
        self.cli.script({
            _GH_VERSION: [_ok("gh version 2.83.0")],
            _GH_AUTH_STATUS: [_fail("You are not logged into any GitHub hosts.")],
        })

        with self.assertRaises(SystemExit) as cm:
            tag_promote.check_environment(only_tagging=True)

        self.assertEqual(cm.exception.code, 1)


class UpdateImagesYamlChartTest(unittest.TestCase):
    """Tests the charts/agent-sandbox multi-tag promotion path."""

    def setUp(self):
        self._temp_files = []

    def tearDown(self):
        for f in self._temp_files:
            if os.path.exists(f):
                os.unlink(f)

    def _write_temp_yaml(self, content):
        tmp = tempfile.NamedTemporaryFile(mode="w", suffix=".yaml", delete=False)
        tmp.write(textwrap.dedent(content))
        tmp.close()
        self._temp_files.append(tmp.name)
        return tmp.name

    def test_chart_block_added_with_both_destination_tags(self):
        sample_yaml = """
        images:
          - name: agent-sandbox-controller
            dmap:
              "sha256:old1": ["v1.2.2"]
        """
        yaml_path = self._write_temp_yaml(sample_yaml)
        collected_digests = {
            "agent-sandbox-controller": "sha256:new1",
            "charts/agent-sandbox": ("sha256:chart1", ["1.2.3"]),
        }

        tag_promote.update_images_yaml(yaml_path, "v1.2.3", collected_digests)

        with open(yaml_path) as f:
            parsed = yaml.safe_load(f)
        by_name = {b["name"]: b for b in parsed["images"]}

        self.assertEqual(
            by_name["agent-sandbox-controller"]["dmap"],
            {"sha256:new1": ["v1.2.3"], "sha256:old1": ["v1.2.2"]},
        )
        self.assertEqual(
            by_name["charts/agent-sandbox"]["dmap"],
            {"sha256:chart1": ["v1.2.3", "1.2.3"]},
        )

    def test_chart_rerun_is_idempotent(self):
        sample_yaml = """
        images:
          - name: charts/agent-sandbox
            dmap:
              "sha256:chart1": ["v1.2.3", "1.2.3"]
        """
        yaml_path = self._write_temp_yaml(sample_yaml)
        collected_digests = {"charts/agent-sandbox": ("sha256:chart1", ["1.2.3"])}

        tag_promote.update_images_yaml(yaml_path, "v1.2.3", collected_digests)

        with open(yaml_path) as f:
            content = f.read()
        self.assertEqual(content.count("charts/agent-sandbox"), 1)
        self.assertEqual(content.count("sha256:chart1"), 1)
        parsed = yaml.safe_load(content)
        chart_block = next(b for b in parsed["images"] if b["name"] == "charts/agent-sandbox")
        self.assertEqual(chart_block["dmap"], {"sha256:chart1": ["v1.2.3", "1.2.3"]})

    def test_chart_rerun_with_changed_digest_replaces_old_entry(self):
        sample_yaml = """
        images:
          - name: charts/agent-sandbox
            dmap:
              "sha256:chart_old": ["v1.2.3", "1.2.3"]
        """
        yaml_path = self._write_temp_yaml(sample_yaml)
        collected_digests = {"charts/agent-sandbox": ("sha256:chart_new", ["1.2.3"])}

        tag_promote.update_images_yaml(yaml_path, "v1.2.3", collected_digests)

        with open(yaml_path) as f:
            content = f.read()
        self.assertNotIn("sha256:chart_old", content)
        parsed = yaml.safe_load(content)
        chart_block = next(b for b in parsed["images"] if b["name"] == "charts/agent-sandbox")
        self.assertEqual(chart_block["dmap"], {"sha256:chart_new": ["v1.2.3", "1.2.3"]})

    def test_mixed_images_and_chart_preserve_history(self):
        sample_yaml = """
        images:
          - name: agent-sandbox-controller
            dmap:
              "sha256:old1": ["v1.2.2"]
          - name: charts/agent-sandbox
            dmap:
              "sha256:old_chart": ["v1.2.2", "1.2.2"]
        """
        yaml_path = self._write_temp_yaml(sample_yaml)
        collected_digests = {
            "agent-sandbox-controller": "sha256:new1",
            "charts/agent-sandbox": ("sha256:new_chart", ["1.2.3"]),
        }

        tag_promote.update_images_yaml(yaml_path, "v1.2.3", collected_digests)

        with open(yaml_path) as f:
            content = f.read()
        parsed = yaml.safe_load(content)
        by_name = {b["name"]: b for b in parsed["images"]}

        self.assertEqual(by_name["agent-sandbox-controller"]["dmap"]["sha256:new1"], ["v1.2.3"])
        self.assertEqual(by_name["charts/agent-sandbox"]["dmap"]["sha256:new_chart"], ["v1.2.3", "1.2.3"])
        self.assertIn('"sha256:old1": ["v1.2.2"]', content)
        self.assertIn('"sha256:old_chart": ["v1.2.2", "1.2.2"]', content)


class GetChartDigestTest(_FakeCliTestCase):
    """Tests polling the staging OCI chart repo with crane."""

    def _chart_digest_cmd(self, version):
        return ("crane", "digest", f"{tag_promote.STAGING_REPO_BASE}/charts/sandbox-router:{version}")

    def test_returns_digest_on_first_successful_poll(self):
        cmd = self._chart_digest_cmd("1.2.3")
        self.cli.script({cmd: [_ok(_DIGEST + "\n")]})

        digest = tag_promote.get_chart_digest("charts/sandbox-router","1.2.3")

        self.assertEqual(digest, _DIGEST)
        self.assertEqual(self.cli.commands, [cmd])
        self.assertEqual(self.cli.programs(), {"crane"})
        self.sleep.assert_not_called()

    def test_retries_until_chart_appears(self):
        cmd = self._chart_digest_cmd("1.2.3")
        self.cli.script({
            cmd: [
                _fail("MANIFEST_UNKNOWN: manifest unknown"),
                _ok("not-a-digest\n"),
                _ok(_DIGEST + "\n"),
            ]
        })

        digest = tag_promote.get_chart_digest("charts/sandbox-router","1.2.3")

        self.assertEqual(digest, _DIGEST)
        self.assertEqual(self.sleep.call_args_list, [mock.call(60), mock.call(60)])

    def test_returns_none_after_timeout(self):
        cmd = self._chart_digest_cmd("1.2.3")
        self.cli.script({cmd: [_fail("MANIFEST_UNKNOWN")] * 90})

        digest = tag_promote.get_chart_digest("charts/sandbox-router","1.2.3")

        self.assertIsNone(digest)
        self.assertEqual(self.sleep.call_count, 90)


class IsStableReleaseTagTest(unittest.TestCase):
    """Tests shared.git_ops.is_stable_release_tag used by chart promotion."""

    def test_stable_tags_are_accepted(self):
        for tag in ("v1.0.0", "v0.1.0", "v10.20.30"):
            self.assertTrue(tag_promote.is_stable_release_tag(tag), tag)

    def test_prerelease_and_malformed_tags_are_rejected(self):
        for tag in ("v1.0.0-rc1", "v1.0.0rc1", "v1.0.0.post1", "1.0.0", "v1.0",
                    "v1.0.0\n", "v1.0.1\u0661", "v01.0.0", "v1.00.0"):
            self.assertFalse(tag_promote.is_stable_release_tag(tag), tag)


class MainChartPromotionTest(unittest.TestCase):

    def setUp(self):
        targets = {
            "check_environment": None,
            "get_gh_username": "release-user",
            "get_remote_name": "upstream",
            "check_local_repo_state": None,
            "check_tag_exists": None,
            "create_and_push_tag": None,
            "get_latest_digest": "sha256:image",
            "get_chart_digest": "sha256:chart",
            "update_images_yaml": None,
            "run_command": "",
        }
        self.mocks = {}
        for name, result in targets.items():
            patcher = mock.patch.object(tag_promote, name, return_value=result)
            self.mocks[name] = patcher.start()
            self.addCleanup(patcher.stop)
        for target, kwargs in (
            ("builtins.open", {"new_callable": mock.mock_open}),
            ("builtins.print", {}),
            ("os.path.isdir", {"return_value": True}),
        ):
            patcher = mock.patch(target, **kwargs)
            patcher.start()
            self.addCleanup(patcher.stop)

    def test_stable_release_promotes_chart_alongside_all_images(self):
        charts = {
            "charts/agent-sandbox": "sha256:controller-chart",
            "charts/sandbox-router": "sha256:router-chart",
        }
        def fake_get_chart_digest(chart, version):
            return charts[chart]
        self.mocks["get_chart_digest"].side_effect = fake_get_chart_digest
        with mock.patch.object(sys, "argv", ["tag-promote-images", "--tag", "v1.2.3"]):
            tag_promote.main()
        self.assertEqual(
            {c.args for c in self.mocks["get_chart_digest"].call_args_list},
            {(chart, "1.2.3") for chart in charts},
        )
        collected = self.mocks["update_images_yaml"].call_args.args[2]
        self.assertEqual(set(collected), set(tag_promote.IMAGES_TO_PROMOTE) | set(charts))
        for chart, digest in charts.items():
            self.assertEqual(collected[chart], (digest, ["1.2.3"]))

    def test_prerelease_does_not_wait_for_chart(self):
        with mock.patch.object(sys, "argv", ["tag-promote-images", "--tag", "v1.2.3rc1"]):
            tag_promote.main()
        self.mocks["get_chart_digest"].assert_not_called()
        collected = self.mocks["update_images_yaml"].call_args.args[2]
        self.assertEqual(set(collected), set(tag_promote.IMAGES_TO_PROMOTE))

    def test_chart_timeout_aborts_before_modifying_k8s_io(self):
        def fake_get_chart_digest(chart, version):
            if chart == "charts/sandbox-router":
                return None
            else:
                return "sha256:chart"
        self.mocks["get_chart_digest"].side_effect = fake_get_chart_digest
        with mock.patch.object(sys, "argv", ["tag-promote-images", "--tag", "v1.2.3"]):
            with self.assertRaises(SystemExit) as cm:
                tag_promote.main()
        self.assertEqual(cm.exception.code, 1)
        self.assertEqual(
            self.mocks["get_chart_digest"].call_args_list,
            [
                mock.call("charts/agent-sandbox", "1.2.3"),
                mock.call("charts/sandbox-router", "1.2.3"),
            ],
        )
        self.mocks["update_images_yaml"].assert_not_called()
        self.mocks["run_command"].assert_not_called()


if __name__ == "__main__":
    unittest.main()

