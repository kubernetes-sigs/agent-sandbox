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

# Constants for API Groups and Resources
GATEWAY_API_GROUP = "gateway.networking.k8s.io"
GATEWAY_API_VERSION = "v1"
GATEWAY_PLURAL = "gateways"

CLAIM_API_GROUP = "extensions.agents.x-k8s.io"
CLAIM_API_VERSION = "v1beta1"
CLAIM_PLURAL_NAME = "sandboxclaims"

SANDBOX_API_GROUP = "agents.x-k8s.io"
SANDBOX_API_VERSION = "v1beta1"
SANDBOX_PLURAL_NAME = "sandboxes"

CLIENT_REQUEST_TIME_ANNOTATION = "agents.x-k8s.io/client-first-requested-at"
# Deprecated: New Sandboxes use their own name for the backing pod while non-empty legacy annotations may still be honored.
POD_NAME_ANNOTATION = "agents.x-k8s.io/pod-name"
CREATED_BY_LABEL = "agents.x-k8s.io/created-by"
PODSNAPSHOT_POD_NAME_ANNOTATION = "podsnapshot.gke.io/origin-pod"
PODSNAPSHOT_NAME_ANNOTATION = "podsnapshot.gke.io/ps-name"
SANDBOX_NAME_HASH_LABEL = "agents.x-k8s.io/sandbox-name-hash"

PODSNAPSHOT_API_GROUP = "podsnapshot.gke.io"
PODSNAPSHOT_API_VERSION = "v1"
PODSNAPSHOT_PLURAL = "podsnapshots"
PODSNAPSHOTMANUALTRIGGER_PLURAL = "podsnapshotmanualtriggers"
PODSNAPSHOTMANUALTRIGGER_API_KIND = "PodSnapshotManualTrigger"
PODSNAPSHOT_API_KIND = "PodSnapshot"

# SandboxClaim Ready=False reasons the claim controller will not recover from
# on its own (see computeReadyCondition in
# extensions/controllers/sandboxclaim_controller.go). Watch-based ready-waits
# fail fast on these instead of burning the full timeout. Transient reasons
# (AdoptionPending, SandboxMissing, SandboxNotReady, ReconcilerError) are
# intentionally absent: the controller retries those. PodTerminating is also
# absent: it is transient while the Pod is being deleted, and the outcome is
# on the Finished condition.
TERMINAL_CLAIM_READY_REASONS = frozenset({
    "InvalidMetadata",
    "EnvVarsInjectionRejected",
    "VolumeClaimTemplatesError",
    "ClaimExpired",          # extensions ClaimExpiredReason
    "SandboxExpired",        # core SandboxReasonExpired, forwarded to the claim
    "InvalidConfiguration",  # core SandboxReasonInvalidConfiguration, forwarded to the claim
    "PodFailed",             # core SandboxReasonPodFailed, forwarded to the claim
    "PodSucceeded",          # core SandboxReasonPodSucceeded, forwarded to the claim
})

# Sandbox Ready=False reasons that end a wait early, keyed by what the wait needs.
# A reason is listed only if the controller cannot reach that state in the same
# generation (see Reconcile in controllers/sandbox_controller.go). It stops
# updating Suspended once the Sandbox expires. InvalidConfiguration rules out
# only Ready: the controller still deletes the Pod to suspend, and it can start a
# Pod whose Service is invalid.
SANDBOX_TERMINAL_REASONS = {
    "Ready": TERMINAL_CLAIM_READY_REASONS,
    "Suspended": frozenset({"SandboxExpired"}),
    "PodReady": frozenset({"SandboxExpired", "PodFailed", "PodSucceeded"}),
}

# A Pod replaced in the same generation leaves the old Pod's reason on the
# Sandbox until the controller reconciles, so waits act on a terminal reason only
# if the Sandbox still reports it this many seconds later.
SANDBOX_RECHECK_SECONDS = 2
# Timeout of that later read. An int because kubernetes 34.x ignores a float.
SANDBOX_RECHECK_REQUEST_TIMEOUT = 1
