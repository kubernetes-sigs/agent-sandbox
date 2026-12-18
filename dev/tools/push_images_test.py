# Copyright 2025 The Kubernetes Authors.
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

"""Unit tests for push-images — container engine dispatching and build context."""

import argparse
import importlib.util
import os
import subprocess
import sys
import tempfile
import unittest
import xml.etree.ElementTree as ET
from importlib.machinery import SourceFileLoader
from unittest import mock
from unittest.mock import patch, MagicMock

# Set up the path so 'from shared import utils' resolves correctly, then
# load the extensionless push-images script via importlib (same pattern as
# dev/tools/release_test.py).
_SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, _SCRIPT_DIR)

_PUSH_IMAGES_PATH = os.path.join(_SCRIPT_DIR, "push-images")
_loader = SourceFileLoader("push_images", _PUSH_IMAGES_PATH)
_spec = importlib.util.spec_from_loader("push_images", _loader)
push_images = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(push_images)
# Register in sys.modules so @patch("push_images.xxx") resolves correctly.
sys.modules["push_images"] = push_images


def _make_args(**overrides):
    """Build a Namespace with the defaults expected by push_images helpers."""
    base = argparse.Namespace(
        image_prefix="kind.local/",
        extra_image_tags=[],
        kind_cluster_name=None,
        container_engine="docker",
        image_tag="test-tag",
        controller_only=False,
        published_only=False,
    )
    for k, v in overrides.items():
        setattr(base, k, v)
    return base


# ---------------------------------------------------------------------------
# Buildx Dockerfile path resolution
# ---------------------------------------------------------------------------
class BuildxDockerfileArgTest(unittest.TestCase):
    """The -f argument must resolve relative to the build context (cwd).

    The sandbox-router-go image overrides the build context to the repo root
    while its Dockerfile stays at sandbox-router/Dockerfile; passing only the
    basename made buildx silently build the repo-root (controller) Dockerfile
    instead (issue #1123).
    """

    def _captured_build_cmd(
        self, srcdir, dockerfile_path, service_name="svc",
        stub_image_name=True, **arg_overrides
    ):
        captured = {}

        def fake_run(cmd, **kwargs):
            captured["cmd"] = cmd
            captured["cwd"] = kwargs.get("cwd")

        orig_run = push_images.subprocess.run
        orig_version_args = push_images._get_version_build_args
        orig_image_name = push_images.utils.get_full_image_name
        push_images.subprocess.run = fake_run
        push_images._get_version_build_args = lambda: []
        if stub_image_name:
            push_images.utils.get_full_image_name = (
                lambda args, service_name, tag: f"example.local/{service_name}:{tag}"
            )
        try:
            args = argparse.Namespace(
                docker_build_output_type="docker",
                extra_image_tags=[],
                image_prefix=None,
                platform=None,
            )
            for k, v in arg_overrides.items():
                setattr(args, k, v)
            push_images.build_and_push_image_with_docker_buildx(
                args, service_name, srcdir, dockerfile_path, "testtag"
            )
        finally:
            push_images.subprocess.run = orig_run
            push_images._get_version_build_args = orig_version_args
            push_images.utils.get_full_image_name = orig_image_name

        return captured

    def _dockerfile_arg(self, cmd):
        return cmd[cmd.index("-f") + 1]

    def test_per_directory_dockerfile_uses_basename(self):
        captured = self._captured_build_cmd(
            srcdir=os.path.join(".", "frobber"),
            dockerfile_path=os.path.join(".", "frobber", "Dockerfile"),
        )
        self.assertEqual(self._dockerfile_arg(captured["cmd"]), "Dockerfile")
        self.assertEqual(captured["cwd"], os.path.join(".", "frobber"))

    def test_context_override_keeps_dockerfile_path(self):
        # Mirrors the sandbox-router-go override in main(): context is the
        # repo root, the Dockerfile is not at the context root.
        captured = self._captured_build_cmd(
            srcdir=".",
            dockerfile_path=os.path.join(".", "sandbox-router", "Dockerfile"),
        )
        self.assertEqual(
            self._dockerfile_arg(captured["cmd"]),
            os.path.join("sandbox-router", "Dockerfile"),
        )
        self.assertEqual(captured["cwd"], ".")

    def test_build_only_exports_nothing(self):
        cmd = self._captured_build_cmd(
            srcdir=".",
            dockerfile_path=os.path.join(".", "Dockerfile"),
            docker_build_output_type="cacheonly",
            # The real helper raises without an image prefix.
            stub_image_name=False,
            extra_image_tags=["latest"],
        )["cmd"]
        self.assertIn("--output=type=cacheonly", cmd)
        self.assertNotIn("-t", cmd)
        # Registry cache and multi-platform builds belong to registry pushes.
        self.assertEqual(
            [a for a in cmd if a.startswith(("--cache-", "--platform="))], [])

    def _platform_args(self, service_name="svc", **arg_overrides):
        cmd = self._captured_build_cmd(
            srcdir=".",
            dockerfile_path=os.path.join(".", "Dockerfile"),
            service_name=service_name,
            **arg_overrides,
        )["cmd"]
        return [a for a in cmd if a.startswith("--platform")]

    def test_registry_push_defaults_to_multi_arch(self):
        self.assertEqual(
            self._platform_args(docker_build_output_type="registry"),
            ["--platform=linux/amd64,linux/arm64"],
        )

    def test_registry_push_honors_platform(self):
        self.assertEqual(
            self._platform_args(
                docker_build_output_type="registry", platform="linux/amd64"
            ),
            ["--platform=linux/amd64"],
        )

    def test_slow_example_images_push_amd64_only(self):
        self.assertEqual(
            self._platform_args(
                service_name="analytics-tool", docker_build_output_type="registry"
            ),
            ["--platform=linux/amd64"],
        )

    def test_slow_example_images_keep_explicit_arm64(self):
        self.assertEqual(
            self._platform_args(
                service_name="analytics-tool",
                docker_build_output_type="registry",
                platform="linux/arm64",
            ),
            ["--platform=linux/arm64"],
        )

    def test_slow_example_images_keep_explicit_multi_arch(self):
        self.assertEqual(
            self._platform_args(
                service_name="analytics-tool",
                docker_build_output_type="registry",
                platform="linux/amd64,linux/arm64",
            ),
            ["--platform=linux/amd64,linux/arm64"],
        )

    def test_kind_load_builds_host_platform_only(self):
        self.assertEqual(self._platform_args(platform="linux/amd64"), [])


class ControllerOnlySelectionTest(unittest.TestCase):
    """The controller-only mode must not build other discovered images."""

    def test_controller_only_rejects_non_controller_image_request(self):
        args = argparse.Namespace(
            controller_only=True,
            published_only=False,
            image_tag="testtag",
            images=["sandbox-router-go"],
            container_engine="docker",
            kind_cluster_name=None,
            docker_build_output_type="registry",
        )

        with (
            mock.patch.object(push_images.os, "walk", return_value=[]),
            self.assertRaisesRegex(
                SystemExit,
                "--controller-only cannot request non-controller image",
            ),
        ):
            push_images.main(args)

    def test_controller_only_builds_only_controller_image(self):
        args = argparse.Namespace(
            controller_only=True,
            published_only=False,
            image_tag="testtag",
            images=[],
            container_engine="docker",
            kind_cluster_name=None,
            docker_build_output_type="registry",
        )
        discovered_dockerfiles = [
            (".", ["sandbox-router"], ["Dockerfile"]),
            (os.path.join(".", "sandbox-router"), [], ["Dockerfile"]),
        ]

        with (
            mock.patch.object(
                push_images.os,
                "walk",
                return_value=discovered_dockerfiles,
            ),
            mock.patch.object(
                push_images,
                "create_buildx_builder_if_not_exists",
            ),
            mock.patch.object(
                push_images,
                "build_and_push_image",
            ) as build_image,
        ):
            push_images.main(args)

        build_image.assert_called_once_with(
            args,
            "agent-sandbox-controller",
            ".",
            os.path.join(".", "Dockerfile"),
            "testtag",
        )

    def test_controller_only_permits_explicit_controller_image_request(self):
        # Positive side of the guard: requesting the controller image by name
        # must stay valid, so a future tightening cannot break it unnoticed.
        args = argparse.Namespace(
            controller_only=True,
            published_only=False,
            image_tag="testtag",
            images=["agent-sandbox-controller"],
            container_engine="docker",
            kind_cluster_name=None,
            docker_build_output_type="registry",
        )
        discovered_dockerfiles = [
            (".", ["sandbox-router"], ["Dockerfile"]),
            (os.path.join(".", "sandbox-router"), [], ["Dockerfile"]),
        ]

        with (
            mock.patch.object(
                push_images.os,
                "walk",
                return_value=discovered_dockerfiles,
            ),
            mock.patch.object(
                push_images,
                "create_buildx_builder_if_not_exists",
            ),
            mock.patch.object(
                push_images,
                "build_and_push_image",
            ) as build_image,
        ):
            push_images.main(args)

        build_image.assert_called_once_with(
            args,
            "agent-sandbox-controller",
            ".",
            os.path.join(".", "Dockerfile"),
            "testtag",
        )

class PublishedOnlySelectionTest(unittest.TestCase):
    """The published-only mode builds the published images and nothing else."""

    _DISCOVERED = [
        (".", ["examples", "clients", "packages", "sandbox-router"], ["Dockerfile"]),
        (os.path.join(".", "examples", "aider-sandbox"), [], ["Dockerfile"]),
        (os.path.join(".", "examples", "chrome-sandbox"), [], ["Dockerfile"]),
        (os.path.join(".", "examples", "python-runtime-sandbox"), [], ["Dockerfile"]),
        (
            os.path.join(".", "clients", "python", "agentic-sandbox-client", "sandbox-router"),
            [],
            ["Dockerfile"],
        ),
        (os.path.join(".", "packages", "sandboxd"), [], ["Dockerfile"]),
        (os.path.join(".", "sandbox-router"), [], ["Dockerfile"]),
    ]

    def _args(self, **overrides):
        args = argparse.Namespace(
            controller_only=False,
            published_only=True,
            image_tag="testtag",
            images=[],
            container_engine="docker",
            kind_cluster_name=None,
            docker_build_output_type="registry",
        )
        for k, v in overrides.items():
            setattr(args, k, v)
        return args

    def _run(self, discovered):
        with (
            mock.patch.object(push_images.os, "walk", return_value=discovered),
            mock.patch.object(push_images, "create_buildx_builder_if_not_exists"),
            mock.patch.object(push_images, "build_and_push_image") as build_image,
            mock.patch("builtins.print"),
        ):
            push_images.main(self._args())
        return [c.args[1] for c in build_image.call_args_list]

    def test_builds_published_images_only(self):
        self.assertEqual(
            self._run(self._DISCOVERED),
            [
                # IMAGES_TO_PROMOTE order, then the staging-only images.
                "agent-sandbox-controller",
                "chrome-sandbox",
                "python-runtime-sandbox",
                "sandbox-router-go",
                "sandboxd",
                "sandbox-router",
            ],
        )

    def test_missing_published_image_fails(self):
        without_sandboxd = [
            entry for entry in self._DISCOVERED
            if entry[0] != os.path.join(".", "packages", "sandboxd")
        ]
        with self.assertRaisesRegex(SystemExit, r"no Dockerfile found.*sandboxd"):
            self._run(without_sandboxd)

    def test_rejects_images_and_controller_only(self):
        for overrides in ({"images": ["aider-sandbox"]}, {"controller_only": True}):
            with self.subTest(overrides=overrides):
                with (
                    mock.patch.object(push_images.os, "walk", return_value=[]),
                    self.assertRaisesRegex(SystemExit, "--published-only cannot be combined"),
                ):
                    push_images.main(self._args(**overrides))

    def test_repo_has_a_dockerfile_for_every_published_image(self):
        # Walks the real tree: a published image whose directory moves or is
        # renamed must fail here, not in the postsubmit.
        repo_root = os.path.dirname(os.path.dirname(_SCRIPT_DIR))
        old_cwd = os.getcwd()
        os.chdir(repo_root)
        try:
            with (
                mock.patch.object(push_images, "create_buildx_builder_if_not_exists"),
                mock.patch.object(push_images, "build_and_push_image") as build_image,
                mock.patch("builtins.print"),
            ):
                push_images.main(self._args())
        finally:
            os.chdir(old_cwd)
        self.assertEqual(
            sorted(c.args[1] for c in build_image.call_args_list),
            sorted(push_images.utils.IMAGES_TO_PROMOTE + push_images.STAGING_ONLY_IMAGES),
        )

    def test_every_staging_image_the_repo_references_is_published(self):
        # The postsubmit pushes only the published images. A manifest or FROM
        # line that names any other staging image would pull a tag that
        # nothing refreshes.
        repo_root = os.path.dirname(os.path.dirname(_SCRIPT_DIR))
        references = subprocess.run(
            ["git", "grep", "-hoE", r"k8s-staging-images/agent-sandbox/[a-z0-9-]+"],
            cwd=repo_root, capture_output=True, text=True, check=True,
        ).stdout.split()
        referenced = {reference.rsplit("/", 1)[1] for reference in references}
        self.assertTrue(referenced)
        published = set(push_images.utils.IMAGES_TO_PROMOTE + push_images.STAGING_ONLY_IMAGES)
        self.assertEqual(referenced - published, set())


class DockerfileOverridesTest(unittest.TestCase):
    """Per-Dockerfile overrides in main() must produce the documented image
    name and build context; otherwise discovery would build the example
    from its own directory (where the COPY of go.mod fails) under a name
    the manifests do not use."""

    def _build_calls(self, discovered_dockerfiles):
        args = argparse.Namespace(
            controller_only=False,
            published_only=False,
            image_tag="testtag",
            images=[],
            container_engine="docker",
            kind_cluster_name=None,
            docker_build_output_type="registry",
        )
        with (
            mock.patch.object(
                push_images.os,
                "walk",
                return_value=discovered_dockerfiles,
            ),
            mock.patch.object(
                push_images,
                "create_buildx_builder_if_not_exists",
            ),
            mock.patch.object(
                push_images,
                "build_and_push_image",
            ) as build_image,
        ):
            push_images.main(args)
        return build_image.call_args_list

    def test_sandboxed_tools_acp_server_builds_from_repo_root(self):
        acp_server_dir = os.path.join(
            ".", "examples", "sandboxed-tools", "cmd", "acp-server")
        calls = self._build_calls([(acp_server_dir, [], ["Dockerfile"])])
        self.assertEqual(len(calls), 1)
        _, service_name, context_dir, dockerfile_path, _ = calls[0].args
        self.assertEqual(service_name, "sandboxed-tools-acp-server")
        self.assertEqual(context_dir, ".")
        self.assertEqual(dockerfile_path, os.path.join(acp_server_dir, "Dockerfile"))

    def test_cma_runner_builds_from_repo_root(self):
        cma_runner_dir = os.path.join(
            ".", "examples", "managed-agents", "claude-managed-agents")
        calls = self._build_calls([(cma_runner_dir, [], ["Dockerfile"])])
        self.assertEqual(len(calls), 1)
        _, service_name, context_dir, dockerfile_path, _ = calls[0].args
        self.assertEqual(service_name, "cma-runner")
        self.assertEqual(context_dir, ".")
        self.assertEqual(dockerfile_path, os.path.join(cma_runner_dir, "Dockerfile"))

    def test_oma_runner_builds_from_repo_root(self):
        oma_runner_dir = os.path.join(
            ".", "examples", "managed-agents", "openai-managed-agents")
        calls = self._build_calls([(oma_runner_dir, [], ["Dockerfile"])])
        self.assertEqual(len(calls), 1)
        _, service_name, context_dir, dockerfile_path, _ = calls[0].args
        self.assertEqual(service_name, "oma-runner")
        self.assertEqual(context_dir, ".")
        self.assertEqual(dockerfile_path, os.path.join(oma_runner_dir, "Dockerfile"))

    def test_bma_runner_builds_from_repo_root(self):
        bma_runner_dir = os.path.join(
            ".", "examples", "managed-agents", "bedrock-managed-agents")
        calls = self._build_calls([(bma_runner_dir, [], ["Dockerfile"])])
        self.assertEqual(len(calls), 1)
        _, service_name, context_dir, dockerfile_path, _ = calls[0].args
        self.assertEqual(service_name, "bma-runner")
        self.assertEqual(context_dir, ".")
        self.assertEqual(dockerfile_path, os.path.join(bma_runner_dir, "Dockerfile"))

    def test_multi_cluster_fleet_deploy_builds_from_repo_root(self):
        # Regression: discovery built this Dockerfile from its own directory
        # as image "deploy", and every post-merge push-images run failed on
        # its repo-root-relative COPY lines (2026-10-08 onward).
        fleet_deploy_dir = os.path.join(
            ".", "examples", "multi-cluster-fleet", "deploy")
        calls = self._build_calls([(fleet_deploy_dir, [], ["Dockerfile"])])
        self.assertEqual(len(calls), 1)
        _, service_name, context_dir, dockerfile_path, _ = calls[0].args
        self.assertEqual(service_name, "fleet-member")
        self.assertEqual(context_dir, ".")
        self.assertEqual(dockerfile_path, os.path.join(fleet_deploy_dir, "Dockerfile"))

    def test_geminicli_toolbox_builds_from_repo_root(self):
        toolbox_dir = os.path.join(
            ".", "examples", "sandboxed-tools", "images", "geminicli-toolbox")
        calls = self._build_calls([(toolbox_dir, [], ["Dockerfile"])])
        self.assertEqual(len(calls), 1)
        _, service_name, context_dir, _, _ = calls[0].args
        self.assertEqual(service_name, "geminicli-toolbox")
        self.assertEqual(context_dir, ".")


class RepoImageNamesUniqueTest(unittest.TestCase):
    """Every Dockerfile in the repo must map to a distinct image name.

    Presubmits and the postsubmit select images by name, so only an unfiltered
    run builds every Dockerfile: `make deploy-kind CONTROLLER_ONLY=false`, or
    push-images without --images. A colliding directory name (e.g. two examples
    each with an image/ directory) fails that run before it builds any image.
    """

    def test_no_duplicate_image_names(self):
        repo_root = os.path.dirname(os.path.dirname(_SCRIPT_DIR))
        args = argparse.Namespace(
            controller_only=False,
            published_only=False,
            image_tag="testtag",
            images=[],
            container_engine="docker",
            kind_cluster_name=None,
            docker_build_output_type="registry",
        )
        old_cwd = os.getcwd()
        os.chdir(repo_root)
        self.addCleanup(os.chdir, old_cwd)
        with (
            mock.patch.object(
                push_images,
                "create_buildx_builder_if_not_exists",
            ),
            mock.patch.object(
                push_images,
                "build_and_push_image",
            ) as build_image,
            mock.patch("builtins.print"),
        ):
            try:
                push_images.main(args)
            except SystemExit as e:
                self.fail(str(e))
        self.assertGreater(build_image.call_count, 1)


class BuildOrderAndFailureTest(unittest.TestCase):
    """The postsubmit push must not let one failed image block the rest.

    Images promoted on release are built first, and a failed build is
    reported at the end instead of stopping the run (issue #2192).
    """

    _DISCOVERED = [
        (".", ["examples", "sandbox-router"], ["Dockerfile"]),
        (os.path.join(".", "examples"), ["aider-sandbox", "chrome-sandbox"], []),
        (os.path.join(".", "examples", "aider-sandbox"), [], ["Dockerfile"]),
        (os.path.join(".", "examples", "chrome-sandbox"), [], ["Dockerfile"]),
        (os.path.join(".", "examples", "analytics-tool"), [], ["Dockerfile"]),
        (os.path.join(".", "sandbox-router"), [], ["Dockerfile"]),
    ]

    def _args(self, output_type="registry"):
        return argparse.Namespace(
            controller_only=False,
            published_only=False,
            image_tag="testtag",
            images=[],
            container_engine="docker",
            kind_cluster_name=None,
            docker_build_output_type=output_type,
        )

    def _run(self, build_side_effect=None, builder_side_effect=None, output_type="registry"):
        with (
            mock.patch.object(push_images.os, "walk", return_value=self._DISCOVERED),
            mock.patch.object(
                push_images,
                "create_buildx_builder_if_not_exists",
                side_effect=builder_side_effect,
            ),
            mock.patch.object(
                push_images, "build_and_push_image", side_effect=build_side_effect
            ) as build_image,
            mock.patch("builtins.print"),
        ):
            try:
                push_images.main(self._args(output_type))
                exit_message = None
            except SystemExit as e:
                exit_message = str(e)
        built = [c.args[1] for c in build_image.call_args_list]
        return built, exit_message

    def test_promoted_images_build_first(self):
        built, exit_message = self._run()
        self.assertIsNone(exit_message)
        self.assertEqual(
            built,
            [
                # IMAGES_TO_PROMOTE order.
                "agent-sandbox-controller",
                "chrome-sandbox",
                "sandbox-router-go",
                # Everything else in walk order.
                "aider-sandbox",
                "analytics-tool",
            ],
        )

    def test_failed_image_does_not_stop_later_images(self):
        def fail_aider(args, service_name, *rest):
            if service_name == "aider-sandbox":
                raise subprocess.CalledProcessError(1, ["docker", "buildx", "build"])

        with mock.patch.object(push_images.sys, "stderr"):
            built, exit_message = self._run(build_side_effect=fail_aider)
        self.assertIn("analytics-tool", built)
        # aider-sandbox appears twice: the failed attempt and its retry.
        self.assertEqual(len(set(built)), 5)
        self.assertIsNotNone(exit_message)
        self.assertIn("1 of 5", exit_message)
        self.assertIn("aider-sandbox", exit_message)

    def test_junit_report_has_one_case_per_image(self):
        def fail_aider(args, service_name, *rest):
            if service_name == "aider-sandbox":
                raise subprocess.CalledProcessError(1, ["docker", "buildx", "build"])

        with tempfile.TemporaryDirectory() as tmp:
            # The report directory does not exist yet.
            path = os.path.join(tmp, "artifacts", "junit_build-images.xml")
            args = self._args("cacheonly")
            args.junit_report = path
            with (
                mock.patch.object(push_images.os, "walk", return_value=self._DISCOVERED),
                mock.patch.object(push_images, "create_buildx_builder_if_not_exists"),
                mock.patch.object(push_images, "build_and_push_image", side_effect=fail_aider),
                mock.patch("builtins.print"),
                mock.patch.object(push_images.sys, "stderr"),
            ):
                # The report must exist even though the run exits with an error.
                with self.assertRaises(SystemExit):
                    push_images.main(args)
            suite = ET.parse(path).getroot()

        self.assertEqual(suite.get("tests"), "5")
        self.assertEqual(suite.get("failures"), "1")
        failed = {
            case.get("name") for case in suite.iter("testcase")
            if case.find("failure") is not None
        }
        self.assertEqual(failed, {"aider-sandbox"})
        self.assertEqual(len(list(suite.iter("testcase"))), 5)

    def test_junit_report_for_a_clean_run(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = os.path.join(tmp, "junit_build-images.xml")
            args = self._args("cacheonly")
            args.junit_report = path
            with (
                mock.patch.object(push_images.os, "walk", return_value=self._DISCOVERED),
                mock.patch.object(push_images, "create_buildx_builder_if_not_exists"),
                mock.patch.object(push_images, "build_and_push_image"),
                mock.patch("builtins.print"),
            ):
                push_images.main(args)
            suite = ET.parse(path).getroot()

            leftovers = os.listdir(tmp)

        self.assertEqual(suite.get("tests"), "5")
        self.assertEqual(suite.get("failures"), "0")
        self.assertEqual(leftovers, ["junit_build-images.xml"])

    def test_failed_registry_push_is_retried_once(self):
        # The first aider-sandbox attempt fails the way an expired Cloud Build
        # credential does; the retry succeeds and the run is clean.
        calls = {"aider-sandbox": 0}

        def fail_aider_once(args, service_name, *rest):
            if service_name == "aider-sandbox":
                calls[service_name] += 1
                if calls[service_name] == 1:
                    raise subprocess.CalledProcessError(1, ["docker", "buildx", "build"])

        with mock.patch.object(push_images.sys, "stderr"):
            built, exit_message = self._run(build_side_effect=fail_aider_once)
        self.assertIsNone(exit_message)
        self.assertEqual(built.count("aider-sandbox"), 2)
        self.assertEqual(built.count("analytics-tool"), 1)

    def test_image_failing_twice_is_reported(self):
        def fail_aider(args, service_name, *rest):
            if service_name == "aider-sandbox":
                raise subprocess.CalledProcessError(1, ["docker", "buildx", "build"])

        with mock.patch.object(push_images.sys, "stderr"):
            built, exit_message = self._run(build_side_effect=fail_aider)
        self.assertEqual(built.count("aider-sandbox"), 2)
        self.assertIsNotNone(exit_message)
        self.assertIn("aider-sandbox", exit_message)

    def test_kind_builds_are_not_retried(self):
        def fail_aider(args, service_name, *rest):
            if service_name == "aider-sandbox":
                raise subprocess.CalledProcessError(1, ["docker", "buildx", "build"])

        built, exit_message = self._run(build_side_effect=fail_aider, output_type="docker")
        self.assertEqual(built.count("aider-sandbox"), 1)
        self.assertIsNotNone(exit_message)

    def test_build_only_builds_are_retried(self):
        def fail_aider(args, service_name, *rest):
            if service_name == "aider-sandbox":
                raise subprocess.CalledProcessError(1, ["docker", "buildx", "build"])

        with mock.patch.object(push_images.sys, "stderr"):
            built, exit_message = self._run(build_side_effect=fail_aider, output_type="cacheonly")
        self.assertEqual(built.count("aider-sandbox"), 2)
        self.assertIsNotNone(exit_message)

    def test_failed_builder_setup_does_not_stop_later_images(self):
        calls = {"n": 0}

        def fail_second_setup(container_engine):
            calls["n"] += 1
            if calls["n"] == 2:
                raise subprocess.CalledProcessError(1, ["docker", "buildx", "use"])

        built, exit_message = self._run(builder_side_effect=fail_second_setup)
        # The image whose builder setup failed (chrome-sandbox) is not built,
        # but every image after it is.
        self.assertEqual(
            built,
            ["agent-sandbox-controller", "sandbox-router-go", "aider-sandbox", "analytics-tool"],
        )
        self.assertIsNotNone(exit_message)
        self.assertIn("1 of 5", exit_message)
        self.assertIn("chrome-sandbox", exit_message)


class KindLoadImagesExtraTagsTest(unittest.TestCase):
    """kind load docker-images should include extra tags as well."""

    def test_all_images_loaded_when_extra_image_tags_exist(self):

        all_image_names = []
        def fake_run(cmd, **kwargs):
            # Collect last three arguments which should be the image names
            all_image_names.extend(cmd[4:])

        # Mock the subprocess run for kind load docker-images
        with (
            mock.patch.object(
                push_images.subprocess, "run", side_effect=fake_run
            )
        ):
            push_images.load_kind_image(
                args=argparse.Namespace(
                    image_prefix="test/",
                    kind_cluster_name="test-cluster",
                    extra_image_tags=["extra-tag-1", "extra-tag-2"]
                ),
                cluster_name="test-cluster",
                service_name="test-service",
                srcdir=".",
                image_tag="testtag",
            )

        self.assertEqual(
            all_image_names,
            [
                "test/test-service:testtag",
                "test/test-service:extra-tag-1",
                "test/test-service:extra-tag-2",
            ]
        )

# ---------------------------------------------------------------------------
# Container engine dispatching — podman vs docker
# ---------------------------------------------------------------------------
class CreateBuildxBuilderTest(unittest.TestCase):
    """create_buildx_builder_if_not_exists should skip buildx for podman."""

    @patch("push_images.subprocess")
    def test_skipped_for_podman(self, mock_subprocess):
        push_images.create_buildx_builder_if_not_exists("podman")
        mock_subprocess.run.assert_not_called()

    @patch("push_images.subprocess")
    def test_runs_for_docker(self, mock_subprocess):
        # docker buildx inspect fails → creates builder
        mock_subprocess.CalledProcessError = subprocess.CalledProcessError
        mock_subprocess.run.side_effect = [
            subprocess.CalledProcessError(1, "inspect"),  # inspect fails
            MagicMock(),  # create
            MagicMock(),  # use
        ]
        push_images.create_buildx_builder_if_not_exists("docker")
        self.assertEqual(mock_subprocess.run.call_count, 3)
        calls = mock_subprocess.run.call_args_list
        self.assertIn("'buildx', 'inspect'", str(calls[0]))
        self.assertIn("'buildx', 'create'", str(calls[1]))
        self.assertIn("'buildx', 'use'", str(calls[2]))


class BuildAndPushImageTest(unittest.TestCase):
    """build_and_push_image dispatches to the correct backend."""

    @patch("push_images.build_image_with_podman")
    @patch("push_images.build_and_push_image_with_docker_buildx")
    @patch("push_images.load_kind_image")
    def test_dispatches_to_podman_when_set(
        self, mock_load, mock_docker, mock_podman
    ):
        args = _make_args(container_engine="podman", kind_cluster_name="test-cluster")
        push_images.build_and_push_image(args, "svc", ".", "Dockerfile", "t1")
        mock_podman.assert_called_once()
        mock_docker.assert_not_called()
        mock_load.assert_called_once()

    @patch("push_images.build_image_with_podman")
    @patch("push_images.build_and_push_image_with_docker_buildx")
    @patch("push_images.load_kind_image")
    def test_dispatches_to_docker_by_default(
        self, mock_load, mock_docker, mock_podman
    ):
        args = _make_args(kind_cluster_name="test-cluster")
        push_images.build_and_push_image(args, "svc", ".", "Dockerfile", "t1")
        mock_docker.assert_called_once()
        mock_podman.assert_not_called()
        mock_load.assert_called_once()

    @patch("push_images.build_image_with_podman")
    @patch("push_images.build_and_push_image_with_docker_buildx")
    @patch("push_images.load_kind_image")
    def test_skips_kind_load_when_no_cluster(
        self, mock_load, mock_docker, mock_podman
    ):
        args = _make_args()
        push_images.build_and_push_image(args, "svc", ".", "Dockerfile", "t1")
        mock_load.assert_not_called()


class BuildImageWithPodmanTest(unittest.TestCase):
    """build_image_with_podman constructs the correct podman command."""

    @patch("push_images.subprocess.run")
    @patch("push_images._get_version_build_args", return_value=["--build-arg=X=1"])
    def test_podman_build_command(self, mock_version, mock_run):
        args = _make_args()
        push_images.build_image_with_podman(args, "my-service", "/ctx", "/ctx/Dockerfile", "t1")
        mock_run.assert_called_once()
        cmd = mock_run.call_args[0][0]
        self.assertEqual(cmd[0], "podman")
        self.assertIn("build", cmd)
        self.assertIn("-t", cmd)
        self.assertIn("kind.local/my-service:t1", cmd)
        self.assertIn("-f", cmd)
        self.assertIn("Dockerfile", cmd)
        self.assertIn(".", cmd)  # build context
        self.assertIn("--build-arg=X=1", cmd)
        self.assertEqual(mock_run.call_args[1]["cwd"], "/ctx")

    @patch("push_images.subprocess.run")
    @patch("push_images._get_version_build_args", return_value=[])
    def test_podman_extra_tags(self, mock_version, mock_run):
        args = _make_args(extra_image_tags=["v1", "latest"])
        push_images.build_image_with_podman(args, "my-service", ".", "Dockerfile", "t1")
        cmd = mock_run.call_args[0][0]
        # Count -t flags: one for primary tag + two extra = 3
        t_flags = [i for i, x in enumerate(cmd) if x == "-t"]
        self.assertEqual(len(t_flags), 3)
        self.assertIn("kind.local/my-service:t1", cmd)
        self.assertIn("kind.local/my-service:v1", cmd)
        self.assertIn("kind.local/my-service:latest", cmd)


class LoadKindImageTest(unittest.TestCase):
    """load_kind_image uses the right loading strategy per engine."""

    @patch("push_images.os.unlink")
    @patch("push_images.subprocess.run")
    @patch("push_images.tempfile.NamedTemporaryFile")
    def test_podman_uses_image_archive(self, mock_tempfile, mock_run, mock_unlink):
        # Simulate a temp file path
        mock_tmp = MagicMock()
        mock_tmp.name = "/tmp/podman-img.tar"
        mock_tempfile.return_value.__enter__.return_value = mock_tmp

        args = _make_args(container_engine="podman", kind_cluster_name="my-cluster")
        push_images.load_kind_image(args, "my-cluster", "svc", ".", "t1")

        # Two subprocess.run calls: podman save + kind load image-archive
        self.assertEqual(mock_run.call_count, 2)
        save_call = mock_run.call_args_list[0]
        load_call = mock_run.call_args_list[1]

        # Verify podman save --output <tmp> <image>
        save_cmd = save_call[0][0]
        self.assertEqual(save_cmd[0], "podman")
        self.assertIn("save", save_cmd)
        self.assertIn("--output", save_cmd)
        self.assertEqual(save_cmd[save_cmd.index("--output") + 1], "/tmp/podman-img.tar")
        self.assertIn("kind.local/svc:t1", save_cmd)

        # Verify kind load image-archive --name=my-cluster <tmp>
        load_cmd = load_call[0][0]
        self.assertEqual(load_cmd[0], "kind")
        self.assertIn("load", load_cmd)
        self.assertIn("image-archive", load_cmd)
        self.assertIn("--name=my-cluster", load_cmd)
        self.assertIn("/tmp/podman-img.tar", load_cmd)

        # Temp file was cleaned up
        mock_unlink.assert_called_once_with("/tmp/podman-img.tar")

    @patch("push_images.subprocess.run")
    def test_docker_uses_load_docker_image(self, mock_run):
        args = _make_args(kind_cluster_name="my-cluster")
        push_images.load_kind_image(args, "my-cluster", "svc", ".", "t1")
        mock_run.assert_called_once()
        cmd = mock_run.call_args[0][0]
        self.assertEqual(cmd[0], "kind")
        self.assertIn("load", cmd)
        self.assertIn("docker-image", cmd)
        self.assertIn("--name=my-cluster", cmd)
        self.assertIn("kind.local/svc:t1", cmd)


class CLITest(unittest.TestCase):
    """CLI argument parsing for --container-engine."""

    def setUp(self):
        self._old_env = os.environ.copy()

    def tearDown(self):
        os.environ.clear()
        os.environ.update(self._old_env)

    def _make_parser(self):
        """Exercises the real parser from push-images so CLI tests don't drift."""
        return push_images.make_parser()

    def test_defaults_to_docker(self):
        os.environ.pop("CONTAINER_ENGINE", None)
        args = self._make_parser().parse_args([])
        self.assertEqual(args.container_engine, "docker")

    def test_defaults_from_env_var(self):
        os.environ["CONTAINER_ENGINE"] = "podman"
        args = self._make_parser().parse_args([])
        self.assertEqual(args.container_engine, "podman")

    def test_platform_unset_by_default(self):
        args = self._make_parser().parse_args([])
        self.assertIsNone(args.platform)

    def test_platform_flag(self):
        args = self._make_parser().parse_args(["--platform", "linux/amd64"])
        self.assertEqual(args.platform, "linux/amd64")

    def test_cli_overrides_env(self):
        os.environ["CONTAINER_ENGINE"] = "podman"
        args = self._make_parser().parse_args(["--container-engine", "docker"])
        self.assertEqual(args.container_engine, "docker")

    def test_rejects_invalid_value(self):
        os.environ.pop("CONTAINER_ENGINE", None)
        p = self._make_parser()
        # argparse prints its error to stderr before calling sys.exit; suppress it.
        with unittest.mock.patch("sys.stderr"):
            with self.assertRaises(SystemExit):
                p.parse_args(["--container-engine", "containerd"])

    def test_published_only_flag(self):
        self.assertFalse(self._make_parser().parse_args([]).published_only)
        self.assertTrue(self._make_parser().parse_args(["--published-only"]).published_only)

    def test_output_type_follows_the_destination(self):
        # The parser reads these variables when it is built.
        os.environ.pop("KIND_CLUSTER_NAME", None)
        os.environ.pop("CONTAINER_ENGINE", None)
        parser = self._make_parser()
        cases = [
            ([], "registry"),
            (["--kind-cluster-name", "kind"], "docker"),
            (["--build-only"], "cacheonly"),
            (["--build-only", "--published-only"], "cacheonly"),
        ]
        for argv, want in cases:
            with self.subTest(argv=argv):
                args = parser.parse_args(argv)
                self.assertEqual(push_images.docker_build_output_type(args), want)

    def test_build_only_rejects_kind_cluster(self):
        os.environ.pop("CONTAINER_ENGINE", None)
        args = self._make_parser().parse_args(
            ["--build-only", "--kind-cluster-name", "kind"])
        with self.assertRaisesRegex(SystemExit, "--build-only cannot be combined"):
            push_images.docker_build_output_type(args)

    def test_build_only_rejects_podman(self):
        os.environ.pop("KIND_CLUSTER_NAME", None)
        args = self._make_parser().parse_args(
            ["--build-only", "--container-engine", "podman"])
        with self.assertRaisesRegex(SystemExit, "--build-only requires"):
            push_images.docker_build_output_type(args)

    def test_podman_requires_kind_cluster(self):
        """main() exits with an error when podman is used without --kind-cluster-name."""
        args = _make_args(container_engine="podman", kind_cluster_name=None)
        with self.assertRaises(SystemExit) as ctx:
            push_images.main(args)
        self.assertIn("kind-cluster-name", str(ctx.exception))


if __name__ == "__main__":
    unittest.main()
