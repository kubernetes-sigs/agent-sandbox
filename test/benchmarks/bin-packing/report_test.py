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

"""Offline tests for the bin packing report."""

import gzip
import json
import tempfile
import unittest
from pathlib import Path

from report import report


def event(uid, node, second, action="MODIFIED", namespace="bench"):
    return {
        "resource": "pods",
        "type": action,
        "timestamp": f"2026-01-01T00:00:0{second}Z",
        "object": {
            "metadata": {"uid": uid, "namespace": namespace, "name": uid},
            "spec": {
                "schedulerName": "packed",
                "nodeName": node,
                "containers": [{
                    "name": "main",
                    "resources": {"requests": {"cpu": "0.5", "memory": "256Mi"}},
                }],
            },
        },
    }


class ReportTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.run_dir = Path(tmp.name)
        self.summary = {
            "cluster": {"nodes": 2},
            "config": {
                "namespace": "bench", "schedulerName": "packed", "claimsWarmCount": 1,
                "cpuRequest": "500m", "memoryRequest": "256Mi",
            },
            "phases": [
                {"kind": "fill", "requested": 1, "ready": 1, "failed": 0,
                 "latency": {"podCreatedToScheduled": {"count": 1, "p95Ms": 17}}},
                {"kind": "claims-warm", "phaseNumber": 2, "requested": 1, "ready": 1, "failed": 0,
                 "latency": {"endToEndReady": {"count": 1, "p95Ms": 42}}},
            ],
        }
        nodes = [
            {"metadata": {"name": name}, "status": {"allocatable": {"cpu": "2", "memory": "4Gi"}}}
            for name in ("a", "b")
        ]
        (self.run_dir / "nodes.json").write_text(json.dumps({"items": nodes}))
        (self.run_dir / "sandboxes.jsonl").write_text(
            '{"phaseNumber":2,"createCalled":"2026-01-01T00:00:05Z"}\n'
        )
        self.events = [event("fill", "a", 1), event("pool", "a", 2)]

    def analyze(self):
        (self.run_dir / "summary.json").write_text(json.dumps(self.summary))
        with gzip.open(self.run_dir / "watch.jsonl.gz", "wt") as stream:
            for obj in self.events:
                print(json.dumps(obj), file=stream)
        return report(self.run_dir)

    def test_snapshot_excludes_refills_and_deleted_pods(self):
        self.events.extend([
            event("fill", "a", 2), event("foreign", "b", 2, namespace="system"),
            event("gone", "b", 3), event("gone", "b", 4, action="DELETED"),
            event("refill", "b", 6),
        ])
        result = self.analyze()
        self.assertEqual(result["occupiedWorkers"], 1)
        self.assertEqual(result["workers"]["a"], {"pods": 2, "cpuRequestPct": 50, "memoryRequestPct": 12.5})
        self.assertEqual(result["workers"]["b"]["pods"], 0)
        self.assertEqual(result["fillScheduling"]["p95Ms"], 17)
        self.assertEqual(result["claimToReady"]["p95Ms"], 42)

    def test_incomplete_watch(self):
        self.events.pop()
        with self.assertRaisesRegex(ValueError, "Expected 2 pods"):
            self.analyze()

    def test_missing_latency(self):
        self.summary["phases"][0]["latency"].clear()
        with self.assertRaisesRegex(ValueError, "Incomplete latency"):
            self.analyze()

    def test_wrong_profile(self):
        self.events[0]["object"]["spec"]["schedulerName"] = "other"
        with self.assertRaisesRegex(ValueError, "Unexpected scheduler"):
            self.analyze()

    def test_admission_changed_requests(self):
        self.summary["config"]["memoryRequest"] = "1Gi"
        with self.assertRaisesRegex(ValueError, "Admitted container requests"):
            self.analyze()

    def test_unbound_pod(self):
        self.events.append(event("pool", None, 3))
        with self.assertRaisesRegex(ValueError, "Unbound pod"):
            self.analyze()
