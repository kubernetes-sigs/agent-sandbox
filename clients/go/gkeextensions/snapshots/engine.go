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

package snapshots

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"
)

const defaultSnapshotTimeout = 180 * time.Second

// triggerPrefixLimit leaves 25 bytes for the "-<timestamp>-<8 hex>" suffix.
const triggerPrefixLimit = 38

// Engine manages PodSnapshots for one sandbox. The Sandbox wrapper owns an
// Engine; callers reach it through Snapshots().
type Engine struct {
	k8s         *sandbox.K8sHelper
	namespace   string
	sandboxName string
	log         logr.Logger

	mu       sync.Mutex
	triggers []string // manual triggers this engine created, for cleanup
	closed   bool     // set by beginClose; rejects new Creates
	inflight sync.WaitGroup

	closeCtx    context.Context // canceled by beginClose to abort in-flight Creates
	closeCancel context.CancelFunc
}

func newEngine(k8s *sandbox.K8sHelper, namespace, sandboxName string, log logr.Logger) *Engine {
	closeCtx, closeCancel := context.WithCancel(context.Background())
	return &Engine{
		k8s: k8s, namespace: namespace, sandboxName: sandboxName, log: log,
		closeCtx: closeCtx, closeCancel: closeCancel,
	}
}

// beginClose rejects new Creates and cancels in-flight ones so Close can
// drain them before cleaning up triggers.
func (e *Engine) beginClose() {
	e.mu.Lock()
	e.closed = true
	e.mu.Unlock()
	e.closeCancel()
}

func (e *Engine) podName(ctx context.Context) (string, error) {
	return resolvePodName(ctx, e.k8s.AgentsClient, e.namespace, e.sandboxName)
}

func (e *Engine) nameHash(ctx context.Context) (string, error) {
	return resolveNameHash(ctx, e.k8s.AgentsClient, e.namespace, e.sandboxName)
}

func (e *Engine) recordTrigger(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.triggers = append(e.triggers, name)
}

// sanitizeTriggerName keeps the trigger within the 63-character Kubernetes
// name limit: the "-<timestamp>-<8 hex>" suffix takes 25 characters.
func sanitizeTriggerName(name string, now time.Time) string {
	safe := sanitizeTriggerPrefix(name)
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%s-%s", safe, now.UTC().Format("20060102-150405"), hex.EncodeToString(b[:]))
}

// sanitizeTriggerPrefix normalizes arbitrary input to a DNS-1123 subdomain
// prefix. The fixed buffer bounds memory independently of the input size.
func sanitizeTriggerPrefix(name string) string {
	var prefix [triggerPrefixLimit]byte
	length := 0
	var separator byte

	for i := range len(name) {
		c := name[i]
		var normalized byte
		switch {
		case c >= 'A' && c <= 'Z':
			normalized = c - 'A' + 'a'
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			normalized = c
		default:
			if length == 0 {
				continue
			}
			// A dot wins over every other separator so valid labels survive
			// inputs such as "my_.v1" and "foo-.bar".
			if c == '.' {
				separator = '.'
			} else if separator == 0 {
				separator = '-'
			}
			continue
		}

		needed := 1
		if separator != 0 {
			needed++
		}
		if length+needed > len(prefix) {
			break
		}
		if separator != 0 {
			prefix[length] = separator
			length++
			separator = 0
		}
		prefix[length] = normalized
		length++
		if length == len(prefix) {
			break
		}
	}

	if length == 0 {
		return "snap"
	}
	return string(prefix[:length])
}

// Create triggers a snapshot of the sandbox's current pod and waits for the
// GKE controller to complete it. The returned Snapshot.UID names the
// PodSnapshot object.
func (e *Engine) Create(ctx context.Context, name string, opts ...CallOption) (*Snapshot, error) {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil, fmt.Errorf("snapshots: sandbox handle is closed")
	}
	e.inflight.Add(1)
	e.mu.Unlock()
	defer e.inflight.Done()

	ctx, cancel := context.WithTimeout(ctx, timeoutOr(opts, defaultSnapshotTimeout))
	defer cancel()
	stop := context.AfterFunc(e.closeCtx, cancel)
	defer stop()

	podName, err := e.podName(ctx)
	if err != nil {
		return nil, err
	}
	triggerName := sanitizeTriggerName(name, time.Now())
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": podSnapshotGroup + "/" + podSnapshotVersion,
		"kind":       "PodSnapshotManualTrigger",
		"metadata":   map[string]any{"name": triggerName, "namespace": e.namespace},
		"spec":       map[string]any{"targetPod": podName},
	}}
	created, err := e.k8s.DynamicClient.Resource(manualTriggerGVR).Namespace(e.namespace).Create(ctx, obj, metav1.CreateOptions{})
	if err != nil {
		if k8serrors.IsForbidden(err) {
			return nil, fmt.Errorf("snapshots: create trigger %s (check RBAC for podsnapshotmanualtriggers): %w", triggerName, err)
		}
		return nil, fmt.Errorf("snapshots: create trigger %s: %w", triggerName, err)
	}
	e.recordTrigger(triggerName)
	e.log.Info("snapshot trigger created", "trigger", triggerName, "pod", podName)
	snap, err := e.waitForTrigger(ctx, triggerName, created.GetResourceVersion())
	if err != nil {
		return nil, err
	}
	// Triggered=Complete only names the PodSnapshot; wait for its Ready
	// condition so Create never reports a snapshot the controller has not
	// finished storing (Suspend terminates the pod right after).
	if err := e.waitForSnapshotReady(ctx, snap.UID); err != nil {
		return nil, err
	}
	return snap, nil
}

// Delete removes one of the sandbox's PodSnapshots and waits until the API
// server confirms it is gone. An already-absent snapshot counts as deleted;
// another sandbox's snapshot is rejected with ErrSnapshotNotFound.
func (e *Engine) Delete(ctx context.Context, uid string, opts ...CallOption) error {
	ctx, cancel := context.WithTimeout(ctx, timeoutOr(opts, defaultSnapshotTimeout))
	defer cancel()

	obj, err := e.k8s.DynamicClient.Resource(podSnapshotGVR).Namespace(e.namespace).Get(ctx, uid, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("snapshots: read snapshot %s: %w", uid, err)
	}
	// Membership check like Restore's List: the grouping label must match
	// the sandbox's name hash.
	hash, err := e.nameHash(ctx)
	if err != nil {
		return err
	}
	if obj.GetLabels()[sandboxv1beta1.SandboxNameHashLabel] != hash {
		return fmt.Errorf("%w: %s does not belong to sandbox %s", ErrSnapshotNotFound, uid, e.sandboxName)
	}
	return e.deleteConfirmed(ctx, uid)
}

// deleteConfirmed deletes a snapshot already known to belong to the sandbox.
func (e *Engine) deleteConfirmed(ctx context.Context, uid string) error {
	err := e.k8s.DynamicClient.Resource(podSnapshotGVR).Namespace(e.namespace).Delete(ctx, uid, metav1.DeleteOptions{})
	if err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("snapshots: delete %s: %w", uid, err)
	}
	return e.waitForSnapshotDeletion(ctx, uid)
}

// DeleteAll deletes the sandbox's snapshots matching f, including NotReady
// ones. It returns the UIDs it deleted; per-snapshot failures are joined so
// one bad object does not hide the rest (Python "Partial failure" parity).
func (e *Engine) DeleteAll(ctx context.Context, f *Filter, opts ...CallOption) ([]string, error) {
	// One budget covers the list and every delete, so WithTimeout bounds the
	// whole bulk operation instead of each individual Delete.
	ctx, cancel := context.WithTimeout(ctx, timeoutOr(opts, defaultSnapshotTimeout))
	defer cancel()
	if f == nil {
		f = &Filter{}
	}
	all := *f
	all.IncludeNotReady = true
	snaps, err := e.List(ctx, &all)
	if err != nil {
		return nil, err
	}
	var deleted []string
	var errs []error
	for _, s := range snaps {
		// List already established membership; skip Delete's re-check.
		if err := e.deleteConfirmed(ctx, s.UID); err != nil {
			errs = append(errs, err)
			continue
		}
		deleted = append(deleted, s.UID)
	}
	return deleted, errors.Join(errs...)
}

// List returns the sandbox's snapshots newest first. A nil filter lists
// Ready snapshots only. Snapshots are grouped by the sandbox name hash, so
// the list survives pod recreations across suspend/resume cycles.
func (e *Engine) List(ctx context.Context, f *Filter) ([]Snapshot, error) {
	if f == nil {
		f = &Filter{}
	}
	hash, err := e.nameHash(ctx)
	if err != nil {
		return nil, err
	}
	list, err := e.k8s.DynamicClient.Resource(podSnapshotGVR).Namespace(e.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: sandboxv1beta1.SandboxNameHashLabel + "=" + hash,
	})
	if err != nil {
		return nil, fmt.Errorf("snapshots: list podsnapshots: %w", err)
	}
	var out []Snapshot
	for i := range list.Items {
		obj := &list.Items[i]
		ready := snapshotReady(obj)
		if !f.IncludeNotReady && !ready {
			continue
		}
		created := obj.GetCreationTimestamp().Time
		if !f.CreatedAfter.IsZero() && created.Before(f.CreatedAfter) {
			continue
		}
		if !f.CreatedBefore.IsZero() && created.After(f.CreatedBefore) {
			continue
		}
		status := "NotReady"
		if ready {
			status = "Ready"
		}
		sourcePod := obj.GetAnnotations()[originPodAnnotation]
		if sourcePod == "" {
			sourcePod = "Unknown"
		}
		out = append(out, Snapshot{UID: obj.GetName(), SourcePod: sourcePod, Status: status, CreatedAt: created})
	}
	// Stable sort keeps API-server order for equal timestamps (Python parity);
	// Resume picks the first element.
	slices.SortStableFunc(out, func(a, b Snapshot) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return out, nil
}

var cleanupRetryPause = time.Second

// CleanupTriggers deletes the manual triggers this engine created, retrying
// transient failures and reporting leftovers. Triggers recorded by a
// concurrent Create survive. The Sandbox wrapper calls it before Close.
func (e *Engine) CleanupTriggers(ctx context.Context) error {
	// Bound the deletes when the caller gave no deadline: a hung API server
	// must not block teardown forever.
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultSnapshotTimeout)
		defer cancel()
	}
	e.mu.Lock()
	remaining := append([]string(nil), e.triggers...)
	e.mu.Unlock()
	snapshot := make(map[string]bool, len(remaining))
	for _, name := range remaining {
		snapshot[name] = true
	}

	for attempt := 0; attempt < 3 && len(remaining) > 0; attempt++ {
		var failed []string
		for _, name := range remaining {
			err := e.k8s.DynamicClient.Resource(manualTriggerGVR).Namespace(e.namespace).Delete(ctx, name, metav1.DeleteOptions{})
			if err != nil && !k8serrors.IsNotFound(err) {
				e.log.Error(err, "trigger cleanup failed", "trigger", name, "attempt", attempt+1)
				failed = append(failed, name)
			}
		}
		remaining = failed
		if len(remaining) > 0 && attempt < 2 {
			sleepWithContext(ctx, cleanupRetryPause)
		}
	}

	// Keep the failed names plus anything a concurrent Create recorded
	// after the snapshot, so cleanup never drops live tracking entries.
	e.mu.Lock()
	kept := append([]string(nil), remaining...)
	for _, name := range e.triggers {
		if !snapshot[name] {
			kept = append(kept, name)
		}
	}
	e.triggers = kept
	e.mu.Unlock()
	if len(remaining) > 0 {
		return fmt.Errorf("snapshots: %d manual triggers leaked, clean up manually: %s", len(remaining), strings.Join(remaining, ", "))
	}
	return nil
}

func snapshotReady(obj *unstructured.Unstructured) bool {
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, c := range conds {
		cond, ok := c.(map[string]any)
		if ok && cond["type"] == "Ready" && cond["status"] == "True" {
			return true
		}
	}
	return false
}
