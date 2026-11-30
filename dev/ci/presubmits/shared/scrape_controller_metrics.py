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

import argparse
import os
import re
import sys
import urllib.request
import xml.etree.ElementTree as ET


def parse_histogram(metric_name, data):
    """Parses Prometheus histogram buckets and computes interpolated percentiles.

    A percentile in the first bucket is reported as that bucket's upper bound,
    because there is no data below it to interpolate from.

    The controller histograms are labeled (e.g. launch_type, sandbox_template). This parser
    aggregates bucket counts across all label sets (equivalent to PromQL `sum(...) by (le)`).
    """
    value_re = r"([0-9]+(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?)"
    pattern = re.compile(
        rf"^{re.escape(metric_name)}_bucket\{{[^}}]*\ble=\"([^\"]+)\"[^}}]*\}}\s+{value_re}",
        re.MULTILINE,
    )
    bucket_counts = {}
    total = 0.0
    for match in pattern.finditer(data):
        le_str, count_str = match.groups()
        c = float(count_str)
        if le_str == "+Inf":
            total += c
            continue
        le = float(le_str)
        bucket_counts[le] = bucket_counts.get(le, 0.0) + c

    buckets = sorted(bucket_counts.items())
    if total == 0.0 and buckets:
        total = buckets[-1][1]
    if total == 0.0:
        return None

    def get_percentile(p):
        target = p * total
        prev_le, prev_count = 0.0, 0.0
        for le, count in buckets:
            if count >= target:
                if count == prev_count or prev_le == 0.0:
                    return le
                # Linear interpolation between adjacent histogram buckets
                fraction = (target - prev_count) / (count - prev_count)
                return prev_le + fraction * (le - prev_le)
            prev_le, prev_count = le, count
        return float("inf")

    first_le = buckets[0][0] if buckets else 0.0
    return get_percentile(0.50), get_percentile(0.90), get_percentile(0.99), int(total), first_le


def format_ms(value, first_le):
    """Formats a percentile, marking one in the first bucket as an upper bound."""
    if value <= first_le:
        return f"<= {value:.1f}"
    return f"~{value:.1f}"


def gate(value, threshold, first_le):
    """Returns "pass", "fail" or "skip" for a percentile checked against its threshold.

    A first-bucket percentile is only an upper bound, so a threshold below the
    first boundary cannot be validated and is skipped instead of failed.
    """
    if value <= first_le and threshold < first_le:
        return "skip"
    return "fail" if value > threshold else "pass"


def write_junit(path, testcases):
    """Writes a JUnit XML report with one testcase per validated metric.

    Without this, a perf-gate violation is only visible in the job stdout: the
    ClusterLoader2 junit reports zero failures, so Spyglass/TestGrid render the
    run as "failed before tests ran". Each entry in testcases is a
    (name, failure_message) tuple where failure_message is None on pass.
    """
    failures = sum(1 for _, failure in testcases if failure)
    suite = ET.Element(
        "testsuite",
        name="controller-metrics",
        tests=str(len(testcases)),
        failures=str(failures),
        errors="0",
    )
    for name, failure in testcases:
        case = ET.SubElement(suite, "testcase", classname="controller-metrics", name=name)
        if failure:
            ET.SubElement(case, "failure", message=failure).text = failure
    parent = os.path.dirname(path)
    if parent:
        os.makedirs(parent, exist_ok=True)
    ET.ElementTree(suite).write(path, encoding="utf-8", xml_declaration=True)


def main():
    parser = argparse.ArgumentParser(
        description=(
            "Scrape and validate Agent Sandbox controller metrics. A threshold below the first "
            "histogram bucket boundary cannot be validated, so percentiles in that bucket are "
            "skipped for it."
        )
    )
    parser.add_argument(
        "--metrics-url",
        default=os.environ.get("CONTROLLER_METRICS_URL", "http://127.0.0.1:8081/metrics"),
        help="Prometheus metrics endpoint URL of the controller",
    )
    parser.add_argument(
        "--threshold-50",
        type=float,
        default=float(os.environ.get("CL2_THRESHOLD_50_MS", 300)),
        help="Target P50 latency threshold in ms for claim adoption",
    )
    parser.add_argument(
        "--threshold-90",
        type=float,
        default=float(os.environ.get("CL2_THRESHOLD_90_MS", 300)),
        help="Target P90 latency threshold in ms for claim adoption",
    )
    parser.add_argument(
        "--threshold-99",
        type=float,
        default=float(os.environ.get("CL2_THRESHOLD_99_MS", 500)),
        help="Target P99 latency threshold in ms for claim adoption",
    )
    parser.add_argument(
        "--junit-out",
        default=None,
        help="Optional path for a JUnit XML report of the validated metrics",
    )
    args = parser.parse_args()

    all_passed = True
    testcases = []

    try:
        raw = urllib.request.urlopen(args.metrics_url, timeout=5).read().decode("utf-8")

        # 1. Controller Claim Adoption Latency (Gated SLO)
        res = parse_histogram("agent_sandbox_claim_controller_startup_latency_ms", raw)
        print("  • Controller Claim Adoption Latency (ms):")
        if res:
            p50, p90, p99, count, first_le = res
            notes = {
                "pass": "",
                "fail": " [VIOLATION]",
                "skip": f" [SKIPPED: below the first bucket boundary of {first_le:.1f} ms]",
            }
            print(f"      Sample Size: {count}")
            outcomes = []
            for label, value, threshold in (
                ("p50", p50, args.threshold_50),
                ("p90", p90, args.threshold_90),
                ("p99", p99, args.threshold_99),
            ):
                outcome = gate(value, threshold, first_le)
                outcomes.append(outcome)
                print(
                    f"      {label.upper()}: {format_ms(value, first_le)} ms"
                    f" (Target: <= {threshold:.1f} ms){notes[outcome]}"
                )
                failure = None
                if outcome == "fail":
                    failure = (
                        f"{label.upper()}: {format_ms(value, first_le)} ms exceeded target <= {threshold:.1f} ms"
                    )
                testcases.append((f"claim-adoption-latency-{label}", failure))
            if "fail" in outcomes:
                print("      Status: [FAILED] ❌ (Latency exceeded threshold)")
                all_passed = False
            else:
                print("      Status: [PASSED] ✅")
        else:
            print("      Status: [FAILED] ❌ (No metrics recorded)")
            testcases.append(
                ("claim-adoption-latency", "No claim adoption latency metrics recorded")
            )
            all_passed = False

        print("")
        # 2. Sandbox Pod Provisioning Latency (Informational Telemetry)
        res_prov = parse_histogram("agent_sandbox_creation_latency_ms", raw)
        if res_prov:
            p50, p90, p99, count, first_le = res_prov
            print(f"  • Sandbox Pod Provisioning Latency (ms) (Sample Size: {count}):")
            print(
                f"      P50: {format_ms(p50, first_le)} ms | P90: {format_ms(p90, first_le)} ms"
                f" | P99: {format_ms(p99, first_le)} ms"
            )
        else:
            print("  • Sandbox Pod Provisioning Latency (ms): No metrics recorded")

    except Exception as e:
        print(f"  Warning: Could not fetch metrics from controller: {e}")
        testcases.append(
            ("claim-adoption-latency", f"Could not fetch metrics from controller: {e}")
        )
        all_passed = False

    if args.junit_out:
        write_junit(args.junit_out, testcases)

    if not all_passed:
        sys.exit(1)


if __name__ == "__main__":
    main()
