/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	k8errors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	"sigs.k8s.io/agent-sandbox/extensions/controllers/queue"
	asmetrics "sigs.k8s.io/agent-sandbox/internal/metrics"
)

const testTeardownFinalizer = "example.com/sandbox-teardown"

func newTerminatingClaimReconciler(t *testing.T, c client.Client, apiReader client.Reader, q queue.SandboxQueue) *SandboxClaimReconciler {
	t.Helper()
	return &SandboxClaimReconciler{
		Client:                          c,
		APIReader:                       apiReader,
		Scheme:                          newScheme(t),
		Recorder:                        events.NewFakeRecorder(10),
		Tracer:                          asmetrics.NewNoOp(),
		WarmSandboxQueue:                q,
		DisableObservabilityAnnotations: true,
	}
}

func requirePoolOwned(t *testing.T, ctx context.Context, c client.Reader, name string) {
	t.Helper()
	sb := &sandboxv1beta1.Sandbox{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "default", Name: name}, sb))
	ref := metav1.GetControllerOf(sb)
	require.NotNil(t, ref)
	require.Equal(t, extensionsv1beta1.SandboxWarmPoolKind, ref.Kind)
	require.Contains(t, sb.Labels, warmPoolSandboxLabel)
	require.NotContains(t, sb.Labels, extensionsv1beta1.SandboxIDLabel)
}

func requireQueued(t *testing.T, q queue.SandboxQueue, name string) {
	t.Helper()
	poolKey := queue.GetNamespacedWarmPoolName("default", "test-pool")
	got, ok := q.Get(poolKey)
	require.True(t, ok, "expected candidate %q to remain queued", name)
	require.Equal(t, name, got.Name)
}

func TestSandboxClaimTerminating_StaleCacheSkipsReadoptionAndMutation(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name              string
		withStatus        bool
		fromLabel         bool
		checkSB1PoolOwned bool
		makeSB1           func() *sandboxv1beta1.Sandbox
	}{
		{
			name:       "status and annotation point to deleted sandbox",
			withStatus: true,
		},
		{
			name: "annotation only points to deleted sandbox",
		},
		{
			name:      "deprecated label points to deleted sandbox",
			fromLabel: true,
		},
		{
			name: "annotation points to unadoptable warm pool sandbox",
			makeSB1: func() *sandboxv1beta1.Sandbox {
				sb := newPoolCandidateSandbox("sb-1")
				delete(sb.Labels, warmPoolSandboxLabel)
				return sb
			},
		},
		{
			name: "annotation points to sandbox owned by another claim",
			makeSB1: func() *sandboxv1beta1.Sandbox {
				sb := newPoolCandidateSandbox("sb-1")
				sb.OwnerReferences = []metav1.OwnerReference{{
					APIVersion: extensionsv1beta1.GroupVersion.String(),
					Kind:       extensionsv1beta1.SandboxClaimKind,
					Name:       "other-claim",
					UID:        "other-claim-uid",
					Controller: new(true),
				}}
				return sb
			},
		},
		{
			name:              "annotation points to pending warm pool adoption",
			checkSB1PoolOwned: true,
			makeSB1: func() *sandboxv1beta1.Sandbox {
				return newPoolCandidateSandbox("sb-1")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newScheme(t)
			_, template, warmPool, _ := newOptimisticLockTestObjects()
			claim := &extensionsv1beta1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-claim",
					Namespace:  "default",
					UID:        "claim-uid-123",
					Finalizers: []string{testTeardownFinalizer},
				},
				Spec: extensionsv1beta1.SandboxClaimSpec{
					WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: "test-pool"},
				},
			}
			if tc.fromLabel {
				claim.Labels = map[string]string{extensionsv1beta1.DeprecatedAssignedSandboxNameLabel: "sb-1"}
			} else {
				claim.Annotations = map[string]string{extensionsv1beta1.AssignedSandboxNameAnnotation: "sb-1"}
			}
			if tc.withStatus {
				claim.Status = extensionsv1beta1.SandboxClaimStatus{
					SandboxStatus: extensionsv1beta1.SandboxStatus{
						Name:        "sb-1",
						PodIPs:      []string{"10.0.0.1"},
						ServiceFQDN: "sb-1.default.svc.cluster.local",
					},
					Conditions: []metav1.Condition{{
						Type:               string(sandboxv1beta1.SandboxConditionReady),
						Status:             metav1.ConditionTrue,
						Reason:             "Ready",
						LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second)),
					}},
				}
			}

			spare := newPoolCandidateSandbox("pool-sb-2")
			objs := []client.Object{template, warmPool, claim, spare}
			if tc.makeSB1 != nil {
				objs = append(objs, tc.makeSB1())
			}
			rawClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objs...).
				WithStatusSubresource(claim).
				Build()

			key := types.NamespacedName{Namespace: "default", Name: "test-claim"}
			staleClaim := &extensionsv1beta1.SandboxClaim{}
			require.NoError(t, rawClient.Get(ctx, key, staleClaim))
			require.NoError(t, rawClient.Delete(ctx, staleClaim.DeepCopy()))

			var claimPatches, claimUpdates, statusPatches, sandboxPatches int
			cachedClient := interceptor.NewClient(rawClient, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if cl, ok := obj.(*extensionsv1beta1.SandboxClaim); ok && k == key {
						staleClaim.DeepCopyInto(cl)
						return nil
					}
					return c.Get(ctx, k, obj, opts...)
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					switch obj.(type) {
					case *extensionsv1beta1.SandboxClaim:
						claimPatches++
					case *sandboxv1beta1.Sandbox:
						sandboxPatches++
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*extensionsv1beta1.SandboxClaim); ok {
						claimUpdates++
					}
					return c.Update(ctx, obj, opts...)
				},
				SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if _, ok := obj.(*extensionsv1beta1.SandboxClaim); ok && sub == "status" {
						statusPatches++
					}
					return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
				},
			})

			q := queue.NewSimpleSandboxQueue()
			q.Add(queue.GetNamespacedWarmPoolName("default", "test-pool"), queue.SandboxKey{Namespace: "default", Name: "pool-sb-2"})
			r := newTerminatingClaimReconciler(t, cachedClient, rawClient, q)

			res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			require.NoError(t, err)
			require.True(t, res.IsZero(), "expected no requeue, got %+v", res)
			require.Zero(t, claimPatches)
			require.Zero(t, claimUpdates)
			require.Zero(t, statusPatches)
			require.Zero(t, sandboxPatches)

			live := &extensionsv1beta1.SandboxClaim{}
			require.NoError(t, rawClient.Get(ctx, key, live))
			require.False(t, live.DeletionTimestamp.IsZero())
			if tc.fromLabel {
				require.Equal(t, "sb-1", live.Labels[extensionsv1beta1.DeprecatedAssignedSandboxNameLabel])
			} else {
				require.Equal(t, "sb-1", live.Annotations[extensionsv1beta1.AssignedSandboxNameAnnotation])
			}
			if tc.withStatus {
				require.Equal(t, "sb-1", live.Status.SandboxStatus.Name)
				require.Equal(t, []string{"10.0.0.1"}, live.Status.SandboxStatus.PodIPs)
				require.Equal(t, "sb-1.default.svc.cluster.local", live.Status.SandboxStatus.ServiceFQDN)
				ready := meta.FindStatusCondition(live.Status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
				require.NotNil(t, ready)
				require.Equal(t, metav1.ConditionTrue, ready.Status)
			}

			requirePoolOwned(t, ctx, rawClient, "pool-sb-2")
			requireQueued(t, q, "pool-sb-2")
			if tc.checkSB1PoolOwned {
				requirePoolOwned(t, ctx, rawClient, "sb-1")
			}
		})
	}
}

func TestSandboxClaimTerminating_ClearReferenceOptimisticLockClosesDeleteRace(t *testing.T) {
	ctx := context.Background()
	scheme := newScheme(t)
	_, template, warmPool, _ := newOptimisticLockTestObjects()
	claim := &extensionsv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-claim",
			Namespace:  "default",
			UID:        "claim-uid-123",
			Finalizers: []string{testTeardownFinalizer},
			Annotations: map[string]string{
				extensionsv1beta1.AssignedSandboxNameAnnotation: "sb-1",
			},
		},
		Spec: extensionsv1beta1.SandboxClaimSpec{
			WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: "test-pool"},
		},
		Status: extensionsv1beta1.SandboxClaimStatus{
			SandboxStatus: extensionsv1beta1.SandboxStatus{
				Name:   "sb-1",
				PodIPs: []string{"10.0.0.1"},
			},
		},
	}
	spare := newPoolCandidateSandbox("pool-sb-2")
	rawClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(template, warmPool, claim, spare).
		WithStatusSubresource(claim).
		Build()

	key := types.NamespacedName{Namespace: "default", Name: "test-claim"}
	initial := &extensionsv1beta1.SandboxClaim{}
	require.NoError(t, rawClient.Get(ctx, key, initial))

	var patchAttempts, statusPatches int
	cachedClient := interceptor.NewClient(rawClient, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*extensionsv1beta1.SandboxClaim); ok {
				patchAttempts++
				data, err := patch.Data(obj)
				require.NoError(t, err)
				require.Contains(t, string(data), fmt.Sprintf(`"resourceVersion":%q`, initial.ResourceVersion))
				// Simulate Delete(claim) committing between ensureClaimActive and the locked Patch.
				live := &extensionsv1beta1.SandboxClaim{}
				require.NoError(t, rawClient.Get(ctx, key, live))
				require.NoError(t, rawClient.Delete(ctx, live))
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if _, ok := obj.(*extensionsv1beta1.SandboxClaim); ok && sub == "status" {
				statusPatches++
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})

	q := queue.NewSimpleSandboxQueue()
	q.Add(queue.GetNamespacedWarmPoolName("default", "test-pool"), queue.SandboxKey{Namespace: "default", Name: "pool-sb-2"})
	r := newTerminatingClaimReconciler(t, cachedClient, rawClient, q)

	res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err)
	require.True(t, res.IsZero())
	require.Equal(t, 1, patchAttempts)
	require.Zero(t, statusPatches)

	live := &extensionsv1beta1.SandboxClaim{}
	require.NoError(t, rawClient.Get(ctx, key, live))
	require.Equal(t, "sb-1", live.Annotations[extensionsv1beta1.AssignedSandboxNameAnnotation])
	require.Equal(t, "sb-1", live.Status.SandboxStatus.Name)
	requirePoolOwned(t, ctx, rawClient, "pool-sb-2")
	requireQueued(t, q, "pool-sb-2")
}

func TestSandboxClaimTerminating_AdoptionConflictAbortsAndRequeuesCandidate(t *testing.T) {
	ctx := context.Background()
	scheme := newScheme(t)
	_, template, warmPool, _ := newOptimisticLockTestObjects()
	claim := &extensionsv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-claim",
			Namespace:  "default",
			UID:        "claim-uid-123",
			Finalizers: []string{testTeardownFinalizer},
		},
		Spec: extensionsv1beta1.SandboxClaimSpec{
			WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: "test-pool"},
		},
	}
	candidate := newPoolCandidateSandbox("pool-sb-1")
	rawClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(template, warmPool, claim, candidate).
		WithStatusSubresource(claim).
		Build()

	key := types.NamespacedName{Namespace: "default", Name: "test-claim"}
	staleClaim := &extensionsv1beta1.SandboxClaim{}
	require.NoError(t, rawClient.Get(ctx, key, staleClaim))
	require.NoError(t, rawClient.Delete(ctx, staleClaim.DeepCopy()))

	var claimUpdates, statusPatches int
	cachedClient := interceptor.NewClient(rawClient, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if cl, ok := obj.(*extensionsv1beta1.SandboxClaim); ok && k == key {
				staleClaim.DeepCopyInto(cl)
				return nil
			}
			return c.Get(ctx, k, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*extensionsv1beta1.SandboxClaim); ok {
				claimUpdates++
			}
			return c.Update(ctx, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if _, ok := obj.(*extensionsv1beta1.SandboxClaim); ok && sub == "status" {
				statusPatches++
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})

	q := queue.NewSimpleSandboxQueue()
	q.Add(queue.GetNamespacedWarmPoolName("default", "test-pool"), queue.SandboxKey{Namespace: "default", Name: "pool-sb-1"})
	r := newTerminatingClaimReconciler(t, cachedClient, rawClient, q)

	res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err)
	require.True(t, res.IsZero())
	require.Equal(t, 1, claimUpdates, "retryAdoptionAnnotation must not issue a second Update on a terminating claim")
	require.Zero(t, statusPatches)

	live := &extensionsv1beta1.SandboxClaim{}
	require.NoError(t, rawClient.Get(ctx, key, live))
	require.NotContains(t, live.Annotations, extensionsv1beta1.AssignedSandboxNameAnnotation)
	require.Empty(t, live.Status.SandboxStatus.Name)
	requirePoolOwned(t, ctx, rawClient, "pool-sb-1")
	requireQueued(t, q, "pool-sb-1")
}

func TestSandboxClaimTerminating_AdoptSandboxFromCandidatesGuardsDeletionTimestamp(t *testing.T) {
	ctx := context.Background()
	scheme := newScheme(t)
	_, template, warmPool, _ := newOptimisticLockTestObjects()
	now := metav1.Now()
	claim := &extensionsv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-claim",
			Namespace:         "default",
			UID:               "claim-uid-123",
			Finalizers:        []string{testTeardownFinalizer},
			DeletionTimestamp: &now,
		},
		Spec: extensionsv1beta1.SandboxClaimSpec{
			WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: "test-pool"},
		},
	}
	candidate := newPoolCandidateSandbox("pool-sb-1")
	var claimUpdates int
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(template, warmPool, claim, candidate).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				claimUpdates++
				return inner.Update(ctx, obj, opts...)
			},
		}).
		Build()

	q := queue.NewSimpleSandboxQueue()
	q.Add(queue.GetNamespacedWarmPoolName("default", "test-pool"), queue.SandboxKey{Namespace: "default", Name: "pool-sb-1"})
	r := newTerminatingClaimReconciler(t, c, c, q)

	adopted, pending, err := r.adoptSandboxFromCandidates(ctx, claim)
	require.ErrorIs(t, err, errClaimTerminating)
	require.Nil(t, adopted)
	require.Zero(t, pending)
	require.Zero(t, claimUpdates)
	requirePoolOwned(t, ctx, c, "pool-sb-1")
	requireQueued(t, q, "pool-sb-1")
}

func TestSandboxClaimTerminating_ResolveAdoptionCompletionStopsOnDelete(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name          string
		deleteSandbox bool
		noFinalizer   bool
	}{
		{name: "conflict while candidate remains pool-owned"},
		{name: "not found preserves assigned reference", deleteSandbox: true},
		{name: "not found when claim already gone", deleteSandbox: true, noFinalizer: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newScheme(t)
			_, template, warmPool, _ := newOptimisticLockTestObjects()
			claim := &extensionsv1beta1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "default",
					UID:       "claim-uid-123",
				},
				Spec: extensionsv1beta1.SandboxClaimSpec{
					WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: "test-pool"},
				},
			}
			if !tc.noFinalizer {
				claim.Finalizers = []string{testTeardownFinalizer}
			}
			candidate := newPoolCandidateSandbox("pool-sb-1")
			rawClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(template, warmPool, claim, candidate).
				WithStatusSubresource(claim).
				Build()

			key := types.NamespacedName{Namespace: "default", Name: "test-claim"}
			var sandboxPatches, statusPatches int
			cachedClient := interceptor.NewClient(rawClient, interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if sb, ok := obj.(*sandboxv1beta1.Sandbox); ok && sb.Name == "pool-sb-1" {
						sandboxPatches++
						if sandboxPatches == 1 {
							live := &extensionsv1beta1.SandboxClaim{}
							require.NoError(t, rawClient.Get(ctx, key, live))
							require.NoError(t, rawClient.Delete(ctx, live))
							if tc.deleteSandbox {
								liveSB := &sandboxv1beta1.Sandbox{}
								require.NoError(t, rawClient.Get(ctx, client.ObjectKeyFromObject(sb), liveSB))
								require.NoError(t, rawClient.Delete(ctx, liveSB))
								return k8errors.NewNotFound(schema.GroupResource{Group: sandboxv1beta1.GroupVersion.Group, Resource: "sandboxes"}, sb.Name)
							}
							return k8errors.NewConflict(schema.GroupResource{Group: sandboxv1beta1.GroupVersion.Group, Resource: "sandboxes"}, sb.Name, errors.New("conflict"))
						}
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
				SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if _, ok := obj.(*extensionsv1beta1.SandboxClaim); ok && sub == "status" {
						statusPatches++
					}
					return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
				},
			})

			q := queue.NewSimpleSandboxQueue()
			q.Add(queue.GetNamespacedWarmPoolName("default", "test-pool"), queue.SandboxKey{Namespace: "default", Name: "pool-sb-1"})
			r := newTerminatingClaimReconciler(t, cachedClient, rawClient, q)

			res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			require.NoError(t, err)
			require.True(t, res.IsZero())
			require.Equal(t, 1, sandboxPatches)
			require.Zero(t, statusPatches)

			live := &extensionsv1beta1.SandboxClaim{}
			if tc.noFinalizer {
				require.True(t, k8errors.IsNotFound(rawClient.Get(ctx, key, live)))
				return
			}
			require.NoError(t, rawClient.Get(ctx, key, live))
			require.Equal(t, "pool-sb-1", live.Annotations[extensionsv1beta1.AssignedSandboxNameAnnotation])
			require.Empty(t, live.Status.SandboxStatus.Name)
			if !tc.deleteSandbox {
				requirePoolOwned(t, ctx, rawClient, "pool-sb-1")
				requireQueued(t, q, "pool-sb-1")
			}
		})
	}
}

func TestSandboxClaimTerminating_ColdCreateSkipped(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name           string
		forceColdStart bool
	}{
		{name: "empty warm pool"},
		{name: "forced cold start with env", forceColdStart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newScheme(t)
			_, template, warmPool, _ := newOptimisticLockTestObjects()
			template.Spec.EnvVarsInjectionPolicy = extensionsv1beta1.EnvVarsInjectionPolicyAllowed
			claim := &extensionsv1beta1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-claim",
					Namespace:  "default",
					UID:        "claim-uid-123",
					Finalizers: []string{testTeardownFinalizer},
				},
				Spec: extensionsv1beta1.SandboxClaimSpec{
					WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: "test-pool"},
				},
			}
			if tc.forceColdStart {
				claim.Spec.Env = []extensionsv1beta1.EnvVar{{Name: "FOO", Value: "bar"}}
			}

			rawClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(template, warmPool, claim).
				WithStatusSubresource(claim).
				Build()

			key := types.NamespacedName{Namespace: "default", Name: "test-claim"}
			staleClaim := &extensionsv1beta1.SandboxClaim{}
			require.NoError(t, rawClient.Get(ctx, key, staleClaim))
			require.NoError(t, rawClient.Delete(ctx, staleClaim.DeepCopy()))

			var statusPatches int
			cachedClient := interceptor.NewClient(rawClient, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if cl, ok := obj.(*extensionsv1beta1.SandboxClaim); ok && k == key {
						staleClaim.DeepCopyInto(cl)
						return nil
					}
					return c.Get(ctx, k, obj, opts...)
				},
				SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if _, ok := obj.(*extensionsv1beta1.SandboxClaim); ok && sub == "status" {
						statusPatches++
					}
					return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
				},
			})

			r := newTerminatingClaimReconciler(t, cachedClient, rawClient, queue.NewSimpleSandboxQueue())
			res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			require.NoError(t, err)
			require.True(t, res.IsZero())
			require.Zero(t, statusPatches)

			cold := &sandboxv1beta1.Sandbox{}
			require.True(t, k8errors.IsNotFound(rawClient.Get(ctx, key, cold)))
		})
	}
}

func TestSandboxClaimTerminating_StatusConflictDoesNotOverwriteStatus(t *testing.T) {
	ctx := context.Background()
	scheme := newScheme(t)
	claim, template, warmPool, adopted := newOptimisticLockTestObjects()
	claim.Finalizers = []string{testTeardownFinalizer}
	claim.Status.SandboxStatus = extensionsv1beta1.SandboxStatus{
		Name:   "orig-sb",
		PodIPs: []string{"10.0.0.1"},
	}

	rawClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(template, warmPool, claim, adopted).
		WithStatusSubresource(claim).
		Build()

	key := types.NamespacedName{Namespace: "default", Name: "test-claim"}
	var statusPatches int
	cachedClient := interceptor.NewClient(rawClient, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if _, ok := obj.(*extensionsv1beta1.SandboxClaim); ok && sub == "status" {
				statusPatches++
				if statusPatches == 1 {
					live := &extensionsv1beta1.SandboxClaim{}
					require.NoError(t, rawClient.Get(ctx, key, live))
					require.NoError(t, rawClient.Delete(ctx, live))
				}
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})

	r := newTerminatingClaimReconciler(t, cachedClient, rawClient, queue.NewSimpleSandboxQueue())
	res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err)
	require.True(t, res.IsZero())
	require.Equal(t, 1, statusPatches, "retryStatusPatchOnFreshBase must not retry on a terminating claim")

	live := &extensionsv1beta1.SandboxClaim{}
	require.NoError(t, rawClient.Get(ctx, key, live))
	require.Equal(t, "orig-sb", live.Status.SandboxStatus.Name)
	require.Equal(t, []string{"10.0.0.1"}, live.Status.SandboxStatus.PodIPs)
	require.Empty(t, live.Status.Conditions)
	require.Empty(t, live.Annotations[asmetrics.ClaimFirstReadyAnnotation])
}

func TestSandboxClaimTerminating_UpdateStatusReturnsNonAuthoritative(t *testing.T) {
	ctx := context.Background()
	scheme := newScheme(t)
	now := metav1.Now()
	claim := &extensionsv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-claim",
			Namespace:         "default",
			UID:               "claim-uid-123",
			Finalizers:        []string{testTeardownFinalizer},
			DeletionTimestamp: &now,
		},
		Status: extensionsv1beta1.SandboxClaimStatus{
			SandboxStatus: extensionsv1beta1.SandboxStatus{Name: "sb-2"},
		},
	}
	var statusPatches int
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(claim).
		WithStatusSubresource(claim).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, inner client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				statusPatches++
				return inner.SubResource(sub).Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	r := newTerminatingClaimReconciler(t, c, c, queue.NewSimpleSandboxQueue())
	auth, err := r.updateStatus(ctx, &extensionsv1beta1.SandboxClaimStatus{SandboxStatus: extensionsv1beta1.SandboxStatus{Name: "sb-1"}}, claim)
	require.NoError(t, err)
	require.False(t, auth)
	auth, err = r.updateStatus(ctx, claim.Status.DeepCopy(), claim)
	require.NoError(t, err)
	require.False(t, auth)
	require.Zero(t, statusPatches)
}

func TestSandboxClaimTerminating_InitializeAnnotationsReloadStopsReconcile(t *testing.T) {
	ctx := context.Background()
	scheme := newScheme(t)
	_, template, warmPool, _ := newOptimisticLockTestObjects()
	claim := &extensionsv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-claim",
			Namespace:  "default",
			UID:        "claim-uid-123",
			Finalizers: []string{testTeardownFinalizer},
		},
		Spec: extensionsv1beta1.SandboxClaimSpec{
			WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: "test-pool"},
		},
	}
	candidate := newPoolCandidateSandbox("pool-sb-1")
	rawClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(template, warmPool, claim, candidate).
		WithStatusSubresource(claim).
		Build()

	key := types.NamespacedName{Namespace: "default", Name: "test-claim"}
	staleClaim := &extensionsv1beta1.SandboxClaim{}
	require.NoError(t, rawClient.Get(ctx, key, staleClaim))
	require.NoError(t, rawClient.Delete(ctx, staleClaim.DeepCopy()))

	var claimUpdates, statusPatches int
	cachedClient := interceptor.NewClient(rawClient, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if cl, ok := obj.(*extensionsv1beta1.SandboxClaim); ok && k == key {
				staleClaim.DeepCopyInto(cl)
				return nil
			}
			return c.Get(ctx, k, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*extensionsv1beta1.SandboxClaim); ok {
				claimUpdates++
			}
			return c.Update(ctx, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if _, ok := obj.(*extensionsv1beta1.SandboxClaim); ok && sub == "status" {
				statusPatches++
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})

	q := queue.NewSimpleSandboxQueue()
	q.Add(queue.GetNamespacedWarmPoolName("default", "test-pool"), queue.SandboxKey{Namespace: "default", Name: "pool-sb-1"})
	r := newTerminatingClaimReconciler(t, cachedClient, rawClient, q)
	r.DisableObservabilityAnnotations = false

	res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err)
	require.True(t, res.IsZero())
	require.Zero(t, claimUpdates)
	require.Zero(t, statusPatches)
	requirePoolOwned(t, ctx, rawClient, "pool-sb-1")
	requireQueued(t, q, "pool-sb-1")
}

func TestSandboxClaimNormalWarmAdoption_ZeroAPIReaderCalls(t *testing.T) {
	ctx := context.Background()
	scheme := newScheme(t)
	_, template, warmPool, _ := newOptimisticLockTestObjects()
	claim := &extensionsv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-claim",
			Namespace: "default",
			UID:       "claim-uid-123",
		},
		Spec: extensionsv1beta1.SandboxClaimSpec{
			WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: "test-pool"},
		},
	}
	candidate := newPoolCandidateSandbox("pool-sb-1")
	rawClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(template, warmPool, claim, candidate).
		WithStatusSubresource(claim).
		Build()

	var apiReaderGets int
	apiReader := interceptor.NewClient(rawClient, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			apiReaderGets++
			return c.Get(ctx, k, obj, opts...)
		},
	})

	q := queue.NewSimpleSandboxQueue()
	q.Add(queue.GetNamespacedWarmPoolName("default", "test-pool"), queue.SandboxKey{Namespace: "default", Name: "pool-sb-1"})
	r := newTerminatingClaimReconciler(t, rawClient, apiReader, q)

	key := types.NamespacedName{Namespace: "default", Name: "test-claim"}
	for range 2 {
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		require.NoError(t, err)
		require.True(t, res.IsZero())
	}
	require.Zero(t, apiReaderGets, "normal warm adoption and steady-state reconcile must not call APIReader")

	live := &extensionsv1beta1.SandboxClaim{}
	require.NoError(t, rawClient.Get(ctx, key, live))
	require.Equal(t, "pool-sb-1", live.Status.SandboxStatus.Name)
}

func TestSandboxClaimTerminating_ColdCreateRechecksClaimAfterNamedSandboxNotFound(t *testing.T) {
	ctx := context.Background()
	scheme := newScheme(t)
	_, template, warmPool, _ := newOptimisticLockTestObjects()
	claim := &extensionsv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-claim",
			Namespace:  "default",
			UID:        "claim-uid-123",
			Finalizers: []string{testTeardownFinalizer},
		},
		Spec: extensionsv1beta1.SandboxClaimSpec{
			WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: "test-pool"},
		},
		Status: extensionsv1beta1.SandboxClaimStatus{
			SandboxStatus: extensionsv1beta1.SandboxStatus{Name: "sb-1", PodIPs: []string{"10.0.0.1"}},
		},
	}
	rawClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(template, warmPool, claim).
		WithStatusSubresource(claim).
		Build()

	key := types.NamespacedName{Namespace: "default", Name: "test-claim"}
	var sandboxAPIGets int
	apiReader := interceptor.NewClient(rawClient, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*sandboxv1beta1.Sandbox); ok && k.Name == "sb-1" {
				sandboxAPIGets++
				// First Get is in getOrCreateSandbox; second is in reconcileActive's cold-start guard.
				if sandboxAPIGets == 2 {
					live := &extensionsv1beta1.SandboxClaim{}
					require.NoError(t, rawClient.Get(ctx, key, live))
					require.NoError(t, rawClient.Delete(ctx, live))
				}
			}
			return c.Get(ctx, k, obj, opts...)
		},
	})

	var statusPatches int
	cachedClient := interceptor.NewClient(rawClient, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if _, ok := obj.(*extensionsv1beta1.SandboxClaim); ok && sub == "status" {
				statusPatches++
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})

	r := newTerminatingClaimReconciler(t, cachedClient, apiReader, queue.NewSimpleSandboxQueue())
	res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err)
	require.True(t, res.IsZero())
	require.Equal(t, 2, sandboxAPIGets)
	require.Zero(t, statusPatches)

	cold := &sandboxv1beta1.Sandbox{}
	require.True(t, k8errors.IsNotFound(rawClient.Get(ctx, key, cold)))
	live := &extensionsv1beta1.SandboxClaim{}
	require.NoError(t, rawClient.Get(ctx, key, live))
	require.Equal(t, "sb-1", live.Status.SandboxStatus.Name)
}
