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

"""Report placement immediately before the stress harness sends its first claim."""

import argparse
import gzip
import json
from collections import Counter
from datetime import datetime
from pathlib import Path

from kubernetes.utils.quantity import parse_quantity


def placement(events, config, cutoff):
    """Keep the last binding of each live pod before pool replenishment begins."""
    pods = {}
    requests = {r: parse_quantity(config[r + "Request"]) for r in ("cpu", "memory")}
    for event in events:
        if event["resource"] != "pods":
            continue
        if datetime.fromisoformat(event["timestamp"]) >= cutoff:
            break
        pod = event["object"]
        meta = pod["metadata"]
        if meta.get("namespace") != config["namespace"]:
            continue
        uid = meta["uid"]
        if event["type"] == "DELETED" or meta.get("deletionTimestamp"):
            pods.pop(uid, None)
            continue
        spec = pod["spec"]
        if spec["schedulerName"] != config["schedulerName"]:
            raise ValueError(f"Unexpected scheduler for pod {meta['name']}")
        container = next(c for c in spec["containers"] if c["name"] == "main")
        pods[uid] = (spec.get("nodeName"), container["resources"]["requests"])
    counts = Counter()
    for node, observed in pods.values():
        if not node:
            raise ValueError("Unbound pod at the start of the claim burst")
        if any(parse_quantity(observed[r]) != q for r, q in requests.items()):
            raise ValueError("Admitted container requests differ from the benchmark settings")
        counts[node] += 1
    return counts


def report(directory):
    summary = json.loads((directory / "summary.json").read_text())
    config = summary["config"]
    if not all(config.get(k) for k in ("cpuRequest", "memoryRequest", "schedulerName")):
        raise ValueError("Set --cpu-request, --memory-request and --scheduler-name for both runs")
    phases = summary["phases"]
    if [p["kind"] for p in phases] != ["fill", "claims-warm"]:
        raise ValueError("Expected --phases=fill,claims-warm")
    fill, claims = phases
    if any(p["failed"] or p["ready"] != p["requested"] for p in phases):
        raise ValueError("Incomplete run. Check the phase counts in summary.json")

    for phase, metric in ((fill, "podCreatedToScheduled"), (claims, "endToEndReady")):
        if phase["latency"].get(metric, {}).get("count") != phase["requested"]:
            raise ValueError(f"Incomplete latency samples for {metric}")

    with (directory / "sandboxes.jsonl").open() as records:
        starts = [
            datetime.fromisoformat(r["createCalled"])
            for r in map(json.loads, records)
            if r["phaseNumber"] == claims["phaseNumber"]
        ]
    if len(starts) != claims["requested"]:
        raise ValueError("Incomplete claim records in sandboxes.jsonl")
    with gzip.open(directory / "watch.jsonl.gz", "rt") as events:
        counts = placement(map(json.loads, events), config, min(starts))
    expected = fill["requested"] + config["claimsWarmCount"]
    if counts.total() != expected:
        raise ValueError(f"Expected {expected} pods, observed {counts.total()}. Check the pod watch")

    nodes = json.loads((directory / "nodes.json").read_text())["items"]
    workers = {n["metadata"]["name"]: n["status"]["allocatable"] for n in nodes}
    if len(workers) != summary["cluster"]["nodes"] or not counts.keys() <= workers.keys():
        raise ValueError("Worker snapshot does not match the stress run")

    def requested_percent(name, resource):
        requested = counts[name] * parse_quantity(config[resource + "Request"])
        capacity = parse_quantity(workers[name][resource])
        return round(float(100 * requested / capacity), 2)

    return {
        "scheduler": config["schedulerName"],
        "cpuRequest": config["cpuRequest"],
        "memoryRequest": config["memoryRequest"],
        "occupiedWorkers": len(counts),
        "workers": {
            name: {
                "pods": counts[name],
                "cpuRequestPct": requested_percent(name, "cpu"),
                "memoryRequestPct": requested_percent(name, "memory"),
            }
            for name in sorted(workers)
        },
        "fillScheduling": fill["latency"]["podCreatedToScheduled"],
        "claimToReady": claims["latency"]["endToEndReady"],
    }


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", type=Path)
    print(json.dumps(report(parser.parse_args().directory), indent=2))
