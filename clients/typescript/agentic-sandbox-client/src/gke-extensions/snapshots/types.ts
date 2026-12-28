// Copyright 2026 The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

import type { SuspendResumeOptions } from "../../types.js";

export const PODSNAPSHOT_API_GROUP = "podsnapshot.gke.io";
export const PODSNAPSHOT_API_VERSION = "v1";
export const PODSNAPSHOT_PLURAL = "podsnapshots";
export const PODSNAPSHOT_API_KIND = "PodSnapshot";
export const PODSNAPSHOTMANUALTRIGGER_PLURAL = "podsnapshotmanualtriggers";
export const PODSNAPSHOTMANUALTRIGGER_API_KIND = "PodSnapshotManualTrigger";

// Marks triggers this SDK submitted, so ambiguous creations can be verified.
export const CREATED_BY_ANNOTATION = "agents.x-k8s.io/created-by";
export const CREATED_BY_VALUE = "agent-sandbox-ts-sdk";

// Tells the GKE controller which snapshot to restore the next pod from.
export const RESTORE_ANNOTATION = "podsnapshot.gke.io/ps-name";
// Records the pod a PodSnapshot captured.
export const ORIGIN_POD_ANNOTATION = "podsnapshot.gke.io/origin-pod";

export const DEFAULT_SNAPSHOT_TIMEOUT_MS = 180_000;
export const PROPAGATION_TIMEOUT_MS = 30_000;
export const SNAPSHOT_CLEANUP_BUDGET_MS = 30_000;
export const SNAPSHOT_POLL_INTERVAL_MS = 500;
export const CLEANUP_RETRY_PAUSE_MS = 1_000;

/** One PodSnapshot belonging to the sandbox. */
export interface Snapshot {
  /** PodSnapshot object name. */
  uid: string;
  /** Pod the snapshot captured ("Unknown" when unrecorded). */
  sourcePod: string;
  status: "Ready" | "NotReady";
  createdAt: Date;
  /** Kubernetes object UID, used as a delete precondition when present. */
  kubernetesUID?: string;
}

/** Narrows list(); the default lists Ready snapshots only. */
export interface SnapshotFilter {
  /**
   * Applies to list() only. deleteAll() always covers NotReady snapshots so
   * unfinished ones are not leaked; only the date bounds apply there.
   */
  includeNotReady?: boolean;
  createdAfter?: Date;
  createdBefore?: Date;
}

/** Reports what resume() or restore() restored from. */
export interface RestoreResult {
  restoredFromSnapshot: boolean;
  /** Empty when no snapshot was involved or resume() pinned no target. */
  snapshotUID: string;
}

/** Per-call timeout and cancellation for snapshot operations. */
export interface SnapshotCallOptions {
  /** Wait budget in milliseconds (default 180000). */
  timeoutMs?: number;
  signal?: AbortSignal;
}

/** Suspend options. snapshotBeforeSuspend defaults to true. */
export interface SnapshotSuspendOptions extends SuspendResumeOptions {
  snapshotBeforeSuspend?: boolean;
}
