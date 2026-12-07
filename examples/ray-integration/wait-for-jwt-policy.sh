#!/usr/bin/env bash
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

set -euo pipefail

deadline=$((SECONDS + 120))
while true; do
    remaining=$((deadline - SECONDS))
    if (( remaining <= 0 )); then
        break
    fi
    request_timeout=$((remaining < 5 ? remaining : 5))

    # An Accepted condition can outlive the policy generation that it describes.
    if policy="$(kubectl -n agent-sandbox-system get securitypolicy/ray-router-jwt \
        --request-timeout="${request_timeout}s" -o json)" &&
        (( SECONDS < deadline )) &&
        jq -e '
            .metadata.generation as $generation
            | any(.status.ancestors[]?;
                .controllerName == "gateway.envoyproxy.io/gatewayclass-controller"
                and .ancestorRef.kind == "Gateway"
                and .ancestorRef.name == "ray-router"
                and .ancestorRef.namespace == "agent-sandbox-system"
                and any(.conditions[]?;
                    .type == "Accepted" and .status == "True"
                    and .observedGeneration == $generation))
        ' >/dev/null <<< "$policy"; then
        exit 0
    fi
    if (( SECONDS < deadline )); then
        sleep 1
    fi
done

printf '%s\n' 'Timed out waiting for Envoy to accept the current Ray JWT policy.' >&2
exit 1
