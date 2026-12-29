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

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel/trace/noop"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	ktesting "k8s.io/client-go/testing"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	fakeagents "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned/fake"
	fakeextensions "sigs.k8s.io/agent-sandbox/clients/k8s/extensions/clientset/versioned/fake"
	extv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
)

func newTestClient(t *testing.T, claims ...runtime.Object) (*Client, *fakeextensions.Clientset) {
	t.Helper()
	agentsCS := fakeagents.NewClientset()
	extensionsCS := fakeextensions.NewClientset(claims...)
	opts := Options{
		WarmPoolName:        "test-warmpool",
		Namespace:           "default",
		APIURL:              "http://localhost:9999",
		SandboxReadyTimeout: 2 * time.Second,
		Quiet:               true,
	}
	opts.setDefaults()
	opts.K8sHelper = &K8sHelper{
		AgentsClient:     agentsCS.AgentsV1beta1(),
		ExtensionsClient: extensionsCS.ExtensionsV1beta1(),
		Log:              logr.Discard(),
	}
	c, err := NewClient(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	return c, extensionsCS
}

func TestClient_Registry(t *testing.T) {
	c, _ := newTestClient(t)

	// Empty registry.
	if got := c.ListActiveSandboxes(); len(got) != 0 {
		t.Errorf("expected empty, got %v", got)
	}

	// Manually inject a handle to test registry operations.
	key := Key{Namespace: "default", ClaimName: "test-claim"}
	sb := &Sandbox{log: logr.Discard()}
	sb.connector = &connector{}
	sb.connector.baseURL = "http://fake" // makes IsReady() true

	c.mu.Lock()
	c.registry[key] = sb
	c.mu.Unlock()

	active := c.ListActiveSandboxes()
	if len(active) != 1 {
		t.Fatalf("expected 1 active, got %d", len(active))
	}
	if active[0].ClaimName != "test-claim" {
		t.Errorf("expected test-claim, got %s", active[0].ClaimName)
	}

	// A handle the caller disconnected is pruned from the registry.
	inactive := &Sandbox{log: logr.Discard(), released: true}
	inactive.connector = &connector{} // baseURL="" -> IsReady() = false
	key = Key{Namespace: "default", ClaimName: "inactive-claim"}
	c.mu.Lock()
	c.registry[key] = inactive
	c.mu.Unlock()

	got := c.ListActiveSandboxes()
	if len(got) != 1 {
		t.Fatalf("expected 1 active after adding inactive, got %d", len(got))
	}
	c.mu.Lock()
	_, stillPresent := c.registry[key]
	c.mu.Unlock()
	if stillPresent {
		t.Error("inactive sandbox should have been pruned from registry")
	}
}

func TestClient_DeleteAll(t *testing.T) {
	names := []string{"claim-a", "claim-b"}
	var claims []runtime.Object
	for _, name := range names {
		claims = append(claims, &extv1beta1.SandboxClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}})
	}
	c, extensionsCS := newTestClient(t, claims...)
	c.opts.WaitForTermination = true
	c.opts.CleanupTimeout = 500 * time.Millisecond

	// Deletes are accepted but never remove the claim, so every wait times out.
	extensionsCS.PrependReactor("delete", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, nil
	})
	deletes := recordClaimDeletes(extensionsCS)

	for _, name := range names {
		sb := &Sandbox{
			k8s:  c.k8s,
			log:  logr.Discard(),
			opts: c.opts,
			connector: &connector{
				strategy:   &DirectStrategy{URL: "http://fake"},
				httpClient: &http.Client{},
			},
			inflightOps:  &sync.WaitGroup{},
			lifecycleSem: make(chan struct{}, 1),
		}
		sb.connector.baseURL = "http://fake"
		sb.mu.Lock()
		sb.claimName = name
		sb.sandboxName = "sb-" + name
		sb.mu.Unlock()

		key := Key{Namespace: "default", ClaimName: name}
		c.mu.Lock()
		c.registry[key] = sb
		c.mu.Unlock()
	}

	start := time.Now()
	c.DeleteAll(context.Background())

	got := deletes()
	if len(got) != len(names) {
		t.Fatalf("expected %d deletes, got %d", len(names), len(got))
	}
	// Closing one handle at a time would send the second delete only
	// after the first wait timed out.
	firstWaitTimesOut := start.Add(c.opts.CleanupTimeout)
	for _, d := range got {
		if !d.at.Before(firstWaitTimesOut) {
			t.Errorf("delete of %s was sent %v after DeleteAll started, after the first wait timed out", d.name, d.at.Sub(start))
		}
	}
}

// trackConnectedHandle registers a connected handle that owns claimName.
func trackConnectedHandle(c *Client, claimName string) *Sandbox {
	sb := &Sandbox{
		k8s:  c.k8s,
		log:  logr.Discard(),
		opts: c.opts,
		connector: &connector{
			strategy:   &DirectStrategy{URL: "http://fake"},
			httpClient: &http.Client{},
		},
		inflightOps:  &sync.WaitGroup{},
		lifecycleSem: make(chan struct{}, 1),
		owner:        c,
	}
	sb.connector.baseURL = "http://fake"
	sb.claimName = claimName
	sb.claimUID = testClaimUID(claimName)
	sb.sandboxName = "sb-" + claimName
	c.mu.Lock()
	c.registry[Key{Namespace: "default", ClaimName: claimName}] = sb
	c.mu.Unlock()
	return sb
}

// stubClaimCreate gives each created claim a UID and a Sandbox of the same
// name. A non-empty name replaces the requested or generated name.
func stubClaimCreate(cs *fakeextensions.Clientset, name string) {
	cs.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		claim := action.(ktesting.CreateAction).GetObject().(*extv1beta1.SandboxClaim)
		if name != "" {
			claim.Name = name
		}
		claim.UID = testClaimUID(claim.Name)
		claim.Status.SandboxStatus.Name = claim.Name
		return false, nil, nil
	})
}

// blockSandboxWatch makes Sandbox watches return w. The returned channel is
// closed once the first watch starts, that is, once Open waits for the
// sandbox to become ready.
func blockSandboxWatch(cs *fakeagents.Clientset, w watch.Interface) <-chan struct{} {
	var once sync.Once
	waiting := make(chan struct{})
	cs.PrependWatchReactor("sandboxes", func(ktesting.Action) (bool, watch.Interface, error) {
		once.Do(func() { close(waiting) })
		return true, w, nil
	})
	return waiting
}

func requireClaimGone(t *testing.T, cs *fakeextensions.Clientset, name string) {
	t.Helper()
	if _, err := cs.Tracker().Get(claimGVR, "default", name); !k8serrors.IsNotFound(err) {
		t.Errorf("claim %s still exists: %v", name, err)
	}
}

func TestClient_DeleteAllAfterPortForwardDied(t *testing.T) {
	// A dead port-forward makes IsReady false while the handle still owns
	// its claim. ListActiveSandboxes must keep tracking that handle so
	// DeleteAll deletes the claim. A handle the caller disconnected is
	// still pruned, and DeleteAll leaves its claim alone.
	c, extensionsCS := newTestClient(t,
		&extv1beta1.SandboxClaim{ObjectMeta: metav1.ObjectMeta{Name: "died-claim", Namespace: "default"}},
		&extv1beta1.SandboxClaim{ObjectMeta: metav1.ObjectMeta{Name: "disconnected-claim", Namespace: "default"}},
	)
	deletes := recordClaimDeletes(extensionsCS)
	died := trackConnectedHandle(c, "died-claim")
	disconnected := trackConnectedHandle(c, "disconnected-claim")

	// The port-forward monitor reports a dead tunnel through SetLastError.
	died.connector.SetLastError(ErrPortForwardDied)
	if err := disconnected.Disconnect(context.Background()); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}

	if got := c.ListActiveSandboxes(); len(got) != 0 {
		t.Errorf("ListActiveSandboxes = %v, want no usable handles", got)
	}
	c.DeleteAll(context.Background())

	var deleted []string
	for _, d := range deletes() {
		deleted = append(deleted, d.name)
	}
	if want := []string{"died-claim"}; !reflect.DeepEqual(deleted, want) {
		t.Fatalf("DeleteAll deleted claims %v, want %v", deleted, want)
	}
}

func TestClient_DisconnectedHandleStaysPrunedAfterLateTunnelDeath(t *testing.T) {
	// The port-forward monitor can report a dead tunnel after the caller's
	// Disconnect has already closed the connector. The late report must not
	// make DeleteAll delete the claim the caller disconnected from.
	c, extensionsCS := newTestClient(t,
		&extv1beta1.SandboxClaim{ObjectMeta: metav1.ObjectMeta{Name: "disconnected-claim", Namespace: "default"}},
	)
	deletes := recordClaimDeletes(extensionsCS)
	sb := trackConnectedHandle(c, "disconnected-claim")

	if err := sb.Disconnect(context.Background()); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	sb.connector.SetLastError(ErrPortForwardDied)

	c.ListActiveSandboxes()
	c.DeleteAll(context.Background())

	if got := deletes(); len(got) != 0 {
		t.Fatalf("DeleteAll sent %d claim deletes, want none", len(got))
	}
}

var claimGVR = extv1beta1.SchemeGroupVersion.WithResource("sandboxclaims")

// A cleanup whose claim delete fails must leave the handle tracked, so a later
// DeleteAll deletes the claim.
func TestClient_FailedCleanupKeepsHandleTracked(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cleanup func(*testing.T, *Client, *Sandbox)
	}{
		{"DeleteAll", func(_ *testing.T, c *Client, _ *Sandbox) { c.DeleteAll(context.Background()) }},
		// Close overrides an earlier Disconnect.
		{"DisconnectCloseThenListActiveSandboxes", func(t *testing.T, c *Client, sb *Sandbox) {
			if err := sb.Disconnect(context.Background()); err != nil {
				t.Fatalf("Disconnect: %v", err)
			}
			if err := sb.Close(context.Background()); err == nil {
				t.Fatal("Close succeeded, want the delete error")
			}
			c.ListActiveSandboxes()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, extensionsCS := newTestClient(t, &extv1beta1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "sandbox-claim-abc", Namespace: "default"},
			})
			var calls atomic.Int32
			extensionsCS.PrependReactor("delete", "sandboxclaims", func(ktesting.Action) (bool, runtime.Object, error) {
				if calls.Add(1) == 1 {
					return true, nil, k8serrors.NewInternalError(errors.New("etcd unavailable"))
				}
				return false, nil, nil
			})
			sb := trackConnectedHandle(c, "sandbox-claim-abc")

			tc.cleanup(t, c, sb)
			c.DeleteAll(context.Background())

			requireClaimGone(t, extensionsCS, "sandbox-claim-abc")
		})
	}
}

// Re-attaching a handle whose port-forward died can fail. While the claim
// may still exist, the Client must keep the handle so DeleteAll deletes the
// claim. Once another actor has replaced the claim, DeleteAll must leave the
// replacement alone.
func TestClient_GetSandboxFailedReattach(t *testing.T) {
	for _, tc := range []struct {
		name        string
		getClaim    ktesting.ReactionFunc
		wantDeletes int
	}{
		{"ClaimUnavailable", func(ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, k8serrors.NewServiceUnavailable("apiserver down")
		}, 1},
		{"ClaimReplaced", func(ktesting.Action) (bool, runtime.Object, error) {
			return true, &extv1beta1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "dead-claim", Namespace: "default", UID: "replacement-uid"},
				Status:     extv1beta1.SandboxClaimStatus{SandboxStatus: extv1beta1.SandboxStatus{Name: "dead-claim"}},
			}, nil
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, extensionsCS := newTestClient(t)
			deletes := recordClaimDeletes(extensionsCS)
			extensionsCS.PrependReactor("get", "sandboxclaims", tc.getClaim)
			trackConnectedHandle(c, "dead-claim")

			if _, err := c.GetSandbox(context.Background(), "dead-claim", "default"); err == nil {
				t.Fatal("GetSandbox succeeded, want an error")
			}
			c.DeleteAll(context.Background())

			if got := len(deletes()); got != tc.wantDeletes {
				t.Fatalf("DeleteAll sent %d claim deletes, want %d", got, tc.wantDeletes)
			}
		})
	}
}

// A DeleteAll that closes the handle after Open returns but before
// CreateSandbox tracks it must not leave the closed handle in the registry.
func TestClient_TrackOrAdoptRaceSkipsClosedHandle(t *testing.T) {
	c, _ := newTestClient(t, &extv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "sandbox-claim-abc", Namespace: "default"},
	})
	sb := trackConnectedHandle(c, "sandbox-claim-abc")
	if err := sb.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	c.trackOrAdoptRace(Key{Namespace: "default", ClaimName: sb.ClaimName()}, sb)
	if len(c.registry) != 0 {
		t.Errorf("registry = %v, want the closed handle left out", c.registry)
	}
}

// DeleteAll that runs while CreateSandbox waits for the sandbox to become
// ready must delete the claim CreateSandbox created, and CreateSandbox must
// fail.
func TestClient_DeleteAllDuringCreateSandbox(t *testing.T) {
	c, extensionsCS := newTestClient(t)
	agentsCS := fakeagents.NewClientset()
	c.k8s.AgentsClient = agentsCS.AgentsV1beta1()
	const claimName = "sandbox-claim-abc"
	stubClaimCreate(extensionsCS, claimName)
	waiting := blockSandboxWatch(agentsCS, watch.NewFake())

	createErr := make(chan error, 1)
	go func() {
		_, err := c.CreateSandbox(context.Background(), "test-warmpool", "default")
		createErr <- err
	}()
	<-waiting
	c.DeleteAll(context.Background())

	requireClaimGone(t, extensionsCS, claimName)
	if err := <-createErr; err == nil {
		t.Error("CreateSandbox succeeded after DeleteAll deleted its claim")
	}
	if n := len(c.registry); n != 0 {
		t.Errorf("registry has %d handles after the rolled-back create, want 0", n)
	}
}

// The Client tracks a named claim only once Open succeeds, because a failed
// Open leaves the claim in place. DeleteSandbox while a named CreateSandbox
// waits for the sandbox must therefore delete the claim by name.
func TestClient_DeleteSandboxDuringNamedCreate(t *testing.T) {
	ctx := context.Background()
	const claimName = "named-x"
	c, extensionsCS := newTestClient(t)
	agentsCS := fakeagents.NewClientset()
	c.k8s.AgentsClient = agentsCS.AgentsV1beta1()
	stubClaimCreate(extensionsCS, "")
	fw := watch.NewRaceFreeFake()
	waiting := blockSandboxWatch(agentsCS, fw)
	createErr := make(chan error, 1)
	go func() {
		_, err := c.CreateSandbox(ctx, "test-warmpool", "default", WithClaimName(claimName))
		createErr <- err
	}()
	<-waiting

	if err := c.DeleteSandbox(ctx, claimName, "default"); err != nil {
		t.Fatalf("DeleteSandbox: %v", err)
	}
	fw.Delete(readySandbox(claimName))
	if err := <-createErr; err == nil {
		t.Error("CreateSandbox succeeded after DeleteSandbox deleted its claim")
	}
	requireClaimGone(t, extensionsCS, claimName)
}

// When Open fails and its rollback cannot delete the generated claim,
// CreateSandbox must leave the claim tracked so DeleteAll deletes it.
func TestClient_CreateSandboxFailedRollbackTracksClaim(t *testing.T) {
	c, extensionsCS := newTestClient(t)
	agentsCS := fakeagents.NewClientset()
	c.k8s.AgentsClient = agentsCS.AgentsV1beta1()
	const claimName = "sandbox-claim-abc"
	stubClaimCreate(extensionsCS, claimName)
	failed := readySandbox(claimName)
	failed.Status.Conditions = []metav1.Condition{{
		Type:   string(sandboxv1beta1.SandboxConditionReady),
		Status: metav1.ConditionFalse,
		Reason: sandboxv1beta1.SandboxReasonPodFailed,
	}}
	agentsCS.PrependReactor("list", "sandboxes", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, &sandboxv1beta1.SandboxList{Items: []sandboxv1beta1.Sandbox{*failed}}, nil
	})
	var calls atomic.Int32
	extensionsCS.PrependReactor("delete", "sandboxclaims", func(ktesting.Action) (bool, runtime.Object, error) {
		if calls.Add(1) == 1 {
			return true, nil, k8serrors.NewInternalError(errors.New("etcd unavailable"))
		}
		return false, nil, nil
	})

	if _, err := c.CreateSandbox(context.Background(), "test-warmpool", "default"); !errors.Is(err, ErrClaimFailed) {
		t.Fatalf("CreateSandbox: got %v, want ErrClaimFailed", err)
	}
	c.DeleteAll(context.Background())

	requireClaimGone(t, extensionsCS, claimName)
}

// Reconnecting with Open after Disconnect takes the handle back, even if
// ListActiveSandboxes stopped tracking it in between. The Client must track
// it again so DeleteAll deletes its claim.
func TestClient_ReopenAfterDisconnectTracksHandle(t *testing.T) {
	ctx := context.Background()
	c, extensionsCS := newTestClient(t)
	agentsCS := fakeagents.NewClientset()
	c.k8s.AgentsClient = agentsCS.AgentsV1beta1()
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("placeholder"))
	const claimName = "sandbox-claim-abc"
	stubClaimCreate(extensionsCS, claimName)
	agentsCS.PrependReactor("get", "sandboxes", func(action ktesting.Action) (bool, runtime.Object, error) {
		return true, readySandbox(action.(ktesting.GetAction).GetName()), nil
	})
	sb, err := c.CreateSandbox(ctx, "test-warmpool", "default")
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if !sb.IsReady() {
		t.Fatal("CreateSandbox returned a handle that is not ready")
	}

	if err := sb.Disconnect(ctx); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	if got := c.ListActiveSandboxes(); len(got) != 0 {
		t.Fatalf("ListActiveSandboxes = %v, want the disconnected handle left out", got)
	}
	if err := sb.Open(ctx); err != nil {
		t.Fatalf("reconnect Open: %v", err)
	}

	if got, want := c.ListActiveSandboxes(), []Key{{Namespace: "default", ClaimName: claimName}}; !reflect.DeepEqual(got, want) {
		t.Errorf("ListActiveSandboxes = %v, want %v", got, want)
	}
	c.DeleteAll(ctx)
	requireClaimGone(t, extensionsCS, claimName)
}

// After its claim is gone, Open on a handle creates another claim, as in the
// README's Port-Forward Recovery. The Client must track the handle under the
// new claim's name, and DeleteSandbox on the old name must leave it alone.
func TestClient_HandleReopenedOnNewClaim(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		release func(*testing.T, *Sandbox, *fakeextensions.Clientset)
	}{
		{"Close", func(t *testing.T, sb *Sandbox, _ *fakeextensions.Clientset) {
			if err := sb.Close(ctx); err != nil {
				t.Fatalf("Close: %v", err)
			}
		}},
		{"ClaimDeletedOnReconnect", func(t *testing.T, sb *Sandbox, extensionsCS *fakeextensions.Clientset) {
			if err := extensionsCS.Tracker().Delete(claimGVR, "default", sb.ClaimName()); err != nil {
				t.Fatal(err)
			}
			sb.connector.SetLastError(ErrPortForwardDied)
			if err := sb.Open(ctx); !errors.Is(err, ErrSandboxDeleted) {
				t.Fatalf("reconnect Open: got %v, want ErrSandboxDeleted", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, extensionsCS := newTestClient(t)
			agentsCS := fakeagents.NewClientset()
			c.k8s.AgentsClient = agentsCS.AgentsV1beta1()
			setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("placeholder"))
			var created atomic.Int32
			extensionsCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
				claim := action.(ktesting.CreateAction).GetObject().(*extv1beta1.SandboxClaim)
				claim.Name = fmt.Sprintf("sandbox-claim-%d", created.Add(1))
				claim.UID = testClaimUID(claim.Name)
				claim.Status.SandboxStatus.Name = claim.Name
				return false, nil, nil
			})
			sb, err := c.CreateSandbox(ctx, "test-warmpool", "default")
			if err != nil {
				t.Fatalf("CreateSandbox: %v", err)
			}

			tc.release(t, sb, extensionsCS)
			if err := sb.Open(ctx); err != nil {
				t.Fatalf("Open on a new claim: %v", err)
			}

			if got, want := c.ListActiveSandboxes(), []Key{{Namespace: "default", ClaimName: "sandbox-claim-2"}}; !reflect.DeepEqual(got, want) {
				t.Errorf("ListActiveSandboxes = %v, want %v", got, want)
			}
			if err := c.DeleteSandbox(ctx, "sandbox-claim-1", "default"); err != nil {
				t.Fatalf("DeleteSandbox(sandbox-claim-1): %v", err)
			}
			if !sb.IsReady() {
				t.Fatal("DeleteSandbox(sandbox-claim-1) closed the handle that holds sandbox-claim-2")
			}
			c.DeleteAll(ctx)
			requireClaimGone(t, extensionsCS, "sandbox-claim-2")
		})
	}
}

// DeleteSandbox closes the tracked handle only if the handle still holds the
// claim once DeleteSandbox has the lifecycle lock. Lifecycle calls queued
// ahead of it on the same handle can close that claim and open a new one.
func TestClient_DeleteSandboxSkipsHandleThatMovedOn(t *testing.T) {
	ctx := context.Background()
	c, extensionsCS := newTestClient(t)
	deletes := recordClaimDeletes(extensionsCS)
	sb := trackConnectedHandle(c, "claim-a")

	// The caller's own lifecycle calls hold the lock. DeleteSandbox
	// interrupts them before it waits for the lock.
	sb.lifecycleSem <- struct{}{}
	interrupted := make(chan struct{})
	defer sb.registerLifecycleCancel(func() { close(interrupted) })()
	done := make(chan error, 1)
	go func() { done <- c.DeleteSandbox(ctx, "claim-a", "default") }()
	<-interrupted

	// While DeleteSandbox waits, the handle lets go of claim-a, as a
	// successful Close does, and an Open takes claim-c.
	sb.mu.Lock()
	sb.claimName = ""
	sb.mu.Unlock()
	sb.notifyOwner("claim-a")
	sb.setClaim(&extv1beta1.SandboxClaim{ObjectMeta: metav1.ObjectMeta{Name: "claim-c"}})
	<-sb.lifecycleSem

	if err := <-done; err != nil {
		t.Fatalf("DeleteSandbox: %v", err)
	}
	if got := deletes(); len(got) != 1 || got[0].name != "claim-a" {
		t.Errorf("DeleteSandbox(claim-a) sent deletes %+v, want one for claim-a", got)
	}
	if !sb.IsReady() {
		t.Error("DeleteSandbox(claim-a) closed the handle that holds claim-c")
	}
}

// enforceDeletePreconditions makes claim deletes fail with a conflict when
// their UID precondition does not match, as kube-apiserver does. The fake
// tracker ignores preconditions.
func enforceDeletePreconditions(cs *fakeextensions.Clientset) {
	cs.PrependReactor("delete", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		da := action.(ktesting.DeleteAction)
		pre := da.GetDeleteOptions().Preconditions
		if pre == nil || pre.UID == nil {
			return false, nil, nil
		}
		obj, err := cs.Tracker().Get(claimGVR, da.GetNamespace(), da.GetName())
		if err != nil {
			return false, nil, nil
		}
		if uid := obj.(*extv1beta1.SandboxClaim).UID; uid != *pre.UID {
			return true, nil, k8serrors.NewConflict(claimGVR.GroupResource(), da.GetName(), fmt.Errorf("the UID in the precondition (%s) does not match the UID in record (%s)", *pre.UID, uid))
		}
		return false, nil, nil
	})
}

// replaceClaim deletes the claim name and creates another claim with that
// name, as kubectl or another client would.
func replaceClaim(t *testing.T, cs *fakeextensions.Clientset, name string) types.UID {
	t.Helper()
	_ = cs.Tracker().Delete(claimGVR, "default", name)
	uid := types.UID("replacement-" + name)
	if err := cs.Tracker().Add(&extv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: uid},
		Spec:       extv1beta1.SandboxClaimSpec{WarmPoolRef: extv1beta1.SandboxWarmPoolRef{Name: "test-warmpool"}},
		Status:     extv1beta1.SandboxClaimStatus{SandboxStatus: extv1beta1.SandboxStatus{Name: name}},
	}); err != nil {
		t.Fatal(err)
	}
	return uid
}

// A handle deletes only the claim it holds, so Close leaves a same-name
// replacement alone. DeleteSandbox takes a name, so it deletes the
// replacement, also with WaitForTermination.
func TestClient_ReplacedClaim(t *testing.T) {
	for _, tc := range []struct {
		name        string
		wait        bool
		cleanup     func(*Client, *Sandbox) error
		wantDeleted bool
	}{
		{"Close", false, func(_ *Client, sb *Sandbox) error { return sb.Close(context.Background()) }, false},
		{"DeleteSandboxWaitForTermination", true, func(c *Client, _ *Sandbox) error { return c.DeleteSandbox(context.Background(), "job", "default") }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, extensionsCS := newTestClient(t)
			c.opts.WaitForTermination = tc.wait
			enforceDeletePreconditions(extensionsCS)
			sb := trackConnectedHandle(c, "job")
			replaceClaim(t, extensionsCS, "job")

			if err := tc.cleanup(c, sb); err != nil {
				t.Fatalf("cleanup: %v", err)
			}

			_, err := extensionsCS.Tracker().Get(claimGVR, "default", "job")
			if deleted := k8serrors.IsNotFound(err); deleted != tc.wantDeleted {
				t.Errorf("replacement deleted = %v, want %v", deleted, tc.wantDeleted)
			}
			if n := len(c.registry); n != 0 {
				t.Errorf("registry has %d handles, want the stale handle dropped", n)
			}
		})
	}
}

// A tracked handle whose claim was replaced must not stand in for the
// replacement, however ready its transport looks.
func TestClient_StaleHandleDoesNotShadowReplacement(t *testing.T) {
	c, extensionsCS := newTestClient(t)
	agentsCS := fakeagents.NewClientset()
	c.k8s.AgentsClient = agentsCS.AgentsV1beta1()
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("job"))
	agentsCS.PrependReactor("get", "sandboxes", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, readySandbox("job"), nil
	})
	enforceDeletePreconditions(extensionsCS)
	stale := trackConnectedHandle(c, "job")
	uid := replaceClaim(t, extensionsCS, "job")

	sb, err := c.CreateSandbox(context.Background(), "test-warmpool", "default", WithClaimName("job"), WithAdoptExisting())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if sb == stale || sb.heldClaimUID() != uid {
		t.Fatalf("CreateSandbox returned a handle holding %q, want the replacement %q", sb.heldClaimUID(), uid)
	}
	c.DeleteAll(context.Background())
	requireClaimGone(t, extensionsCS, "job")
}

func TestClient_ListAllSandboxes(t *testing.T) {
	c, extensionsCS := newTestClient(t)

	// Seed two claims.
	extensionsCS.PrependReactor("list", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, &extv1beta1.SandboxClaimList{
			Items: []extv1beta1.SandboxClaim{
				{ObjectMeta: metav1.ObjectMeta{Name: "claim-1", Namespace: "default"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "claim-2", Namespace: "default"}},
			},
		}, nil
	})

	names, err := c.ListAllSandboxes(context.Background(), "default")
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 2 {
		t.Fatalf("expected 2 claims, got %d", len(names))
	}
}

func TestClient_ListAllSandboxes_LabelSelector(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []ListOption
		want string
	}{
		{name: "no selector"},
		{name: "selector", opts: []ListOption{WithLabelSelector("app=agent,tier!=dev")}, want: "app=agent,tier!=dev"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, extensionsCS := newTestClient(t)

			var got string
			extensionsCS.PrependReactor("list", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
				got = action.(ktesting.ListAction).GetListRestrictions().Labels.String()
				return true, &extv1beta1.SandboxClaimList{}, nil
			})

			if _, err := c.ListAllSandboxes(context.Background(), "default", tc.opts...); err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("label selector = %q, want %q", got, tc.want)
			}
		})
	}
}

// A Client built with Options.Namespace uses it when a call passes an empty
// namespace.
func TestClient_EmptyNamespaceUsesOptionsNamespace(t *testing.T) {
	for _, tc := range []struct {
		verb string
		call func(*Client) error
	}{
		{"create", func(c *Client) error { _, err := c.CreateSandbox(context.Background(), "pool", ""); return err }},
		{"get", func(c *Client) error { _, err := c.GetSandbox(context.Background(), "claim", ""); return err }},
		{"list", func(c *Client) error { _, err := c.ListAllSandboxes(context.Background(), ""); return err }},
		{"delete", func(c *Client) error { return c.DeleteSandbox(context.Background(), "claim", "") }},
	} {
		t.Run(tc.verb, func(t *testing.T) {
			extensionsCS := fakeextensions.NewClientset()
			var got string
			extensionsCS.PrependReactor(tc.verb, "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
				got = action.GetNamespace()
				return true, nil, errors.New("stop after recording the namespace")
			})
			opts := Options{Namespace: "team-a", Quiet: true}
			opts.K8sHelper = &K8sHelper{
				AgentsClient:     fakeagents.NewClientset().AgentsV1beta1(),
				ExtensionsClient: extensionsCS.ExtensionsV1beta1(),
				Log:              logr.Discard(),
			}
			c, err := NewClient(context.Background(), opts)
			if err != nil {
				t.Fatal(err)
			}

			_ = tc.call(c)
			if got != "team-a" {
				t.Fatalf("%s request namespace = %q, want %q", tc.verb, got, "team-a")
			}
		})
	}
}

func TestClient_DeleteSandbox_Untracked(t *testing.T) {
	c, extensionsCS := newTestClient(t)

	deleted := false
	extensionsCS.PrependReactor("delete", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		deleted = true
		return true, nil, nil
	})

	if err := c.DeleteSandbox(context.Background(), "orphan-claim", "default"); err != nil {
		t.Fatal(err)
	}
	if !deleted {
		t.Error("expected claim deletion for untracked sandbox")
	}
}

func TestClient_CreateSandbox_EmptyWarmPool(t *testing.T) {
	c, _ := newTestClient(t)

	_, err := c.CreateSandbox(context.Background(), "", "default")
	if err == nil {
		t.Error("expected error for empty warm pool")
	}
	if !strings.Contains(err.Error(), "WarmPoolName is required") {
		t.Errorf("expected WarmPoolName required error, got: %v", err)
	}
}

func TestClient_CreateSandbox_InvalidWarmPoolName(t *testing.T) {
	c, extensionsCS := newTestClient(t)

	createCalled := false
	extensionsCS.PrependReactor("create", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		createCalled = true
		return false, nil, nil
	})

	_, err := c.CreateSandbox(context.Background(), "MyWarmPool", "default")
	if err == nil {
		t.Fatal("expected error for invalid warm pool name")
	}
	if !strings.Contains(err.Error(), "not a valid Kubernetes DNS subdomain name") {
		t.Errorf("expected DNS subdomain validation error, got: %v", err)
	}
	if createCalled {
		t.Error("CreateSandbox should reject invalid name before creating a claim")
	}
}

func TestClient_CreateSandbox_CreateOptions(t *testing.T) {
	agentsCS := fakeagents.NewClientset()
	extensionsCS := fakeextensions.NewClientset()

	baseOpts := Options{
		Namespace:           "default",
		APIURL:              "http://localhost:9999",
		SandboxReadyTimeout: 2 * time.Second,
		Quiet:               true,
		Labels:              map[string]string{"base": "keep", "override": "old"},
		PodLabels:           map[string]string{"sandbox.users.io/base": "keep", "sandbox.users.io/override": "old"},
		PodAnnotations:      map[string]string{"example.com/base": "keep", "example.com/override": "old"},
		Env:                 []extv1beta1.EnvVar{{Name: "BASE", Value: "1"}},
	}
	baseOpts.setDefaults()
	baseOpts.K8sHelper = &K8sHelper{
		AgentsClient:     agentsCS.AgentsV1beta1(),
		ExtensionsClient: extensionsCS.ExtensionsV1beta1(),
		Log:              logr.Discard(),
	}

	extensionsCS.PrependReactor("get", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		ga := action.(ktesting.GetAction)
		return true, &extv1beta1.SandboxClaim{
			ObjectMeta: metav1.ObjectMeta{Name: ga.GetName(), Namespace: ga.GetNamespace()},
			Status: extv1beta1.SandboxClaimStatus{
				SandboxStatus: extv1beta1.SandboxStatus{Name: ga.GetName()},
			},
		}, nil
	})
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("placeholder"))

	var created *extv1beta1.SandboxClaim
	extensionsCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		created = action.(ktesting.CreateAction).GetObject().(*extv1beta1.SandboxClaim)
		return false, nil, nil
	})

	c, err := NewClient(context.Background(), baseOpts)
	if err != nil {
		t.Fatal(err)
	}

	vct := []sandboxv1beta1.PersistentVolumeClaimTemplate{
		{
			EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{Name: "data"},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			},
		},
	}

	sb, err := c.CreateSandbox(
		context.Background(),
		"test-warmpool",
		"default",
		WithClaimName("custom-claim"),
		WithClaimLabels(map[string]string{"override": "new", "extra": "1"}),
		WithPodLabels(map[string]string{"sandbox.users.io/override": "new", "sandbox.users.io/extra": "1"}),
		WithPodAnnotations(map[string]string{"example.com/override": "new", "example.com/extra": "1"}),
		WithClaimEnv([]extv1beta1.EnvVar{{Name: "CALL", Value: "2"}}),
		WithVolumeClaimTemplates(vct),
	)
	if err != nil {
		t.Fatalf("CreateSandbox with CreateOptions: %v", err)
	}
	if sb.ClaimName() != "custom-claim" {
		t.Errorf("sb.ClaimName() = %q, want %q", sb.ClaimName(), "custom-claim")
	}
	if created == nil {
		t.Fatal("expected SandboxClaim to be created")
	}
	wantLabels := map[string]string{
		"base":                        "keep",
		"override":                    "new",
		"extra":                       "1",
		sandboxv1beta1.CreatedByLabel: "go-client",
	}
	if !reflect.DeepEqual(created.Labels, wantLabels) {
		t.Errorf("created.Labels = %v, want %v", created.Labels, wantLabels)
	}
	wantPodLabels := map[string]string{
		"sandbox.users.io/base":     "keep",
		"sandbox.users.io/override": "new",
		"sandbox.users.io/extra":    "1",
	}
	if !reflect.DeepEqual(created.Spec.AdditionalPodMetadata.Labels, wantPodLabels) {
		t.Errorf("AdditionalPodMetadata.Labels = %v, want %v", created.Spec.AdditionalPodMetadata.Labels, wantPodLabels)
	}
	wantPodAnnotations := map[string]string{
		"example.com/base":     "keep",
		"example.com/override": "new",
		"example.com/extra":    "1",
	}
	if !reflect.DeepEqual(created.Spec.AdditionalPodMetadata.Annotations, wantPodAnnotations) {
		t.Errorf("AdditionalPodMetadata.Annotations = %v, want %v", created.Spec.AdditionalPodMetadata.Annotations, wantPodAnnotations)
	}
	wantEnv := []extv1beta1.EnvVar{{Name: "CALL", Value: "2"}}
	if !reflect.DeepEqual(created.Spec.Env, wantEnv) {
		t.Errorf("created.Spec.Env = %v, want %v", created.Spec.Env, wantEnv)
	}
	if len(created.Spec.VolumeClaimTemplates) != 1 || created.Spec.VolumeClaimTemplates[0].Name != "data" {
		t.Errorf("created.Spec.VolumeClaimTemplates = %+v, want [data]", created.Spec.VolumeClaimTemplates)
	}

	// Ensure Client base options were not mutated by per-call merges.
	if c.opts.Labels["override"] != "old" {
		t.Errorf("c.opts.Labels was mutated: %v", c.opts.Labels)
	}
	if c.opts.PodLabels["sandbox.users.io/override"] != "old" {
		t.Errorf("c.opts.PodLabels was mutated: %v", c.opts.PodLabels)
	}
	if c.opts.PodAnnotations["example.com/override"] != "old" {
		t.Errorf("c.opts.PodAnnotations was mutated: %v", c.opts.PodAnnotations)
	}
}

func TestClient_CreateSandbox_WithClaimName_AdoptsExisting(t *testing.T) {
	agentsCS := fakeagents.NewClientset()
	extensionsCS := fakeextensions.NewClientset()

	opts := Options{
		Namespace:           "default",
		APIURL:              "http://localhost:9999",
		SandboxReadyTimeout: 2 * time.Second,
		Quiet:               true,
	}
	opts.setDefaults()
	opts.K8sHelper = &K8sHelper{
		AgentsClient:     agentsCS.AgentsV1beta1(),
		ExtensionsClient: extensionsCS.ExtensionsV1beta1(),
		Log:              logr.Discard(),
	}

	const (
		claimName   = "adopted-claim"
		sandboxName = "adopted-sandbox"
	)

	extensionsCS.PrependReactor("create", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, k8serrors.NewAlreadyExists(schema.GroupResource{Group: "extensions.agents.x-k8s.io", Resource: "sandboxclaims"}, claimName)
	})
	extensionsCS.PrependReactor("get", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, &extv1beta1.SandboxClaim{
			ObjectMeta: metav1.ObjectMeta{Name: claimName, Namespace: "default"},
			Spec: extv1beta1.SandboxClaimSpec{
				WarmPoolRef: extv1beta1.SandboxWarmPoolRef{Name: "test-warmpool"},
			},
			Status: extv1beta1.SandboxClaimStatus{
				SandboxStatus: extv1beta1.SandboxStatus{Name: sandboxName},
			},
		}, nil
	})
	agentsCS.PrependReactor("list", "sandboxes", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, &sandboxv1beta1.SandboxList{Items: []sandboxv1beta1.Sandbox{*readySandbox(sandboxName)}}, nil
	})

	c, err := NewClient(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}

	sb, err := c.CreateSandbox(context.Background(), "test-warmpool", "default", WithClaimName(claimName), WithAdoptExisting())
	if err != nil {
		t.Fatalf("CreateSandbox adopting existing claim: %v", err)
	}
	if sb.ClaimName() != claimName {
		t.Errorf("sb.ClaimName() = %q, want %q", sb.ClaimName(), claimName)
	}
	if sb.SandboxName() != sandboxName {
		t.Errorf("sb.SandboxName() = %q, want %q", sb.SandboxName(), sandboxName)
	}
	if _, named := c.namedClaims[Key{Namespace: "default", ClaimName: claimName}]; !named {
		t.Error("CreateSandbox with WithClaimName should record the claim as named on the Client")
	}
}

func TestClient_CreateSandbox_InvalidCreateOptions(t *testing.T) {
	c, extensionsCS := newTestClient(t)
	createCalled := false
	extensionsCS.PrependReactor("create", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		createCalled = true
		return false, nil, nil
	})
	if _, err := c.CreateSandbox(context.Background(), "test-warmpool", "default", WithClaimName("Invalid_Name")); err == nil {
		t.Fatal("expected validation error for invalid ClaimName")
	}
	if createCalled {
		t.Error("CreateSandbox should fail validation before creating a claim")
	}
}

func TestClient_GetSandbox_Reattach_WithoutClientWarmPoolName(t *testing.T) {
	agentsCS := fakeagents.NewClientset()
	extensionsCS := fakeextensions.NewClientset()

	const (
		claimName   = "reattach-claim"
		sandboxName = "reattach-sandbox"
	)

	extensionsCS.PrependReactor("get", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		ga := action.(ktesting.GetAction)
		return true, &extv1beta1.SandboxClaim{
			ObjectMeta: metav1.ObjectMeta{Name: ga.GetName(), Namespace: ga.GetNamespace(), UID: testClaimUID(ga.GetName())},
			Status: extv1beta1.SandboxClaimStatus{
				SandboxStatus: extv1beta1.SandboxStatus{Name: sandboxName},
			},
		}, nil
	})
	agentsCS.PrependReactor("get", "sandboxes", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, readySandbox(sandboxName), nil
	})

	opts := Options{
		Namespace:           "default",
		APIURL:              "http://localhost:9999",
		SandboxReadyTimeout: 2 * time.Second,
		Quiet:               true,
	}
	opts.setDefaults()
	opts.K8sHelper = &K8sHelper{
		AgentsClient:     agentsCS.AgentsV1beta1(),
		ExtensionsClient: extensionsCS.ExtensionsV1beta1(),
		Log:              logr.Discard(),
	}

	c, err := NewClient(context.Background(), opts)
	if err != nil {
		t.Fatalf("NewClient() without WarmPoolName: %v", err)
	}

	sb, err := c.GetSandbox(context.Background(), claimName, "default")
	if err != nil {
		t.Fatalf("GetSandbox() re-attach without client WarmPoolName: %v", err)
	}
	if !sb.IsReady() {
		t.Fatal("expected re-attached sandbox to be ready")
	}
	if sb.ClaimName() != claimName {
		t.Errorf("expected claim %q, got %q", claimName, sb.ClaimName())
	}
	if sb.SandboxName() != sandboxName {
		t.Errorf("expected sandbox %q, got %q", sandboxName, sb.SandboxName())
	}
	if sb.claimUID != testClaimUID(claimName) {
		t.Errorf("expected claim UID %q, got %q", testClaimUID(claimName), sb.claimUID)
	}
	if err := sb.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if n := len(c.registry); n != 0 {
		t.Errorf("registry has %d handles after Close, want 0", n)
	}
}

func TestClient_GetSandbox_TerminatingClaim(t *testing.T) {
	agentsCS := fakeagents.NewClientset()
	extensionsCS := fakeextensions.NewClientset()
	deleting := metav1.Now()
	extensionsCS.PrependReactor("get", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		ga := action.(ktesting.GetAction)
		return true, &extv1beta1.SandboxClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name: ga.GetName(), Namespace: ga.GetNamespace(), UID: testClaimUID(ga.GetName()),
				DeletionTimestamp: &deleting, Finalizers: []string{metav1.FinalizerDeleteDependents},
			},
			Status: extv1beta1.SandboxClaimStatus{SandboxStatus: extv1beta1.SandboxStatus{Name: "sb"}},
		}, nil
	})
	agentsCS.PrependReactor("get", "sandboxes", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, readySandbox("sb"), nil
	})
	opts := Options{
		Namespace:           "default",
		APIURL:              "http://localhost:9999",
		SandboxReadyTimeout: 2 * time.Second,
		Quiet:               true,
	}
	opts.setDefaults()
	opts.K8sHelper = &K8sHelper{
		AgentsClient:     agentsCS.AgentsV1beta1(),
		ExtensionsClient: extensionsCS.ExtensionsV1beta1(),
		Log:              logr.Discard(),
	}
	c, err := NewClient(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}

	_, err = c.GetSandbox(context.Background(), "my-claim", "default")
	if !errors.Is(err, ErrSandboxDeleted) {
		t.Fatalf("expected ErrSandboxDeleted for a terminating claim, got: %v", err)
	}
}

func TestSandbox_Open_Reconnect_RejectsTerminatingOrReplacedClaim(t *testing.T) {
	deleting := metav1.Now()
	tests := []struct {
		name  string
		claim extv1beta1.SandboxClaim
	}{
		{"terminating", extv1beta1.SandboxClaim{ObjectMeta: metav1.ObjectMeta{
			UID: testClaimUID("my-claim"), DeletionTimestamp: &deleting, Finalizers: []string{metav1.FinalizerDeleteDependents},
		}}},
		{"replaced", extv1beta1.SandboxClaim{ObjectMeta: metav1.ObjectMeta{UID: "other-uid"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agentsCS := fakeagents.NewClientset()
			extensionsCS := fakeextensions.NewClientset()
			extensionsCS.PrependReactor("get", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
				ga := action.(ktesting.GetAction)
				claim := tt.claim.DeepCopy()
				claim.Name, claim.Namespace = ga.GetName(), ga.GetNamespace()
				return true, claim, nil
			})
			agentsCS.PrependReactor("get", "sandboxes", func(ktesting.Action) (bool, runtime.Object, error) {
				return true, readySandbox("sb"), nil
			})
			opts := Options{
				Namespace:           "default",
				APIURL:              "http://localhost:9999",
				SandboxReadyTimeout: 2 * time.Second,
				Quiet:               true,
			}
			opts.setDefaults()
			opts.K8sHelper = &K8sHelper{
				AgentsClient:     agentsCS.AgentsV1beta1(),
				ExtensionsClient: extensionsCS.ExtensionsV1beta1(),
				Log:              logr.Discard(),
			}
			sb, err := New(context.Background(), opts)
			if err != nil {
				t.Fatal(err)
			}
			sb.claimName = "my-claim"
			sb.claimUID = testClaimUID("my-claim")
			sb.sandboxName = "sb"

			if err := sb.Open(context.Background()); !errors.Is(err, ErrSandboxDeleted) {
				t.Fatalf("expected ErrSandboxDeleted, got: %v", err)
			}
		})
	}
}

// After re-attach finds a replaced claim, the handle must forget it. It must
// not report itself as suspended, and Close must not delete the replacement,
// which now owns the name.
func TestSandbox_Open_Reconnect_ReplacedClaim_ForgetsClaim(t *testing.T) {
	agentsCS := fakeagents.NewClientset()
	extensionsCS := fakeextensions.NewClientset(&extv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "my-claim", Namespace: "default", UID: "other-uid"},
	})
	agentsCS.PrependReactor("get", "sandboxes", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, readySandbox("sb"), nil
	})
	opts := Options{
		Namespace:           "default",
		APIURL:              "http://localhost:9999",
		SandboxReadyTimeout: 2 * time.Second,
		Quiet:               true,
	}
	opts.setDefaults()
	opts.K8sHelper = &K8sHelper{
		AgentsClient:     agentsCS.AgentsV1beta1(),
		ExtensionsClient: extensionsCS.ExtensionsV1beta1(),
		Log:              logr.Discard(),
	}
	sb, err := New(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	sb.claimName = "my-claim"
	sb.claimUID = testClaimUID("my-claim")
	sb.sandboxName = "sb"
	sb.setSuspendedLocally(true)

	if err := sb.Open(context.Background()); !errors.Is(err, ErrSandboxDeleted) {
		t.Fatalf("expected ErrSandboxDeleted, got: %v", err)
	}
	if sb.suspendedLocally() {
		t.Error("handle is still tracked as suspended after its claim was replaced")
	}
	if err := sb.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := extensionsCS.ExtensionsV1beta1().SandboxClaims("default").Get(context.Background(), "my-claim", metav1.GetOptions{}); err != nil {
		t.Fatalf("replacement claim was deleted: %v", err)
	}
}

func TestClient_GetSandbox_ReturnsCached(t *testing.T) {
	c, _ := newTestClient(t, &extv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "cached-claim", Namespace: "default", UID: testClaimUID("cached-claim")},
	})
	sb := trackConnectedHandle(c, "cached-claim")

	got, err := c.GetSandbox(context.Background(), "cached-claim", "default")
	if err != nil {
		t.Fatal(err)
	}
	if got != sb {
		t.Error("expected cached handle to be returned")
	}
}

func TestClient_DeleteSandbox_Tracked(t *testing.T) {
	c, extensionsCS := newTestClient(t)

	extensionsCS.PrependReactor("delete", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, nil
	})

	sb := &Sandbox{
		k8s:  c.k8s,
		log:  logr.Discard(),
		opts: c.opts,
		connector: &connector{
			strategy:   &DirectStrategy{URL: "http://fake"},
			httpClient: &http.Client{},
		},
		inflightOps:  &sync.WaitGroup{},
		lifecycleSem: make(chan struct{}, 1),
		owner:        c,
	}
	sb.mu.Lock()
	sb.claimName = "tracked-claim"
	sb.sandboxName = "sb-tracked"
	sb.mu.Unlock()

	key := Key{Namespace: "default", ClaimName: "tracked-claim"}
	c.mu.Lock()
	c.registry[key] = sb
	c.mu.Unlock()

	if err := c.DeleteSandbox(context.Background(), "tracked-claim", "default"); err != nil {
		t.Fatalf("DeleteSandbox for tracked sandbox: %v", err)
	}

	c.mu.Lock()
	remaining := len(c.registry)
	c.mu.Unlock()
	if remaining != 0 {
		t.Errorf("expected empty registry after DeleteSandbox of tracked sandbox, got %d", remaining)
	}
}

// Retrying DeleteSandbox after a WaitForTermination timeout must resume the
// handle's foreground Close, rather than delete the claim by name without
// waiting.
func TestClient_DeleteSandbox_RetryResumesFailedClose(t *testing.T) {
	c, extensionsCS := newTestClient(t)
	c.opts.WaitForTermination = true
	c.opts.CleanupTimeout = 5 * time.Second
	const claimName = "tracked-claim"

	var gone atomic.Bool
	extensionsCS.PrependReactor("get", "sandboxclaims", func(ktesting.Action) (bool, runtime.Object, error) {
		if gone.Load() {
			return true, nil, k8serrors.NewNotFound(schema.GroupResource{Resource: "sandboxclaims"}, claimName)
		}
		return true, &extv1beta1.SandboxClaim{ObjectMeta: metav1.ObjectMeta{Name: claimName, Namespace: "default", UID: testClaimUID(claimName)}}, nil
	})
	// Accept deletes without removing the claim. The GETs above decide when
	// it is gone.
	extensionsCS.PrependReactor("delete", "sandboxclaims", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, nil
	})
	deletes := recordClaimDeletes(extensionsCS)
	trackConnectedHandle(c, claimName)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := c.DeleteSandbox(ctx, claimName, "default"); !errors.Is(err, ErrTimeout) {
		t.Fatalf("first DeleteSandbox: got %v, want ErrTimeout", err)
	}

	gone.Store(true)
	if err := c.DeleteSandbox(context.Background(), claimName, "default"); err != nil {
		t.Fatalf("retried DeleteSandbox: %v", err)
	}
	if got := len(deletes()); got != 2 {
		t.Fatalf("claim deletes = %d, want 2", got)
	}
	requireForegroundDeletes(t, deletes())
}

// With WaitForTermination, DeleteSandbox also waits for a claim it deletes by
// name, such as one the Client doesn't track.
func TestClient_DeleteSandbox_WaitsForClaimDeletedByName(t *testing.T) {
	deleting := metav1.Now()
	c, extensionsCS := newTestClient(t, &extv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: "job", Namespace: "default", UID: testClaimUID("job"),
			DeletionTimestamp: &deleting, Finalizers: []string{metav1.FinalizerDeleteDependents},
		},
	})
	c.opts.WaitForTermination = true
	extensionsCS.PrependReactor("delete", "sandboxclaims", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, nil
	})
	deletes := recordClaimDeletes(extensionsCS)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := c.DeleteSandbox(ctx, "job", "default"); !errors.Is(err, ErrTimeout) {
		t.Fatalf("DeleteSandbox: got %v, want ErrTimeout while the claim is still there", err)
	}
	all := deletes()
	if len(all) != 1 || all[0].opts.PropagationPolicy == nil || *all[0].opts.PropagationPolicy != metav1.DeletePropagationForeground {
		t.Errorf("deletes = %+v, want one foreground delete", all)
	}
}

// A handle that reopens on another claim while GetSandbox reads the claim
// keeps its registry entry and isn't served for the claim that was read.
func TestClient_GetSandboxRechecksHandleAfterClaimRead(t *testing.T) {
	for _, tc := range []struct {
		name string
		read func() (runtime.Object, error)
	}{
		{"ClaimGone", func() (runtime.Object, error) {
			return nil, k8serrors.NewNotFound(claimGVR.GroupResource(), "job")
		}},
		{"StaleClaim", func() (runtime.Object, error) {
			return &extv1beta1.SandboxClaim{ObjectMeta: metav1.ObjectMeta{Name: "job", Namespace: "default", UID: testClaimUID("job")}}, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, extensionsCS := newTestClient(t)
			sb := trackConnectedHandle(c, "job")
			extensionsCS.PrependReactor("get", "sandboxclaims", func(ktesting.Action) (bool, runtime.Object, error) {
				sb.mu.Lock()
				sb.claimUID = "reopened"
				sb.mu.Unlock()
				obj, err := tc.read()
				return true, obj, err
			})

			if got, _ := c.GetSandbox(context.Background(), "job", "default"); got == sb {
				t.Error("GetSandbox served the handle that reopened on another claim")
			}
			if c.registry[Key{Namespace: "default", ClaimName: "job"}] != sb {
				t.Error("GetSandbox stopped tracking the handle that reopened on another claim")
			}
		})
	}
}

// TestClient_CreateSandbox_RedundantHandleKeepsSharedClaim guards the registry
// re-check branch in CreateSandbox. The registry key is the server-assigned
// (GenerateName) claim name, so a hit under our key means a concurrent
// GetSandbox already attached to the very claim we just created and registered a
// ready handle first. In that case CreateSandbox must tear down only its
// redundant transport (Disconnect) and NOT delete the shared claim — otherwise
// it deletes the sandbox out from under the tracked handle it returns.
func TestClient_CreateSandbox_RedundantHandleKeepsSharedClaim(t *testing.T) {
	agentsCS := fakeagents.NewClientset()
	extensionsCS := fakeextensions.NewClientset()

	opts := Options{
		WarmPoolName:        "test-warmpool",
		Namespace:           "default",
		APIURL:              "http://localhost:9999",
		SandboxReadyTimeout: 2 * time.Second,
		Quiet:               true,
	}
	opts.setDefaults()
	opts.K8sHelper = &K8sHelper{
		AgentsClient:     agentsCS.AgentsV1beta1(),
		ExtensionsClient: extensionsCS.ExtensionsV1beta1(),
		Log:              logr.Discard(),
	}

	// Resolve the sandbox name from the claim status (claim name == sandbox name).
	extensionsCS.PrependReactor("get", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		ga := action.(ktesting.GetAction)
		return true, &extv1beta1.SandboxClaim{
			ObjectMeta: metav1.ObjectMeta{Name: ga.GetName(), Namespace: ga.GetNamespace()},
			Status: extv1beta1.SandboxClaimStatus{
				SandboxStatus: extv1beta1.SandboxStatus{Name: ga.GetName()},
			},
		}, nil
	})

	// Wire create (GenerateName -> deterministic name) and a ready sandbox on
	// list/watch so CreateSandbox's Open() succeeds.
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("placeholder"))

	// Fail loudly if the shared claim is ever deleted: the old Close()-based
	// path in this branch would issue a delete here.
	var deleteCalled bool
	extensionsCS.PrependReactor("delete", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		deleteCalled = true
		return true, nil, nil
	})

	c, err := NewClient(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}

	// setupWatchWithReactor assigns "<GenerateName>test12345" to created claims,
	// so the key CreateSandbox computes is known ahead of time. Pre-seed a ready
	// handle under it to force the re-check branch to fire deterministically.
	const claimName = "sandbox-claim-test12345"
	tracked := &Sandbox{log: logr.Discard()}
	tracked.connector = &connector{}
	tracked.connector.baseURL = "http://fake" // makes IsReady() true
	key := Key{Namespace: "default", ClaimName: claimName}
	c.mu.Lock()
	c.registry[key] = tracked
	c.mu.Unlock()

	got, err := c.CreateSandbox(context.Background(), "test-warmpool", "default")
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}

	if got != tracked {
		t.Error("expected the already-tracked handle to be returned, not the redundant one")
	}
	if deleteCalled {
		t.Error("shared claim was deleted; redundant handle must be Disconnect()ed, not Close()d")
	}
	if !tracked.IsReady() {
		t.Error("tracked handle should remain ready after the redundant handle is torn down")
	}

	// The registry must still hold the tracked handle under the shared key.
	c.mu.Lock()
	stillTracked := c.registry[key]
	c.mu.Unlock()
	if stillTracked != tracked {
		t.Error("expected tracked handle to remain registered under the shared key")
	}
}

// TestClient_GetSandbox_AdoptsRacingHandleKeepsSharedClaim guards the registry
// re-check branch in GetSandbox — the symmetric counterpart to the CreateSandbox
// branch. While GetSandbox is resolving+attaching, a concurrent
// GetSandbox/CreateSandbox for the same key can install a ready handle first. In
// that case GetSandbox must return the already-tracked handle and tear down only
// its own redundant transport (Disconnect), never deleting the shared claim.
//
// The race is forced deterministically: a "get sandboxclaims" reactor installs a
// ready tracked handle during resolveSandboxName (before this GetSandbox finishes
// attaching), so by the time it reaches trackOrAdoptRace the adopt branch is
// guaranteed to fire.
func TestClient_GetSandbox_AdoptsRacingHandleKeepsSharedClaim(t *testing.T) {
	agentsCS := fakeagents.NewClientset()
	extensionsCS := fakeextensions.NewClientset()

	opts := Options{
		WarmPoolName:        "test-warmpool",
		Namespace:           "default",
		APIURL:              "http://localhost:9999",
		SandboxReadyTimeout: 2 * time.Second,
		Quiet:               true,
	}
	opts.setDefaults()
	opts.K8sHelper = &K8sHelper{
		AgentsClient:     agentsCS.AgentsV1beta1(),
		ExtensionsClient: extensionsCS.ExtensionsV1beta1(),
		Log:              logr.Discard(),
	}

	c, err := NewClient(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}

	const claimName = "shared-claim"
	key := Key{Namespace: "default", ClaimName: claimName}

	// The handle a concurrent caller registers first. GetSandbox must return
	// exactly this handle and leave it registered.
	tracked := &Sandbox{log: logr.Discard()}
	tracked.connector = &connector{}
	tracked.connector.baseURL = "http://fake" // makes IsReady() true

	// Reactor for every "get sandboxclaims" (verifyClaimExists +
	// resolveSandboxName). On the resolveSandboxName call — the second get — it
	// installs the ready tracked handle under key, simulating a concurrent caller
	// that wins the race while this GetSandbox is still attaching.
	var getCalls int
	extensionsCS.PrependReactor("get", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		getCalls++
		if getCalls == 2 {
			c.mu.Lock()
			c.registry[key] = tracked
			c.mu.Unlock()
		}
		ga := action.(ktesting.GetAction)
		return true, &extv1beta1.SandboxClaim{
			ObjectMeta: metav1.ObjectMeta{Name: ga.GetName(), Namespace: ga.GetNamespace()},
			Status: extv1beta1.SandboxClaimStatus{
				SandboxStatus: extv1beta1.SandboxStatus{Name: ga.GetName()},
			},
		}, nil
	})

	// Reconnect path: verifySandboxAlive gets a ready sandbox so the redundant
	// handle this GetSandbox builds actually opens — proving adoption happens
	// because a ready handle already exists, not because our own attach failed.
	agentsCS.PrependReactor("get", "sandboxes", func(action ktesting.Action) (bool, runtime.Object, error) {
		ga := action.(ktesting.GetAction)
		return true, readySandbox(ga.GetName()), nil
	})

	// Fail loudly if the shared claim is ever deleted: the buggy Close()-based
	// path in this branch would issue a delete here.
	var deleteCalled bool
	extensionsCS.PrependReactor("delete", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		deleteCalled = true
		return true, nil, nil
	})

	got, err := c.GetSandbox(context.Background(), claimName, "default")
	if err != nil {
		t.Fatalf("GetSandbox: %v", err)
	}

	if got != tracked {
		t.Error("expected the already-tracked handle to be returned, not the redundant one")
	}
	if deleteCalled {
		t.Error("shared claim was deleted; redundant handle must be Disconnect()ed, not Close()d")
	}
	if !tracked.IsReady() {
		t.Error("tracked handle should remain ready after the redundant handle is torn down")
	}

	// The registry must still hold the tracked handle under the shared key.
	c.mu.Lock()
	stillTracked := c.registry[key]
	c.mu.Unlock()
	if stillTracked != tracked {
		t.Error("expected tracked handle to remain registered under the shared key")
	}
}

func TestClient_EnableAutoCleanup_Idempotent(t *testing.T) {
	c, _ := newTestClient(t)

	stop1 := c.EnableAutoCleanup()
	stop2 := c.EnableAutoCleanup() // should be a no-op

	stop1()
	stop2()
}

// Signal cleanup must delete generated-name claims but only disconnect named
// claims, including when the tracked handle came from GetSandbox and so has
// no Options.ClaimName.
func TestClient_SignalCleanup_KeepsNamedClaims(t *testing.T) {
	c, extensionsCS := newTestClient(t)

	var deleted []string
	extensionsCS.PrependReactor("delete", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		deleted = append(deleted, action.(ktesting.DeleteAction).GetName())
		return true, nil, nil
	})

	handles := map[string]*Sandbox{}
	for _, name := range []string{"sandbox-claim-gen", "my-named-claim"} {
		sb := &Sandbox{
			k8s:  c.k8s,
			log:  logr.Discard(),
			opts: c.opts,
			connector: &connector{
				strategy:   &DirectStrategy{URL: "http://fake"},
				httpClient: &http.Client{},
			},
			inflightOps:  &sync.WaitGroup{},
			lifecycleSem: make(chan struct{}, 1),
			owner:        c,
		}
		sb.connector.baseURL = "http://fake"
		sb.claimName = name
		sb.sandboxName = "sb-" + name
		handles[name] = sb
		c.registry[Key{Namespace: "default", ClaimName: name}] = sb
	}
	c.namedClaims[Key{Namespace: "default", ClaimName: "my-named-claim"}] = struct{}{}

	c.closeTracked(context.Background(), true)

	if !reflect.DeepEqual(deleted, []string{"sandbox-claim-gen"}) {
		t.Errorf("deleted claims = %v, want only the generated-name claim", deleted)
	}
	if handles["my-named-claim"].IsReady() {
		t.Error("named claim's handle should be disconnected")
	}
	if len(c.registry) != 0 {
		t.Errorf("expected empty registry, got %d entries", len(c.registry))
	}
}

// A handle created with WithClaimName that opens again after DeleteSandbox
// holds a caller-named claim again, so signal cleanup must keep the claim.
func TestClient_SignalCleanup_KeepsReopenedNamedClaim(t *testing.T) {
	ctx := context.Background()
	const claimName = "named-x"
	c, extensionsCS := newTestClient(t)
	agentsCS := fakeagents.NewClientset()
	c.k8s.AgentsClient = agentsCS.AgentsV1beta1()
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("placeholder"))
	stubClaimCreate(extensionsCS, "")
	sb, err := c.CreateSandbox(ctx, "test-warmpool", "default", WithClaimName(claimName))
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if err := c.DeleteSandbox(ctx, claimName, "default"); err != nil {
		t.Fatalf("DeleteSandbox: %v", err)
	}
	if err := sb.Open(ctx); err != nil {
		t.Fatalf("Open: %v", err)
	}

	c.closeTracked(ctx, true)

	if _, err := extensionsCS.Tracker().Get(claimGVR, "default", claimName); err != nil {
		t.Errorf("signal cleanup deleted the named claim: %v", err)
	}
}

func TestNewClient_RejectsPerSandboxClaimOptions(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts Options
	}{
		{"ClaimName", Options{ClaimName: "my-claim"}},
		{"AdoptExisting", Options{AdoptExisting: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewClient(context.Background(), tc.opts); err == nil || !strings.Contains(err.Error(), "per-sandbox") {
				t.Fatalf("expected per-sandbox rejection, got: %v", err)
			}
		})
	}
}

func TestClient_CreateSandbox_PerCallLifetimeAndTimeout(t *testing.T) {
	c, extensionsCS := newTestClient(t)
	c.opts.ShutdownAfter = time.Hour
	agentsCS := fakeagents.NewClientset()
	c.k8s.AgentsClient = agentsCS.AgentsV1beta1()
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("placeholder"))
	extensionsCS.PrependReactor("get", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		name := action.(ktesting.GetAction).GetName()
		return true, &extv1beta1.SandboxClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Status:     extv1beta1.SandboxClaimStatus{SandboxStatus: extv1beta1.SandboxStatus{Name: name}},
		}, nil
	})
	var created []*extv1beta1.SandboxClaim
	extensionsCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		claim := action.(ktesting.CreateAction).GetObject().(*extv1beta1.SandboxClaim)
		created = append(created, claim)
		return false, nil, nil
	})

	sb, err := c.CreateSandbox(context.Background(), "test-warmpool", "default",
		WithClaimName("no-ttl"), WithShutdownAfter(0), WithSandboxReadyTimeout(7*time.Second))
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if created[0].Spec.Lifecycle != nil {
		t.Errorf("WithShutdownAfter(0) should clear the Client-level lifetime, got %+v", created[0].Spec.Lifecycle)
	}
	if sb.opts.SandboxReadyTimeout != 7*time.Second {
		t.Errorf("SandboxReadyTimeout = %s, want 7s", sb.opts.SandboxReadyTimeout)
	}

	if _, err := c.CreateSandbox(context.Background(), "test-warmpool", "default", WithClaimName("client-ttl")); err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if created[1].Spec.Lifecycle == nil || created[1].Spec.Lifecycle.ShutdownTime == nil {
		t.Error("without WithShutdownAfter the Client-level ShutdownAfter should apply")
	}

	sb, err = c.CreateSandbox(context.Background(), "test-warmpool", "default", WithClaimName("zero-timeout"), WithSandboxReadyTimeout(0))
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if sb.opts.SandboxReadyTimeout != c.opts.SandboxReadyTimeout {
		t.Errorf("WithSandboxReadyTimeout(0): SandboxReadyTimeout = %s, want Client value %s", sb.opts.SandboxReadyTimeout, c.opts.SandboxReadyTimeout)
	}
}

// TestResolveSandboxName_FromClaimStatus verifies the new resolution path.
func TestResolveSandboxName_FromClaimStatus(t *testing.T) {
	agentsCS := fakeagents.NewClientset()
	extensionsCS := fakeextensions.NewClientset()
	k8s := &K8sHelper{
		AgentsClient:     agentsCS.AgentsV1beta1(),
		ExtensionsClient: extensionsCS.ExtensionsV1beta1(),
		Log:              logr.Discard(),
	}

	// Seed claim with sandbox name already resolved.
	extensionsCS.PrependReactor("get", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, &extv1beta1.SandboxClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "my-claim", Namespace: "default"},
			Status: extv1beta1.SandboxClaimStatus{
				SandboxStatus: extv1beta1.SandboxStatus{
					Name: "warm-pool-sandbox-xyz",
				},
			},
		}, nil
	})

	name, err := k8s.resolveSandboxName(context.Background(), "my-claim", "default", "", 5*time.Second, noop.NewTracerProvider().Tracer("test"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if name != "warm-pool-sandbox-xyz" {
		t.Errorf("expected warm-pool-sandbox-xyz, got %s", name)
	}
}

// claimNotReady returns a claim whose Ready condition is False for reason.
func claimNotReady(name, reason string) *extv1beta1.SandboxClaim {
	return &extv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: testClaimUID(name)},
		Status: extv1beta1.SandboxClaimStatus{
			Conditions: []metav1.Condition{{
				Type:    string(sandboxv1beta1.SandboxConditionReady),
				Status:  metav1.ConditionFalse,
				Reason:  reason,
				Message: "detail",
			}},
		},
	}
}

func TestClaimFailure(t *testing.T) {
	for _, tc := range []struct {
		reason string
		want   error
	}{
		{"TemplateNotFound", ErrTemplateNotFound},
		{"WarmPoolNotFound", ErrWarmPoolNotFound},
		{"InvalidMetadata", ErrClaimFailed},
		{"EnvVarsInjectionRejected", ErrClaimFailed},
		{"VolumeClaimTemplatesError", ErrClaimFailed},
		{"ClaimExpired", ErrClaimFailed},
		{"SandboxExpired", ErrClaimFailed},
		{"InvalidConfiguration", ErrClaimFailed},
		{"PodFailed", ErrClaimFailed},
		{"PodSucceeded", ErrClaimFailed},
		// The controller retries these, so waiting can still succeed.
		{"AdoptionPending", nil},
		{"SandboxMissing", nil},
		{"SandboxNotReady", nil},
		{"ReconcilerError", nil},
		// Transient while the Pod is being deleted. The outcome is on Finished.
		{sandboxv1beta1.SandboxReasonPodTerminating, nil},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			err := claimFailure(claimNotReady("c", tc.reason))
			if tc.want == nil {
				if err != nil {
					t.Fatalf("expected no failure, got: %v", err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("expected %v, got: %v", tc.want, err)
			}
		})
	}

	t.Run("no conditions", func(t *testing.T) {
		if err := claimFailure(&extv1beta1.SandboxClaim{}); err != nil {
			t.Fatalf("expected no failure, got: %v", err)
		}
	})
	t.Run("ready", func(t *testing.T) {
		claim := claimNotReady("c", "ClaimExpired")
		claim.Status.Conditions[0].Status = metav1.ConditionTrue
		if err := claimFailure(claim); err != nil {
			t.Fatalf("expected no failure for Ready=True, got: %v", err)
		}
	})
	t.Run("stale generation", func(t *testing.T) {
		claim := claimNotReady("c", "WarmPoolNotFound")
		claim.Generation = 2
		claim.Status.Conditions[0].ObservedGeneration = 1
		if err := claimFailure(claim); err != nil {
			t.Fatalf("expected no failure for a stale condition, got: %v", err)
		}
		claim.Status.Conditions[0].ObservedGeneration = 2
		if err := claimFailure(claim); !errors.Is(err, ErrWarmPoolNotFound) {
			t.Fatalf("expected ErrWarmPoolNotFound for a current condition, got: %v", err)
		}
	})
}

// A claim that can never become ready must fail fast instead of waiting out
// the timeout, whether it is seen by the initial get or by the watch.
func TestResolveSandboxName_FailsFastOnTerminalClaim(t *testing.T) {
	newHelper := func() (*K8sHelper, *fakeextensions.Clientset) {
		extensionsCS := fakeextensions.NewClientset()
		return &K8sHelper{ExtensionsClient: extensionsCS.ExtensionsV1beta1(), Log: logr.Discard()}, extensionsCS
	}
	tracer := noop.NewTracerProvider().Tracer("test")

	t.Run("get", func(t *testing.T) {
		k8s, extensionsCS := newHelper()
		extensionsCS.PrependReactor("get", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
			return true, claimNotReady("c", "WarmPoolNotFound"), nil
		})

		_, err := k8s.resolveSandboxName(context.Background(), "c", "default", "", 5*time.Second, tracer, "test")
		if !errors.Is(err, ErrWarmPoolNotFound) {
			t.Fatalf("expected ErrWarmPoolNotFound, got: %v", err)
		}
	})

	t.Run("watch", func(t *testing.T) {
		k8s, extensionsCS := newHelper()
		extensionsCS.PrependReactor("get", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
			return true, &extv1beta1.SandboxClaim{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default"}}, nil
		})
		fw := watch.NewFake()
		extensionsCS.PrependWatchReactor("sandboxclaims", ktesting.DefaultWatchReactor(fw, nil))
		go fw.Modify(claimNotReady("c", "InvalidMetadata"))

		_, err := k8s.resolveSandboxName(context.Background(), "c", "default", "", 5*time.Second, tracer, "test")
		if !errors.Is(err, ErrClaimFailed) {
			t.Fatalf("expected ErrClaimFailed, got: %v", err)
		}
	})
}

// With a pinned UID, a same-name replacement or a terminating claim must fail
// resolution instead of binding the handle to another claim's sandbox.
func TestResolveSandboxName_PinnedUID(t *testing.T) {
	tracer := noop.NewTracerProvider().Tracer("test")
	resolved := func(uid types.UID, terminating bool) *extv1beta1.SandboxClaim {
		claim := &extv1beta1.SandboxClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default", UID: uid},
			Status:     extv1beta1.SandboxClaimStatus{SandboxStatus: extv1beta1.SandboxStatus{Name: "sb-" + string(uid)}},
		}
		if terminating {
			now := metav1.Now()
			claim.DeletionTimestamp = &now
		}
		return claim
	}

	for _, tc := range []struct {
		name    string
		claim   *extv1beta1.SandboxClaim
		wantErr bool
	}{
		{"same uid resolves", resolved("uid-1", false), false},
		{"replacement fails", resolved("uid-2", false), true},
		{"terminating fails", resolved("uid-1", true), true},
	} {
		for _, path := range []string{"get", "watch"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				extensionsCS := fakeextensions.NewClientset()
				k8s := &K8sHelper{ExtensionsClient: extensionsCS.ExtensionsV1beta1(), Log: logr.Discard()}
				if path == "get" {
					extensionsCS.PrependReactor("get", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
						return true, tc.claim, nil
					})
				} else {
					extensionsCS.PrependReactor("get", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
						return true, &extv1beta1.SandboxClaim{ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default", UID: "uid-1"}}, nil
					})
					fw := watch.NewFake()
					extensionsCS.PrependWatchReactor("sandboxclaims", ktesting.DefaultWatchReactor(fw, nil))
					go fw.Modify(tc.claim)
				}

				name, err := k8s.resolveSandboxName(context.Background(), "c", "default", "uid-1", 5*time.Second, tracer, "test")
				if !tc.wantErr {
					if err != nil || name != "sb-uid-1" {
						t.Fatalf("resolveSandboxName() = %q, %v; want sb-uid-1, nil", name, err)
					}
					return
				}
				if !errors.Is(err, ErrSandboxDeleted) {
					t.Fatalf("expected ErrSandboxDeleted, got name=%q err=%v", name, err)
				}
			})
		}
	}
}

func TestSandboxFailure(t *testing.T) {
	notReady := func(reason string) *sandboxv1beta1.Sandbox {
		return &sandboxv1beta1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{Name: "sb", Generation: 2},
			Status: sandboxv1beta1.SandboxStatus{Conditions: []metav1.Condition{{
				Type:               string(sandboxv1beta1.SandboxConditionReady),
				Status:             metav1.ConditionFalse,
				Reason:             reason,
				ObservedGeneration: 2,
			}}},
		}
	}
	if err := sandboxFailure(notReady("PodFailed")); !errors.Is(err, ErrClaimFailed) {
		t.Fatalf("expected ErrClaimFailed, got: %v", err)
	}
	if err := sandboxFailure(notReady("DependenciesNotReady")); err != nil {
		t.Fatalf("expected no failure for a transient reason, got: %v", err)
	}
	if err := sandboxFailure(notReady(sandboxv1beta1.SandboxReasonPodTerminating)); err != nil {
		t.Fatalf("expected no failure while the Pod is terminating, got: %v", err)
	}
	stale := notReady("PodFailed")
	stale.Status.Conditions[0].ObservedGeneration = 1
	if err := sandboxFailure(stale); err != nil {
		t.Fatalf("expected no failure for a stale condition, got: %v", err)
	}
}

// A Sandbox that can never become ready must fail fast instead of waiting out
// the timeout, whether it is seen by the initial list or by the watch.
func TestWaitForSandboxReady_FailsFastOnTerminalSandbox(t *testing.T) {
	failed := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "target", Namespace: "default"},
		Status: sandboxv1beta1.SandboxStatus{Conditions: []metav1.Condition{{
			Type:   string(sandboxv1beta1.SandboxConditionReady),
			Status: metav1.ConditionFalse,
			Reason: sandboxv1beta1.SandboxReasonPodFailed,
		}}},
	}
	for _, scenario := range []string{"list", "watch"} {
		t.Run(scenario, func(t *testing.T) {
			agentsCS := fakeagents.NewClientset()
			k8s := &K8sHelper{AgentsClient: agentsCS.AgentsV1beta1(), Log: logr.Discard()}
			agentsCS.PrependReactor("list", "sandboxes", func(_ ktesting.Action) (bool, runtime.Object, error) {
				list := &sandboxv1beta1.SandboxList{}
				if scenario == "list" {
					list.Items = append(list.Items, *failed)
				}
				return true, list, nil
			})
			fw := watch.NewRaceFreeFake()
			defer fw.Stop()
			agentsCS.PrependWatchReactor("sandboxes", func(_ ktesting.Action) (bool, watch.Interface, error) {
				fw.Modify(failed)
				return true, fw, nil
			})

			_, err := k8s.waitForSandboxReady(context.Background(), "target", "default", 5*time.Second, 0, "", "", noop.NewTracerProvider().Tracer("test"), "test")
			if !errors.Is(err, ErrClaimFailed) {
				t.Fatalf("expected ErrClaimFailed, got: %v", err)
			}
		})
	}
}

// TestWaitForSandboxReady_UsesSandboxName verifies the ready check uses the
// resolved sandbox name, not the claim name.
func TestWaitForSandboxReady_UsesSandboxName(t *testing.T) {
	agentsCS := fakeagents.NewClientset()
	extensionsCS := fakeextensions.NewClientset()
	k8s := &K8sHelper{
		AgentsClient:     agentsCS.AgentsV1beta1(),
		ExtensionsClient: extensionsCS.ExtensionsV1beta1(),
		Log:              logr.Discard(),
	}

	// Seed a ready sandbox with a name different from the claim.
	agentsCS.PrependReactor("list", "sandboxes", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, &sandboxv1beta1.SandboxList{
			Items: []sandboxv1beta1.Sandbox{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "warm-pool-sandbox-xyz",
						Namespace: "default",
					},
					Status: sandboxv1beta1.SandboxStatus{
						Conditions: []metav1.Condition{
							{Type: string(sandboxv1beta1.SandboxConditionReady), Status: metav1.ConditionTrue},
						},
					},
				},
			},
		}, nil
	})

	state, err := k8s.waitForSandboxReady(context.Background(), "warm-pool-sandbox-xyz", "default", 5*time.Second, 0, "", "", noop.NewTracerProvider().Tracer("test"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if state.SandboxName != "warm-pool-sandbox-xyz" {
		t.Errorf("expected warm-pool-sandbox-xyz, got %s", state.SandboxName)
	}
}

func TestStampClientRequestTime(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)

	t.Run("stamps the key when absent", func(t *testing.T) {
		got := stampClientRequestTime(nil, now)
		if got[clientAnnotation] != "2026-08-05T12:00:00Z" {
			t.Errorf("expected stamped time, got %q", got[clientAnnotation])
		}
	})

	t.Run("preserves a caller-supplied value", func(t *testing.T) {
		caller := "2026-08-05T11:59:00Z"
		got := stampClientRequestTime(map[string]string{clientAnnotation: caller}, now)
		if got[clientAnnotation] != caller {
			t.Errorf("expected caller value %q to be preserved, got %q", caller, got[clientAnnotation])
		}
	})

	t.Run("leaves unrelated annotations intact", func(t *testing.T) {
		got := stampClientRequestTime(map[string]string{"opentelemetry.io/trace-context": "abc"}, now)
		if got["opentelemetry.io/trace-context"] != "abc" {
			t.Errorf("trace-context annotation was clobbered: %v", got)
		}
		if got[clientAnnotation] == "" {
			t.Error("expected client annotation to be stamped alongside existing keys")
		}
	})
}

func TestClient_GetSandbox_ForbiddenIsNotNotFound(t *testing.T) {
	c, extensionsCS := newTestClient(t)
	forbidden := k8serrors.NewForbidden(schema.GroupResource{Group: "extensions.agents.x-k8s.io", Resource: "sandboxclaims"}, "my-claim", errors.New("no RBAC"))
	extensionsCS.PrependReactor("get", "sandboxclaims", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, forbidden
	})

	_, err := c.GetSandbox(context.Background(), "my-claim", "default")
	if err == nil {
		t.Fatal("GetSandbox() succeeded, want error")
	}
	if strings.Contains(err.Error(), "not found") {
		t.Errorf("error says not found for a Forbidden lookup: %v", err)
	}
	if !k8serrors.IsForbidden(err) {
		t.Errorf("error does not wrap the Forbidden error: %v", err)
	}
}
