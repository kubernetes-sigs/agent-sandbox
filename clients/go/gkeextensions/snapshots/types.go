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

// Package snapshots adds GKE Pod Snapshot support to the agent-sandbox Go
// SDK: it creates snapshots of a running sandbox, suspends with a snapshot,
// resumes from the latest snapshot, and restores from a specific snapshot.
// It requires the GKE Pod Snapshot Controller (podsnapshot.gke.io/v1).
package snapshots

import (
	"errors"
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	podSnapshotGroup   = "podsnapshot.gke.io"
	podSnapshotVersion = "v1"

	// restoreAnnotation on the claim's additional pod metadata tells the
	// GKE controller which snapshot to restore the next pod from.
	restoreAnnotation = "podsnapshot.gke.io/ps-name"
	// originPodAnnotation on a PodSnapshot records the pod it captured.
	originPodAnnotation = "podsnapshot.gke.io/origin-pod"
)

var (
	podSnapshotGVR = schema.GroupVersionResource{
		Group: podSnapshotGroup, Version: podSnapshotVersion, Resource: "podsnapshots",
	}
	manualTriggerGVR = schema.GroupVersionResource{
		Group: podSnapshotGroup, Version: podSnapshotVersion, Resource: "podsnapshotmanualtriggers",
	}
)

var (
	// ErrCRDNotInstalled means the cluster lacks the PodSnapshot CRD.
	ErrCRDNotInstalled = errors.New("snapshots: PodSnapshot CRD is not installed")
	// ErrSnapshotNotFound means the requested snapshot does not exist for this sandbox.
	ErrSnapshotNotFound = errors.New("snapshots: snapshot not found")
	// ErrSnapshotFailed means the snapshot trigger reported Failed or Error.
	ErrSnapshotFailed = errors.New("snapshots: snapshot trigger failed")
	// ErrNotSuspended means Restore was called on a running sandbox.
	ErrNotSuspended = errors.New("snapshots: sandbox is not suspended")
	// ErrRestoreVerification means the pod came up but not from the expected snapshot.
	ErrRestoreVerification = errors.New("snapshots: pod was not restored from the expected snapshot")
	// ErrLifecycleBusy means another Suspend/Resume/Restore holds the lifecycle lock; retry after it completes.
	ErrLifecycleBusy = errors.New("snapshots: another suspend, resume, or restore is in progress")
)

// Snapshot describes one PodSnapshot belonging to the sandbox.
type Snapshot struct {
	UID       string // PodSnapshot object name
	SourcePod string // pod the snapshot captured ("Unknown" when unrecorded)
	Status    string // "Ready" or "NotReady"
	CreatedAt time.Time
}

// Filter narrows List and DeleteAll. The zero value lists Ready snapshots
// only, matching the Python SDK default.
type Filter struct {
	IncludeNotReady bool
	CreatedAfter    time.Time // zero = unbounded
	CreatedBefore   time.Time
}

// RestoreResult reports what a Resume or Restore restored from.
type RestoreResult struct {
	RestoredFromSnapshot bool
	SnapshotUID          string // empty when no snapshot was involved
}

// CallOption configures a single extension call. The core SDK's option
// struct is unexported, so the extension defines its own timeout option and
// converts it when calling base methods.
type CallOption func(*callOptions)

type callOptions struct {
	timeout time.Duration
}

// WithTimeout overrides the wait budget for one operation (default 180s).
func WithTimeout(d time.Duration) CallOption {
	return func(o *callOptions) {
		if d > 0 {
			o.timeout = d
		}
	}
}

func timeoutOr(opts []CallOption, def time.Duration) time.Duration {
	var o callOptions
	for _, opt := range opts {
		opt(&o)
	}
	if o.timeout > 0 {
		return o.timeout
	}
	return def
}
