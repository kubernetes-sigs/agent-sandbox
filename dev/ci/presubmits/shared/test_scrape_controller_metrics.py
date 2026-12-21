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

import os
import sys
import tempfile
import unittest
import xml.etree.ElementTree as ET

# Make the test importable regardless of how it is invoked (pytest, unittest, etc.)
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

from scrape_controller_metrics import (
    main,
    parse_histogram,
    summarize_histogram,
    write_json,
    write_junit,
)

import http.server
import json
import threading
from unittest import mock


class TestScrapeControllerMetrics(unittest.TestCase):
    """Unit tests for parse_histogram in scrape_controller_metrics."""

    def test_labels_containing_le_substring(self):
        """Verify that label names containing 'le' as a substring (like 'scale', 'idle') do not cause false matches or ValueError."""
        mock_data = """
# HELP agent_sandbox_claim_controller_startup_latency_ms Latency
# TYPE agent_sandbox_claim_controller_startup_latency_ms histogram
agent_sandbox_claim_controller_startup_latency_ms_bucket{scale="large",idle="false",le="100"} 50
agent_sandbox_claim_controller_startup_latency_ms_bucket{scale="large",idle="false",le="250"} 90
agent_sandbox_claim_controller_startup_latency_ms_bucket{scale="large",idle="false",le="+Inf"} 100
"""
        res = parse_histogram("agent_sandbox_claim_controller_startup_latency_ms", mock_data)
        self.assertIsNotNone(res)
        p50, p90, p99, count = res
        self.assertEqual(count, 100)
        self.assertEqual(p50, 100.0)

    def test_multiple_label_sets_aggregated(self):
        """Verify that bucket counts across multiple label combinations are correctly aggregated."""
        mock_data = """
agent_sandbox_claim_controller_startup_latency_ms_bucket{launch_type="warm",le="100"} 40
agent_sandbox_claim_controller_startup_latency_ms_bucket{launch_type="cold",le="100"} 10
agent_sandbox_claim_controller_startup_latency_ms_bucket{launch_type="warm",le="300"} 80
agent_sandbox_claim_controller_startup_latency_ms_bucket{launch_type="cold",le="300"} 20
agent_sandbox_claim_controller_startup_latency_ms_bucket{launch_type="warm",le="+Inf"} 80
agent_sandbox_claim_controller_startup_latency_ms_bucket{launch_type="cold",le="+Inf"} 20
"""
        res = parse_histogram("agent_sandbox_claim_controller_startup_latency_ms", mock_data)
        self.assertIsNotNone(res)
        p50, p90, p99, count = res
        self.assertEqual(count, 100)
        self.assertEqual(p50, 100.0)
        self.assertAlmostEqual(p90, 260.0)

    def test_empty_or_zero_counts(self):
        """Verify that empty data or 0-count histograms return None."""
        mock_data = """
agent_sandbox_claim_controller_startup_latency_ms_bucket{le="100"} 0
agent_sandbox_claim_controller_startup_latency_ms_bucket{le="+Inf"} 0
"""
        self.assertIsNone(parse_histogram("agent_sandbox_claim_controller_startup_latency_ms", mock_data))
        self.assertIsNone(parse_histogram("agent_sandbox_claim_controller_startup_latency_ms", ""))


METRIC = "agent_sandbox_claim_controller_startup_latency_ms"


def histogram(counts):
    """Builds Prometheus histogram text from [(le, cumulative_count), ...]."""
    return "".join(f'{METRIC}_bucket{{le="{le}"}} {count}\n' for le, count in counts)


class TestSummarizeHistogram(unittest.TestCase):
    """Unit tests for the per-run summary written to the JSON artifact."""

    def test_all_samples_in_first_bucket_are_flagged(self):
        data = histogram([(10, 64), (25, 64), (50, 64), ("+Inf", 64)])
        summary = summarize_histogram(METRIC, data)
        p50, p90, p99, count = parse_histogram(METRIC, data)
        self.assertEqual(summary["metric"], METRIC)
        self.assertEqual(summary["count"], count)
        self.assertEqual(summary["bucket_bounds"], [10.0, 25.0, 50.0])
        self.assertEqual(
            (summary["p50"], summary["p90"], summary["p99"]), (p50, p90, p99))
        self.assertEqual(
            summary["first_bucket"], {"p50": True, "p90": True, "p99": True})
        self.assertEqual(
            summary["above_last_bucket"], {"p50": False, "p90": False, "p99": False})

    def test_spread_samples_are_not_flagged(self):
        data = histogram([(10, 0), (100, 50), (250, 90), (500, 100), ("+Inf", 100)])
        summary = summarize_histogram(METRIC, data)
        p50, p90, p99, _ = parse_histogram(METRIC, data)
        self.assertEqual(
            (summary["p50"], summary["p90"], summary["p99"]), (p50, p90, p99))
        self.assertEqual(
            summary["first_bucket"], {"p50": False, "p90": False, "p99": False})
        self.assertEqual(
            summary["above_last_bucket"], {"p50": False, "p90": False, "p99": False})

    def test_percentile_past_last_bucket_is_null_not_infinity(self):
        # Half the samples are slower than the largest finite bucket, so
        # parse_histogram returns inf for p90 and p99.
        data = histogram([(100, 5), (240000, 5), ("+Inf", 10)])
        summary = summarize_histogram(METRIC, data)
        self.assertEqual(summary["p50"], 100.0)
        self.assertIsNone(summary["p90"])
        self.assertIsNone(summary["p99"])
        self.assertEqual(
            summary["above_last_bucket"], {"p50": False, "p90": True, "p99": True})
        # Must serialize as strict JSON: no Infinity or NaN tokens.
        json.dumps(summary, allow_nan=False)

    def test_empty_histogram_returns_none(self):
        self.assertIsNone(summarize_histogram(METRIC, ""))
        self.assertIsNone(summarize_histogram(METRIC, histogram([(100, 0), ("+Inf", 0)])))


class TestWriteJson(unittest.TestCase):
    """Unit tests for the JSON artifact writer."""

    def test_creates_missing_parent_directory(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = os.path.join(tmp, "artifacts", "controller-metrics.json")
            write_json(path, {"status": "passed"})
            with open(path) as f:
                self.assertEqual(json.load(f), {"status": "passed"})

    def test_rejects_non_finite_values(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = os.path.join(tmp, "controller-metrics.json")
            with self.assertRaises(ValueError):
                write_json(path, {"p99": float("inf")})


class TestWriteJunit(unittest.TestCase):
    """Unit tests for the JUnit report emitted for perf-gate results."""

    def test_all_passed(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = os.path.join(tmp, "junit_controller-metrics.xml")
            write_junit(path, [
                ("claim-adoption-latency-p50", None),
                ("claim-adoption-latency-p99", None),
            ])
            suite = ET.parse(path).getroot()
            self.assertEqual(suite.tag, "testsuite")
            self.assertEqual(suite.get("tests"), "2")
            self.assertEqual(suite.get("failures"), "0")
            cases = suite.findall("testcase")
            self.assertEqual(len(cases), 2)
            for case in cases:
                self.assertIsNone(case.find("failure"))

    def test_failure_message_contains_measured_value_and_target(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = os.path.join(tmp, "junit_controller-metrics.xml")
            msg = "P99: ~562.5 ms exceeded target <= 500.0 ms"
            write_junit(path, [
                ("claim-adoption-latency-p50", None),
                ("claim-adoption-latency-p99", msg),
            ])
            suite = ET.parse(path).getroot()
            self.assertEqual(suite.get("tests"), "2")
            self.assertEqual(suite.get("failures"), "1")
            failed = suite.find("testcase[@name='claim-adoption-latency-p99']")
            self.assertIsNotNone(failed)
            failure = failed.find("failure")
            self.assertIsNotNone(failure)
            self.assertEqual(failure.get("message"), msg)
            self.assertEqual(failure.text, msg)

    def test_creates_missing_parent_directory(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = os.path.join(tmp, "artifacts", "junit_controller-metrics.xml")
            write_junit(path, [("claim-adoption-latency", "No metrics recorded")])
            suite = ET.parse(path).getroot()
            self.assertEqual(suite.get("failures"), "1")


class TestMainCLI(unittest.TestCase):
    """End-to-end tests of main(): fetch, validate, exit code, junit."""

    PASSING = (
        'agent_sandbox_claim_controller_startup_latency_ms_bucket{le="100"} 100\n'
        'agent_sandbox_claim_controller_startup_latency_ms_bucket{le="+Inf"} 100\n'
    )
    VIOLATING = (
        'agent_sandbox_claim_controller_startup_latency_ms_bucket{le="100"} 0\n'
        'agent_sandbox_claim_controller_startup_latency_ms_bucket{le="1000"} 100\n'
        'agent_sandbox_claim_controller_startup_latency_ms_bucket{le="+Inf"} 100\n'
    )

    def serve(self, body):
        class Handler(http.server.BaseHTTPRequestHandler):
            def do_GET(self, _body=body.encode()):
                self.send_response(200)
                self.end_headers()
                self.wfile.write(_body)

            def log_message(self, *args):
                pass

        server = http.server.HTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.shutdown)
        return f"http://127.0.0.1:{server.server_address[1]}/metrics"

    def run_main(self, url, junit_path, extra_args=()):
        argv = ["scrape_controller_metrics.py", "--metrics-url", url,
                "--threshold-50", "300", "--threshold-90", "300",
                "--threshold-99", "500", "--junit-out", junit_path, *extra_args]
        with mock.patch.object(sys, "argv", argv):
            try:
                main()
            except SystemExit as e:
                return e.code or 0
        return 0

    def junit(self, path):
        return ET.parse(path).getroot().find(".")

    def test_violation_exits_nonzero_with_failing_junit(self):
        with tempfile.TemporaryDirectory() as d:
            junit_path = os.path.join(d, "junit.xml")
            code = self.run_main(self.serve(self.VIOLATING), junit_path)
            self.assertEqual(code, 1)
            suite = ET.parse(junit_path).getroot()
            self.assertEqual(suite.get("failures"), "3")
            messages = [f.get("message") for f in suite.iter("failure")]
            self.assertTrue(any("exceeded target" in m for m in messages))

    def test_metrics_unavailable_exits_nonzero_with_failing_junit(self):
        with tempfile.TemporaryDirectory() as d:
            junit_path = os.path.join(d, "junit.xml")
            # Nothing listens on port 1; the fetch fails immediately.
            code = self.run_main("http://127.0.0.1:1/metrics", junit_path)
            self.assertEqual(code, 1)
            suite = ET.parse(junit_path).getroot()
            self.assertEqual(suite.get("failures"), "1")
            (failure,) = list(suite.iter("failure"))
            self.assertIn("Could not fetch metrics", failure.get("message"))

    def test_passing_run_exits_zero_with_clean_junit(self):
        with tempfile.TemporaryDirectory() as d:
            junit_path = os.path.join(d, "junit.xml")
            code = self.run_main(self.serve(self.PASSING), junit_path)
            self.assertEqual(code, 0)
            suite = ET.parse(junit_path).getroot()
            self.assertEqual(suite.get("failures"), "0")
            self.assertEqual(suite.get("tests"), "3")

    def test_json_out_records_passing_run_and_job_identity(self):
        env = {"JOB_NAME": "presubmit-kwok", "BUILD_ID": "42", "PULL_PULL_SHA": "abc123"}
        with tempfile.TemporaryDirectory() as d, mock.patch.dict(os.environ, env):
            json_path = os.path.join(d, "out", "controller-metrics.json")
            code = self.run_main(self.serve(self.PASSING), os.path.join(d, "junit.xml"),
                                 ["--json-out", json_path])
            self.assertEqual(code, 0)
            with open(json_path) as f:
                result = json.load(f)
            self.assertEqual(result["status"], "passed")
            self.assertIsNone(result["error"])
            self.assertEqual(result["claim_adoption_latency"]["count"], 100)
            self.assertEqual(result["job"],
                             {"job_name": "presubmit-kwok", "build_id": "42", "commit": "abc123"})

    def test_json_out_falls_back_to_base_sha(self):
        env = {"PULL_BASE_SHA": "def456"}
        with tempfile.TemporaryDirectory() as d, mock.patch.dict(os.environ, env, clear=True):
            json_path = os.path.join(d, "controller-metrics.json")
            self.run_main(self.serve(self.PASSING), os.path.join(d, "junit.xml"),
                          ["--json-out", json_path])
            with open(json_path) as f:
                self.assertEqual(json.load(f)["job"]["commit"], "def456")

    def test_json_out_write_failure_keeps_exit_status(self):
        with tempfile.TemporaryDirectory() as d:
            blocker = os.path.join(d, "not-a-directory")
            open(blocker, "w").close()
            json_path = os.path.join(blocker, "controller-metrics.json")
            passing = self.run_main(self.serve(self.PASSING), os.path.join(d, "junit.xml"),
                                    ["--json-out", json_path])
            violating = self.run_main(self.serve(self.VIOLATING), os.path.join(d, "junit.xml"),
                                      ["--json-out", json_path])
            self.assertEqual(passing, 0)
            self.assertEqual(violating, 1)

    def test_json_out_written_when_metrics_unavailable(self):
        with tempfile.TemporaryDirectory() as d:
            json_path = os.path.join(d, "controller-metrics.json")
            code = self.run_main("http://127.0.0.1:1/metrics", os.path.join(d, "junit.xml"),
                                 ["--json-out", json_path])
            self.assertEqual(code, 1)
            with open(json_path) as f:
                result = json.load(f)
            self.assertEqual(result["status"], "failed")
            self.assertIsNone(result["claim_adoption_latency"])
            self.assertIn("Could not fetch metrics", result["error"])


if __name__ == "__main__":
    unittest.main()
