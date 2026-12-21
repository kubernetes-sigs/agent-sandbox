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
import json
import math
import os
import re
import sys
import urllib.request
import xml.etree.ElementTree as ET


def parse_buckets(metric_name, data):
    """Returns the finite (le, cumulative_count) buckets sorted by le, and the total count.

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
    return buckets, total


def parse_histogram(metric_name, data):
    """Computes interpolated p50, p90 and p99 from a Prometheus histogram.

    Returns (p50, p90, p99, count), or None when the histogram has no samples.
    A percentile that falls past the last finite bucket is float("inf").
    """
    buckets, total = parse_buckets(metric_name, data)
    if total == 0.0:
        return None

    def get_percentile(p):
        target = p * total
        prev_le, prev_count = 0.0, 0.0
        for le, count in buckets:
            if count >= target:
                if count == prev_count:
                    return le
                # Linear interpolation between adjacent histogram buckets
                fraction = (target - prev_count) / (count - prev_count)
                return prev_le + fraction * (le - prev_le)
            prev_le, prev_count = le, count
        return float("inf")

    return get_percentile(0.50), get_percentile(0.90), get_percentile(0.99), int(total)


def summarize_histogram(metric_name, data):
    """Returns the percentiles of one histogram as a JSON-safe dict, or None if it is empty.

    Linear interpolation cannot resolve values inside the first bucket, so a
    percentile there is an estimate rather than a measurement. The first_bucket
    flags let a reader comparing runs discount those values. A percentile past
    the last finite bucket has no upper bound, so it is recorded as None, because
    strict JSON has no Infinity.
    """
    result = parse_histogram(metric_name, data)
    if result is None:
        return None
    p50, p90, p99, count = result
    bounds = [le for le, _ in parse_buckets(metric_name, data)[0]]
    percentiles = {"p50": p50, "p90": p90, "p99": p99}

    summary = {"metric": metric_name, "count": count, "bucket_bounds": bounds}
    for name, value in percentiles.items():
        summary[name] = value if math.isfinite(value) else None
    summary["first_bucket"] = {
        name: math.isfinite(value) and bool(bounds) and value <= bounds[0]
        for name, value in percentiles.items()
    }
    summary["above_last_bucket"] = {
        name: not math.isfinite(value) for name, value in percentiles.items()
    }
    return summary


def write_json(path, payload):
    """Writes payload as strict JSON, so an Infinity or NaN fails here instead of in a consumer."""
    parent = os.path.dirname(path)
    if parent:
        os.makedirs(parent, exist_ok=True)
    with open(path, "w", encoding="utf-8") as f:
        json.dump(payload, f, indent=2, allow_nan=False)
        f.write("\n")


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
    parser = argparse.ArgumentParser(description="Scrape and validate Agent Sandbox controller metrics.")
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
    parser.add_argument(
        "--json-out",
        default=None,
        help="Optional path for a JSON record of this run's percentiles, for comparing runs",
    )
    args = parser.parse_args()

    all_passed = True
    testcases = []
    claim_summary = None
    error = None

    try:
        raw = urllib.request.urlopen(args.metrics_url, timeout=5).read().decode("utf-8")

        # 1. Controller Claim Adoption Latency (Gated SLO)
        res = parse_histogram("agent_sandbox_claim_controller_startup_latency_ms", raw)
        claim_summary = summarize_histogram("agent_sandbox_claim_controller_startup_latency_ms", raw)
        print("  • Controller Claim Adoption Latency (ms):")
        if res:
            p50, p90, p99, count = res
            v50 = " [VIOLATION]" if p50 > args.threshold_50 else ""
            v90 = " [VIOLATION]" if p90 > args.threshold_90 else ""
            v99 = " [VIOLATION]" if p99 > args.threshold_99 else ""
            print(f"      Sample Size: {count}")
            print(f"      P50: ~{p50:.1f} ms (Target: <= {args.threshold_50:.1f} ms){v50}")
            print(f"      P90: ~{p90:.1f} ms (Target: <= {args.threshold_90:.1f} ms){v90}")
            print(f"      P99: ~{p99:.1f} ms (Target: <= {args.threshold_99:.1f} ms){v99}")
            for label, value, threshold in (
                ("p50", p50, args.threshold_50),
                ("p90", p90, args.threshold_90),
                ("p99", p99, args.threshold_99),
            ):
                failure = None
                if value > threshold:
                    failure = (
                        f"{label.upper()}: ~{value:.1f} ms exceeded target <= {threshold:.1f} ms"
                    )
                testcases.append((f"claim-adoption-latency-{label}", failure))
            if p50 > args.threshold_50 or p90 > args.threshold_90 or p99 > args.threshold_99:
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
            p50, p90, p99, count = res_prov
            print(f"  • Sandbox Pod Provisioning Latency (ms) (Sample Size: {count}):")
            print(f"      P50: ~{p50:.1f} ms | P90: ~{p90:.1f} ms | P99: ~{p99:.1f} ms")
        else:
            print("  • Sandbox Pod Provisioning Latency (ms): No metrics recorded")

    except Exception as e:
        print(f"  Warning: Could not fetch metrics from controller: {e}")
        error = f"Could not fetch metrics from controller: {e}"
        testcases.append(("claim-adoption-latency", error))
        all_passed = False

    if args.junit_out:
        write_junit(args.junit_out, testcases)

    if args.json_out:
        # Prow sets these on every job. PULL_PULL_SHA exists only on presubmits,
        # so periodic runs fall back to the base commit.
        record = {
            "status": "passed" if all_passed else "failed",
            "error": error,
            "claim_adoption_latency": claim_summary,
            "job": {
                "job_name": os.environ.get("JOB_NAME"),
                "build_id": os.environ.get("BUILD_ID"),
                "commit": os.environ.get("PULL_PULL_SHA") or os.environ.get("PULL_BASE_SHA"),
            },
        }
        # The record is an extra output, so failing to write it must not change
        # the exit status that the latency gate below decides.
        try:
            write_json(args.json_out, record)
        except OSError as e:
            print(f"  Warning: Could not write JSON output: {e}")

    if not all_passed:
        sys.exit(1)


if __name__ == "__main__":
    main()
