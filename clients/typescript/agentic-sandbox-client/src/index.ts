// Copyright 2025 The Kubernetes Authors.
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

export { ProcessHandle, SandboxCommands } from "./commands.js";
export {
  LifecycleBusyError,
  RestoreVerificationError,
  SandboxClaimFailedError,
  SandboxClosedError,
  SandboxConnectionError,
  type SandboxConnectionErrorKind,
  type SandboxdApiCode,
  SandboxdApiError,
  SandboxdRpcError,
  SandboxError,
  SandboxMetadataError,
  SandboxNoServiceError,
  SandboxNotFoundError,
  SandboxTemplateNotFoundError,
  SandboxTimeoutError,
  SandboxWarmPoolNotFoundError,
  SnapshotCRDNotInstalledError,
  SnapshotFailedError,
  SnapshotNotFoundError,
  SnapshotNotSuspendedError,
  SnapshotPartialFailureError,
} from "./exceptions.js";
export { SandboxFiles } from "./files.js";
export {
  PodSnapshotSandboxClient,
  type RestoreResult,
  SandboxWithSnapshotSupport,
  type Snapshot,
  type SnapshotCallOptions,
  SnapshotEngine,
  type SnapshotFilter,
  type SnapshotSuspendOptions,
} from "./gke-extensions/snapshots/index.js";
export { Sandbox } from "./sandbox.js";
export { SandboxClient } from "./sandbox-client.js";
export type {
  CreateSandboxOptions,
  DeleteOptions,
  DirectoryListing,
  ExecutionResult,
  ExpandVolumeOptions,
  FileCallOptions,
  FileEntry,
  FileEvent,
  FileEventType,
  GetSandboxByNameOptions,
  GetSandboxOptions,
  ListOptions,
  Logger,
  MkdirOptions,
  MoveCopyOptions,
  PodMetadata,
  ProcessCallOptions,
  ProcessEvent,
  ProcessOptions,
  ProcessSignal,
  PtySize,
  RunOptions,
  RuntimeCallOptions,
  SandboxClientOptions,
  SandboxdConnectivity,
  SandboxdOptions,
  SandboxHealth,
  SandboxMetadata,
  SandboxStatus,
  ShutdownPolicy,
  StartOptions,
  SuspendResumeOptions,
  VolumeClaimTemplate,
  VolumeExpansionResult,
  WatchOptions,
  WriteOptions,
} from "./types.js";
export { SandboxWatcher } from "./watcher.js";
