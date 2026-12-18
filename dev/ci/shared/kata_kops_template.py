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

"""Clone a kOps GCE instance template with nested virtualization enabled."""

import argparse
import json
import subprocess
import sys
import time
from copy import deepcopy
from urllib.error import HTTPError
from urllib.parse import quote
from urllib.request import Request, urlopen


def compute_request(base, token, path, payload=None):
    data = json.dumps(payload).encode("utf-8") if payload is not None else None
    request = Request(
        f"{base}/{path}",
        data=data,
        headers={
            "Authorization": f"Bearer {token}",
            "Content-Type": "application/json",
        },
    )
    with urlopen(request, timeout=30) as response:
        return json.load(response)


def wait_for_operation(base, token, operation):
    name = operation["name"]
    deadline = time.monotonic() + 300
    while operation["status"] != "DONE":
        if time.monotonic() >= deadline:
            raise RuntimeError(f"Timed out waiting for operation {name}")
        time.sleep(2)
        operation = compute_request(base, token, f"operations/{name}")
    if errors := operation.get("error", {}).get("errors"):
        raise RuntimeError(f"Instance template creation failed: {errors}")


def nested_virtualization_enabled(template):
    return (
        template["properties"]
        .get("advancedMachineFeatures", {})
        .get("enableNestedVirtualization", False)
    )


def template_properties(template):
    # GCE assigns fingerprints independently. Normalize unordered fields but
    # preserve the order of network interfaces and disks.
    properties = deepcopy(template["properties"])
    for field in ("metadata", "tags"):
        section = properties.get(field, {})
        section.pop("fingerprint", None)
        if "items" in section:
            if field == "metadata":
                section["items"].sort(key=lambda item: item["key"])
            else:
                section["items"].sort()
    for interface in properties.get("networkInterfaces", []):
        interface.pop("fingerprint", None)
    for account in properties.get("serviceAccounts", []):
        if "scopes" in account:
            account["scopes"].sort()
    return properties


def ensure_nested_template(project, token, name):
    base = f"https://compute.googleapis.com/compute/v1/projects/{quote(project, safe='')}/global"
    source = compute_request(base, token, f"instanceTemplates/{quote(name, safe='')}")
    if nested_virtualization_enabled(source):
        return name

    # Names can be reused after deletion. Bind retries to this source ID.
    kata_name = f"kata-{name}"
    description = f"Kata nested virtualization for {name} (source ID {source['id']})"
    properties = template_properties(source)
    features = properties.setdefault("advancedMachineFeatures", {})
    features["enableNestedVirtualization"] = True
    try:
        existing = compute_request(
            base, token, f"instanceTemplates/{quote(kata_name, safe='')}"
        )
    except HTTPError as error:
        if error.code != 404:
            raise
    else:
        if (
            existing.get("description") != description
            or template_properties(existing) != properties
        ):
            raise RuntimeError(
                f"Instance template {kata_name} already exists with a different configuration"
            )
        return kata_name

    operation = compute_request(
        base,
        token,
        "instanceTemplates",
        {"name": kata_name, "description": description, "properties": properties},
    )
    wait_for_operation(base, token, operation)
    return kata_name


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("project")
    parser.add_argument("template")
    args = parser.parse_args()
    try:
        token = subprocess.check_output(
            ["gcloud", "auth", "print-access-token"], text=True
        ).strip()
        print(ensure_nested_template(args.project, token, args.template))
    except (
        OSError,
        ValueError,
        KeyError,
        RuntimeError,
        subprocess.CalledProcessError,
    ) as error:
        print(f"Could not prepare a Kata instance template: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
