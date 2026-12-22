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

package controllers

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandboxcontrollers "sigs.k8s.io/agent-sandbox/controllers"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	"sigs.k8s.io/agent-sandbox/extensions/controllers/queue"
)

func TestResolveRollingUpdateBounds(t *testing.T) {
	tests := []struct {
		name          string
		desired       int32
		rollingUpdate *extensionsv1beta1.RollingUpdateSandboxWarmPool
		wantSurge     int32
		wantUnavail   int32
	}{
		{
			name:        "defaults on 10 replicas: 25% surge rounds up to 3, maxUnavailable 0",
			desired:     10,
			wantSurge:   3,
			wantUnavail: 0,
		},
		{
			name:        "defaults on 1 replica: 25% surge rounds up to 1, maxUnavailable 0",
			desired:     1,
			wantSurge:   1,
			wantUnavail: 0,
		},
		{
			name:    "zero desired returns 0/0",
			desired: 0,
			rollingUpdate: &extensionsv1beta1.RollingUpdateSandboxWarmPool{
				MaxSurge:       new(intstr.FromInt32(5)),
				MaxUnavailable: new(intstr.FromInt32(2)),
			},
			wantSurge:   0,
			wantUnavail: 0,
		},
		{
			name:    "deadlock guard clamps maxUnavailable to 1 when both resolve to 0",
			desired: 2,
			rollingUpdate: &extensionsv1beta1.RollingUpdateSandboxWarmPool{
				MaxSurge:       new(intstr.FromInt32(0)),
				MaxUnavailable: new(intstr.FromString("10%")),
			},
			wantSurge:   0,
			wantUnavail: 1,
		},
		{
			name:    "maxUnavailable capped at desired",
			desired: 3,
			rollingUpdate: &extensionsv1beta1.RollingUpdateSandboxWarmPool{
				MaxSurge:       new(intstr.FromInt32(0)),
				MaxUnavailable: new(intstr.FromInt32(10)),
			},
			wantSurge:   0,
			wantUnavail: 3,
		},
		{
			name:    "explicit int surge and unavailable",
			desired: 10,
			rollingUpdate: &extensionsv1beta1.RollingUpdateSandboxWarmPool{
				MaxSurge:       new(intstr.FromInt32(2)),
				MaxUnavailable: new(intstr.FromInt32(3)),
			},
			wantSurge:   2,
			wantUnavail: 3,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool := newTestPool("p", "t", tc.desired)
			pool.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
				Type:          extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType,
				RollingUpdate: tc.rollingUpdate,
			}
			gotSurge, gotUnavail, err := resolveRollingUpdateBounds(pool, tc.desired)
			require.NoError(t, err)
			require.Equal(t, tc.wantSurge, gotSurge)
			require.Equal(t, tc.wantUnavail, gotUnavail)
		})
	}

	t.Run("unscalable maxSurge percentage returns error instead of substituting 0", func(t *testing.T) {
		pool := newTestPool("p", "t", 4)
		pool.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
			Type: extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType,
			RollingUpdate: &extensionsv1beta1.RollingUpdateSandboxWarmPool{
				MaxSurge:       new(intstr.FromString("99999999999999999999999%")),
				MaxUnavailable: new(intstr.FromInt32(0)),
			},
		}
		_, _, err := resolveRollingUpdateBounds(pool, 4)
		require.Error(t, err)
		require.Contains(t, err.Error(), "maxSurge")
	})

	t.Run("negative maxUnavailable returns error", func(t *testing.T) {
		pool := newTestPool("p", "t", 4)
		pool.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
			Type: extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType,
			RollingUpdate: &extensionsv1beta1.RollingUpdateSandboxWarmPool{
				MaxSurge:       new(intstr.FromInt32(1)),
				MaxUnavailable: new(intstr.FromInt32(-1)),
			},
		}
		_, _, err := resolveRollingUpdateBounds(pool, 4)
		require.Error(t, err)
		require.Contains(t, err.Error(), "maxUnavailable")
	})
}

type rollingTestHarness struct {
	t       *testing.T
	c       client.Client
	r       *SandboxWarmPoolReconciler
	poolKey types.NamespacedName
	tmpl    *extensionsv1beta1.SandboxTemplate
	v2Hash  string
	now     time.Time
}

func newRollingTestHarness(
	t *testing.T,
	replicas int32,
	ru *extensionsv1beta1.RollingUpdateSandboxWarmPool,
	minReadySeconds *int32,
) *rollingTestHarness {
	t.Helper()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	scheme := newTestScheme()
	const poolName, ns = "rolling-pool", "default"
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	wp := newTestPool(poolName, "test-template", replicas)
	wp.Spec.MinReadySeconds = minReadySeconds
	wp.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
		Type:          extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType,
		RollingUpdate: ru,
	}

	v1 := createTemplate(ns)
	v2 := v1.DeepCopy()
	v2.Spec.PodTemplate.Spec.Containers[0].Image = "test-image-v2"
	v2Hash, err := computeSandboxBlueprintHash(v2)
	require.NoError(t, err)

	objs := []runtime.Object{wp, v2}
	for i := range replicas {
		sb := createPoolSandbox(poolName, ns, poolNameHash, v1, fmt.Sprintf("-v1-%d", i))
		sb.UID = types.UID(fmt.Sprintf("uid-v1-%d", i))
		sb.CreationTimestamp = metav1.Time{Time: now.Add(-10 * time.Minute).Add(time.Duration(i) * time.Second)}
		sb.Labels[sandboxv1beta1.SandboxLaunchTypeLabel] = sandboxv1beta1.SandboxLaunchTypeWarm
		sb.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       extensionsv1beta1.SandboxWarmPoolKind,
			Name:       poolName,
			UID:        wp.UID,
			Controller: new(true),
		}}
		sb.Status.Conditions = []metav1.Condition{{
			Type:               string(sandboxv1beta1.SandboxConditionReady),
			Status:             metav1.ConditionTrue,
			LastTransitionTime: metav1.Time{Time: now.Add(-9 * time.Minute)},
		}}
		objs = append(objs, sb)
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&extensionsv1beta1.SandboxWarmPool{}, &sandboxv1beta1.Sandbox{}).
		WithIndex(&sandboxv1beta1.Sandbox{}, sandboxWarmPoolLabelIndex, sandboxWarmPoolLabelIndexer).
		WithIndex(&extensionsv1beta1.SandboxWarmPool{}, extensionsv1beta1.TemplateRefField, sandboxTemplateRefNameIndexer).
		WithRuntimeObjects(objs...).
		Build()

	h := &rollingTestHarness{
		t:       t,
		c:       c,
		poolKey: types.NamespacedName{Namespace: ns, Name: poolName},
		tmpl:    v2,
		v2Hash:  v2Hash,
		now:     now,
	}
	h.r = &SandboxWarmPoolReconciler{
		Client:       c,
		Scheme:       scheme,
		MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
		now:          func() time.Time { return h.now },
	}
	return h
}

func (h *rollingTestHarness) step(ctx context.Context) ctrl.Result {
	h.t.Helper()
	res, err := h.r.Reconcile(ctx, ctrl.Request{NamespacedName: h.poolKey})
	require.NoError(h.t, err)
	h.r.exp().Forget(h.poolKey)
	return res
}

func (h *rollingTestHarness) list(ctx context.Context) []sandboxv1beta1.Sandbox {
	h.t.Helper()
	list := &sandboxv1beta1.SandboxList{}
	require.NoError(h.t, h.c.List(ctx, list,
		client.InNamespace(h.poolKey.Namespace),
		client.MatchingFields{sandboxWarmPoolLabelIndex: sandboxcontrollers.NameHash(h.poolKey.Name)},
	))
	return list.Items
}

func (h *rollingTestHarness) pool(ctx context.Context) *extensionsv1beta1.SandboxWarmPool {
	h.t.Helper()
	wp := &extensionsv1beta1.SandboxWarmPool{}
	require.NoError(h.t, h.c.Get(ctx, h.poolKey, wp))
	return wp
}

func (h *rollingTestHarness) markFreshReady(ctx context.Context, hash string, limit int) int {
	h.t.Helper()
	items := h.list(ctx)
	marked := 0
	for i := range items {
		if limit > 0 && marked >= limit {
			break
		}
		sb := &items[i]
		if sb.Labels[sandboxv1beta1.SandboxTemplateHashLabel] == hash && !isSandboxReady(sb) {
			sb.Status.Conditions = []metav1.Condition{{
				Type:               string(sandboxv1beta1.SandboxConditionReady),
				Status:             metav1.ConditionTrue,
				LastTransitionTime: metav1.Time{Time: h.now},
			}}
			require.NoError(h.t, h.c.Status().Update(ctx, sb))
			marked++
		}
	}
	return marked
}

func TestReconcilePool_RollingUpdate_SurgeFirstDefault(t *testing.T) {
	ctx := context.Background()
	h := newRollingTestHarness(t, 4, &extensionsv1beta1.RollingUpdateSandboxWarmPool{
		MaxSurge:       new(intstr.FromInt32(2)),
		MaxUnavailable: new(intstr.FromInt32(0)),
	}, nil)

	// Wave 1 surge: 4 -> 6, then hold while unready (readyReplicas stays 4).
	h.step(ctx)
	require.Len(t, h.list(ctx), 6)
	h.step(ctx)
	require.Len(t, h.list(ctx), 6)
	wp := h.pool(ctx)
	require.Equal(t, int32(4), wp.Status.ReadyReplicas)
	require.Equal(t, int32(2), *wp.Status.UpdatedReplicas)
	require.Equal(t, int32(0), *wp.Status.UpdatedReadyReplicas)

	// Wave 1 Ready -> deletes 2 stale; Wave 2 surges 2 -> Ready -> deletes final 2 stale.
	require.Equal(t, 2, h.markFreshReady(ctx, h.v2Hash, 0))
	h.step(ctx)
	require.Len(t, h.list(ctx), 4)

	h.step(ctx)
	require.Len(t, h.list(ctx), 6)
	require.Equal(t, 2, h.markFreshReady(ctx, h.v2Hash, 0))
	h.step(ctx)
	h.step(ctx)

	wp = h.pool(ctx)
	require.Equal(t, int32(4), wp.Status.Replicas)
	require.Equal(t, int32(4), wp.Status.ReadyReplicas)
	require.Equal(t, int32(4), *wp.Status.UpdatedReplicas)
	require.Equal(t, int32(4), *wp.Status.UpdatedReadyReplicas)
}

func TestReconcilePool_RollingUpdate_MaxSurgeZero_MaxUnavailable(t *testing.T) {
	ctx := context.Background()
	h := newRollingTestHarness(t, 4, &extensionsv1beta1.RollingUpdateSandboxWarmPool{
		MaxSurge:       new(intstr.FromInt32(0)),
		MaxUnavailable: new(intstr.FromInt32(1)),
	}, nil)

	for wave := range 4 {
		h.step(ctx) // delete 1 stale
		require.Len(t, h.list(ctx), 3, "wave %d delete", wave)
		h.step(ctx) // create 1 fresh (never > 4)
		require.Len(t, h.list(ctx), 4, "wave %d create", wave)
		h.step(ctx) // hold while unready
		require.Len(t, h.list(ctx), 4, "wave %d hold", wave)
		require.Equal(t, 1, h.markFreshReady(ctx, h.v2Hash, 0))
	}
	h.step(ctx)
	require.Equal(t, int32(4), *h.pool(ctx).Status.UpdatedReadyReplicas)
}

func TestReconcilePool_RollingUpdate_MinReadySeconds(t *testing.T) {
	ctx := context.Background()
	h := newRollingTestHarness(t, 2, &extensionsv1beta1.RollingUpdateSandboxWarmPool{
		MaxSurge:       new(intstr.FromInt32(1)),
		MaxUnavailable: new(intstr.FromInt32(0)),
	}, new(int32(30)))

	// Even if stale sandboxes became Ready only 1s ago (< minReadySeconds=30s),
	// minReadySeconds must only gate fresh replacements, never delete Ready stale stock.
	for _, sb := range h.list(ctx) {
		sb.Status.Conditions[0].LastTransitionTime = metav1.Time{Time: h.now.Add(-1 * time.Second)}
		require.NoError(t, h.c.Status().Update(ctx, &sb))
	}

	h.step(ctx) // surge 1 fresh without deleting recently-Ready stale members
	require.Len(t, h.list(ctx), 3)

	require.Equal(t, 1, h.markFreshReady(ctx, h.v2Hash, 0))
	h.now = h.now.Add(10 * time.Second)
	res := h.step(ctx)
	require.Len(t, h.list(ctx), 3, "must hold stale until fresh meets minReadySeconds")
	require.Equal(t, 20*time.Second, res.RequeueAfter)

	h.now = h.now.Add(20 * time.Second)
	h.step(ctx)
	require.Len(t, h.list(ctx), 2, "stale deleted once fresh stabilizes")
}

func TestReconcilePool_RollingUpdate_BrokenTemplatePreservesWarmStock(t *testing.T) {
	ctx := context.Background()
	h := newRollingTestHarness(t, 4, nil, nil) // default: maxSurge=25% (1), maxUnavailable=0

	for range 3 {
		h.step(ctx)
	}
	wp := h.pool(ctx)
	require.Equal(t, int32(5), wp.Status.Replicas)
	require.Equal(t, int32(4), wp.Status.ReadyReplicas)
	require.Equal(t, int32(1), *wp.Status.UpdatedReplicas)
	require.Equal(t, int32(0), *wp.Status.UpdatedReadyReplicas)
}

func TestReconcilePool_RollingUpdate_ScaleDownMidRolloutDeletesStaleFirst(t *testing.T) {
	ctx := context.Background()
	h := newRollingTestHarness(t, 4, &extensionsv1beta1.RollingUpdateSandboxWarmPool{
		MaxSurge:       new(intstr.FromInt32(2)),
		MaxUnavailable: new(intstr.FromInt32(0)),
	}, nil)

	h.step(ctx)
	require.Equal(t, 2, h.markFreshReady(ctx, h.v2Hash, 0))

	wp := h.pool(ctx)
	wp.Spec.Replicas = new(int32(2))
	require.NoError(t, h.c.Update(ctx, wp))

	h.step(ctx) // excess 6 -> maxTotal(2+2=4) must trim stale first
	items := h.list(ctx)
	require.Len(t, items, 4)
	freshCount := 0
	for i := range items {
		if items[i].Labels[sandboxv1beta1.SandboxTemplateHashLabel] == h.v2Hash {
			freshCount++
		}
	}
	require.Equal(t, 2, freshCount)
}

func TestReconcilePool_RollingUpdate_TemplateChangeMidRollout_AtoBtoC(t *testing.T) {
	ctx := context.Background()
	h := newRollingTestHarness(t, 4, &extensionsv1beta1.RollingUpdateSandboxWarmPool{
		MaxSurge:       new(intstr.FromInt32(2)),
		MaxUnavailable: new(intstr.FromInt32(0)),
	}, nil)

	// Wave 1 (A -> B): 2 v1 + 2 v2.
	h.step(ctx)
	require.Equal(t, 2, h.markFreshReady(ctx, h.v2Hash, 0))
	h.step(ctx)
	require.Len(t, h.list(ctx), 4)

	// Switch template to v3 (C): both v1 and v2 become stale and converge to v3.
	v3 := h.tmpl.DeepCopy()
	v3.Spec.PodTemplate.Spec.Containers[0].Image = "test-image-v3"
	require.NoError(t, h.c.Update(ctx, v3))
	v3Hash, err := computeSandboxBlueprintHash(v3)
	require.NoError(t, err)

	for range 2 {
		h.step(ctx)
		require.Len(t, h.list(ctx), 6)
		require.Equal(t, 2, h.markFreshReady(ctx, v3Hash, 0))
		h.step(ctx)
		require.Len(t, h.list(ctx), 4)
	}
	h.step(ctx)
	require.Equal(t, int32(4), *h.pool(ctx).Status.UpdatedReadyReplicas)
	for _, sb := range h.list(ctx) {
		require.Equal(t, v3Hash, sb.Labels[sandboxv1beta1.SandboxTemplateHashLabel])
	}
}

func TestReconcilePool_RollingUpdate_ClaimsPauseStaleDeletionUntilRecovered(t *testing.T) {
	ctx := context.Background()
	h := newRollingTestHarness(t, 4, &extensionsv1beta1.RollingUpdateSandboxWarmPool{
		MaxSurge:       new(intstr.FromInt32(2)),
		MaxUnavailable: new(intstr.FromInt32(0)),
	}, nil)

	// Claims remove 2 stale sandboxes -> 2 stale left.
	items := h.list(ctx)
	require.NoError(t, h.c.Delete(ctx, &items[0]))
	require.NoError(t, h.c.Delete(ctx, &items[1]))

	h.step(ctx) // creates 4 fresh (headroom=6-2=4)
	require.Len(t, h.list(ctx), 6)

	// Only 1 fresh Ready -> total available = 3 < minAvailable(4) -> must NOT delete stale.
	require.Equal(t, 1, h.markFreshReady(ctx, h.v2Hash, 1))
	h.step(ctx)
	require.Len(t, h.list(ctx), 6)

	// Remaining 3 fresh Ready -> available=6 -> both stale deleted.
	require.Equal(t, 3, h.markFreshReady(ctx, h.v2Hash, 0))
	h.step(ctx)
	require.Len(t, h.list(ctx), 4)
	for _, sb := range h.list(ctx) {
		require.Equal(t, h.v2Hash, sb.Labels[sandboxv1beta1.SandboxTemplateHashLabel])
	}
}

func TestReconcilePool_UpdatedReplicasStatusNilWhenTemplateMissing(t *testing.T) {
	ctx := context.Background()
	h := newRollingTestHarness(t, 2, nil, nil)
	require.NoError(t, h.c.Delete(ctx, h.tmpl))

	h.step(ctx)
	wp := h.pool(ctx)
	require.Equal(t, int32(2), wp.Status.Replicas)
	require.Equal(t, int32(2), wp.Status.ReadyReplicas)
	require.Nil(t, wp.Status.UpdatedReplicas)
	require.Nil(t, wp.Status.UpdatedReadyReplicas)
}

func TestSandboxClaim_RollingUpdate_PrefersReadyFreshThenFallsBackToReadyStale(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme()
	const ns, poolName = "default", "rolling-pool"
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	wp := newTestPool(poolName, "test-template", 4)
	wp.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
		Type: extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType,
	}
	v1 := createTemplate(ns)
	v2 := v1.DeepCopy()
	v2.Spec.PodTemplate.Spec.Containers[0].Image = "test-image-v2"
	v2Hash, err := computeSandboxBlueprintHash(v2)
	require.NoError(t, err)

	makeSB := func(name string, tmpl *extensionsv1beta1.SandboxTemplate, ready bool, node string) *sandboxv1beta1.Sandbox {
		sb := createPoolSandbox(poolName, ns, poolNameHash, tmpl, "-"+name)
		sb.Name = name
		sb.UID = types.UID("uid-" + name)
		sb.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       extensionsv1beta1.SandboxWarmPoolKind,
			Name:       poolName,
			UID:        wp.UID,
			Controller: new(true),
		}}
		sb.Status.NodeName = node
		sb.Status.PodIPs = []string{"10.0.0.1"}
		if ready {
			sb.Status.Conditions = []metav1.Condition{{
				Type:   string(sandboxv1beta1.SandboxConditionReady),
				Status: metav1.ConditionTrue,
			}}
		}
		return sb
	}

	staleReady := makeSB("stale-ready", v1, true, "node-a")
	freshUnready := makeSB("fresh-unready", v2, false, "node-b")
	freshReady := makeSB("fresh-ready", v2, true, "node-c")
	claim := &extensionsv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-1", Namespace: ns, UID: "claim-uid-1"},
		Spec:       extensionsv1beta1.SandboxClaimSpec{WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: poolName}},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(wp, v2, staleReady, freshUnready, freshReady, claim).Build()
	sq := queue.NewSimpleSandboxQueue()
	h := &sandboxEventHandler{sandboxQueue: sq}
	h.Create(ctx, event.CreateEvent{Object: staleReady}, nil)
	h.Create(ctx, event.CreateEvent{Object: freshUnready}, nil)
	h.Create(ctx, event.CreateEvent{Object: freshReady}, nil)

	r := &SandboxClaimReconciler{Client: c, Scheme: scheme, WarmSandboxQueue: sq}

	// 1st claim prefers Ready+Fresh even though stale-ready was enqueued first.
	cand1, _, _, err := r.getCandidate(ctx, claim)
	require.NoError(t, err)
	require.Equal(t, "fresh-ready", cand1.Name)
	require.Equal(t, v2Hash, cand1.Labels[sandboxv1beta1.SandboxTemplateHashLabel])

	// 2nd claim adopts Ready+Stale rather than scanning unready surge pods or cold-starting.
	cand2, _, _, err := r.getCandidate(ctx, claim)
	require.NoError(t, err)
	require.Equal(t, "stale-ready", cand2.Name)
}

func TestSandboxClaim_RollingUpdate_MinReadySecondsPrefersStabilizedStaleOverStabilizingFresh(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme()
	const ns, poolName = "default", "rolling-minready-pool"
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	wp := newTestPool(poolName, "test-template", 4)
	wp.Spec.MinReadySeconds = new(int32(30))
	wp.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
		Type: extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType,
	}
	v1 := createTemplate(ns)
	v2 := v1.DeepCopy()
	v2.Spec.PodTemplate.Spec.Containers[0].Image = "test-image-v2"

	now := time.Now()
	makeSB := func(name string, tmpl *extensionsv1beta1.SandboxTemplate, readySince time.Time, node string) *sandboxv1beta1.Sandbox {
		sb := createPoolSandbox(poolName, ns, poolNameHash, tmpl, "-"+name)
		sb.Name = name
		sb.UID = types.UID("uid-" + name)
		sb.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       extensionsv1beta1.SandboxWarmPoolKind,
			Name:       poolName,
			UID:        wp.UID,
			Controller: new(true),
		}}
		sb.Status.NodeName = node
		sb.Status.PodIPs = []string{"10.0.0.1"}
		sb.Status.Conditions = []metav1.Condition{{
			Type:               string(sandboxv1beta1.SandboxConditionReady),
			Status:             metav1.ConditionTrue,
			LastTransitionTime: metav1.NewTime(readySince),
		}}
		return sb
	}

	// stabilizingFresh is Ready for only 5s (< minReadySeconds=30s);
	// availableFresh is Ready for 60s (>= 30s); staleReady is Ready.
	stabilizingFresh := makeSB("fresh-stabilizing", v2, now.Add(-5*time.Second), "node-a")
	staleReady := makeSB("stale-ready", v1, now.Add(-5*time.Second), "node-b")
	availableFresh := makeSB("fresh-available", v2, now.Add(-60*time.Second), "node-c")
	claim := &extensionsv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-1", Namespace: ns, UID: "claim-uid-1"},
		Spec:       extensionsv1beta1.SandboxClaimSpec{WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: poolName}},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(wp, v2, stabilizingFresh, staleReady, availableFresh, claim).Build()
	sq := queue.NewSimpleSandboxQueue()
	h := &sandboxEventHandler{sandboxQueue: sq}
	h.Create(ctx, event.CreateEvent{Object: stabilizingFresh}, nil)
	h.Create(ctx, event.CreateEvent{Object: staleReady}, nil)
	h.Create(ctx, event.CreateEvent{Object: availableFresh}, nil)

	r := &SandboxClaimReconciler{Client: c, Scheme: scheme, WarmSandboxQueue: sq}

	// 1st claim gets Available+Fresh (>= minReadySeconds).
	cand1, _, _, err := r.getCandidate(ctx, claim)
	require.NoError(t, err)
	require.Equal(t, "fresh-available", cand1.Name)

	// 2nd claim prefers Ready stale over stabilizing fresh (< minReadySeconds).
	cand2, _, _, err := r.getCandidate(ctx, claim)
	require.NoError(t, err)
	require.Equal(t, "stale-ready", cand2.Name)

	// 3rd claim falls back to stabilizing fresh rather than cold-starting.
	cand3, _, _, err := r.getCandidate(ctx, claim)
	require.NoError(t, err)
	require.Equal(t, "fresh-stabilizing", cand3.Name)
}

func TestReconcile_UpdatedReplicasStatusNilWhenListFails(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme()
	wp := newTestPool("list-err-pool", "test-template", 2)
	wp.Status.Replicas = 2
	wp.Status.ReadyReplicas = 2
	wp.Status.UpdatedReplicas = new(int32(2))
	wp.Status.UpdatedReadyReplicas = new(int32(2))

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&extensionsv1beta1.SandboxWarmPool{}).
		WithObjects(wp, createTemplate("default")).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return errors.New("injected list error")
			},
		}).Build()

	r := &SandboxWarmPoolReconciler{Client: c, Scheme: scheme, MaxBatchSize: 300}
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: wp.Name, Namespace: wp.Namespace}})
	require.Error(t, err)

	got := &extensionsv1beta1.SandboxWarmPool{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: wp.Name, Namespace: wp.Namespace}, got))
	require.Equal(t, int32(2), got.Status.Replicas)
	require.Equal(t, int32(2), got.Status.ReadyReplicas)
	require.Nil(t, got.Status.UpdatedReplicas)
	require.Nil(t, got.Status.UpdatedReadyReplicas)
}

func TestReconcilePool_RollingUpdate_ScaleDownPreservesAvailabilityFloor(t *testing.T) {
	ctx := context.Background()
	// Start with 10 Ready stale members, maxSurge=40% (4) -> surge creates 4 unready fresh (total=14).
	h := newRollingTestHarness(t, 10, &extensionsv1beta1.RollingUpdateSandboxWarmPool{
		MaxSurge:       new(intstr.FromString("40%")),
		MaxUnavailable: new(intstr.FromInt32(0)),
	}, nil)
	h.step(ctx)
	require.Len(t, h.list(ctx), 14)

	// Tighten maxSurge to 25% (maxTotal=13, minAvailable=10) while the 4 fresh surge
	// members are still unready: excess deletion (14 -> 13) must delete an unready fresh
	// member instead of a Ready stale member so ReadyReplicas stays >= minAvailable (10).
	wp := h.pool(ctx)
	wp.Spec.UpdateStrategy.RollingUpdate.MaxSurge = new(intstr.FromString("25%"))
	require.NoError(t, h.c.Update(ctx, wp))

	h.step(ctx)
	items := h.list(ctx)
	require.Len(t, items, 13)
	readyStale := 0
	unreadyFresh := 0
	for i := range items {
		if items[i].Labels[sandboxv1beta1.SandboxTemplateHashLabel] == h.v2Hash {
			if !isSandboxReady(&items[i]) {
				unreadyFresh++
			}
		} else if isSandboxReady(&items[i]) {
			readyStale++
		}
	}
	require.Equal(t, 10, readyStale, "excess deletion must not drop Ready stale members below minAvailable")
	require.Equal(t, 3, unreadyFresh)
}

func TestSandboxClaim_RollingUpdate_TemplateRenameDistinguishesRefHash(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme()
	const ns, poolName = "default", "rolling-rename-pool"
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	tmplA := createTemplate(ns)
	tmplA.Name = "template-a"
	tmplB := tmplA.DeepCopy()
	tmplB.Name = "template-b" // identical blueprint, different template name

	wp := newTestPool(poolName, tmplB.Name, 2)
	wp.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
		Type: extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType,
	}

	makeSB := func(name string, tmpl *extensionsv1beta1.SandboxTemplate, node string) *sandboxv1beta1.Sandbox {
		sb := createPoolSandbox(poolName, ns, poolNameHash, tmpl, "-"+name)
		sb.Name = name
		sb.UID = types.UID("uid-" + name)
		sb.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       extensionsv1beta1.SandboxWarmPoolKind,
			Name:       poolName,
			UID:        wp.UID,
			Controller: new(true),
		}}
		sb.Status.NodeName = node
		sb.Status.PodIPs = []string{"10.0.0.1"}
		sb.Status.Conditions = []metav1.Condition{{
			Type:   string(sandboxv1beta1.SandboxConditionReady),
			Status: metav1.ConditionTrue,
		}}
		return sb
	}

	oldRef := makeSB("old-ref-ready", tmplA, "node-a")
	newRef := makeSB("new-ref-ready", tmplB, "node-b")
	claim := &extensionsv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-1", Namespace: ns, UID: "claim-uid-1"},
		Spec:       extensionsv1beta1.SandboxClaimSpec{WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: poolName}},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(wp, tmplB, oldRef, newRef, claim).Build()
	sq := queue.NewSimpleSandboxQueue()
	h := &sandboxEventHandler{sandboxQueue: sq}
	// Enqueue oldRef first so FIFO would pick it if TemplateRefHash were ignored.
	h.Create(ctx, event.CreateEvent{Object: oldRef}, nil)
	h.Create(ctx, event.CreateEvent{Object: newRef}, nil)

	r := &SandboxClaimReconciler{Client: c, Scheme: scheme, WarmSandboxQueue: sq}
	cand, _, _, err := r.getCandidate(ctx, claim)
	require.NoError(t, err)
	require.Equal(t, "new-ref-ready", cand.Name)
}

func TestReconcilePool_RollingUpdate_PostRolloutExcessPreservesMinAvailable(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme()
	const ns, poolName = "default", "post-rollout-trim"
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	tmpl := createTemplate(ns)
	wp := newTestPool(poolName, tmpl.Name, 1)
	wp.Spec.MinReadySeconds = new(int32(30))
	wp.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
		Type: extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType,
		RollingUpdate: &extensionsv1beta1.RollingUpdateSandboxWarmPool{
			MaxSurge:       new(intstr.FromString("25%")),
			MaxUnavailable: new(intstr.FromInt32(0)),
		},
	}

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	makeFresh := func(name string, createdAgo, readyAgo time.Duration) *sandboxv1beta1.Sandbox {
		sb := createPoolSandbox(poolName, ns, poolNameHash, tmpl, "-"+name)
		sb.Name = name
		sb.UID = types.UID("uid-" + name)
		sb.CreationTimestamp = metav1.NewTime(now.Add(-createdAgo))
		sb.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       extensionsv1beta1.SandboxWarmPoolKind,
			Name:       poolName,
			UID:        wp.UID,
			Controller: new(true),
		}}
		sb.Status.Conditions = []metav1.Condition{{
			Type:               string(sandboxv1beta1.SandboxConditionReady),
			Status:             metav1.ConditionTrue,
			LastTransitionTime: metav1.NewTime(now.Add(-readyAgo)),
		}}
		return sb
	}

	// Zero stale members remain. Older member is still stabilizing (< 30s), while
	// newer member is already available (>= 30s). Trimming 2 -> 1 must delete the
	// stabilizing member instead of the newer available one.
	stabilizing := makeFresh("older-stabilizing", 120*time.Second, 5*time.Second)
	available := makeFresh("newer-available", 60*time.Second, 45*time.Second)

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&extensionsv1beta1.SandboxWarmPool{}).
		WithIndex(&sandboxv1beta1.Sandbox{}, sandboxWarmPoolLabelIndex, sandboxWarmPoolLabelIndexer).
		WithObjects(wp, tmpl, stabilizing, available).Build()
	r := &SandboxWarmPoolReconciler{
		Client:       c,
		Scheme:       scheme,
		MaxBatchSize: 300,
		now:          func() time.Time { return now },
	}

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: poolName, Namespace: ns}})
	require.NoError(t, err)

	list := &sandboxv1beta1.SandboxList{}
	require.NoError(t, c.List(ctx, list, client.InNamespace(ns)))
	require.Len(t, list.Items, 1)
	require.Equal(t, "newer-available", list.Items[0].Name)
}

func TestSandboxClaim_RollingUpdate_SpecThenMetadataEditPreservesFreshness(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme()
	const ns, poolName = "default", "rolling-meta-pool"
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	v1 := createTemplate(ns)
	v1.UID = "tmpl-uid-1"
	v2 := v1.DeepCopy()
	v2.Spec.PodTemplate.Spec.Containers[0].Image = "test-image-v2"
	v2Meta := v2.DeepCopy()
	v2Meta.ResourceVersion = "42"
	v2Meta.Spec.PodTemplate.ObjectMeta.Annotations = map[string]string{"note": "metadata-only-edit"}

	wp := newTestPool(poolName, v2Meta.Name, 2)
	wp.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
		Type: extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType,
	}

	makeSB := func(name string, tmpl *extensionsv1beta1.SandboxTemplate, node string) *sandboxv1beta1.Sandbox {
		sb := createPoolSandbox(poolName, ns, poolNameHash, tmpl, "-"+name)
		sb.Name = name
		sb.UID = types.UID("uid-" + name)
		ApplySandboxSecureDefaults(tmpl, &sb.Spec.PodTemplate.Spec)
		sb.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       extensionsv1beta1.SandboxWarmPoolKind,
			Name:       poolName,
			UID:        wp.UID,
			Controller: new(true),
		}}
		sb.Status.NodeName = node
		sb.Status.PodIPs = []string{"10.0.0.1"}
		sb.Status.Conditions = []metav1.Condition{{
			Type:   string(sandboxv1beta1.SandboxConditionReady),
			Status: metav1.ConditionTrue,
		}}
		return sb
	}

	// Both v1 and v2 carry non-current raw hashes after the metadata-only edit to v2Meta.
	// v2 is semantically fresh while v1 is stale; Claim must pick v2 over v1 even though
	// v1 was enqueued first.
	oldSpec := makeSB("v1-stale", v1, "node-a")
	newSpec := makeSB("v2-semantically-fresh", v2, "node-b")
	claim := &extensionsv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-1", Namespace: ns, UID: "claim-uid-1"},
		Spec:       extensionsv1beta1.SandboxClaimSpec{WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: poolName}},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(wp, v2Meta, oldSpec, newSpec, claim).Build()
	sq := queue.NewSimpleSandboxQueue()
	h := &sandboxEventHandler{sandboxQueue: sq}
	h.Create(ctx, event.CreateEvent{Object: oldSpec}, nil)
	h.Create(ctx, event.CreateEvent{Object: newSpec}, nil)

	r := &SandboxClaimReconciler{Client: c, Scheme: scheme, WarmSandboxQueue: sq}
	cand, _, _, err := r.getCandidate(ctx, claim)
	require.NoError(t, err)
	require.Equal(t, "v2-semantically-fresh", cand.Name)
}

func TestSandboxClaim_RollingUpdate_MissingHashComparedPerSandbox(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme()
	const ns, poolName = "default", "rolling-nohash-pool"
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	v1 := createTemplate(ns)
	v1.UID = "tmpl-uid-nohash"
	v2 := v1.DeepCopy()
	v2.ResourceVersion = "99"
	v2.Spec.PodTemplate.Spec.Containers[0].Image = "test-image-v2"

	wp := newTestPool(poolName, v2.Name, 2)
	wp.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
		Type: extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType,
	}

	makeUnlabeled := func(name string, tmpl *extensionsv1beta1.SandboxTemplate, node string) *sandboxv1beta1.Sandbox {
		sb := createPoolSandbox(poolName, ns, poolNameHash, tmpl, "-"+name)
		sb.Name = name
		sb.UID = types.UID("uid-" + name)
		ApplySandboxSecureDefaults(tmpl, &sb.Spec.PodTemplate.Spec)
		delete(sb.Labels, sandboxv1beta1.SandboxTemplateHashLabel) // simulate adopted pre-label member
		sb.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       extensionsv1beta1.SandboxWarmPoolKind,
			Name:       poolName,
			UID:        wp.UID,
			Controller: new(true),
		}}
		sb.Status.NodeName = node
		sb.Status.PodIPs = []string{"10.0.0.1"}
		sb.Status.Conditions = []metav1.Condition{{
			Type:   string(sandboxv1beta1.SandboxConditionReady),
			Status: metav1.ConditionTrue,
		}}
		return sb
	}

	// Both members have empty SandboxTemplateHashLabel but different blueprints.
	// Claim must evaluate each individually by UID and prefer the v2-matching one.
	staleNoHash := makeUnlabeled("stale-nohash", v1, "node-a")
	freshNoHash := makeUnlabeled("fresh-nohash", v2, "node-b")
	claim := &extensionsv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-1", Namespace: ns, UID: "claim-uid-1"},
		Spec:       extensionsv1beta1.SandboxClaimSpec{WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: poolName}},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(wp, v2, staleNoHash, freshNoHash, claim).Build()
	sq := queue.NewSimpleSandboxQueue()
	h := &sandboxEventHandler{sandboxQueue: sq}
	h.Create(ctx, event.CreateEvent{Object: staleNoHash}, nil)
	h.Create(ctx, event.CreateEvent{Object: freshNoHash}, nil)

	r := &SandboxClaimReconciler{Client: c, Scheme: scheme, WarmSandboxQueue: sq}
	cand, _, _, err := r.getCandidate(ctx, claim)
	require.NoError(t, err)
	require.Equal(t, "fresh-nohash", cand.Name)

	// Re-enqueue both and edit fresh-nohash's blueprint in place (same UID, same
	// template revision) so it becomes stale while stale-nohash becomes fresh.
	// Spec-derived hashing must invalidate the old verdict immediately.
	oldFresh := freshNoHash.DeepCopy()
	freshNoHash.Spec.PodTemplate.Spec.Containers[0].Image = "test-image-stale-edited"
	require.NoError(t, c.Update(ctx, freshNoHash))
	oldStale := staleNoHash.DeepCopy()
	staleNoHash.Spec.PodTemplate.Spec.Containers[0].Image = "test-image-v2"
	require.NoError(t, c.Update(ctx, staleNoHash))

	h.Create(ctx, event.CreateEvent{Object: oldFresh}, nil)
	h.Update(ctx, event.UpdateEvent{ObjectOld: oldFresh, ObjectNew: freshNoHash}, nil)
	h.Update(ctx, event.UpdateEvent{ObjectOld: oldStale, ObjectNew: staleNoHash}, nil)

	cand2, _, _, err := r.getCandidate(ctx, claim)
	require.NoError(t, err)
	require.Equal(t, "stale-nohash", cand2.Name)
}

func TestSandboxClaim_RollingUpdate_LabeledInPlaceBlueprintEditReRanks(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme()
	const ns, poolName = "default", "rolling-labeled-edit-pool"
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	v1 := createTemplate(ns)
	v1.UID = "tmpl-uid-labeled-edit"
	v2 := v1.DeepCopy()
	v2.ResourceVersion = "10"
	v2.Spec.PodTemplate.Spec.Containers[0].Image = "test-image-v2"

	wp := newTestPool(poolName, v2.Name, 2)
	wp.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
		Type: extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType,
	}

	makeSB := func(name string, tmpl *extensionsv1beta1.SandboxTemplate, node string) *sandboxv1beta1.Sandbox {
		sb := createPoolSandbox(poolName, ns, poolNameHash, tmpl, "-"+name)
		sb.Name = name
		sb.UID = types.UID("uid-" + name)
		ApplySandboxSecureDefaults(tmpl, &sb.Spec.PodTemplate.Spec)
		sb.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       extensionsv1beta1.SandboxWarmPoolKind,
			Name:       poolName,
			UID:        wp.UID,
			Controller: new(true),
		}}
		sb.Status.NodeName = node
		sb.Status.PodIPs = []string{"10.0.0.1"}
		sb.Status.Conditions = []metav1.Condition{{
			Type:   string(sandboxv1beta1.SandboxConditionReady),
			Status: metav1.ConditionTrue,
		}}
		return sb
	}

	stale1 := makeSB("stale-1", v1, "node-a")
	edited := makeSB("stale-2-edited-fresh", v1, "node-b")
	claim := &extensionsv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-1", Namespace: ns, UID: "claim-uid-1"},
		Spec:       extensionsv1beta1.SandboxClaimSpec{WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: poolName}},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(wp, v2, stale1, edited, claim).Build()
	sq := queue.NewSimpleSandboxQueue()
	h := &sandboxEventHandler{sandboxQueue: sq}
	h.Create(ctx, event.CreateEvent{Object: stale1}, nil)
	h.Create(ctx, event.CreateEvent{Object: edited}, nil)

	r := &SandboxClaimReconciler{Client: c, Scheme: scheme, WarmSandboxQueue: sq}
	// Prime the stale verdict cache for v1's hash via a first claim check.
	cand1, _, _, err := r.getCandidate(ctx, claim)
	require.NoError(t, err)
	require.Equal(t, "stale-1", cand1.Name)
	sq.Add(queue.GetNamespacedWarmPoolName(ns, poolName), sandboxKeyFromSandbox(stale1))

	// Edit edited's Spec.PodTemplate in place to match v2 WITHOUT changing its
	// SandboxTemplateHashLabel. Semantic blueprint hashing must produce a fresh
	// key immediately so Claim picks edited ahead of stale-1.
	oldEdited := edited.DeepCopy()
	edited.Spec.PodTemplate.Spec.Containers[0].Image = "test-image-v2"
	require.NoError(t, c.Update(ctx, edited))
	h.Update(ctx, event.UpdateEvent{ObjectOld: oldEdited, ObjectNew: edited}, nil)

	cand2, _, _, err := r.getCandidate(ctx, claim)
	require.NoError(t, err)
	require.Equal(t, "stale-2-edited-fresh", cand2.Name)
}

func TestReconcilePool_RollingUpdate_MaxSurgeZeroDoesNotArmReplenishDelay(t *testing.T) {
	ctx := context.Background()
	h := newRollingTestHarness(t, 4, &extensionsv1beta1.RollingUpdateSandboxWarmPool{
		MaxSurge:       new(intstr.FromInt32(0)),
		MaxUnavailable: new(intstr.FromInt32(2)),
	}, nil)
	h.r.ReplenishDelay = 30 * time.Second

	// Pass 1: rollout deletes 2 stale members; noteReplenishDeletes lowers the
	// baseline from 4 to 2 so the rollout's own deletions do not arm the hold.
	h.step(ctx)
	require.Len(t, h.list(ctx), 2)

	// Pass 2 (1s later, well within ReplenishDelay): must immediately create
	// 2 fresh replacements without waiting for ReplenishDelay.
	h.now = h.now.Add(1 * time.Second)
	res := h.step(ctx)
	require.Zero(t, res.RequeueAfter)
	items := h.list(ctx)
	require.Len(t, items, 4)
	freshCount := 0
	for i := range items {
		if items[i].Labels[sandboxv1beta1.SandboxTemplateHashLabel] == h.v2Hash {
			freshCount++
		}
	}
	require.Equal(t, 2, freshCount)

	// Now simulate a concurrent Claim adoption removing 1 member from the pool.
	// Unlike rollout-initiated stale deletions, an external drop must still arm
	// ReplenishDelay and defer replacement creation.
	require.NoError(t, h.c.Delete(ctx, &items[0]))
	h.now = h.now.Add(1 * time.Second)
	res = h.step(ctx)
	require.Equal(t, 30*time.Second, res.RequeueAfter)
	require.Len(t, h.list(ctx), 3)
}

func TestReconcilePool_RollingUpdate_TransientTemplateErrorPreservesSurge(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	scheme := newTestScheme()
	const poolName, ns = "rolling-transient-pool", "default"
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	wp := newTestPool(poolName, "test-template", 4)
	wp.Spec.MinReadySeconds = new(int32(30))
	wp.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
		Type: extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType,
		RollingUpdate: &extensionsv1beta1.RollingUpdateSandboxWarmPool{
			MaxSurge:       new(intstr.FromInt32(1)),
			MaxUnavailable: new(intstr.FromInt32(1)),
		},
	}

	v1 := createTemplate(ns)
	v2 := v1.DeepCopy()
	v2.Spec.PodTemplate.Spec.Containers[0].Image = "test-image-v2"

	objs := []runtime.Object{wp, v2}
	for i := range 4 {
		sb := createPoolSandbox(poolName, ns, poolNameHash, v1, fmt.Sprintf("-v1-%d", i))
		sb.UID = types.UID(fmt.Sprintf("uid-v1-%d", i))
		sb.CreationTimestamp = metav1.Time{Time: now.Add(-10 * time.Minute).Add(time.Duration(i) * time.Second)}
		sb.Labels[sandboxv1beta1.SandboxLaunchTypeLabel] = sandboxv1beta1.SandboxLaunchTypeWarm
		sb.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       extensionsv1beta1.SandboxWarmPoolKind,
			Name:       poolName,
			UID:        wp.UID,
			Controller: new(true),
		}}
		sb.Status.Conditions = []metav1.Condition{{
			Type:               string(sandboxv1beta1.SandboxConditionReady),
			Status:             metav1.ConditionTrue,
			LastTransitionTime: metav1.Time{Time: now.Add(-9 * time.Minute)},
		}}
		objs = append(objs, sb)
	}

	failTemplateGet := false
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&extensionsv1beta1.SandboxWarmPool{}, &sandboxv1beta1.Sandbox{}).
		WithIndex(&sandboxv1beta1.Sandbox{}, sandboxWarmPoolLabelIndex, sandboxWarmPoolLabelIndexer).
		WithIndex(&extensionsv1beta1.SandboxWarmPool{}, extensionsv1beta1.TemplateRefField, sandboxTemplateRefNameIndexer).
		WithRuntimeObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isTmpl := obj.(*extensionsv1beta1.SandboxTemplate); isTmpl && failTemplateGet {
					return errors.New("transient apiserver timeout")
				}
				return cl.Get(ctx, key, obj, opts...)
			},
		}).
		Build()

	poolKey := types.NamespacedName{Namespace: ns, Name: poolName}
	r := &SandboxWarmPoolReconciler{
		Client:       c,
		Scheme:       scheme,
		MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
		now:          func() time.Time { return now },
	}
	listPool := func() []sandboxv1beta1.Sandbox {
		list := &sandboxv1beta1.SandboxList{}
		require.NoError(t, c.List(ctx, list,
			client.InNamespace(ns),
			client.MatchingFields{sandboxWarmPoolLabelIndex: poolNameHash},
		))
		return list.Items
	}

	// Pass 1: surge creates 1 fresh member (4 Ready stale + 1 unready fresh = 5).
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: poolKey})
	require.NoError(t, err)
	r.exp().Forget(poolKey)
	require.Len(t, listPool(), 5)

	// Pass 2: transient (non-NotFound) template fetch error mid-rollout pauses
	// the rollout, sets counters to nil, and keeps maxTotal = desired + maxSurge (5)
	// so the in-flight surge member is not deleted.
	failTemplateGet = true
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: poolKey})
	require.Error(t, err)
	r.exp().Forget(poolKey)
	require.Len(t, listPool(), 5)
	gotPool := &extensionsv1beta1.SandboxWarmPool{}
	require.NoError(t, c.Get(ctx, poolKey, gotPool))
	require.Nil(t, gotPool.Status.UpdatedReplicas)
	require.Nil(t, gotPool.Status.UpdatedReadyReplicas)

	// Pass 3: genuine scale-down while transient error persists (desired 4 -> 2 =>
	// maxTotal=3, minAvailable=1) trims excess (5 -> 3), deleting the unready
	// surge ahead of available members.
	gotPool.Spec.Replicas = new(int32(2))
	require.NoError(t, c.Update(ctx, gotPool))
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: poolKey})
	require.Error(t, err)
	r.exp().Forget(poolKey)
	remaining := listPool()
	require.Len(t, remaining, 3)
	for i := range remaining {
		require.True(t, isSandboxReady(&remaining[i]), "unready surge should be trimmed before Ready members")
	}

	// Pass 4: when the template is actually deleted (NotFound, non-transient),
	// maxTotal returns to desired (2) so the scale-down trims 3 -> 2 instead of
	// staying stuck at desired + maxSurge (3).
	failTemplateGet = false
	require.NoError(t, c.Delete(ctx, v2))
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: poolKey})
	require.NoError(t, err)
	r.exp().Forget(poolKey)
	require.Len(t, listPool(), 2)

	// Pass 5: scale-to-zero while tmplErr != nil (maxTotal = 0) drains completely.
	require.NoError(t, c.Get(ctx, poolKey, gotPool))
	gotPool.Spec.Replicas = new(int32(0))
	require.NoError(t, c.Update(ctx, gotPool))
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: poolKey})
	require.NoError(t, err)
	r.exp().Forget(poolKey)
	require.Empty(t, listPool())
}

func TestReconcilePool_RollingUpdate_TransientTemplateErrorConservativeAvailability(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	scheme := newTestScheme()
	const ns, poolName = "default", "rolling-tmplerr-conservative"
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	v1 := createTemplate(ns)
	v2 := v1.DeepCopy()
	v2.Spec.PodTemplate.Spec.Containers[0].Image = "test-image-v2"

	// Pool scaled down to desired=1 with maxSurge=1, maxUnavailable=0 (minAvailable=1),
	// minReadySeconds=30s, while template is missing (NotFound => maxTotal=desired=1).
	wp := newTestPool(poolName, v2.Name, 1)
	wp.Spec.MinReadySeconds = new(int32(30))
	wp.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
		Type: extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType,
		RollingUpdate: &extensionsv1beta1.RollingUpdateSandboxWarmPool{
			MaxSurge:       new(intstr.FromInt32(1)),
			MaxUnavailable: new(intstr.FromInt32(0)),
		},
	}

	makeSB := func(name string, tmpl *extensionsv1beta1.SandboxTemplate, ready bool, readyAge time.Duration) *sandboxv1beta1.Sandbox {
		sb := createPoolSandbox(poolName, ns, poolNameHash, tmpl, "-"+name)
		sb.Name = name
		sb.UID = types.UID("uid-" + name)
		sb.Labels[sandboxv1beta1.SandboxLaunchTypeLabel] = sandboxv1beta1.SandboxLaunchTypeWarm
		sb.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       extensionsv1beta1.SandboxWarmPoolKind,
			Name:       poolName,
			UID:        wp.UID,
			Controller: new(true),
		}}
		if ready {
			sb.Status.Conditions = []metav1.Condition{{
				Type:               string(sandboxv1beta1.SandboxConditionReady),
				Status:             metav1.ConditionTrue,
				LastTransitionTime: metav1.Time{Time: now.Add(-readyAge)},
			}}
		}
		return sb
	}

	// 1 recently-Ready stale + 2 stabilizing fresh + 1 unready = 4 active (> maxTotal=1).
	// Because staleness is unknown (tmplErr != nil), only unready may be trimmed
	// unconstrained; all 3 recently-Ready members are protected by availableBudget=0
	// so the recently-Ready stale member is never deleted in violation of minAvailable=1.
	recentStale := makeSB("recent-stale", v1, true, 10*time.Second)
	stabFresh1 := makeSB("stab-fresh-1", v2, true, 10*time.Second)
	stabFresh2 := makeSB("stab-fresh-2", v2, true, 10*time.Second)
	unreadyFresh := makeSB("unready-fresh", v2, false, 0)

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&extensionsv1beta1.SandboxWarmPool{}, &sandboxv1beta1.Sandbox{}).
		WithIndex(&sandboxv1beta1.Sandbox{}, sandboxWarmPoolLabelIndex, sandboxWarmPoolLabelIndexer).
		WithObjects(wp, recentStale, stabFresh1, stabFresh2, unreadyFresh).Build() // v2 intentionally omitted
	r := &SandboxWarmPoolReconciler{
		Client:       c,
		Scheme:       scheme,
		MaxBatchSize: 300,
		now:          func() time.Time { return now },
	}
	poolKey := types.NamespacedName{Namespace: ns, Name: poolName}

	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: poolKey})
	require.NoError(t, err)
	r.exp().Forget(poolKey)
	require.Equal(t, 20*time.Second, res.RequeueAfter)

	list := &sandboxv1beta1.SandboxList{}
	require.NoError(t, c.List(ctx, list, client.InNamespace(ns)))
	// Only unready-fresh was trimmed; all 3 recently-Ready members survived.
	require.Len(t, list.Items, 3)
	for i := range list.Items {
		require.NotEqual(t, "unready-fresh", list.Items[i].Name)
	}

	// Once 20s pass and the 3 Ready members stabilize (stabilizedReady=3,
	// availableBudget=3-1=2), excess deletion safely trims 3 -> maxTotal=1
	// while keeping minAvailable=1 stabilized Ready member.
	now = now.Add(20 * time.Second)
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: poolKey})
	require.NoError(t, err)
	r.exp().Forget(poolKey)

	list = &sandboxv1beta1.SandboxList{}
	require.NoError(t, c.List(ctx, list, client.InNamespace(ns)))
	require.Len(t, list.Items, 1)
}

func TestReconcilePool_UpdatedReplicas_OrderIndependentAcrossSharedRawHash(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	for _, reverseOrder := range []bool{false, true} {
		name := "forward-order"
		if reverseOrder {
			name = "reverse-order"
		}
		t.Run(name, func(t *testing.T) {
			scheme := newTestScheme()
			const ns, poolName = "default", "order-independent-pool"
			poolNameHash := sandboxcontrollers.NameHash(poolName)

			// Step 1: template starts with implicit secure-by-default DNS (NetworkPolicy == nil).
			tmplImplicitDNS := createTemplate(ns)
			// Step 2: template sets spec.networkPolicy: {} (leaves DNS untouched, same raw blueprint hash).
			tmplExplicitNP := tmplImplicitDNS.DeepCopy()
			tmplExplicitNP.Spec.NetworkPolicy = &extensionsv1beta1.NetworkPolicySpec{}
			// Step 3: metadata-only Pod template annotation edit changes the raw blueprint hash,
			// forcing both members through vettedHashes.
			tmplAnnotated := tmplExplicitNP.DeepCopy()
			tmplAnnotated.Spec.PodTemplate.ObjectMeta.Annotations = map[string]string{"note": "metadata-edit"}

			wp := newTestPool(poolName, tmplAnnotated.Name, 2)
			wp.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
				Type: extensionsv1beta1.OnReplenishSandboxWarmPoolUpdateStrategyType,
			}

			makeSB := func(sbName string, tmpl *extensionsv1beta1.SandboxTemplate) *sandboxv1beta1.Sandbox {
				sb := createPoolSandbox(poolName, ns, poolNameHash, tmpl, "-"+sbName)
				sb.Name = sbName
				sb.UID = types.UID("uid-" + sbName)
				sb.Labels[sandboxv1beta1.SandboxLaunchTypeLabel] = sandboxv1beta1.SandboxLaunchTypeWarm
				sb.OwnerReferences = []metav1.OwnerReference{{
					APIVersion: extensionsv1beta1.GroupVersion.String(),
					Kind:       extensionsv1beta1.SandboxWarmPoolKind,
					Name:       poolName,
					UID:        wp.UID,
					Controller: new(true),
				}}
				sb.Status.Conditions = []metav1.Condition{{
					Type:               string(sandboxv1beta1.SandboxConditionReady),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: now.Add(-5 * time.Minute)},
				}}
				return sb
			}

			staleOldDNS := makeSB("a-old-dns", tmplImplicitDNS)
			freshNewDNS := makeSB("b-new-dns", tmplExplicitNP)
			// Verify precondition: both members carry the exact same raw template hash label
			// despite having different effective DNS settings.
			require.Equal(t,
				staleOldDNS.Labels[sandboxv1beta1.SandboxTemplateHashLabel],
				freshNewDNS.Labels[sandboxv1beta1.SandboxTemplateHashLabel],
			)
			require.NotEqual(t, staleOldDNS.Spec.PodTemplate.Spec.DNSPolicy, freshNewDNS.Spec.PodTemplate.Spec.DNSPolicy)

			c := fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(&extensionsv1beta1.SandboxWarmPool{}, &sandboxv1beta1.Sandbox{}).
				WithIndex(&sandboxv1beta1.Sandbox{}, sandboxWarmPoolLabelIndex, sandboxWarmPoolLabelIndexer).
				WithObjects(wp, tmplAnnotated, staleOldDNS, freshNewDNS).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if err := cl.List(ctx, list, opts...); err != nil {
							return err
						}
						if sbList, ok := list.(*sandboxv1beta1.SandboxList); ok && reverseOrder && len(sbList.Items) == 2 {
							sbList.Items[0], sbList.Items[1] = sbList.Items[1], sbList.Items[0]
						}
						return nil
					},
				}).
				Build()

			poolKey := types.NamespacedName{Namespace: ns, Name: poolName}
			r := &SandboxWarmPoolReconciler{
				Client:       c,
				Scheme:       scheme,
				MaxBatchSize: 300,
				now:          func() time.Time { return now },
			}

			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: poolKey})
			require.NoError(t, err)

			got := &extensionsv1beta1.SandboxWarmPool{}
			require.NoError(t, c.Get(ctx, poolKey, got))
			require.Equal(t, int32(2), got.Status.Replicas)
			require.Equal(t, int32(2), got.Status.ReadyReplicas)
			require.NotNil(t, got.Status.UpdatedReplicas)
			require.NotNil(t, got.Status.UpdatedReadyReplicas)
			require.Equal(t, int32(1), *got.Status.UpdatedReplicas)
			require.Equal(t, int32(1), *got.Status.UpdatedReadyReplicas)
		})
	}
}

func TestReconcilePool_RollingUpdate_NetworkPolicyChangeReplacesWithoutMetadataEdit(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	scheme := newTestScheme()
	const ns, poolName = "default", "rolling-netpol-pool"
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	// Template starts with implicit secure-by-default DNS (NetworkPolicy == nil).
	tmplImplicitDNS := createTemplate(ns)
	// Change spec.networkPolicy from nil to {} WITHOUT any metadata edit: raw
	// SandboxBlueprint hash stays identical, but ApplySandboxSecureDefaults DNS
	// settings change.
	tmplExplicitNP := tmplImplicitDNS.DeepCopy()
	tmplExplicitNP.Spec.NetworkPolicy = &extensionsv1beta1.NetworkPolicySpec{}

	rawOld, err := computeSandboxBlueprintHash(tmplImplicitDNS)
	require.NoError(t, err)
	rawNew, err := computeSandboxBlueprintHash(tmplExplicitNP)
	require.NoError(t, err)
	require.Equal(t, rawOld, rawNew, "precondition: raw SandboxBlueprint hash is unchanged")

	wp := newTestPool(poolName, tmplExplicitNP.Name, 2)
	wp.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
		Type: extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType,
		RollingUpdate: &extensionsv1beta1.RollingUpdateSandboxWarmPool{
			MaxSurge:       new(intstr.FromInt32(1)),
			MaxUnavailable: new(intstr.FromInt32(0)),
		},
	}

	objs := []runtime.Object{wp, tmplExplicitNP}
	for i := range 2 {
		sb := createPoolSandbox(poolName, ns, poolNameHash, tmplImplicitDNS, fmt.Sprintf("-old-%d", i))
		sb.UID = types.UID(fmt.Sprintf("uid-old-%d", i))
		sb.Labels[sandboxv1beta1.SandboxLaunchTypeLabel] = sandboxv1beta1.SandboxLaunchTypeWarm
		sb.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       extensionsv1beta1.SandboxWarmPoolKind,
			Name:       poolName,
			UID:        wp.UID,
			Controller: new(true),
		}}
		sb.Status.Conditions = []metav1.Condition{{
			Type:               string(sandboxv1beta1.SandboxConditionReady),
			Status:             metav1.ConditionTrue,
			LastTransitionTime: metav1.Time{Time: now.Add(-5 * time.Minute)},
		}}
		objs = append(objs, sb)
	}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&extensionsv1beta1.SandboxWarmPool{}, &sandboxv1beta1.Sandbox{}).
		WithIndex(&sandboxv1beta1.Sandbox{}, sandboxWarmPoolLabelIndex, sandboxWarmPoolLabelIndexer).
		WithRuntimeObjects(objs...).Build()
	poolKey := types.NamespacedName{Namespace: ns, Name: poolName}
	r := &SandboxWarmPoolReconciler{
		Client:       c,
		Scheme:       scheme,
		MaxBatchSize: 300,
		now:          func() time.Time { return now },
	}

	// Pass 1: both old-DNS members must be classified stale (UpdatedReplicas=0)
	// and RollingUpdate must surge 1 fresh member with the new effective DNS.
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: poolKey})
	require.NoError(t, err)
	r.exp().Forget(poolKey)

	got := &extensionsv1beta1.SandboxWarmPool{}
	require.NoError(t, c.Get(ctx, poolKey, got))
	require.NotNil(t, got.Status.UpdatedReplicas)
	require.NotNil(t, got.Status.UpdatedReadyReplicas)
	require.Equal(t, int32(0), *got.Status.UpdatedReplicas)
	require.Equal(t, int32(0), *got.Status.UpdatedReadyReplicas)

	list := &sandboxv1beta1.SandboxList{}
	require.NoError(t, c.List(ctx, list, client.InNamespace(ns)))
	require.Len(t, list.Items, 3, "RollingUpdate should surge a fresh member despite matching raw hash")

	// Mark the new member Ready and reconcile: one stale member should be deleted.
	for i := range list.Items {
		if !isSandboxReady(&list.Items[i]) {
			require.Empty(t, list.Items[i].Spec.PodTemplate.Spec.DNSPolicy)
			list.Items[i].Status.Conditions = []metav1.Condition{{
				Type:               string(sandboxv1beta1.SandboxConditionReady),
				Status:             metav1.ConditionTrue,
				LastTransitionTime: metav1.Time{Time: now},
			}}
			require.NoError(t, c.Status().Update(ctx, &list.Items[i]))
		}
	}
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: poolKey})
	require.NoError(t, err)
	r.exp().Forget(poolKey)

	require.NoError(t, c.Get(ctx, poolKey, got))
	require.Equal(t, int32(1), *got.Status.UpdatedReplicas)
	require.Equal(t, int32(1), *got.Status.UpdatedReadyReplicas)
	list = &sandboxv1beta1.SandboxList{}
	require.NoError(t, c.List(ctx, list, client.InNamespace(ns)))
	require.Len(t, list.Items, 2, "one stale member should be replaced after fresh surge is Ready")
}

func TestReconcilePool_RollingUpdate_InvalidBoundsPausesAndEmitsWarning(t *testing.T) {
	ctx := context.Background()
	h := newRollingTestHarness(t, 3, &extensionsv1beta1.RollingUpdateSandboxWarmPool{
		MaxSurge:       new(intstr.FromString("99999999999999999999999%")),
		MaxUnavailable: new(intstr.FromInt32(0)),
	}, nil)
	recorder := events.NewFakeRecorder(10)
	h.r.Recorder = recorder

	// Must NOT silently substitute maxSurge=0 -> deadlock-guard maxUnavailable=1
	// and delete a Ready stale member; must pause rollout and emit a Warning event.
	h.step(ctx)
	require.Len(t, h.list(ctx), 3, "invalid maxSurge must not delete Ready stale members")

	select {
	case ev := <-recorder.Events:
		require.Contains(t, ev, "Warning")
		require.Contains(t, ev, reasonInvalidRollingUpdate)
	default:
		t.Fatal("expected InvalidRollingUpdate Warning event to be recorded")
	}
}

func TestSandboxClaim_RollingUpdate_MutatedRepresentativeDoesNotPoisonCache(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme()
	const ns, poolName = "default", "rolling-rep-mutated-pool"
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	v1 := createTemplate(ns)
	v1.UID = "tmpl-uid-rep-mutate"
	v2 := v1.DeepCopy()
	v2.ResourceVersion = "20"
	v2.Spec.PodTemplate.Spec.Containers[0].Image = "test-image-v2"

	wp := newTestPool(poolName, v2.Name, 3)
	wp.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
		Type: extensionsv1beta1.RollingUpdateSandboxWarmPoolUpdateStrategyType,
	}

	makeSB := func(name string, tmpl *extensionsv1beta1.SandboxTemplate, node, rv string) *sandboxv1beta1.Sandbox {
		sb := createPoolSandbox(poolName, ns, poolNameHash, tmpl, "-"+name)
		sb.Name = name
		sb.UID = types.UID("uid-" + name)
		sb.ResourceVersion = rv
		ApplySandboxSecureDefaults(tmpl, &sb.Spec.PodTemplate.Spec)
		sb.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       extensionsv1beta1.SandboxWarmPoolKind,
			Name:       poolName,
			UID:        wp.UID,
			Controller: new(true),
		}}
		sb.Status.NodeName = node
		sb.Status.PodIPs = []string{"10.0.0.1"}
		sb.Status.Conditions = []metav1.Condition{{
			Type:   string(sandboxv1beta1.SandboxConditionReady),
			Status: metav1.ConditionTrue,
		}}
		return sb
	}

	// Ready members A and B are both queued with stale v1 blueprint hash H.
	// Before the representative Get returns for A, A's live blueprint in the
	// cluster has already mutated to v2 (fresh).
	sbA := makeSB("a-mutated", v1, "node-a", "10")
	sbB := makeSB("b-still-stale", v1, "node-b", "11")
	sbC := makeSB("c-fresh", v2, "node-c", "12")

	sq := queue.NewSimpleSandboxQueue()
	h := &sandboxEventHandler{sandboxQueue: sq}
	h.Create(ctx, event.CreateEvent{Object: sbA}, nil)
	h.Create(ctx, event.CreateEvent{Object: sbB}, nil)

	// Now mutate A in the API server to match v2 WITHOUT firing a watch update
	// yet, so its queue snapshot still carries stale hash H.
	sbALive := sbA.DeepCopy()
	sbALive.ResourceVersion = "15"
	sbALive.Spec.PodTemplate.Spec.Containers[0].Image = "test-image-v2"

	claim1 := &extensionsv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-1", Namespace: ns, UID: "claim-uid-1"},
		Spec:       extensionsv1beta1.SandboxClaimSpec{WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: poolName}},
	}
	claim2 := &extensionsv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-2", Namespace: ns, UID: "claim-uid-2"},
		Spec:       extensionsv1beta1.SandboxClaimSpec{WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: poolName}},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(wp, v2, sbALive, sbB, sbC, claim1, claim2).Build()
	r := &SandboxClaimReconciler{Client: c, Scheme: scheme, WarmSandboxQueue: sq}

	// Claim 1 picks A (now refreshed as fresh) and must NOT cache true under old stale hash H.
	cand1, _, _, err := r.getCandidate(ctx, claim1)
	require.NoError(t, err)
	require.Equal(t, "a-mutated", cand1.Name)

	// Now fresh C joins behind stale B in FIFO order. Because stale hash H was
	// not poisoned with true, Claim 2 must pick fresh C ahead of stale B.
	h.Create(ctx, event.CreateEvent{Object: sbC}, nil)
	cand2, _, _, err := r.getCandidate(ctx, claim2)
	require.NoError(t, err)
	require.Equal(t, "c-fresh", cand2.Name)
}
