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
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-logr/logr"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"
	fakeagents "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned/fake"
)

func engineK8s(agents *fakeagents.Clientset, dyn *dynamicfake.FakeDynamicClient) *sandbox.K8sHelper {
	return &sandbox.K8sHelper{
		AgentsClient: agents.AgentsV1beta1(), DynamicClient: dyn, Log: logr.Discard(),
	}
}

func seedEngineSandbox(t *testing.T) *fakeagents.Clientset {
	t.Helper()
	cs := fakeagents.NewSimpleClientset()
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning)
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	seedSandbox(t, cs, cr)
	return cs
}

func TestSanitizeTriggerName(t *testing.T) {
	now := time.Date(2026, 12, 8, 1, 2, 3, 0, time.UTC)
	tests := []struct {
		in   string
		want string // prefix before "-20261208-010203-"
	}{
		{"My_Snapshot", "my-snapshot"},
		{"", "snap"},
		{"---", "snap"},
		{".-.-.", "snap"},
		{".leading", "leading"},
		{"/snap/", "snap"},
		{"step 1: save/checkpoint", "step-1-save-checkpoint"},
		{"  before@eval+v1  ", "before-eval-v1"},
		{"a\x00b", "a-b"},
		{"a\nb", "a-b"},
		{"my_.v1", "my.v1"},
		{"my._v1", "my.v1"},
		{"v1..2", "v1.2"},
		{"a - . - b", "a.b"},
		{"a. .b", "a.b"},
		{"foo-.bar.-baz", "foo.bar.baz"},
		{"快照", "snap"},
		{"checkpoint-中文", "checkpoint"},
		{"café", "caf"},
		{strings.Repeat("a", 37) + "中", strings.Repeat("a", 37)},
		{strings.Repeat("a", 37) + "é", strings.Repeat("a", 37)},
		{"\u0130test", "test"},
		{strings.Repeat("-", 40) + "real", "real"},
		{"   ...   real", "real"},
		{strings.Repeat("a", 10) + "\xff\xfeend", strings.Repeat("a", 10) + "-end"},
		{strings.Repeat(" ", 100) + "a" + strings.Repeat("!", 100) + "b", "a-b"},
		{strings.Repeat("a", 36) + ".b", strings.Repeat("a", 36) + ".b"},
		{strings.Repeat("a", 36) + "-b", strings.Repeat("a", 36) + "-b"},
		{strings.Repeat("a", 36) + strings.Repeat("!", 100) + "b", strings.Repeat("a", 36) + "-b"},
		{strings.Repeat("a", 37) + "-b", strings.Repeat("a", 37)},
		{strings.Repeat("a", 37) + "中b", strings.Repeat("a", 37)},
		{strings.Repeat("a", 37) + ".b", strings.Repeat("a", 37)}, // truncation leaves a trailing dot
		{strings.Repeat("a", 80), strings.Repeat("a", 38)},
		{"example.com." + strings.Repeat("a", 40), "example.com." + strings.Repeat("a", 26)},
	}
	for _, tt := range tests {
		got := sanitizeTriggerName(tt.in, now)
		assertTriggerName(t, tt.in, got, now, tt.want)
	}
}

func assertTriggerName(t *testing.T, input, got string, now time.Time, wantPrefix string) {
	t.Helper()
	assertValidTriggerName(t, input, got)

	suffixStart := "-" + now.UTC().Format("20060102-150405") + "-"
	at := strings.LastIndex(got, suffixStart)
	if at < 0 {
		t.Fatalf("sanitizeTriggerName(%q) = %q lacks timestamp suffix %q", input, got, suffixStart)
	}
	prefix, randomSuffix := got[:at], got[at+len(suffixStart):]
	if prefix != wantPrefix {
		t.Fatalf("sanitizeTriggerName(%q) = %q, want prefix %q", input, got, wantPrefix)
	}
	decoded, err := hex.DecodeString(randomSuffix)
	if err != nil || len(decoded) != 4 || randomSuffix != strings.ToLower(randomSuffix) {
		t.Fatalf("sanitizeTriggerName(%q) = %q has invalid random suffix %q", input, got, randomSuffix)
	}
}

func assertValidTriggerName(t *testing.T, input, got string) {
	t.Helper()
	if !utf8.ValidString(got) {
		t.Fatalf("sanitizeTriggerName(%q) produced invalid UTF-8: %q", input, got)
	}
	if len(got) > 63 {
		t.Fatalf("sanitizeTriggerName(%q) = %q exceeds 63 bytes (%d)", input, got, len(got))
	}
	if errs := validation.IsDNS1123Subdomain(got); len(errs) > 0 {
		t.Fatalf("sanitizeTriggerName(%q) = %q is not a valid DNS-1123 subdomain: %v", input, got, errs)
	}
}

func FuzzSanitizeTriggerName(f *testing.F) {
	now := time.Date(2026, 12, 8, 1, 2, 3, 0, time.UTC)
	for _, seed := range []string{
		"",
		"My_Snapshot",
		"step 1: save/checkpoint",
		"my_.v1",
		"v1..2",
		"foo-.bar.-baz",
		"快照",
		strings.Repeat("a", 37) + "中",
		"\u0130test",
		strings.Repeat("-", 40) + "real",
		strings.Repeat("a", 10) + "\xff\xfeend",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, name string) {
		got := sanitizeTriggerName(name, now)
		assertValidTriggerName(t, name, got)
	})
}

func TestCreate_Completes(t *testing.T) {
	agents := seedEngineSandbox(t)
	dyn := newFakeDynamic()
	completeTriggerOnCreate(dyn, "snap-uid-1")
	e := newTestEngine(engineK8s(agents, dyn))

	snap, err := e.Create(context.Background(), "my_snapshot", WithTimeout(5*time.Second))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if snap.UID != "snap-uid-1" {
		t.Fatalf("UID = %q, want snap-uid-1", snap.UID)
	}
	if len(e.triggers) != 1 {
		t.Fatalf("trigger not recorded for cleanup: %v", e.triggers)
	}
}

func TestCreate_SanitizesTriggerName(t *testing.T) {
	agents := seedEngineSandbox(t)
	dyn := newFakeDynamic()
	completeTriggerOnCreate(dyn, "snap-uid-1")
	e := newTestEngine(engineK8s(agents, dyn))

	input := "step 1: save/checkpoint"
	if _, err := e.Create(context.Background(), input, WithTimeout(5*time.Second)); err != nil {
		t.Fatalf("Create: %v", err)
	}

	var triggerName string
	for _, action := range dyn.Actions() {
		if action.GetVerb() == "create" && action.GetResource().Resource == manualTriggerGVR.Resource {
			triggerName = action.(ktesting.CreateAction).GetObject().(*unstructured.Unstructured).GetName()
			break
		}
	}
	if triggerName == "" {
		t.Fatal("Create issued no PodSnapshotManualTrigger")
	}
	assertValidTriggerName(t, input, triggerName)
	if !strings.HasPrefix(triggerName, "step-1-save-checkpoint-") {
		t.Fatalf("trigger name %q does not preserve the sanitized input", triggerName)
	}
	if len(e.triggers) != 1 || e.triggers[0] != triggerName {
		t.Fatalf("recorded triggers = %v, want [%s]", e.triggers, triggerName)
	}
}

func TestCreate_TriggerFailed(t *testing.T) {
	agents := seedEngineSandbox(t)
	dyn := newFakeDynamic()
	failTriggerOnCreate(dyn, "disk full")
	e := newTestEngine(engineK8s(agents, dyn))

	_, err := e.Create(context.Background(), "x", WithTimeout(5*time.Second))
	if !errors.Is(err, ErrSnapshotFailed) {
		t.Fatalf("err = %v, want ErrSnapshotFailed", err)
	}
	if !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("error lacks condition message: %v", err)
	}
}

func TestCreate_TimesOut(t *testing.T) {
	agents := seedEngineSandbox(t)
	dyn := newFakeDynamic() // created trigger never gets a status
	e := newTestEngine(engineK8s(agents, dyn))

	_, err := e.Create(context.Background(), "x", WithTimeout(200*time.Millisecond))
	if !errors.Is(err, sandbox.ErrTimeout) {
		t.Fatalf("err = %v, want sandbox.ErrTimeout", err)
	}
}

func TestCreate_TriggerDeletedBeforeCompletion(t *testing.T) {
	agents := seedEngineSandbox(t)
	dyn := newFakeDynamic()
	fakeWatch := watch.NewRaceFreeFake()
	dyn.PrependWatchReactor("podsnapshotmanualtriggers", func(ktesting.Action) (bool, watch.Interface, error) {
		return true, fakeWatch, nil
	})
	e := newTestEngine(engineK8s(agents, dyn))

	errCh := make(chan error, 1)
	go func() {
		_, err := e.Create(context.Background(), "x", WithTimeout(5*time.Second))
		errCh <- err
	}()
	// Wait for the create, then delete the trigger through the watch.
	deadline := time.Now().Add(5 * time.Second)
	for {
		created := false
		for _, a := range dyn.Actions() {
			if a.GetVerb() == "create" {
				created = true
			}
		}
		if created {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("create never issued")
		}
		time.Sleep(5 * time.Millisecond)
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "podsnapshot.gke.io/v1", "kind": "PodSnapshotManualTrigger",
		"metadata": map[string]any{"name": "x", "namespace": "default"},
	}}
	fakeWatch.Delete(obj)
	if err := <-errCh; err == nil || !strings.Contains(err.Error(), "deleted") {
		t.Fatalf("err = %v, want deleted-before-completion error", err)
	}
}

func TestList_FiltersAndSorts(t *testing.T) {
	agents := seedEngineSandbox(t)
	base := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	dyn := newFakeDynamic(
		newPodSnapshot("old", "hash-1", true, base.Add(-2*time.Hour)),
		newPodSnapshot("new", "hash-1", true, base),
		newPodSnapshot("notready", "hash-1", false, base.Add(-time.Hour)),
		newPodSnapshot("other-sandbox", "hash-2", true, base),
	)
	e := newTestEngine(engineK8s(agents, dyn))

	got, err := e.List(context.Background(), nil)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 2 || got[0].UID != "new" || got[1].UID != "old" {
		t.Fatalf("want [new old] newest-first Ready only, got %+v", got)
	}
	if got[0].SourcePod != "pod-new" || got[0].Status != "Ready" {
		t.Fatalf("bad detail: %+v", got[0])
	}

	all, err := e.List(context.Background(), &Filter{IncludeNotReady: true})
	if err != nil || len(all) != 3 {
		t.Fatalf("IncludeNotReady: got %d items err=%v, want 3", len(all), err)
	}

	window, err := e.List(context.Background(), &Filter{CreatedAfter: base.Add(-90 * time.Minute)})
	if err != nil || len(window) != 1 || window[0].UID != "new" {
		t.Fatalf("CreatedAfter: got %+v err=%v, want [new]", window, err)
	}
	before, err := e.List(context.Background(), &Filter{CreatedBefore: base.Add(-90 * time.Minute)})
	if err != nil || len(before) != 1 || before[0].UID != "old" {
		t.Fatalf("CreatedBefore: got %+v err=%v, want [old]", before, err)
	}
}

func TestList_MissingNameHash(t *testing.T) {
	cs := fakeagents.NewSimpleClientset()
	seedSandbox(t, cs, newCR(sandboxv1beta1.SandboxOperatingModeRunning)) // no selector
	e := newTestEngine(engineK8s(cs, newFakeDynamic()))
	if _, err := e.List(context.Background(), nil); err == nil {
		t.Fatal("expected error when status.selector lacks the name hash")
	}
}

func TestDelete_ConfirmsGone(t *testing.T) {
	agents := seedEngineSandbox(t)
	dyn := newFakeDynamic(newPodSnapshot("snap-a", "hash-1", true, time.Now()))
	e := newTestEngine(engineK8s(agents, dyn))

	if err := e.Delete(context.Background(), "snap-a", WithTimeout(5*time.Second)); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	_, err := dyn.Resource(podSnapshotGVR).Namespace("default").Get(context.Background(), "snap-a", metav1.GetOptions{})
	if !k8serrors.IsNotFound(err) {
		t.Fatalf("snapshot still present: %v", err)
	}
}

func TestDelete_AlreadyGone(t *testing.T) {
	e := newTestEngine(engineK8s(seedEngineSandbox(t), newFakeDynamic()))
	if err := e.Delete(context.Background(), "missing", WithTimeout(5*time.Second)); err != nil {
		t.Fatalf("Delete of absent snapshot should succeed: %v", err)
	}
}

func TestDelete_DeletionBetweenGetAndWatch(t *testing.T) {
	agents := seedEngineSandbox(t)
	snap := newPodSnapshot("snap-a", "hash-1", true, time.Now())
	snap.SetResourceVersion("42")
	dyn := newFakeDynamic(snap)
	// Swallow the API delete; the object disappears only when the watch
	// starts, simulating a deletion racing between Get and Watch.
	dyn.PrependReactor("delete", "podsnapshots", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, nil
	})
	dyn.PrependWatchReactor("podsnapshots", func(action ktesting.Action) (bool, watch.Interface, error) {
		fakeWatch := watch.NewRaceFreeFake()
		rv := action.(ktesting.WatchAction).GetWatchRestrictions().ResourceVersion
		if err := dyn.Tracker().Delete(podSnapshotGVR, "default", "snap-a"); err != nil {
			return true, nil, err
		}
		// A real watch anchored at the Get's resourceVersion replays the
		// deletion; an unanchored watch starting from "now" misses it.
		if rv != "" {
			fakeWatch.Delete(snap)
		}
		return true, fakeWatch, nil
	})
	e := newTestEngine(engineK8s(agents, dyn))
	if err := e.Delete(context.Background(), "snap-a", WithTimeout(500*time.Millisecond)); err != nil {
		t.Fatalf("Delete: %v", err)
	}
}

func TestDelete_TimesOutWhenObjectStays(t *testing.T) {
	agents := seedEngineSandbox(t)
	dyn := newFakeDynamic(newPodSnapshot("snap-a", "hash-1", true, time.Now()))
	// Swallow the delete so the object never goes away.
	dyn.PrependReactor("delete", "podsnapshots", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, nil
	})
	e := newTestEngine(engineK8s(agents, dyn))
	err := e.Delete(context.Background(), "snap-a", WithTimeout(300*time.Millisecond))
	if !errors.Is(err, sandbox.ErrTimeout) {
		t.Fatalf("err = %v, want sandbox.ErrTimeout", err)
	}
}

func TestDeleteAll_DeletesMatchingIncludingNotReady(t *testing.T) {
	agents := seedEngineSandbox(t)
	base := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	dyn := newFakeDynamic(
		newPodSnapshot("a", "hash-1", true, base.Add(-2*time.Hour)),
		newPodSnapshot("b", "hash-1", false, base),
		newPodSnapshot("other", "hash-2", true, base),
	)
	e := newTestEngine(engineK8s(agents, dyn))

	deleted, err := e.DeleteAll(context.Background(), nil, WithTimeout(5*time.Second))
	if err != nil {
		t.Fatalf("DeleteAll: %v", err)
	}
	if len(deleted) != 2 {
		t.Fatalf("deleted = %v, want a and b (not other)", deleted)
	}
}

func TestDeleteAll_PartialFailure(t *testing.T) {
	agents := seedEngineSandbox(t)
	dyn := newFakeDynamic(
		newPodSnapshot("a", "hash-1", true, time.Now()),
		newPodSnapshot("b", "hash-1", true, time.Now()),
	)
	dyn.PrependReactor("delete", "podsnapshots", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.(ktesting.DeleteAction).GetName() == "b" {
			return true, nil, k8serrors.NewForbidden(schema.GroupResource{Resource: "podsnapshots"}, "b", errors.New("denied"))
		}
		return false, nil, nil // default reactor handles "a"
	})
	e := newTestEngine(engineK8s(agents, dyn))

	deleted, err := e.DeleteAll(context.Background(), nil, WithTimeout(5*time.Second))
	if err == nil {
		t.Fatal("expected partial-failure error")
	}
	if len(deleted) != 1 || deleted[0] != "a" {
		t.Fatalf("deleted = %v, want [a]", deleted)
	}
}

func TestDeleteAll_TimeFilter(t *testing.T) {
	agents := seedEngineSandbox(t)
	base := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	dyn := newFakeDynamic(
		newPodSnapshot("old", "hash-1", true, base.Add(-2*time.Hour)),
		newPodSnapshot("new", "hash-1", true, base),
	)
	e := newTestEngine(engineK8s(agents, dyn))
	deleted, err := e.DeleteAll(context.Background(), &Filter{CreatedBefore: base.Add(-time.Hour)}, WithTimeout(5*time.Second))
	if err != nil || len(deleted) != 1 || deleted[0] != "old" {
		t.Fatalf("deleted = %v err=%v, want [old]", deleted, err)
	}
}

func TestCleanupTriggers_DeletesRecorded(t *testing.T) {
	dyn := newFakeDynamic()
	e := newTestEngine(engineK8s(seedEngineSandbox(t), dyn))
	completeTriggerOnCreate(dyn, "uid-1")
	if _, err := e.Create(context.Background(), "t1", WithTimeout(5*time.Second)); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := e.CleanupTriggers(context.Background()); err != nil {
		t.Fatalf("CleanupTriggers: %v", err)
	}
	if len(e.triggers) != 0 {
		t.Fatalf("triggers not cleared: %v", e.triggers)
	}
	for _, a := range dyn.Actions() {
		if a.GetVerb() == "delete" && a.GetResource().Resource == "podsnapshotmanualtriggers" {
			return
		}
	}
	t.Fatal("no trigger delete issued")
}

func TestCleanupTriggers_ToleratesNotFound(t *testing.T) {
	e := newTestEngine(engineK8s(seedEngineSandbox(t), newFakeDynamic()))
	e.recordTrigger("already-gone")
	if err := e.CleanupTriggers(context.Background()); err != nil {
		t.Fatalf("404 must be tolerated: %v", err)
	}
}

func TestCleanupTriggers_ReportsLeak(t *testing.T) {
	old := cleanupRetryPause
	cleanupRetryPause = time.Millisecond
	t.Cleanup(func() { cleanupRetryPause = old })

	dyn := newFakeDynamic()
	dyn.PrependReactor("delete", "podsnapshotmanualtriggers", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, k8serrors.NewInternalError(errors.New("boom"))
	})
	e := newTestEngine(engineK8s(seedEngineSandbox(t), dyn))
	e.recordTrigger("stuck")
	err := e.CleanupTriggers(context.Background())
	if err == nil || !strings.Contains(err.Error(), "stuck") {
		t.Fatalf("err = %v, want leak naming stuck", err)
	}
}

func TestCleanupTriggers_ConcurrentCreateSurvives(t *testing.T) {
	dyn := newFakeDynamic()
	e := newTestEngine(engineK8s(seedEngineSandbox(t), dyn))
	e.recordTrigger("first")
	dyn.PrependReactor("delete", "podsnapshotmanualtriggers", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.(ktesting.DeleteAction).GetName() == "first" {
			e.recordTrigger("late-trigger") // simulate a concurrent Create
		}
		return false, nil, nil // default reactor performs the delete
	})
	if err := e.CleanupTriggers(context.Background()); err != nil {
		t.Fatalf("CleanupTriggers: %v", err)
	}
	if len(e.triggers) != 1 || e.triggers[0] != "late-trigger" {
		t.Fatalf("triggers = %v, want [late-trigger]", e.triggers)
	}
}

func TestCreate_WaitsForSnapshotReady(t *testing.T) {
	agents := seedEngineSandbox(t)
	dyn := newFakeDynamic()
	// The trigger completes, but the PodSnapshot never turns Ready: Create
	// must not report success on an unfinished snapshot.
	dyn.PrependReactor("create", "podsnapshotmanualtriggers", func(action ktesting.Action) (bool, runtime.Object, error) {
		obj := action.(ktesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
		_ = unstructured.SetNestedSlice(obj.Object, []any{map[string]any{
			"type": "Triggered", "status": "True", "reason": "Complete",
			"lastTransitionTime": "2026-12-08T00:00:00Z",
		}}, "status", "conditions")
		_ = unstructured.SetNestedField(obj.Object, "snap-uid-1", "status", "snapshotCreated", "name")
		if err := dyn.Tracker().Add(obj); err != nil {
			return true, nil, err
		}
		if err := dyn.Tracker().Add(newPodSnapshot("snap-uid-1", "hash-1", false, time.Now())); err != nil {
			return true, nil, err
		}
		return true, obj, nil
	})
	e := newTestEngine(engineK8s(agents, dyn))

	_, err := e.Create(context.Background(), "x", WithTimeout(300*time.Millisecond))
	if !errors.Is(err, sandbox.ErrTimeout) {
		t.Fatalf("err = %v, want sandbox.ErrTimeout while snapshot is NotReady", err)
	}
}

func TestCreate_ReadyPollSurfacesForbidden(t *testing.T) {
	agents := seedEngineSandbox(t)
	dyn := newFakeDynamic()
	// Trigger completes but no PodSnapshot is seeded; reading it is forbidden.
	dyn.PrependReactor("create", "podsnapshotmanualtriggers", func(action ktesting.Action) (bool, runtime.Object, error) {
		obj := action.(ktesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
		_ = unstructured.SetNestedSlice(obj.Object, []any{map[string]any{
			"type": "Triggered", "status": "True", "reason": "Complete",
			"lastTransitionTime": "2026-12-08T00:00:00Z",
		}}, "status", "conditions")
		_ = unstructured.SetNestedField(obj.Object, "snap-uid-1", "status", "snapshotCreated", "name")
		if err := dyn.Tracker().Add(obj); err != nil {
			return true, nil, err
		}
		return true, obj, nil
	})
	dyn.PrependReactor("get", "podsnapshots", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, k8serrors.NewForbidden(schema.GroupResource{Resource: "podsnapshots"}, "snap-uid-1", errors.New("denied"))
	})
	e := newTestEngine(engineK8s(agents, dyn))

	start := time.Now()
	_, err := e.Create(context.Background(), "x", WithTimeout(10*time.Second))
	if !k8serrors.IsForbidden(err) {
		t.Fatalf("err = %v, want Forbidden surfaced immediately", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("Forbidden must not burn the timeout budget")
	}
}

func TestDelete_RejectsForeignSnapshot(t *testing.T) {
	agents := seedEngineSandbox(t)
	dyn := newFakeDynamic(newPodSnapshot("other", "hash-2", true, time.Now()))
	e := newTestEngine(engineK8s(agents, dyn))

	err := e.Delete(context.Background(), "other", WithTimeout(5*time.Second))
	if !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("err = %v, want ErrSnapshotNotFound for another sandbox's snapshot", err)
	}
	if _, err := dyn.Resource(podSnapshotGVR).Namespace("default").Get(context.Background(), "other", metav1.GetOptions{}); err != nil {
		t.Fatalf("foreign snapshot must survive Delete: %v", err)
	}
}

func TestCreate_TriggerListSurfacesForbidden(t *testing.T) {
	agents := seedEngineSandbox(t)
	dyn := newFakeDynamic()
	dyn.PrependReactor("list", "podsnapshotmanualtriggers", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, k8serrors.NewForbidden(schema.GroupResource{Resource: "podsnapshotmanualtriggers"}, "", errors.New("denied"))
	})
	e := newTestEngine(engineK8s(agents, dyn))

	start := time.Now()
	_, err := e.Create(context.Background(), "x", WithTimeout(10*time.Second))
	if !k8serrors.IsForbidden(err) {
		t.Fatalf("err = %v, want Forbidden surfaced immediately", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("Forbidden must not burn the timeout budget")
	}
}

func TestCreate_TriggerWatchSurfacesForbidden(t *testing.T) {
	agents := seedEngineSandbox(t)
	dyn := newFakeDynamic()
	dyn.PrependWatchReactor("podsnapshotmanualtriggers", func(ktesting.Action) (bool, watch.Interface, error) {
		return true, nil, k8serrors.NewForbidden(schema.GroupResource{Resource: "podsnapshotmanualtriggers"}, "", errors.New("denied"))
	})
	e := newTestEngine(engineK8s(agents, dyn))

	start := time.Now()
	_, err := e.Create(context.Background(), "x", WithTimeout(10*time.Second))
	if !k8serrors.IsForbidden(err) {
		t.Fatalf("err = %v, want Forbidden surfaced immediately", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("Forbidden must not burn the timeout budget")
	}
}
