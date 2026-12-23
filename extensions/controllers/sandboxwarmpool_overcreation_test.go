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

// Regression tests for #1215: SandboxWarmPool over-creates replicas.
//
// The production failure mode: reconcilePool computes
// "toCreate = spec.replicas - len(cachedSandboxes)" from the informer cache,
// which lags the controller's own just-issued creates. Every create event
// re-enqueues the pool (ownership watch), so under load the same pool is
// re-reconciled while the cache still shows the pre-create state, and each
// pass creates toward the target again — ~10x over-creation observed at
// --sandbox-warm-pool-concurrent-workers=1000 (>=5,000 creates for a 500-pod
// target; log-confirmed by tomergee on the issue).
package controllers

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandboxcontrollers "sigs.k8s.io/agent-sandbox/controllers"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	asmetrics "sigs.k8s.io/agent-sandbox/internal/metrics"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
)

// laggingClient wraps the fake client to model an informer cache that has NOT
// yet observed the controller's own writes: sandboxes created through it stay
// invisible to List until catchUp() is called. This reproduces the stale-read
// window in which the #1215 over-creation happens.
type laggingClient struct {
	client.WithWatch

	mu      sync.Mutex
	hidden  map[string]struct{} // namespace/name of creates not yet "cache-visible"
	creates int
}

func newLaggingClient(inner client.WithWatch) *laggingClient {
	return &laggingClient{WithWatch: inner, hidden: map[string]struct{}{}}
}

func (c *laggingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if err := c.WithWatch.Create(ctx, obj, opts...); err != nil {
		return err
	}
	if _, ok := obj.(*sandboxv1beta1.Sandbox); !ok {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.creates++
	c.hidden[obj.GetNamespace()+"/"+obj.GetName()] = struct{}{}
	return nil
}

func (c *laggingClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.WithWatch.List(ctx, list, opts...); err != nil {
		return err
	}
	sl, ok := list.(*sandboxv1beta1.SandboxList)
	if !ok {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.hidden) == 0 {
		return nil
	}
	filtered := sl.Items[:0]
	for _, item := range sl.Items {
		if _, isHidden := c.hidden[item.Namespace+"/"+item.Name]; !isHidden {
			filtered = append(filtered, item)
		}
	}
	sl.Items = filtered
	return nil
}

// catchUp makes all previous creates cache-visible (the informer caught up)
// and returns the keys it revealed.
func (c *laggingClient) catchUp() []types.NamespacedName {
	c.mu.Lock()
	defer c.mu.Unlock()
	revealed := make([]types.NamespacedName, 0, len(c.hidden))
	for key := range c.hidden {
		namespace, name, _ := strings.Cut(key, "/")
		revealed = append(revealed, types.NamespacedName{Namespace: namespace, Name: name})
	}
	c.hidden = map[string]struct{}{}
	return revealed
}

func (c *laggingClient) createCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.creates
}

func newOverCreationFixture(replicas int32) (*extensionsv1beta1.SandboxWarmPool, *extensionsv1beta1.SandboxTemplate) {
	template := createTemplate("default")
	warmPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pool",
			Namespace: "default",
			UID:       "warmpool-uid-1215",
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas:    &replicas,
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{Name: template.Name},
		},
	}
	return warmPool, template
}

// TestReconcilePool_NoOverCreationWithStaleCache is the #1215 repro shape:
// repeated reconciles of the same pool against a List that lags behind the
// controller's own creates.
//
// Repro proof: this test catches the original bug. Verified during
// development by disabling the expectations gate (forcing TryExpectCreations
// to return true): every pass then re-created toward the target off the
// stale list and the test failed with 15 creates for replicas=3 after 5
// reconciles — the exact over-creation mechanism from the issue. With the
// gate in place, total creates == spec.replicas exactly.
func TestReconcilePool_NoOverCreationWithStaleCache(t *testing.T) {
	const replicas = int32(3)
	warmPool, template := newOverCreationFixture(replicas)
	scheme := newTestScheme()
	lc := newLaggingClient(newFakeClient(scheme, template, warmPool))

	r := SandboxWarmPoolReconciler{
		Client:       lc,
		Scheme:       scheme,
		MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
	}
	ctx := context.Background()

	// Reconcile the pool 5 times while the "cache" still reports the
	// pre-create state (models the rapid watch-triggered re-reconciles that
	// amplified the bug at high worker concurrency).
	for range 5 {
		_, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
	}
	require.Equal(t, int(replicas), lc.createCount(),
		"total creates must equal spec.replicas even when List lags behind Creates")

	// The cache catches up and the watch observes the adds (production path:
	// warmPoolSandboxEventHandler.Create). Exercise the real handler so the
	// observation path is covered end to end.
	lc.catchUp()
	created := &sandboxv1beta1.SandboxList{}
	require.NoError(t, lc.List(ctx, created, client.InNamespace(warmPool.Namespace)))
	require.Len(t, created.Items, int(replicas))
	h := &warmPoolSandboxEventHandler{EventHandler: handler.Funcs{}, expectations: r.exp()}
	for i := range created.Items {
		h.Create(ctx, event.CreateEvent{Object: &created.Items[i]}, nil)
	}
	poolKey := types.NamespacedName{Namespace: warmPool.Namespace, Name: warmPool.Name}
	require.True(t, r.exp().SatisfiedExpectations(poolKey),
		"watch-observed adds must satisfy the recorded expectations")

	// Further reconciles are steady-state: no additional creates.
	for range 3 {
		_, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
	}
	require.Equal(t, int(replicas), lc.createCount(), "steady state must not create more sandboxes")
	require.Equal(t, replicas, warmPool.Status.Replicas)
}

// TestReconcilePool_AddEventBetweenListAndGateDoesNotDuplicateCreate: the add
// event for one pass's create lands between the next pass's List and its
// expectations gate, so the gate reads satisfied while the List still lacks
// the new member.
func TestReconcilePool_AddEventBetweenListAndGateDoesNotDuplicateCreate(t *testing.T) {
	const replicas = int32(1)
	warmPool, template := newOverCreationFixture(replicas)
	scheme := newTestScheme()
	lc := newLaggingClient(newFakeClient(scheme, template, warmPool))

	var h *warmPoolSandboxEventHandler
	// The List hook returns the lagging snapshot (own creates hidden), then
	// lets the informer catch up and deliver those creates' add events through
	// the real handler before reconcilePool reaches its gate.
	c := interceptor.NewClient(lc, interceptor.Funcs{
		List: func(ctx context.Context, inner client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := inner.List(ctx, list, opts...); err != nil {
				return err
			}
			for _, key := range lc.catchUp() {
				sb := &sandboxv1beta1.Sandbox{}
				if err := inner.Get(ctx, key, sb); err != nil {
					return err
				}
				h.Create(ctx, event.CreateEvent{Object: sb}, nil)
			}
			return nil
		},
	})
	r := SandboxWarmPoolReconciler{Client: c, Scheme: scheme, MaxBatchSize: sandboxCreateDeleteMaxBatchSize}
	h = &warmPoolSandboxEventHandler{EventHandler: handler.Funcs{}, expectations: r.exp()}
	ctx := context.Background()

	// Pass 1: empty pool, one create.
	_, err := r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.Equal(t, 1, lc.createCount())

	// Pass 2: the List misses the new member, and its add event lands right
	// after the List.
	_, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.Equal(t, int(replicas), lc.createCount(),
		"a pass whose List predates the add event must not create again")
}

// TestReconcilePool_NoOverCreationConcurrent asserts the create gate is
// atomic under truly parallel reconciles of the same pool (run with -race).
func TestReconcilePool_NoOverCreationConcurrent(t *testing.T) {
	const replicas = int32(3)
	warmPool, template := newOverCreationFixture(replicas)
	scheme := newTestScheme()
	lc := newLaggingClient(newFakeClient(scheme, template, warmPool))

	r := SandboxWarmPoolReconciler{
		Client:       lc,
		Scheme:       scheme,
		MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
	}
	ctx := context.Background()

	const goroutines = 8
	var wg sync.WaitGroup
	errs := make([]error, goroutines)
	start := make(chan struct{})
	for i := range goroutines {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			<-start
			// Each reconcile works on its own copy, as real reconciles do
			// (each Reconcile call Gets a fresh object).
			_, errs[n] = r.reconcilePool(ctx, warmPool.DeepCopy())
		}(i)
	}
	close(start)
	wg.Wait()

	for _, err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, int(replicas), lc.createCount(),
		"concurrent reconciles of the same pool must not over-create")
}

// TestReconcilePool_TerminatingCountsAgainstTarget: a pool-owned sandbox that
// is terminating (deletionTimestamp set, still present) no longer counts as
// active, but it still occupies capacity — the create path must count it
// against spec.replicas instead of racing a replacement into the cluster
// while the delete drains (#1215 delete-lag ballooning).
func TestReconcilePool_TerminatingCountsAgainstTarget(t *testing.T) {
	const poolName = "test-pool"
	const poolNamespace = "default"
	replicas := int32(2)
	template := createTemplate(poolNamespace)
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	warmPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      poolName,
			Namespace: poolNamespace,
			UID:       "warmpool-uid-1215",
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas:    &replicas,
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{Name: template.Name},
		},
	}

	ownedBy := func(sb *sandboxv1beta1.Sandbox, uid types.UID) *sandboxv1beta1.Sandbox {
		controller := true
		sb.UID = uid
		sb.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       "SandboxWarmPool",
			Name:       poolName,
			UID:        warmPool.UID,
			Controller: &controller,
		}}
		return sb
	}

	active := ownedBy(createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-active"), "uid-active")
	terminating := ownedBy(createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-terminating"), "uid-terminating")
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	// A finalizer keeps the fake object present-while-terminating, like a
	// real sandbox draining behind its finalizer.
	terminating.Finalizers = []string{"test.agents.x-k8s.io/drain"}

	scheme := newTestScheme()
	lc := newLaggingClient(newFakeClient(scheme, template, warmPool, active, terminating))
	r := SandboxWarmPoolReconciler{
		Client:       lc,
		Scheme:       scheme,
		MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
	}
	ctx := context.Background()

	_, err := r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)

	// Population = 1 active + 1 terminating = spec.replicas: no create.
	// (The old code excluded terminating sandboxes entirely and would have
	// created a replacement here, ballooning the population to 3.)
	require.Equal(t, 0, lc.createCount(),
		"terminating sandbox must count against the create target while still present")
	// Terminating sandboxes are excluded from status accounting.
	require.Equal(t, int32(1), warmPool.Status.Replicas)

	// Once the terminating sandbox is fully gone, the replacement is created.
	terminating.Finalizers = nil
	require.NoError(t, lc.Update(ctx, terminating))
	require.NoError(t, client.IgnoreNotFound(lc.Delete(ctx, terminating)))

	_, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.Equal(t, 1, lc.createCount(), "replacement is created once the terminating sandbox is gone")
}

// TestReconcilePool_OrphanTerminatingCountsAgainstTarget verifies that an
// orphan that is already terminating still blocks replacement creation. It
// occupies capacity, but must not enter the owned active set.
func TestReconcilePool_OrphanTerminatingCountsAgainstTarget(t *testing.T) {
	const poolName = "test-pool"
	const poolNamespace = "default"
	replicas := int32(1)
	template := createTemplate(poolNamespace)
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	warmPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      poolName,
			Namespace: poolNamespace,
			UID:       "warmpool-uid",
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas:    &replicas,
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{Name: template.Name},
		},
	}
	orphan := createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-terminating")
	orphan.UID = "uid-terminating"
	orphan.Finalizers = []string{"test.agents.x-k8s.io/drain"}
	now := metav1.Now()
	orphan.DeletionTimestamp = &now

	scheme := newTestScheme()
	fakeClient := newFakeClient(scheme, template, warmPool, orphan)
	r := &SandboxWarmPoolReconciler{
		Client:       fakeClient,
		Scheme:       scheme,
		MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
	}
	poolKey := types.NamespacedName{Namespace: poolNamespace, Name: poolName}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: poolKey})
	require.NoError(t, err)
	require.True(t, r.exp().SatisfiedExpectations(poolKey))

	var sandboxes sandboxv1beta1.SandboxList
	require.NoError(t, r.List(context.Background(), &sandboxes, client.InNamespace(poolNamespace)))
	require.Len(t, sandboxes.Items, 1, "terminating orphan must remain counted against the replica target")

	var updated extensionsv1beta1.SandboxWarmPool
	require.NoError(t, r.Get(context.Background(), poolKey, &updated))
	require.Zero(t, updated.Status.Replicas, "terminating orphan must not count as an active owned replica")
	require.Zero(t, updated.Status.ReadyReplicas)
}

// nextEvent returns the next event recorded by recorder, or "" if none is pending.
func nextEvent(recorder *events.FakeRecorder) string {
	select {
	case e := <-recorder.Events:
		return e
	default:
		return ""
	}
}

// TestReconcilePool_FailedMemberMutationKeepsPopulation covers the accounting
// boundary between observing a pool member and successfully mutating it. A
// failed Update or Delete does not remove the Sandbox from the cluster or free
// its capacity, so it must remain in the population used by the create gate.
// Only owned members may enter active status or deletion paths.
func TestReconcilePool_FailedMemberMutationKeepsPopulation(t *testing.T) {
	const (
		poolName  = "test-pool"
		namespace = "default"
	)
	replicas := int32(1)
	template := createTemplate(namespace)
	scheme := newTestScheme()
	poolNameHash := sandboxcontrollers.NameHash(poolName)
	operationErr := errors.New("injected sandbox mutation failure")

	newWarmPool := func(staleDelete bool) *extensionsv1beta1.SandboxWarmPool {
		warmPool := &extensionsv1beta1.SandboxWarmPool{
			ObjectMeta: metav1.ObjectMeta{
				Name:      poolName,
				Namespace: namespace,
				UID:       "warmpool-uid",
			},
			Spec: extensionsv1beta1.SandboxWarmPoolSpec{
				Replicas:    &replicas,
				TemplateRef: extensionsv1beta1.SandboxTemplateRef{Name: template.Name},
			},
		}
		if staleDelete {
			warmPool.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
				Type: extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType,
			}
		}
		return warmPool
	}
	newSandbox := func(controlledByPool, staleDelete bool) *sandboxv1beta1.Sandbox {
		sb := createPoolSandbox(poolName, namespace, poolNameHash, template, "-existing")
		sb.UID = "sandbox-uid"
		sb.Status.Conditions = []metav1.Condition{{
			Type:   string(sandboxv1beta1.SandboxConditionReady),
			Status: metav1.ConditionTrue,
		}}
		if controlledByPool {
			sb.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: extensionsv1beta1.GroupVersion.String(),
				Kind:       extensionsv1beta1.SandboxWarmPoolKind,
				Name:       poolName,
				UID:        "warmpool-uid",
				Controller: new(true),
			}}
		}
		if staleDelete {
			sb.Labels[sandboxTemplateRefHash] = "stale-template-hash"
		}
		return sb
	}

	testCases := []struct {
		name               string
		controlledByPool   bool
		staleDelete        bool
		wantStatusReplicas int32
		wantReadyReplicas  int32
		failureDoc         string
	}{
		{
			name:               "launch type label update fails",
			controlledByPool:   true,
			wantStatusReplicas: 1,
			wantReadyReplicas:  1,
			failureDoc:         "controlled pool members must survive a failed launch type normalization update",
		},
		{
			name:             "orphan adoption update fails",
			controlledByPool: false,
			failureDoc:       "orphaned pool members must remain part of the population when adoption fails",
		},
		{
			name:               "controlled stale member delete fails",
			controlledByPool:   true,
			staleDelete:        true,
			wantStatusReplicas: 1,
			wantReadyReplicas:  1,
			failureDoc:         "controlled stale pool members must remain part of the population when cleanup fails",
		},
		{
			name:             "orphan stale member delete fails",
			controlledByPool: false,
			staleDelete:      true,
			failureDoc:       "orphan stale pool members must remain capacity-only when cleanup fails",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			warmPool := newWarmPool(tc.staleDelete)
			existing := newSandbox(tc.controlledByPool, tc.staleDelete)
			poolKey := types.NamespacedName{Namespace: namespace, Name: poolName}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&extensionsv1beta1.SandboxWarmPool{}).
				WithIndex(&sandboxv1beta1.Sandbox{}, sandboxWarmPoolLabelIndex, sandboxWarmPoolLabelIndexer).
				WithIndex(&extensionsv1beta1.SandboxWarmPool{}, extensionsv1beta1.TemplateRefField, sandboxTemplateRefNameIndexer).
				WithRuntimeObjects(warmPool, template, existing).
				WithInterceptorFuncs(interceptor.Funcs{
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						if !tc.staleDelete {
							if _, ok := obj.(*sandboxv1beta1.Sandbox); ok {
								return operationErr
							}
						}
						return c.Update(ctx, obj, opts...)
					},
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						if tc.staleDelete {
							if _, ok := obj.(*sandboxv1beta1.Sandbox); ok {
								return operationErr
							}
						}
						return c.Delete(ctx, obj, opts...)
					},
				}).
				Build()

			r := &SandboxWarmPoolReconciler{
				Client:       fakeClient,
				Scheme:       scheme,
				MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			}

			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: poolKey})
			require.ErrorIs(t, err, operationErr)
			require.True(t, r.exp().SatisfiedExpectations(poolKey),
				"failed mutations must not leave a deletion expectation for an orphan")

			var sandboxes sandboxv1beta1.SandboxList
			require.NoError(t, r.List(ctx, &sandboxes, client.InNamespace(namespace)))
			poolMembers := 0
			for i := range sandboxes.Items {
				if sandboxes.Items[i].Labels[warmPoolSandboxLabel] == poolNameHash {
					poolMembers++
				}
			}
			require.Equal(t, int(replicas), poolMembers, tc.failureDoc)

			var updated extensionsv1beta1.SandboxWarmPool
			require.NoError(t, r.Get(ctx, poolKey, &updated))
			require.Equal(t, tc.wantStatusReplicas, updated.Status.Replicas,
				"only owned active members may count in status.replicas")
			require.Equal(t, tc.wantReadyReplicas, updated.Status.ReadyReplicas,
				"only owned active members may count in status.readyReplicas")
		})
	}
}

func TestReconcilePool_RoutingConflictDoesNotEvictReadyMember(t *testing.T) {
	for _, kind := range []string{"service", "pod"} {
		t.Run(kind, func(t *testing.T) {
			template := createTemplate("default")
			template.Spec.Service = new(true)
			pool := &extensionsv1beta1.SandboxWarmPool{
				ObjectMeta: metav1.ObjectMeta{Name: "conflict-pool", Namespace: "default", UID: "pool-uid"},
				Spec: extensionsv1beta1.SandboxWarmPoolSpec{
					Replicas: new(int32(1)), TemplateRef: extensionsv1beta1.SandboxTemplateRef{Name: template.Name},
				},
			}
			sb := createPoolSandbox(pool.Name, pool.Namespace, sandboxcontrollers.NameHash(pool.Name), template, "-old")
			sb.UID = "sandbox-uid"
			sb.Spec.Service = new(true)
			sb.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
			sb.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: extensionsv1beta1.GroupVersion.String(), Kind: "SandboxWarmPool",
				Name: pool.Name, UID: pool.UID, Controller: new(true),
			}}
			sb.Status.Conditions = []metav1.Condition{
				{Type: "Ready", Status: metav1.ConditionTrue, Reason: sandboxv1beta1.SandboxReasonDependenciesReady,
					LastTransitionTime: sb.CreationTimestamp},
				{Type: "PodScheduled", Status: metav1.ConditionTrue, Reason: sandboxv1beta1.SandboxReasonPodScheduled,
					LastTransitionTime: sb.CreationTimestamp},
			}
			owner := metav1.OwnerReference{
				APIVersion: sandboxv1beta1.GroupVersion.String(), Kind: "Sandbox",
				Name: sb.Name, UID: sb.UID, Controller: new(true),
			}
			hash := sandboxcontrollers.NameHash(sb.Name)
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: sb.Name, Namespace: sb.Namespace, UID: "pod-uid",
					Labels: map[string]string{sandboxv1beta1.SandboxNameHashLabel: hash}, OwnerReferences: []metav1.OwnerReference{owner},
				},
				Spec: corev1.PodSpec{NodeName: "node-1", Containers: []corev1.Container{{Name: "test-container", Image: "test-image"}}},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning, PodIPs: []corev1.PodIP{{IP: "10.0.0.9"}},
					Conditions: []corev1.PodCondition{
						{Type: corev1.PodReady, Status: corev1.ConditionTrue},
						{Type: corev1.PodScheduled, Status: corev1.ConditionTrue},
					},
				},
			}
			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: sb.Name, Namespace: sb.Namespace, OwnerReferences: []metav1.OwnerReference{owner}},
				Spec:       corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone, Selector: map[string]string{sandboxv1beta1.SandboxNameHashLabel: hash}},
			}
			scheme := newTestScheme()
			cl := fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(&sandboxv1beta1.Sandbox{}, &extensionsv1beta1.SandboxWarmPool{}).
				WithIndex(&sandboxv1beta1.Sandbox{}, sandboxWarmPoolLabelIndex, sandboxWarmPoolLabelIndexer).
				WithIndex(&corev1.Pod{}, ".metadata.labels["+sandboxv1beta1.SandboxNameHashLabel+"]", func(obj client.Object) []string {
					return []string{obj.GetLabels()[sandboxv1beta1.SandboxNameHashLabel]}
				}).
				WithObjects(template, pool, sb, pod, service).Build()
			var cachedPod *corev1.Pod
			var cachedService *corev1.Service
			stale := false
			cachedClient := interceptor.NewClient(cl, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					switch obj := obj.(type) {
					case *corev1.Pod:
						if stale && kind == "pod" {
							cachedPod.DeepCopyInto(obj)
							return nil
						}
						if err := c.Get(ctx, key, obj, opts...); err != nil {
							return err
						}
						cachedPod = obj.DeepCopy()
						return nil
					case *corev1.Service:
						if stale && kind == "service" {
							cachedService.DeepCopyInto(obj)
							return nil
						}
						if err := c.Get(ctx, key, obj, opts...); err != nil {
							return err
						}
						cachedService = obj.DeepCopy()
						return nil
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			core := sandboxcontrollers.SandboxReconciler{
				Client: cachedClient, Scheme: scheme, Tracer: asmetrics.NewNoOp(), ClusterDomain: "cluster.local",
			}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)}
			_, err := core.Reconcile(t.Context(), req)
			require.NoError(t, err)
			before := &sandboxv1beta1.Sandbox{}
			require.NoError(t, cl.Get(t.Context(), req.NamespacedName, before))
			stale = true
			warm := SandboxWarmPoolReconciler{
				Client: cl, Scheme: scheme, MaxBatchSize: 1, Recorder: events.NewFakeRecorder(20),
			}
			for range 3 {
				_, err = core.Reconcile(t.Context(), req)
				require.True(t, k8serrors.IsConflict(err), "stale routing write must retry: %v", err)
				_, err = warm.reconcilePool(t.Context(), pool)
				require.NoError(t, err)
				after := &sandboxv1beta1.Sandbox{}
				require.NoError(t, cl.Get(t.Context(), req.NamespacedName, after), "routing conflict must not cause stuck-member deletion")
				require.Equal(t, before.Status, after.Status)
				require.Equal(t, int32(1), pool.Status.ReadyReplicas)
			}
		})
	}
}

// TestReconcilePool_UnschedulableStuckGC: a non-Ready sandbox past the
// readiness grace period whose backing pod is unschedulable must be HELD, not
// deleted — deleting it would just create an equally unschedulable
// replacement in an unbounded loop (#1215). A genuinely stuck sandbox (pod
// scheduled or missing) is still replaced as before.
func TestReconcilePool_UnschedulableStuckGC(t *testing.T) {
	const poolName = "test-pool"
	const poolNamespace = "default"
	replicas := int32(1)
	template := createTemplate(poolNamespace)
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	newPool := func() *extensionsv1beta1.SandboxWarmPool {
		return &extensionsv1beta1.SandboxWarmPool{
			ObjectMeta: metav1.ObjectMeta{
				Name:      poolName,
				Namespace: poolNamespace,
				UID:       "warmpool-uid-1215",
			},
			Spec: extensionsv1beta1.SandboxWarmPoolSpec{
				Replicas:    &replicas,
				TemplateRef: extensionsv1beta1.SandboxTemplateRef{Name: template.Name},
			},
		}
	}

	agedSandbox := func(suffix string) *sandboxv1beta1.Sandbox {
		sb := createPoolSandbox(poolName, poolNamespace, poolNameHash, template, suffix)
		sb.UID = types.UID("uid" + suffix)
		sb.CreationTimestamp = metav1.Time{Time: time.Now().Add(-10 * time.Minute)}
		sb.Status.Conditions = []metav1.Condition{{
			Type:   string(sandboxv1beta1.SandboxConditionReady),
			Status: metav1.ConditionFalse,
		}}
		controller := true
		sb.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       "SandboxWarmPool",
			Name:       poolName,
			UID:        "warmpool-uid-1215",
			Controller: &controller,
		}}
		return sb
	}

	// withPodScheduled appends the mirrored PodScheduled condition the sandbox
	// controller copies off the backing Pod. The pool now reads this instead of
	// fetching the Pod, so the signal belongs on the Sandbox.
	withPodScheduled := func(sb *sandboxv1beta1.Sandbox, status metav1.ConditionStatus, reason string) *sandboxv1beta1.Sandbox {
		sb.Status.Conditions = append(sb.Status.Conditions, metav1.Condition{
			Type:               string(sandboxv1beta1.SandboxConditionPodScheduled),
			Status:             status,
			Reason:             reason,
			LastTransitionTime: metav1.Now(),
		})
		return sb
	}

	t.Run("unschedulable sandbox is held, not replaced", func(t *testing.T) {
		warmPool := newPool()
		sb := withPodScheduled(agedSandbox("-unsched"), metav1.ConditionFalse, corev1.PodReasonUnschedulable)

		recorder := events.NewFakeRecorder(16)
		lc := newLaggingClient(newFakeClient(newTestScheme(), template, warmPool, sb))
		r := SandboxWarmPoolReconciler{
			Client:       lc,
			Scheme:       newTestScheme(),
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			Recorder:     recorder,
		}
		ctx := context.Background()

		requeueAfter, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)

		// Held: still present, no replacement created, rate-limited requeue.
		got := &sandboxv1beta1.Sandbox{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: poolNamespace, Name: sb.Name}, got))
		require.Equal(t, 0, lc.createCount(), "no replacement may be created for an unschedulable sandbox")
		require.Equal(t, DefaultUnschedulableRecheckInterval, requeueAfter)
		// It still counts as a (non-ready) replica.
		require.Equal(t, replicas, warmPool.Status.Replicas)
		require.Equal(t, int32(0), warmPool.Status.ReadyReplicas)

		// Not-progressing surfaced as a Warning event, exactly once across
		// repeated reconciles in the same state.
		select {
		case e := <-recorder.Events:
			require.Contains(t, e, reasonWarmPoolNotProgressing)
			require.Contains(t, e, corev1.EventTypeWarning)
		default:
			t.Fatal("expected a WarmPoolNotProgressing event")
		}
		_, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		select {
		case e := <-recorder.Events:
			t.Fatalf("unexpected duplicate event while state is unchanged: %s", e)
		default:
		}

		// Capacity frees up: the pod schedules and the sandbox goes Ready. The
		// mirrored PodScheduled flips to True in the same pass, so the hold
		// clears and a WarmPoolProgressing event is emitted.
		got.Status.Conditions = []metav1.Condition{
			{
				Type:   string(sandboxv1beta1.SandboxConditionReady),
				Status: metav1.ConditionTrue,
			},
			{
				Type:               string(sandboxv1beta1.SandboxConditionPodScheduled),
				Status:             metav1.ConditionTrue,
				Reason:             sandboxv1beta1.SandboxReasonPodScheduled,
				LastTransitionTime: metav1.Now(),
			},
		}
		// Plain Update: the fake client only registers a status subresource
		// for SandboxWarmPool, so sandbox status is part of the main object.
		require.NoError(t, r.Update(ctx, got))
		requeueAfter, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeueAfter)
		require.Equal(t, replicas, warmPool.Status.ReadyReplicas)
		select {
		case e := <-recorder.Events:
			require.Contains(t, e, reasonWarmPoolProgressing)
			require.Contains(t, e, corev1.EventTypeNormal)
		default:
			t.Fatal("expected a WarmPoolProgressing event once progress resumes")
		}
	})

	t.Run("genuinely stuck sandbox (pod scheduled) is still replaced", func(t *testing.T) {
		warmPool := newPool()
		// The pod scheduled fine; the sandbox is stuck for some other reason.
		sb := withPodScheduled(agedSandbox("-stuck"), metav1.ConditionTrue, sandboxv1beta1.SandboxReasonPodScheduled)
		// Scheduled after creation, but longer ago than the grace period.
		sb.Status.Conditions[len(sb.Status.Conditions)-1].LastTransitionTime = metav1.NewTime(time.Now().Add(-8 * time.Minute))

		lc := newLaggingClient(newFakeClient(newTestScheme(), template, warmPool, sb))
		r := SandboxWarmPoolReconciler{
			Client:       lc,
			Scheme:       newTestScheme(),
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
		}
		ctx := context.Background()

		// Pass 1 deletes the stuck sandbox; pass 2 (deletion observed by the
		// watch) creates the replacement.
		_, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		err = r.Get(ctx, types.NamespacedName{Namespace: poolNamespace, Name: sb.Name}, &sandboxv1beta1.Sandbox{})
		require.True(t, client.IgnoreNotFound(err) == nil && err != nil, "stuck sandbox should be deleted")

		h := &warmPoolSandboxEventHandler{EventHandler: handler.Funcs{}, expectations: r.exp()}
		h.Delete(ctx, event.DeleteEvent{Object: sb}, nil)

		_, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Equal(t, 1, lc.createCount(), "stuck (non-unschedulable) sandbox is replaced")
	})

	t.Run("stuck sandbox with missing pod is still replaced", func(t *testing.T) {
		warmPool := newPool()
		sb := withPodScheduled(agedSandbox("-nopod"), metav1.ConditionFalse, sandboxv1beta1.SandboxReasonPodAbsent)

		lc := newLaggingClient(newFakeClient(newTestScheme(), template, warmPool, sb))
		r := SandboxWarmPoolReconciler{
			Client:       lc,
			Scheme:       newTestScheme(),
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
		}
		ctx := context.Background()

		_, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		err = r.Get(ctx, types.NamespacedName{Namespace: poolNamespace, Name: sb.Name}, &sandboxv1beta1.Sandbox{})
		require.True(t, client.IgnoreNotFound(err) == nil && err != nil, "sandbox without a pod should be deleted")
	})

	t.Run("held sandbox gets a fresh grace once scheduled", func(t *testing.T) {
		warmPool := newPool()
		// Created well past the grace period, scheduled just now, not Ready yet.
		sb := withPodScheduled(agedSandbox("-held"), metav1.ConditionTrue, sandboxv1beta1.SandboxReasonPodScheduled)

		lc := newLaggingClient(newFakeClient(newTestScheme(), template, warmPool, sb))
		r := SandboxWarmPoolReconciler{
			Client:       lc,
			Scheme:       newTestScheme(),
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
		}
		ctx := context.Background()

		requeueAfter, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: poolNamespace, Name: sb.Name}, &sandboxv1beta1.Sandbox{}),
			"a just-scheduled sandbox must not be deleted as stuck")
		require.Positive(t, requeueAfter, "the post-grace evaluation must be self-scheduled")
	})

	t.Run("scheduling-gated sandbox is held, not replaced", func(t *testing.T) {
		warmPool := newPool()
		sb := withPodScheduled(agedSandbox("-gated"), metav1.ConditionFalse, corev1.PodReasonSchedulingGated)

		recorder := events.NewFakeRecorder(16)
		lc := newLaggingClient(newFakeClient(newTestScheme(), template, warmPool, sb))
		r := SandboxWarmPoolReconciler{
			Client:       lc,
			Scheme:       newTestScheme(),
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			Recorder:     recorder,
		}
		ctx := context.Background()

		requeueAfter, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: poolNamespace, Name: sb.Name}, &sandboxv1beta1.Sandbox{}),
			"a gated sandbox must not be deleted as stuck")
		require.Equal(t, 0, lc.createCount(), "no replacement may be created for a gated sandbox")
		require.Equal(t, DefaultUnschedulableRecheckInterval, requeueAfter)
		require.Equal(t, replicas, warmPool.Status.Replicas)
		_, message := notProgressingSignal(0, 1, replicas, DefaultWarmPoolReadinessGracePeriod)
		require.Equal(t, corev1.EventTypeWarning+" "+reasonWarmPoolNotProgressing+" "+message, nextEvent(recorder))
	})

	// Once its gate is removed, a Pod may still find no capacity. Unlike
	// client-go, FakeRecorder does not fold same-action events, so check the
	// action.
	t.Run("a change of hold cause is reported again", func(t *testing.T) {
		warmPool := newPool()
		sb := withPodScheduled(agedSandbox("-switch"), metav1.ConditionFalse, corev1.PodReasonSchedulingGated)
		key := types.NamespacedName{Namespace: poolNamespace, Name: sb.Name}

		recorder := events.NewFakeRecorder(16)
		recorder.Verbose = true
		lc := newLaggingClient(newFakeClient(newTestScheme(), template, warmPool, sb))
		r := SandboxWarmPoolReconciler{
			Client:       lc,
			Scheme:       newTestScheme(),
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			Recorder:     recorder,
		}
		ctx := context.Background()

		_, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Contains(t, nextEvent(recorder), corev1.EventTypeWarning+" "+reasonWarmPoolNotProgressing+" HoldingSchedulingGated ")

		got := &sandboxv1beta1.Sandbox{}
		require.NoError(t, r.Get(ctx, key, got))
		for i := range got.Status.Conditions {
			if got.Status.Conditions[i].Type == string(sandboxv1beta1.SandboxConditionPodScheduled) {
				got.Status.Conditions[i].Reason = corev1.PodReasonUnschedulable
			}
		}
		require.NoError(t, r.Update(ctx, got))
		_, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Contains(t, nextEvent(recorder), corev1.EventTypeWarning+" "+reasonWarmPoolNotProgressing+" HoldingUnschedulable ")

		_, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Empty(t, nextEvent(recorder), "no duplicate event while the cause is unchanged")
	})

	// A terminating sandbox keeps its last mirrored PodScheduled condition until
	// the sandbox controller observes the Pod's absence, so a stale Unschedulable
	// must not hold a pool slot on an object that is already going away.
	t.Run("terminating sandbox with a stale unschedulable condition is not held", func(t *testing.T) {
		sb := withPodScheduled(agedSandbox("-terminating"), metav1.ConditionFalse, corev1.PodReasonUnschedulable)
		now := metav1.Now()
		sb.DeletionTimestamp = &now
		sb.Finalizers = []string{"agents.x-k8s.io/test-hold"}

		require.False(t, isSandboxPodUnschedulable(sb),
			"a terminating sandbox must not be treated as unschedulable-and-held")
	})
}

// TestSandboxPodHoldPredicates pins the decision table of the mirrored-condition
// reads directly, independent of reconcilePool. PodScheduled=False with reason
// Unschedulable or SchedulingGated is a hold signal, and each reason belongs to
// exactly one predicate so a held member is counted once. False with reason
// PodAbsent and an Unknown status are the shapes the mirror uses for "Pod absent"
// and "Pod state unknown", so both fall through to the stuck-sandbox path, as do
// any other False reason and a missing condition.
func TestSandboxPodHoldPredicates(t *testing.T) {
	deleting := metav1.Now()

	cond := func(status metav1.ConditionStatus, reason string) []metav1.Condition {
		return []metav1.Condition{{
			Type:               string(sandboxv1beta1.SandboxConditionPodScheduled),
			Status:             status,
			Reason:             reason,
			LastTransitionTime: metav1.Now(),
		}}
	}

	tests := []struct {
		name              string
		conditions        []metav1.Condition
		deleting          bool
		wantUnschedulable bool
		wantGated         bool
	}{
		{
			name:       "no PodScheduled condition (sandbox controller predates the mirror)",
			conditions: nil,
		},
		{
			name:       "False/PodAbsent (Pod confirmed absent)",
			conditions: cond(metav1.ConditionFalse, sandboxv1beta1.SandboxReasonPodAbsent),
		},
		{
			name:       "other conditions but no PodScheduled",
			conditions: []metav1.Condition{{Type: string(sandboxv1beta1.SandboxConditionReady), Status: metav1.ConditionFalse, Reason: "NotReady", LastTransitionTime: metav1.Now()}},
		},
		{
			name:       "Unknown (transient Pod lookup failure)",
			conditions: cond(metav1.ConditionUnknown, sandboxv1beta1.SandboxReasonPodSchedulingUnknown),
		},
		{
			name:       "True/PodScheduled (scheduled fine; stuck for another reason)",
			conditions: cond(metav1.ConditionTrue, sandboxv1beta1.SandboxReasonPodScheduled),
		},
		{
			name:       "False/PodTerminating (backing Pod is terminating)",
			conditions: cond(metav1.ConditionFalse, sandboxv1beta1.SandboxReasonPodTerminating),
		},
		{
			name:              "False/Unschedulable (waiting on capacity)",
			conditions:        cond(metav1.ConditionFalse, corev1.PodReasonUnschedulable),
			wantUnschedulable: true,
		},
		{
			name:       "False/SchedulingGated (waiting on its gate owner)",
			conditions: cond(metav1.ConditionFalse, corev1.PodReasonSchedulingGated),
			wantGated:  true,
		},
		{
			name:       "False/SchedulerError (any other reason)",
			conditions: cond(metav1.ConditionFalse, corev1.PodReasonSchedulerError),
		},
		{
			name:       "deleting sandbox with a stale False/Unschedulable",
			conditions: cond(metav1.ConditionFalse, corev1.PodReasonUnschedulable),
			deleting:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sb := &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "sb", Namespace: "default"},
				Status:     sandboxv1beta1.SandboxStatus{Conditions: tc.conditions},
			}
			if tc.deleting {
				sb.DeletionTimestamp = &deleting
				sb.Finalizers = []string{"agents.x-k8s.io/test-hold"}
			}
			require.Equal(t, tc.wantUnschedulable, isSandboxPodUnschedulable(sb), "isSandboxPodUnschedulable")
			require.Equal(t, tc.wantGated, isSandboxPodSchedulingGated(sb), "isSandboxPodSchedulingGated")
		})
	}
}

// TestReadinessGraceStart pins when a pool member's readiness grace period
// starts: at creation, or when its Pod was scheduled if that is later.
func TestReadinessGraceStart(t *testing.T) {
	created := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	scheduled := created.Add(7 * time.Minute)
	podScheduled := func(status metav1.ConditionStatus, at time.Time) []metav1.Condition {
		return []metav1.Condition{{
			Type:               string(sandboxv1beta1.SandboxConditionPodScheduled),
			Status:             status,
			Reason:             "Test",
			LastTransitionTime: metav1.NewTime(at),
		}}
	}

	tests := []struct {
		name       string
		conditions []metav1.Condition
		want       time.Time
	}{
		{name: "no PodScheduled condition", conditions: nil, want: created},
		{name: "scheduled after creation", conditions: podScheduled(metav1.ConditionTrue, scheduled), want: scheduled},
		{name: "scheduled transition before creation", conditions: podScheduled(metav1.ConditionTrue, created.Add(-time.Minute)), want: created},
		{name: "scheduling state unknown after creation", conditions: podScheduled(metav1.ConditionUnknown, scheduled), want: scheduled},
		{name: "not scheduled", conditions: podScheduled(metav1.ConditionFalse, scheduled), want: created},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sb := &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(created)},
				Status:     sandboxv1beta1.SandboxStatus{Conditions: tc.conditions},
			}
			got := readinessGraceStart(sb)
			require.True(t, tc.want.Equal(got), "got %v, want %v", got, tc.want)
		})
	}
}

// TestNotProgressingSignal pins the not-progressing cause and message for each
// kind of hold.
func TestNotProgressingSignal(t *testing.T) {
	tests := []struct {
		name          string
		unschedulable int32
		gated         int32
		wantCause     string
		wantMessage   string
	}{
		{name: "nothing held"},
		{
			name:          "unschedulable only",
			unschedulable: 2,
			wantCause:     "HoldingUnschedulable",
			wantMessage:   "2/4 sandboxes are unschedulable past the 5m0s readiness grace period; holding them instead of replacing (replacements would be equally unschedulable)",
		},
		{
			name:        "gated only",
			gated:       3,
			wantCause:   "HoldingSchedulingGated",
			wantMessage: "3/4 sandboxes are waiting on scheduling gates (SchedulingGated) past the 5m0s readiness grace period; holding them until the controller that owns the gates removes them (replacements would be gated again)",
		},
		{
			name:          "unschedulable and gated",
			unschedulable: 1,
			gated:         2,
			wantCause:     "HoldingUnschedulableAndSchedulingGated",
			wantMessage:   "3/4 sandboxes are not scheduled past the 5m0s readiness grace period (1 unschedulable, 2 waiting on scheduling gates); holding them instead of replacing (replacements would be blocked the same way)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cause, message := notProgressingSignal(tc.unschedulable, tc.gated, 4, 5*time.Minute)
			require.Equal(t, tc.wantCause, cause)
			require.Equal(t, tc.wantMessage, message)
		})
	}
}

// phantomListClient wraps the fake client to model the opposite staleness of
// laggingClient: List still reports a sandbox that is ALREADY GONE from the
// backing store (its delete watch event fired, but the reconciler's List ran
// against a snapshot that predates it). Deleting a phantom yields NotFound.
type phantomListClient struct {
	client.WithWatch
	phantoms []sandboxv1beta1.Sandbox
}

func (c *phantomListClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.WithWatch.List(ctx, list, opts...); err != nil {
		return err
	}
	if sl, ok := list.(*sandboxv1beta1.SandboxList); ok {
		sl.Items = append(sl.Items, c.phantoms...)
	}
	return nil
}

// TestReconcilePool_ExcessDeleteNotFoundLowersExpectation: an excess delete
// that hits NotFound (the sandbox vanished between our stale List and the
// Delete call — its delete watch event has already been processed, so no
// future event will arrive) must lower its deletion expectation immediately.
// Without the synthetic observation the pool would stay blocked from creating
// or deleting for up to expectationsTimeout (5 minutes).
func TestReconcilePool_ExcessDeleteNotFoundLowersExpectation(t *testing.T) {
	const poolName = "test-pool"
	const poolNamespace = "default"
	replicas := int32(3)
	template := createTemplate(poolNamespace)
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	warmPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      poolName,
			Namespace: poolNamespace,
			UID:       "warmpool-uid-1215",
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas:    &replicas,
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{Name: template.Name},
		},
	}
	poolKey := types.NamespacedName{Namespace: poolNamespace, Name: poolName}

	controller := true
	newSandbox := func(suffix string, ready metav1.ConditionStatus, age time.Duration) *sandboxv1beta1.Sandbox {
		sb := createPoolSandbox(poolName, poolNamespace, poolNameHash, template, suffix)
		sb.UID = types.UID("uid" + suffix)
		// Pre-set the launch-type label so the reconcile does not try to
		// backfill it with an Update (which would NotFound on the phantom
		// before the delete path is ever reached).
		sb.Labels[sandboxv1beta1.SandboxLaunchTypeLabel] = sandboxv1beta1.SandboxLaunchTypeWarm
		sb.CreationTimestamp = metav1.Time{Time: time.Now().Add(-age)}
		sb.Status.Conditions = []metav1.Condition{{
			Type:   string(sandboxv1beta1.SandboxConditionReady),
			Status: ready,
		}}
		sb.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       "SandboxWarmPool",
			Name:       poolName,
			UID:        warmPool.UID,
			Controller: &controller,
		}}
		return sb
	}

	// Three healthy Ready sandboxes exist for real. A fourth — not Ready and
	// newest, so the excess-delete victim sort picks it first — appears only
	// in List: it is already gone from the store, so deleting it → NotFound.
	real1 := newSandbox("-a", metav1.ConditionTrue, time.Minute)
	real2 := newSandbox("-b", metav1.ConditionTrue, time.Minute)
	real3 := newSandbox("-c", metav1.ConditionTrue, time.Minute)
	phantom := newSandbox("-phantom", metav1.ConditionFalse, time.Second)

	scheme := newTestScheme()
	pc := &phantomListClient{
		WithWatch: newFakeClient(scheme, template, warmPool, real1, real2, real3),
		phantoms:  []sandboxv1beta1.Sandbox{*phantom},
	}
	r := SandboxWarmPoolReconciler{
		Client:       pc,
		Scheme:       scheme,
		MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
	}
	ctx := context.Background()

	// The reconcile sees 4 > 3, picks the phantom (unready first), and its
	// Delete returns NotFound.
	_, err := r.reconcilePool(ctx, warmPool)
	require.NoError(t, err, "a NotFound excess delete is not an error")

	// The deletion expectation must be lowered synchronously: no watch event
	// will ever arrive for the phantom.
	require.True(t, r.exp().SatisfiedExpectations(poolKey),
		"NotFound delete must lower its expectation immediately, not wait for the 5m timeout")
	require.False(t, r.exp().IsPendingDeletion(poolKey, phantom.UID))

	// All real sandboxes survived.
	for _, name := range []string{real1.Name, real2.Name, real3.Name} {
		require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: poolNamespace, Name: name}, &sandboxv1beta1.Sandbox{}))
	}

	// And the pool is immediately unblocked: with the phantom gone from List
	// (cache caught up) and replicas raised, the next reconcile creates
	// right away instead of being expectation-blocked.
	pc.phantoms = nil
	newReplicas := int32(4)
	warmPool.Spec.Replicas = &newReplicas
	_, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	list := &sandboxv1beta1.SandboxList{}
	require.NoError(t, pc.List(ctx, list, client.InNamespace(poolNamespace)))
	require.Len(t, list.Items, 4, "next reconcile must not be blocked by the phantom's stale expectation")
}

// zeroGraceJitter disables the grace-requeue jitter for the duration of a
// test so fake-clock assertions can be exact; restored on cleanup.
func zeroGraceJitter(t *testing.T) {
	t.Helper()
	prev := graceRequeueJitterFactor
	graceRequeueJitterFactor = 0
	t.Cleanup(func() { graceRequeueJitterFactor = prev })
}

// TestReconcilePool_YoungNotReadyArmsGraceRequeue: a reconcile that observes
// not-yet-Ready sandboxes still inside the readiness grace period must
// self-schedule the post-grace evaluation (RequeueAfter = time until the
// EARLIEST grace deadline, plus slack). Without this, a pool that settles at
// Ready=False in a quiet cluster gets no further reconciles until the ~10h
// resync (pod FailedScheduling events never touch Sandbox objects), so
// neither the stuck-sandbox GC nor the unschedulable-hold/NotProgressing
// signal is ever reached — a latent reliability gap in the upstream stuck-GC
// as well.
func TestReconcilePool_YoungNotReadyArmsGraceRequeue(t *testing.T) {
	zeroGraceJitter(t)
	const poolName = "test-pool"
	const poolNamespace = "default"
	replicas := int32(3)
	template := createTemplate(poolNamespace)
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	warmPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      poolName,
			Namespace: poolNamespace,
			UID:       "warmpool-uid-1215",
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas:    &replicas,
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{Name: template.Name},
		},
	}

	// Whole-second base: metav1.Time truncates to seconds on storage round-trips.
	base := time.Now().Truncate(time.Second)
	controller := true
	newSandbox := func(suffix string, age time.Duration, ready metav1.ConditionStatus) *sandboxv1beta1.Sandbox {
		sb := createPoolSandbox(poolName, poolNamespace, poolNameHash, template, suffix)
		sb.UID = types.UID("uid" + suffix)
		sb.CreationTimestamp = metav1.Time{Time: base.Add(-age)}
		sb.Status.Conditions = []metav1.Condition{{
			Type:   string(sandboxv1beta1.SandboxConditionReady),
			Status: ready,
		}}
		sb.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       "SandboxWarmPool",
			Name:       poolName,
			UID:        warmPool.UID,
			Controller: &controller,
		}}
		return sb
	}

	scheme := newTestScheme()
	r := SandboxWarmPoolReconciler{
		Client: newFakeClient(scheme,
			template, warmPool,
			newSandbox("-ready", 10*time.Minute, metav1.ConditionTrue),
			newSandbox("-young2m", 2*time.Minute, metav1.ConditionFalse),
			newSandbox("-young4m", 4*time.Minute, metav1.ConditionFalse),
		),
		Scheme:       scheme,
		MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
		now:          func() time.Time { return base },
	}
	ctx := context.Background()

	requeueAfter, err := r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	// Earliest deadline wins: the 4-minute-old sandbox has 1 minute of grace
	// left. The fake clock makes this exact.
	require.Equal(t, DefaultWarmPoolReadinessGracePeriod-4*time.Minute+graceRequeueSlack, requeueAfter,
		"requeue must target the earliest remaining grace deadline")

	// With the default jitter factor, the requeue is spread inside
	// [base, base*(1+factor)] — never earlier than the deadline, never more
	// than 50% beyond it.
	graceRequeueJitterFactor = 0.5
	jitterBase := DefaultWarmPoolReadinessGracePeriod - 4*time.Minute + graceRequeueSlack
	for range 20 {
		rj := SandboxWarmPoolReconciler{
			Client: newFakeClient(scheme,
				template, warmPool,
				newSandbox("-jitter", 4*time.Minute, metav1.ConditionFalse),
			),
			Scheme:       scheme,
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			now:          func() time.Time { return base },
		}
		got, jerr := rj.reconcilePool(ctx, warmPool)
		require.NoError(t, jerr)
		require.GreaterOrEqual(t, got, jitterBase, "jitter must never fire before the grace deadline")
		require.LessOrEqual(t, got, time.Duration(float64(jitterBase)*(1+graceRequeueJitterFactor)),
			"jitter must be bounded by the configured factor")
	}
	graceRequeueJitterFactor = 0

	// A fully Ready pool arms no grace requeue.
	rReady := SandboxWarmPoolReconciler{
		Client: newFakeClient(scheme,
			template, warmPool,
			newSandbox("-r1", 10*time.Minute, metav1.ConditionTrue),
			newSandbox("-r2", 10*time.Minute, metav1.ConditionTrue),
			newSandbox("-r3", 10*time.Minute, metav1.ConditionTrue),
		),
		Scheme:       scheme,
		MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
		now:          func() time.Time { return base },
	}
	requeueAfter, err = rReady.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.Zero(t, requeueAfter, "a settled Ready pool must not self-requeue")
}

// TestReconcilePool_QuietClusterSelfScheduledGraceEvaluation walks the exact
// quiet-cluster sequence end to end on a fake clock, with NO external events
// between reconciles: the pool's only sandbox sits at Ready=False with an
// unschedulable pod. Reconcile 1 (inside the grace period) arms the
// self-scheduled requeue; reconcile 2 — modeling that requeue firing, nothing
// else having touched the pool — crosses the grace deadline and must apply
// the unschedulable hold and emit exactly one WarmPoolNotProgressing event.
func TestReconcilePool_QuietClusterSelfScheduledGraceEvaluation(t *testing.T) {
	zeroGraceJitter(t)
	const poolName = "test-pool"
	const poolNamespace = "default"
	replicas := int32(1)
	template := createTemplate(poolNamespace)
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	warmPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      poolName,
			Namespace: poolNamespace,
			UID:       "warmpool-uid-1215",
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas:    &replicas,
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{Name: template.Name},
		},
	}

	// Whole-second base: metav1.Time truncates to seconds on storage round-trips.
	base := time.Now().Truncate(time.Second)
	controller := true
	sb := createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-quiet")
	sb.UID = "uid-quiet"
	sb.CreationTimestamp = metav1.Time{Time: base}
	sb.Status.Conditions = []metav1.Condition{{
		Type:   string(sandboxv1beta1.SandboxConditionReady),
		Status: metav1.ConditionFalse,
	}}
	sb.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: extensionsv1beta1.GroupVersion.String(),
		Kind:       "SandboxWarmPool",
		Name:       poolName,
		UID:        warmPool.UID,
		Controller: &controller,
	}}
	// The pool reads the PodScheduled condition the sandbox controller mirrors
	// onto Sandbox.status, so the unschedulable signal belongs on the Sandbox.
	sb.Status.Conditions = append(sb.Status.Conditions, metav1.Condition{
		Type:               string(sandboxv1beta1.SandboxConditionPodScheduled),
		Status:             metav1.ConditionFalse,
		Reason:             corev1.PodReasonUnschedulable,
		LastTransitionTime: metav1.Now(),
	})

	current := base
	recorder := events.NewFakeRecorder(16)
	scheme := newTestScheme()
	lc := newLaggingClient(newFakeClient(scheme, template, warmPool, sb))
	r := SandboxWarmPoolReconciler{
		Client:       lc,
		Scheme:       scheme,
		MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
		Recorder:     recorder,
		now:          func() time.Time { return current },
	}
	ctx := context.Background()

	// Reconcile 1: inside the grace period. No hold, no event yet — but the
	// post-grace evaluation is self-scheduled.
	requeueAfter, err := r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.Equal(t, DefaultWarmPoolReadinessGracePeriod+graceRequeueSlack, requeueAfter)
	select {
	case e := <-recorder.Events:
		t.Fatalf("no event may fire inside the grace period, got: %s", e)
	default:
	}

	// The self-scheduled requeue fires (nothing else touched the pool).
	current = current.Add(requeueAfter)
	requeueAfter, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)

	// Past grace: unschedulable hold applies (sandbox kept, no replacement)
	// and exactly one WarmPoolNotProgressing warning is emitted.
	require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: poolNamespace, Name: sb.Name}, &sandboxv1beta1.Sandbox{}))
	require.Equal(t, 0, lc.createCount())
	require.Equal(t, DefaultUnschedulableRecheckInterval, requeueAfter)
	select {
	case e := <-recorder.Events:
		require.Contains(t, e, reasonWarmPoolNotProgressing)
		require.Contains(t, e, corev1.EventTypeWarning)
	default:
		t.Fatal("expected WarmPoolNotProgressing after the self-scheduled post-grace reconcile")
	}

	// The rate-limited hold requeue fires again: still held, no duplicate.
	current = current.Add(requeueAfter)
	_, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	select {
	case e := <-recorder.Events:
		t.Fatalf("unexpected duplicate event while state is unchanged: %s", e)
	default:
	}
}

// TestReconcilePool_ConfigurableGraceAndRecheck: ReadinessGracePeriod and
// UnschedulableRecheckInterval override the defaults (#1274). A sandbox past
// the default 5m grace but inside a configured 10m grace must be held as
// still-warming (not delete-and-replaced, not unschedulable-held); once past
// the configured grace with an unschedulable pod, the hold requeue must use
// the configured recheck interval.
func TestReconcilePool_ConfigurableGraceAndRecheck(t *testing.T) {
	zeroGraceJitter(t)
	const poolName = "test-pool"
	const poolNamespace = "default"
	const configuredGrace = 10 * time.Minute
	const configuredRecheck = 30 * time.Second
	replicas := int32(1)
	template := createTemplate(poolNamespace)
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	warmPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      poolName,
			Namespace: poolNamespace,
			UID:       "warmpool-uid-1274",
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas:    &replicas,
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{Name: template.Name},
		},
	}

	// Whole-second base: metav1.Time truncates to seconds on storage round-trips.
	base := time.Now().Truncate(time.Second)
	controller := true
	sb := createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-cfg")
	sb.UID = "uid-cfg"
	// Age 6m at the first reconcile: past the 5m default, inside the 10m config.
	sb.CreationTimestamp = metav1.Time{Time: base.Add(-6 * time.Minute)}
	sb.Status.Conditions = []metav1.Condition{{
		Type:   string(sandboxv1beta1.SandboxConditionReady),
		Status: metav1.ConditionFalse,
	}}
	sb.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: extensionsv1beta1.GroupVersion.String(),
		Kind:       "SandboxWarmPool",
		Name:       poolName,
		UID:        warmPool.UID,
		Controller: &controller,
	}}
	// The pool reads the PodScheduled condition the sandbox controller mirrors
	// onto Sandbox.status, so the unschedulable signal belongs on the Sandbox.
	sb.Status.Conditions = append(sb.Status.Conditions, metav1.Condition{
		Type:               string(sandboxv1beta1.SandboxConditionPodScheduled),
		Status:             metav1.ConditionFalse,
		Reason:             corev1.PodReasonUnschedulable,
		LastTransitionTime: metav1.Now(),
	})

	current := base
	recorder := events.NewFakeRecorder(16)
	scheme := newTestScheme()
	lc := newLaggingClient(newFakeClient(scheme, template, warmPool, sb))
	r := SandboxWarmPoolReconciler{
		Client:                       lc,
		Scheme:                       scheme,
		MaxBatchSize:                 sandboxCreateDeleteMaxBatchSize,
		Recorder:                     recorder,
		ReadinessGracePeriod:         configuredGrace,
		UnschedulableRecheckInterval: configuredRecheck,
		now:                          func() time.Time { return current },
	}
	ctx := context.Background()

	// Phase 1: at age 6m the sandbox is inside the configured grace. Under
	// the 5m default it would have been GC'd (or unschedulable-held); with
	// the override it must be kept as still-warming, with the requeue armed
	// for the remaining configured grace — not the recheck interval.
	requeueAfter, err := r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: poolNamespace, Name: sb.Name}, &sandboxv1beta1.Sandbox{}),
		"sandbox inside the configured grace must not be deleted")
	require.Equal(t, 0, lc.createCount(), "no replacement may be created inside the configured grace")
	require.Equal(t, configuredGrace-6*time.Minute+graceRequeueSlack, requeueAfter,
		"requeue must target the remaining configured grace")
	select {
	case e := <-recorder.Events:
		t.Fatalf("no event may fire inside the configured grace period, got: %s", e)
	default:
	}

	// Phase 2: the self-scheduled requeue fires past the configured grace.
	// The unschedulable pod now triggers the hold, re-checked at the
	// configured interval.
	current = current.Add(requeueAfter)
	requeueAfter, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: poolNamespace, Name: sb.Name}, &sandboxv1beta1.Sandbox{}),
		"unschedulable sandbox past grace must be held, not replaced")
	require.Equal(t, 0, lc.createCount())
	require.Equal(t, configuredRecheck, requeueAfter,
		"hold requeue must use the configured recheck interval")
	select {
	case e := <-recorder.Events:
		require.Contains(t, e, reasonWarmPoolNotProgressing)
		require.Contains(t, e, corev1.EventTypeWarning)
	default:
		t.Fatal("expected WarmPoolNotProgressing after the configured grace elapsed")
	}
}

// newGraceTestPool builds a one-replica pool whose single sandbox is non-Ready
// and was created age before base, so tests can place it on either side of a
// grace period. unschedulable adds the PodScheduled=False/Unschedulable signal
// the sandbox controller mirrors onto Sandbox.status.
func newGraceTestPool(base time.Time, age time.Duration, graceSeconds *int32, unschedulable bool) (*extensionsv1beta1.SandboxWarmPool, *sandboxv1beta1.Sandbox, *extensionsv1beta1.SandboxTemplate) {
	const poolName = "test-pool"
	const poolNamespace = "default"
	replicas := int32(1)
	template := createTemplate(poolNamespace)
	poolNameHash := sandboxcontrollers.NameHash(poolName)
	warmPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{Name: poolName, Namespace: poolNamespace, UID: "warmpool-uid-1293"},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas:                    &replicas,
			TemplateRef:                 extensionsv1beta1.SandboxTemplateRef{Name: template.Name},
			ReadinessGracePeriodSeconds: graceSeconds,
		},
	}
	controller := true
	sb := createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-grace")
	sb.UID = "uid-grace"
	sb.CreationTimestamp = metav1.Time{Time: base.Add(-age)}
	sb.Status.Conditions = []metav1.Condition{{
		Type:   string(sandboxv1beta1.SandboxConditionReady),
		Status: metav1.ConditionFalse,
	}}
	if unschedulable {
		sb.Status.Conditions = append(sb.Status.Conditions, metav1.Condition{
			Type:               string(sandboxv1beta1.SandboxConditionPodScheduled),
			Status:             metav1.ConditionFalse,
			Reason:             corev1.PodReasonUnschedulable,
			LastTransitionTime: metav1.Now(),
		})
	}
	sb.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: extensionsv1beta1.GroupVersion.String(),
		Kind:       "SandboxWarmPool",
		Name:       poolName,
		UID:        warmPool.UID,
		Controller: &controller,
	}}
	return warmPool, sb, template
}

// TestReconcilePool_PerPoolReadinessGracePeriod: spec.readinessGracePeriodSeconds
// wins over the controller-level value in both directions (#1293), and leaves
// the controller-level unschedulable recheck interval alone.
func TestReconcilePool_PerPoolReadinessGracePeriod(t *testing.T) {
	zeroGraceJitter(t)
	const controllerGrace = 5 * time.Minute
	const controllerRecheck = 45 * time.Second

	tests := []struct {
		name          string
		age           time.Duration
		poolGraceSecs *int32
		unschedulable bool
		wantDeleted   bool
		wantRequeue   time.Duration
	}{
		{
			name:          "longer pool grace keeps a sandbox the controller value would replace",
			age:           6 * time.Minute,
			poolGraceSecs: new(int32(600)),
			wantRequeue:   10*time.Minute - 6*time.Minute + graceRequeueSlack,
		},
		{
			name:          "shorter pool grace replaces a sandbox the controller value would keep",
			age:           90 * time.Second,
			poolGraceSecs: new(int32(60)),
			wantDeleted:   true,
		},
		{
			name:        "unset pool grace uses the controller value",
			age:         90 * time.Second,
			wantRequeue: controllerGrace - 90*time.Second + graceRequeueSlack,
		},
		{
			name:          "unschedulable past the pool grace is held and rechecked at the controller interval",
			age:           90 * time.Second,
			poolGraceSecs: new(int32(60)),
			unschedulable: true,
			wantRequeue:   controllerRecheck,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base := time.Now().Truncate(time.Second)
			warmPool, sb, template := newGraceTestPool(base, tc.age, tc.poolGraceSecs, tc.unschedulable)
			scheme := newTestScheme()
			recorder := events.NewFakeRecorder(16)
			r := SandboxWarmPoolReconciler{
				Client:                       newLaggingClient(newFakeClient(scheme, template, warmPool, sb)),
				Scheme:                       scheme,
				MaxBatchSize:                 sandboxCreateDeleteMaxBatchSize,
				Recorder:                     recorder,
				ReadinessGracePeriod:         controllerGrace,
				UnschedulableRecheckInterval: controllerRecheck,
				now:                          func() time.Time { return base },
			}
			ctx := context.Background()

			requeueAfter, err := r.reconcilePool(ctx, warmPool)
			require.NoError(t, err)

			getErr := r.Get(ctx, types.NamespacedName{Namespace: sb.Namespace, Name: sb.Name}, &sandboxv1beta1.Sandbox{})
			if tc.wantDeleted {
				require.True(t, k8serrors.IsNotFound(getErr), "sandbox past the pool grace must be deleted, got: %v", getErr)
				return
			}
			require.NoError(t, getErr, "sandbox must be kept")
			require.Equal(t, tc.wantRequeue, requeueAfter)

			if tc.unschedulable {
				// The hold event quotes the grace period it used, so it proves the
				// message reads the pool value and not the controller-level one.
				select {
				case e := <-recorder.Events:
					require.Contains(t, e, reasonWarmPoolNotProgressing)
					require.Contains(t, e, "past the 1m0s readiness grace period")
					require.NotContains(t, e, controllerGrace.String())
				default:
					t.Fatal("expected a WarmPoolNotProgressing event for the held sandbox")
				}
			}
		})
	}
}

// TestReconcilePool_ReadinessGracePeriodEditDoesNotChurn: editing
// spec.readinessGracePeriodSeconds must not mark sandboxes stale (staleness is
// derived from the template only), and shortening it takes effect on the very
// next reconcile for a sandbox that is already past the new value.
func TestReconcilePool_ReadinessGracePeriodEditDoesNotChurn(t *testing.T) {
	zeroGraceJitter(t)
	base := time.Now().Truncate(time.Second)
	warmPool, sb, template := newGraceTestPool(base, 4*time.Minute, nil, false)
	scheme := newTestScheme()
	lc := newLaggingClient(newFakeClient(scheme, template, warmPool, sb))
	r := SandboxWarmPoolReconciler{
		Client:       lc,
		Scheme:       scheme,
		MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
		Recorder:     events.NewFakeRecorder(16),
		now:          func() time.Time { return base },
	}
	ctx := context.Background()
	key := types.NamespacedName{Namespace: sb.Namespace, Name: sb.Name}

	// 4m old, inside the 5m default: kept.
	_, err := r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.NoError(t, r.Get(ctx, key, &sandboxv1beta1.Sandbox{}))

	// Lengthening the grace changes nothing: no delete, no create.
	warmPool.Spec.ReadinessGracePeriodSeconds = new(int32(1800))
	_, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.NoError(t, r.Get(ctx, key, &sandboxv1beta1.Sandbox{}), "editing the field must not replace a healthy-in-grace sandbox")
	require.Equal(t, 0, lc.createCount())

	// Shortening it below the sandbox's age takes effect immediately.
	warmPool.Spec.ReadinessGracePeriodSeconds = new(int32(120))
	_, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.True(t, k8serrors.IsNotFound(r.Get(ctx, key, &sandboxv1beta1.Sandbox{})),
		"a sandbox older than the new, shorter grace must be replaced on the next reconcile")
}

func TestStuckBackoffDelay(t *testing.T) {
	for failures, want := range map[int]time.Duration{
		-1:  0,
		0:   0,
		1:   30 * time.Second,
		2:   time.Minute,
		3:   2 * time.Minute,
		6:   16 * time.Minute,
		7:   stuckBackoffMax,
		100: stuckBackoffMax,
	} {
		require.Equal(t, want, stuckBackoffDelay(failures), "failures=%d", failures)
	}
}

func TestReadyReplacements(t *testing.T) {
	now := time.Now()
	roundStart := now.Add(-10 * time.Minute)
	ready := func(since time.Duration) sandboxv1beta1.Sandbox {
		return sandboxv1beta1.Sandbox{Status: sandboxv1beta1.SandboxStatus{Conditions: []metav1.Condition{{
			Type:               string(sandboxv1beta1.SandboxConditionReady),
			Status:             metav1.ConditionTrue,
			LastTransitionTime: metav1.Time{Time: now.Add(-since)},
		}}}}
	}
	notReady := sandboxv1beta1.Sandbox{Status: sandboxv1beta1.SandboxStatus{Conditions: []metav1.Condition{{
		Type:               string(sandboxv1beta1.SandboxConditionReady),
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Time{Time: now.Add(-time.Minute)},
	}}}}

	stable, remaining := readyReplacements(nil, roundStart, now)
	require.False(t, stable)
	require.Zero(t, remaining)

	stable, _ = readyReplacements([]sandboxv1beta1.Sandbox{notReady}, roundStart, now)
	require.False(t, stable)

	// A crash loop without a readiness probe is Ready for seconds after each restart.
	stable, remaining = readyReplacements([]sandboxv1beta1.Sandbox{ready(3 * time.Second)}, roundStart, now)
	require.False(t, stable, "a replacement that just turned Ready is not yet progress")
	require.Equal(t, stuckProgressReadyFor-3*time.Second, remaining)

	stable, _ = readyReplacements([]sandboxv1beta1.Sandbox{notReady, ready(time.Minute)}, roundStart, now)
	require.True(t, stable)

	// A member that was already Ready before the round began says nothing
	// about whether the replacements succeed.
	stable, remaining = readyReplacements([]sandboxv1beta1.Sandbox{ready(time.Hour)}, roundStart, now)
	require.False(t, stable, "a member Ready before the round does not count as progress")
	require.Zero(t, remaining)

	// Transition times are stored with second precision, so a replacement that
	// turns Ready in the second the round began is stored as that whole second.
	started := time.Date(2026, 11, 1, 10, 0, 0, 500_000_000, time.UTC)
	later := started.Add(time.Minute)
	readyAt := func(at time.Time) sandboxv1beta1.Sandbox {
		return sandboxv1beta1.Sandbox{Status: sandboxv1beta1.SandboxStatus{Conditions: []metav1.Condition{{
			Type:               string(sandboxv1beta1.SandboxConditionReady),
			Status:             metav1.ConditionTrue,
			LastTransitionTime: metav1.Time{Time: at},
		}}}}
	}
	stable, _ = readyReplacements([]sandboxv1beta1.Sandbox{readyAt(started.Truncate(time.Second))}, started, later)
	require.True(t, stable, "Ready in the same second as the round start still counts")
	stable, _ = readyReplacements([]sandboxv1beta1.Sandbox{readyAt(started.Truncate(time.Second).Add(-time.Second))}, started, later)
	require.False(t, stable, "Ready in the previous second does not")
}

func TestObserveStuckBackoff(t *testing.T) {
	key := types.NamespacedName{Namespace: "default", Name: "pool"}
	grace := 5 * time.Minute
	base := time.Now()
	seed := func() *SandboxWarmPoolReconciler {
		r := &SandboxWarmPoolReconciler{}
		r.noteStuckReplacement(key, "uid", "hash-a", grace, base)
		r.noteStuckReplacement(key, "uid", "hash-a", grace, base.Add(grace+time.Second))
		return r
	}
	readySince := func(since time.Time) []sandboxv1beta1.Sandbox {
		return []sandboxv1beta1.Sandbox{{Status: sandboxv1beta1.SandboxStatus{Conditions: []metav1.Condition{{
			Type:               string(sandboxv1beta1.SandboxConditionReady),
			Status:             metav1.ConditionTrue,
			LastTransitionTime: metav1.Time{Time: since},
		}}}}}
	}
	observe := func(r *SandboxWarmPoolReconciler, hash string, members []sandboxv1beta1.Sandbox, now time.Time) int {
		failures, _ := r.observeStuckBackoff(key, "uid", hash, members, grace, now)
		return failures
	}
	now := base.Add(grace + time.Minute) // the second round began at base+grace+1s

	require.Equal(t, 2, observe(seed(), "hash-a", nil, now),
		"unchanged blueprint without progress keeps the count")
	require.Equal(t, 0, observe(seed(), "hash-a", readySince(base.Add(grace+5*time.Second)), now),
		"a replacement that stayed Ready is progress")
	require.Equal(t, 2, observe(seed(), "hash-a", readySince(base.Add(-time.Hour)), now),
		"a member that was Ready before the round began is not")
	require.Equal(t, 0, observe(seed(), "hash-b", nil, now),
		"a changed blueprint is a new experiment")
	require.Equal(t, 0, observe(seed(), "hash-a", nil, base.Add(3*time.Hour)),
		"a long quiet period means nothing is being replaced any more")
	require.Equal(t, 0, observe(&SandboxWarmPoolReconciler{}, "hash-a", nil, now),
		"no state means no backoff")

	// A different pool object that reuses the name starts without history.
	failures, _ := seed().observeStuckBackoff(key, "other-uid", "hash-a", nil, grace, now)
	require.Zero(t, failures, "history belongs to one pool object")
	require.Equal(t, 1, seed().noteStuckReplacement(key, "other-uid", "hash-a", grace, now),
		"a recreated pool begins at its first round")

	// A replacement that waits hours for a node keeps the pool busy, so the
	// history survives until it is stuck. The pool is idle only after it has
	// had no non-Ready member for a while.
	notReadySince := func(created time.Time) []sandboxv1beta1.Sandbox {
		return []sandboxv1beta1.Sandbox{{
			ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.Time{Time: created}},
			Status: sandboxv1beta1.SandboxStatus{Conditions: []metav1.Condition{{
				Type: string(sandboxv1beta1.SandboxConditionReady), Status: metav1.ConditionFalse,
			}}},
		}}
	}
	later := base.Add(3 * time.Hour)
	r := seed()
	require.Equal(t, 2, observe(r, "hash-a", notReadySince(base.Add(time.Hour)), later),
		"a member that is not Ready past its grace period means the pool is not idle")
	require.Equal(t, 2, observe(r, "hash-a", nil, later.Add(time.Minute)))
	require.Equal(t, 0, observe(r, "hash-a", nil, base.Add(4*time.Hour)), "idle for long enough")

	// A member still inside its grace period is normal warm-up, not a sign of
	// trouble. A pool whose Ready members are claimed within seconds always has
	// one, and must still go idle.
	require.Equal(t, 0, observe(seed(), "hash-a", notReadySince(later.Add(-10*time.Second)), later),
		"a young member does not keep the failure history alive")

	// A replacement that only just turned Ready keeps the history and asks for a recheck.
	r = seed()
	failures, recheck := r.observeStuckBackoff(key, "uid", "hash-a", readySince(now.Add(-5*time.Second)), grace, now)
	require.Equal(t, 2, failures)
	require.Equal(t, stuckProgressReadyFor-5*time.Second, recheck)

	// Deletions within one grace period are one round; the next round starts a grace later.
	r = &SandboxWarmPoolReconciler{}
	require.Equal(t, 1, r.noteStuckReplacement(key, "uid", "h", grace, base))
	require.Equal(t, 1, r.noteStuckReplacement(key, "uid", "h", grace, base.Add(grace-time.Second)))
	require.Equal(t, 2, r.noteStuckReplacement(key, "uid", "h", grace, base.Add(grace)))
}

// TestReconcilePool_StuckReplacementBackoff walks a pool whose template can
// never become Ready (#2321): the first stuck member is replaced as before,
// then each further round waits longer than the readiness grace period, and
// the pool says so once rounds repeat.
func TestReconcilePool_StuckReplacementBackoff(t *testing.T) {
	zeroGraceJitter(t)
	base := time.Now().Truncate(time.Second)
	grace := DefaultWarmPoolReadinessGracePeriod
	warmPool, sb, template := newGraceTestPool(base, grace+time.Minute, nil, false)

	scheme := newTestScheme()
	inner := newFakeClient(scheme, template, warmPool, sb)
	recorder := events.NewFakeRecorder(16)
	current := base
	r := SandboxWarmPoolReconciler{
		Client:       newLaggingClient(inner),
		Scheme:       scheme,
		MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
		Recorder:     recorder,
		now:          func() time.Time { return current },
	}
	ctx := context.Background()
	exists := func(sb *sandboxv1beta1.Sandbox) bool {
		err := inner.Get(ctx, types.NamespacedName{Namespace: sb.Namespace, Name: sb.Name}, &sandboxv1beta1.Sandbox{})
		if err != nil {
			require.True(t, k8serrors.IsNotFound(err), "unexpected error: %v", err)
		}
		return err == nil
	}
	// replacement stands in for the sandbox the pool would create after a delete.
	replacement := func(name string, conditions ...metav1.Condition) *sandboxv1beta1.Sandbox {
		n := sb.DeepCopy()
		n.Name, n.UID, n.ResourceVersion = name, types.UID(name), ""
		n.CreationTimestamp = metav1.Time{Time: current}
		if len(conditions) > 0 {
			n.Status.Conditions = conditions
		}
		require.NoError(t, inner.Create(ctx, n))
		return n
	}
	warnings := func() []string {
		var out []string
		for {
			select {
			case e := <-recorder.Events:
				out = append(out, e)
			default:
				return out
			}
		}
	}

	// Round 1: nothing has failed before, so the stuck member goes at once.
	_, err := r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.False(t, exists(sb), "the first stuck member is replaced without extra delay")
	require.Empty(t, warnings(), "a single replacement is not yet a pattern")

	// Round 2: the replacement is stuck too. One failed round adds 30s.
	second := replacement("pool-second")
	current = current.Add(grace + time.Second)
	requeue, err := r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.True(t, exists(second), "past the grace period but inside the backoff, the member is held")
	require.Equal(t, stuckBackoffDelay(1)-time.Second+graceRequeueSlack, requeue, "requeue targets the end of the backoff")
	require.Empty(t, warnings())

	current = current.Add(stuckBackoffDelay(1))
	_, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.False(t, exists(second), "deleted once the backoff has passed")
	ev := warnings()
	require.Len(t, ev, 1, "the pool reports the repeat once")
	require.Contains(t, ev[0], reasonStuckReplacements)
	require.Contains(t, ev[0], corev1.EventTypeWarning)
	require.Contains(t, ev[0], "2 rounds")

	// Round 3: the delay doubles.
	third := replacement("pool-third")
	current = current.Add(grace + stuckBackoffDelay(1))
	_, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.True(t, exists(third), "30s is no longer enough after a second failed round")
	current = current.Add(stuckBackoffDelay(2))
	_, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.False(t, exists(third))
	require.Empty(t, warnings(), "the same backoff does not repeat its event")

	// A replacement that stays Ready ends the backoff, and the pool says it is progressing again.
	current = current.Add(2 * time.Minute)
	replacement("pool-fourth", metav1.Condition{
		Type:               string(sandboxv1beta1.SandboxConditionReady),
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.Time{Time: current.Add(-time.Minute)},
	})
	_, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	ev = warnings()
	require.Len(t, ev, 1)
	require.Contains(t, ev[0], reasonWarmPoolProgressing)
	failures, _ := r.observeStuckBackoff(types.NamespacedName{Namespace: warmPool.Namespace, Name: warmPool.Name}, warmPool.UID, "", nil, grace, current)
	require.Zero(t, failures)
}

// TestReconcilePool_StuckBackoffRechecksStableReady: a member that has only
// just turned Ready is not yet progress. With every member Ready nothing else
// wakes the pool, so it must schedule a recheck for when the member has stayed
// Ready long enough, and clear the failure history then.
func TestReconcilePool_StuckBackoffRechecksStableReady(t *testing.T) {
	zeroGraceJitter(t)
	base := time.Now().Truncate(time.Second)
	warmPool, sb, template := newGraceTestPool(base, time.Minute, nil, false)
	sb.Status.Conditions = []metav1.Condition{{
		Type:               string(sandboxv1beta1.SandboxConditionReady),
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.Time{Time: base.Add(-5 * time.Second)},
	}}
	hash, err := computeSandboxBlueprintHash(template)
	require.NoError(t, err)

	scheme := newTestScheme()
	current := base
	r := SandboxWarmPoolReconciler{
		Client:       newLaggingClient(newFakeClient(scheme, template, warmPool, sb)),
		Scheme:       scheme,
		MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
		Recorder:     events.NewFakeRecorder(16),
		now:          func() time.Time { return current },
	}
	key := types.NamespacedName{Namespace: warmPool.Namespace, Name: warmPool.Name}
	grace := DefaultWarmPoolReadinessGracePeriod
	r.noteStuckReplacement(key, warmPool.UID, hash, grace, base.Add(-time.Minute))
	ctx := context.Background()

	requeueAfter, err := r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.Equal(t, stuckProgressReadyFor-5*time.Second+graceRequeueSlack, requeueAfter,
		"the recheck lands once the member has been Ready long enough")
	failures, _ := r.observeStuckBackoff(key, warmPool.UID, hash, nil, grace, current)
	require.Equal(t, 1, failures, "not progress yet")

	current = current.Add(requeueAfter)
	_, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	failures, _ = r.observeStuckBackoff(key, warmPool.UID, hash, nil, grace, current)
	require.Zero(t, failures, "a replacement that stayed Ready ends the backoff")
}

// TestReconcilePool_StuckBackoffIgnoresOlderReadyMember: a pool with a member
// that has been Ready for a long time must still back off while its
// replacements keep failing. The older member says nothing about whether the
// replacements succeed.
func TestReconcilePool_StuckBackoffIgnoresOlderReadyMember(t *testing.T) {
	zeroGraceJitter(t)
	base := time.Now().Truncate(time.Second)
	grace := DefaultWarmPoolReadinessGracePeriod
	warmPool, stuck, template := newGraceTestPool(base, grace+time.Minute, nil, false)
	replicas := int32(2)
	warmPool.Spec.Replicas = &replicas

	healthy := stuck.DeepCopy()
	healthy.Name, healthy.UID = "pool-healthy", "uid-healthy"
	healthy.Status.Conditions = []metav1.Condition{{
		Type:               string(sandboxv1beta1.SandboxConditionReady),
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.Time{Time: base.Add(-time.Hour)},
	}}

	scheme := newTestScheme()
	inner := newFakeClient(scheme, template, warmPool, stuck, healthy)
	current := base
	r := SandboxWarmPoolReconciler{
		Client:       newLaggingClient(inner),
		Scheme:       scheme,
		MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
		Recorder:     events.NewFakeRecorder(16),
		now:          func() time.Time { return current },
	}
	ctx := context.Background()
	get := func(name string) error {
		return inner.Get(ctx, types.NamespacedName{Namespace: stuck.Namespace, Name: name}, &sandboxv1beta1.Sandbox{})
	}

	_, err := r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.True(t, k8serrors.IsNotFound(get(stuck.Name)), "the first stuck member is replaced at once")

	replacement := stuck.DeepCopy()
	replacement.Name, replacement.UID, replacement.ResourceVersion = "pool-replacement", "uid-replacement", ""
	replacement.CreationTimestamp = metav1.Time{Time: current}
	require.NoError(t, inner.Create(ctx, replacement))

	current = current.Add(grace + time.Second)
	requeue, err := r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.NoError(t, get(replacement.Name), "the failing replacement is held, although another member has long been Ready")
	require.Equal(t, stuckBackoffDelay(1)-time.Second+graceRequeueSlack, requeue)
}

// TestWarmPoolDefaults pins the exported defaults behind the
// --sandbox-warm-pool-readiness-grace-period and
// --sandbox-warm-pool-unschedulable-recheck-interval flags. These are the
// controller's user-visible flag defaults, so changing either is a behavioral
// change for every existing deployment that does not set the flag: raising the
// grace period delays replacement of stuck pool members, lowering it can GC
// sandboxes that were merely slow to start. The assertions are deliberately
// exact values rather than derived expressions so an accidental edit fails here
// instead of silently shipping.
func TestWarmPoolDefaults(t *testing.T) {
	require.Equal(t, 5*time.Minute, DefaultWarmPoolReadinessGracePeriod,
		"DefaultWarmPoolReadinessGracePeriod is the --sandbox-warm-pool-readiness-grace-period default; changing it alters replacement timing for every deployment that does not set the flag")
	require.Equal(t, time.Minute, DefaultUnschedulableRecheckInterval,
		"DefaultUnschedulableRecheckInterval is the --sandbox-warm-pool-unschedulable-recheck-interval default; changing it alters the requeue rate for pools holding unschedulable sandboxes")

	// The zero value must remain the "use the default" sentinel: main.go
	// rejects explicit non-positive flag values, so a zero field can only come
	// from a programmatically constructed reconciler (or a test).
	var r SandboxWarmPoolReconciler
	require.Equal(t, DefaultWarmPoolReadinessGracePeriod, r.readinessGracePeriod(nil),
		"zero ReadinessGracePeriod must fall back to the default")
	require.Equal(t, DefaultUnschedulableRecheckInterval, r.unschedulableRecheckInterval(),
		"zero UnschedulableRecheckInterval must fall back to the default")
}

// TestWarmPoolSandboxEventHandler_ObservesOwnedEvents covers the watch-side
// bookkeeping: add/delete events for pool-owned sandboxes lower the matching
// expectations; unowned or foreign-owned objects are ignored.
func TestWarmPoolSandboxEventHandler_ObservesOwnedEvents(t *testing.T) {
	e := newWarmPoolExpectations()
	h := &warmPoolSandboxEventHandler{EventHandler: handler.Funcs{}, expectations: e}
	ctx := context.Background()
	poolKey := types.NamespacedName{Namespace: "default", Name: "test-pool"}

	controller := true
	owned := &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{
		Name:      "owned",
		Namespace: "default",
		UID:       "uid-owned",
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       "SandboxWarmPool",
			Name:       poolKey.Name,
			UID:        "warmpool-uid",
			Controller: &controller,
		}},
	}}
	orphan := &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{
		Name: "orphan", Namespace: "default", UID: "uid-orphan",
	}}
	foreign := owned.DeepCopy()
	foreign.OwnerReferences[0].Kind = "ReplicaSet"
	foreign.OwnerReferences[0].APIVersion = "apps/v1"

	require.True(t, e.TryExpectCreations(poolKey, 1))
	h.Create(ctx, event.CreateEvent{Object: orphan}, nil)
	h.Create(ctx, event.CreateEvent{Object: foreign}, nil)
	require.False(t, e.SatisfiedExpectations(poolKey), "unowned/foreign adds must not lower expectations")
	h.Create(ctx, event.CreateEvent{Object: owned}, nil)
	require.True(t, e.SatisfiedExpectations(poolKey))

	e.ExpectDeletion(poolKey, owned.UID)
	h.Delete(ctx, event.DeleteEvent{Object: orphan}, nil)
	require.False(t, e.SatisfiedExpectations(poolKey))
	h.Delete(ctx, event.DeleteEvent{Object: owned}, nil)
	require.True(t, e.SatisfiedExpectations(poolKey))
}
