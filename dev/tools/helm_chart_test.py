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


def render(*set_values):
    """Renders the controller chart with the given --set values."""
    helm_binary = subprocess.run(
        utils.go_tool_args("-n", "helm"),
        cwd=REPO_ROOT,
        capture_output=True,
        text=True,
        check=True,
    ).stdout.strip()
    args = [helm_binary, "template", "agent-sandbox", str(REPO_ROOT / "helm")]
    for value in ("image.tag=v0.0.0-test", *set_values):
        args += ["--set", value]
    result = subprocess.run(
        args, cwd=REPO_ROOT, capture_output=True, text=True, check=True
    )
    return [document for document in yaml.safe_load_all(result.stdout) if document]


def find(documents, kind):
    return next(document for document in documents if document["kind"] == kind)


class HelmChartTest(unittest.TestCase):
    def test_deployment_labels_render_only_on_deployment_metadata(self):
        deployment = find(render("deploymentLabels.team=platform"), "Deployment")

        self.assertEqual(deployment["metadata"]["labels"]["team"], "platform")
        self.assertNotIn(
            "team", deployment["spec"]["template"]["metadata"]["labels"]
        )

    def test_service_app_protocol_is_omitted_by_default(self):
        port = find(render(), "Service")["spec"]["ports"][0]

        self.assertEqual(port["name"], "metrics")
        self.assertNotIn("appProtocol", port)

    def test_service_app_protocol_renders_when_set(self):
        port = find(render("service.appProtocol=http"), "Service")["spec"]["ports"][0]

        self.assertEqual(port["name"], "metrics")
        self.assertEqual(port["appProtocol"], "http")


if __name__ == "__main__":
    unittest.main()
