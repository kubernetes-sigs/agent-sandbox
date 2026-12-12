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

"""Tests for resources rendered by the controller Helm chart."""

import subprocess
import unittest
from pathlib import Path

import yaml

from shared import utils

REPO_ROOT = Path(utils.get_repo_root())


class HelmChartTest(unittest.TestCase):
    def test_deployment_labels_render_only_on_deployment_metadata(self):
        helm_binary = subprocess.run(
            utils.go_tool_args("-n", "helm"),
            cwd=REPO_ROOT,
            capture_output=True,
            text=True,
            check=True,
        ).stdout.strip()
        result = subprocess.run(
            [
                helm_binary,
                "template",
                "agent-sandbox",
                str(REPO_ROOT / "helm"),
                "--set",
                "image.tag=v0.0.0-test",
                "--set",
                "deploymentLabels.team=platform",
            ],
            cwd=REPO_ROOT,
            capture_output=True,
            text=True,
            check=True,
        )
        documents = list(yaml.safe_load_all(result.stdout))
        deployment = next(
            document
            for document in documents
            if document and document["kind"] == "Deployment"
        )

        self.assertEqual(deployment["metadata"]["labels"]["team"], "platform")
        self.assertNotIn(
            "team", deployment["spec"]["template"]["metadata"]["labels"]
        )

    def test_deployment_renders_when_release_values_lack_deployment_labels(self):
        # `helm upgrade --reuse-values` from a release that predates
        # deploymentLabels renders without the key, as setting it to null does.
        helm_binary = subprocess.run(
            utils.go_tool_args("-n", "helm"),
            cwd=REPO_ROOT,
            capture_output=True,
            text=True,
            check=True,
        ).stdout.strip()
        result = subprocess.run(
            [
                helm_binary,
                "template",
                "agent-sandbox",
                str(REPO_ROOT / "helm"),
                "--set",
                "image.tag=v0.0.0-test",
                "--set",
                "deploymentLabels=null",
            ],
            cwd=REPO_ROOT,
            capture_output=True,
            text=True,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        deployment = next(
            document
            for document in yaml.safe_load_all(result.stdout)
            if document and document["kind"] == "Deployment"
        )
        self.assertEqual(
            deployment["metadata"]["labels"]["app.kubernetes.io/name"],
            "agent-sandbox",
        )


if __name__ == "__main__":
    unittest.main()
