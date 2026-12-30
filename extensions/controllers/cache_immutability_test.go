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
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandboxcontrollers "sigs.k8s.io/agent-sandbox/controllers"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
)

type cachedObjectKey struct {
	gvk schema.GroupVersionKind
	key types.NamespacedName
}

// sharedCacheClient wraps a controller-runtime fake client and mirrors
// CacheReader's UnsafeDisableDeepCopy contract: reads that pass
// UnsafeDisableDeepCopy receive shallow copies backed by shared cached entries
// with cleared TypeMeta, while writes reject objects whose backing maps or
// slices still alias a cached entry.
type sharedCacheClient struct {
	client.WithWatch
	scheme *runtime.Scheme

	mu                  sync.Mutex
	cached              map[cachedObjectKey]client.Object
	snapshots           map[cachedObjectKey]client.Object
	unsafeGets          map[schema.GroupVersionKind]int
	safeGets            map[schema.GroupVersionKind]int
	unsafeLists         map[schema.GroupVersionKind]int
	safeLists           map[schema.GroupVersionKind]int
	updatedSnapshots    map[types.NamespacedName][]client.Object
	deletePreconditions map[types.NamespacedName]client.Preconditions
	onUpdate            func(obj client.Object) error
}

func newSharedCacheClient(t *testing.T, scheme *runtime.Scheme, initialObjs ...client.Object) *sharedCacheClient {
	t.Helper()

	base := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&extensionsv1beta1.SandboxWarmPool{}).
		WithIndex(&sandboxv1beta1.Sandbox{}, sandboxWarmPoolLabelIndex, sandboxWarmPoolLabelIndexer).
		WithIndex(&extensionsv1beta1.SandboxWarmPool{}, extensionsv1beta1.TemplateRefField, sandboxTemplateRefNameIndexer).
		WithIndex(&extensionsv1beta1.SandboxClaim{}, extensionsv1beta1.WarmPoolRefField, func(obj client.Object) []string {
			claim := obj.(*extensionsv1beta1.SandboxClaim)
			if claim.Spec.WarmPoolRef.Name == "" {
				return nil
			}
			return []string{claim.Spec.WarmPoolRef.Name}
		}).
		WithObjects(initialObjs...).
		Build()

	c := &sharedCacheClient{
		WithWatch:           base,
		scheme:              scheme,
		cached:              make(map[cachedObjectKey]client.Object, len(initialObjs)),
		snapshots:           make(map[cachedObjectKey]client.Object, len(initialObjs)),
		unsafeGets:          make(map[schema.GroupVersionKind]int),
		safeGets:            make(map[schema.GroupVersionKind]int),
		unsafeLists:         make(map[schema.GroupVersionKind]int),
		safeLists:           make(map[schema.GroupVersionKind]int),
		updatedSnapshots:    make(map[types.NamespacedName][]client.Object),
		deletePreconditions: make(map[types.NamespacedName]client.Preconditions),
	}

	ctx := context.Background()
	for _, obj := range initialObjs {
		gvk, err := apiutil.GVKForObject(obj, scheme)
		require.NoError(t, err)
		raw, err := scheme.New(gvk)
		require.NoError(t, err)
		stored := raw.(client.Object)
		nn := client.ObjectKeyFromObject(obj)
		require.NoError(t, base.Get(ctx, nn, stored))
		// CacheReader skips SetGroupVersionKind when UnsafeDisableDeepCopy is set.
		stored.GetObjectKind().SetGroupVersionKind(schema.GroupVersionKind{})
		ck := cachedObjectKey{gvk: gvk, key: nn}
		c.cached[ck] = stored
		c.snapshots[ck] = stored.DeepCopyObject().(client.Object)
	}
	return c
}

func (c *sharedCacheClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	var getOpts client.GetOptions
	getOpts.ApplyOptions(opts)
	gvk, err := apiutil.GVKForObject(obj, c.scheme)
	if err != nil {
		return err
	}

	c.mu.Lock()
	if getOpts.UnsafeDisableDeepCopy != nil && *getOpts.UnsafeDisableDeepCopy {
		c.unsafeGets[gvk]++
		stored, ok := c.cached[cachedObjectKey{gvk: gvk, key: key}]
		c.mu.Unlock()
		if !ok {
			return c.WithWatch.Get(ctx, key, obj, opts...)
		}
		reflect.Indirect(reflect.ValueOf(obj)).Set(reflect.Indirect(reflect.ValueOf(stored)))
		return nil
	}
	c.safeGets[gvk]++
	c.mu.Unlock()
	return c.WithWatch.Get(ctx, key, obj, opts...)
}

func (c *sharedCacheClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.WithWatch.List(ctx, list, opts...); err != nil {
		return err
	}
	var listOpts client.ListOptions
	listOpts.ApplyOptions(opts)
	listGVK, err := apiutil.GVKForObject(list, c.scheme)
	if err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if listOpts.UnsafeDisableDeepCopy == nil || !*listOpts.UnsafeDisableDeepCopy {
		c.safeLists[listGVK]++
		return nil
	}
	c.unsafeLists[listGVK]++

	items, err := meta.ExtractList(list)
	if err != nil {
		return err
	}
	for i, item := range items {
		obj := item.(client.Object)
		gvk, err := apiutil.GVKForObject(obj, c.scheme)
		if err != nil {
			return err
		}
		if stored, ok := c.cached[cachedObjectKey{gvk: gvk, key: client.ObjectKeyFromObject(obj)}]; ok {
			items[i] = stored
		}
	}
	return meta.SetList(list, items)
}

func (c *sharedCacheClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if err := c.checkNoCachedAlias(obj); err != nil {
		return err
	}
	c.mu.Lock()
	hook := c.onUpdate
	c.mu.Unlock()
	if hook != nil {
		if err := hook(obj); err != nil {
			return err
		}
	}
	if err := c.WithWatch.Update(ctx, obj, opts...); err != nil {
		return err
	}
	c.mu.Lock()
	nn := client.ObjectKeyFromObject(obj)
	c.updatedSnapshots[nn] = append(c.updatedSnapshots[nn], obj.DeepCopyObject().(client.Object))
	c.mu.Unlock()
	return nil
}

func (c *sharedCacheClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if err := c.checkNoCachedAlias(obj); err != nil {
		return err
	}
	return c.WithWatch.Patch(ctx, obj, patch, opts...)
}

func (c *sharedCacheClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	var delOpts client.DeleteOptions
	delOpts.ApplyOptions(opts)
	if delOpts.Preconditions != nil {
		pc := client.Preconditions{}
		if delOpts.Preconditions.UID != nil {
			uid := *delOpts.Preconditions.UID
			pc.UID = &uid
		}
		if delOpts.Preconditions.ResourceVersion != nil {
			rv := *delOpts.Preconditions.ResourceVersion
			pc.ResourceVersion = &rv
		}
		c.mu.Lock()
		c.deletePreconditions[client.ObjectKeyFromObject(obj)] = pc
		c.mu.Unlock()
	}
	return c.WithWatch.Delete(ctx, obj, opts...)
}

func (c *sharedCacheClient) Status() client.SubResourceWriter {
	return &sharedCacheStatusWriter{SubResourceWriter: c.WithWatch.Status(), parent: c}
}

type sharedCacheStatusWriter struct {
	client.SubResourceWriter
	parent *sharedCacheClient
}

func (w *sharedCacheStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if err := w.parent.checkNoCachedAlias(obj); err != nil {
		return err
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

func (w *sharedCacheStatusWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	if err := w.parent.checkNoCachedAlias(obj); err != nil {
		return err
	}
	return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
}

func (c *sharedCacheClient) checkNoCachedAlias(obj client.Object) error {
	gvk, err := apiutil.GVKForObject(obj, c.scheme)
	if err != nil {
		return err
	}
	c.mu.Lock()
	stored, ok := c.cached[cachedObjectKey{gvk: gvk, key: client.ObjectKeyFromObject(obj)}]
	c.mu.Unlock()
	if !ok {
		return nil
	}
	if reflect.ValueOf(obj).Pointer() == reflect.ValueOf(stored).Pointer() {
		return fmt.Errorf("write passed cached %s %s directly without DeepCopy", gvk.Kind, client.ObjectKeyFromObject(obj))
	}
	if mapsAlias(obj.GetLabels(), stored.GetLabels()) {
		return fmt.Errorf("write for %s %s aliases cached labels map", gvk.Kind, client.ObjectKeyFromObject(obj))
	}
	if mapsAlias(obj.GetAnnotations(), stored.GetAnnotations()) {
		return fmt.Errorf("write for %s %s aliases cached annotations map", gvk.Kind, client.ObjectKeyFromObject(obj))
	}
	if slicesAlias(obj.GetOwnerReferences(), stored.GetOwnerReferences()) {
		return fmt.Errorf("write for %s %s aliases cached ownerReferences slice", gvk.Kind, client.ObjectKeyFromObject(obj))
	}
	if sb, ok := obj.(*sandboxv1beta1.Sandbox); ok {
		cachedSB := stored.(*sandboxv1beta1.Sandbox)
		if mapsAlias(sb.Spec.PodTemplate.ObjectMeta.Labels, cachedSB.Spec.PodTemplate.ObjectMeta.Labels) {
			return fmt.Errorf("write for Sandbox %s aliases cached pod template labels", client.ObjectKeyFromObject(obj))
		}
		if mapsAlias(sb.Spec.PodTemplate.ObjectMeta.Annotations, cachedSB.Spec.PodTemplate.ObjectMeta.Annotations) {
			return fmt.Errorf("write for Sandbox %s aliases cached pod template annotations", client.ObjectKeyFromObject(obj))
		}
		if slicesAlias(sb.Spec.PodTemplate.Spec.Containers, cachedSB.Spec.PodTemplate.Spec.Containers) {
			return fmt.Errorf("write for Sandbox %s aliases cached pod template containers", client.ObjectKeyFromObject(obj))
		}
	}
	return nil
}

func mapsAlias[M ~map[K]V, K comparable, V any](a, b M) bool {
	return a != nil && b != nil && reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

func slicesAlias[S ~[]E, E any](a, b S) bool {
	return len(a) > 0 && len(b) > 0 && reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

func (c *sharedCacheClient) assertUnchanged(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for ck, snapshot := range c.snapshots {
		require.Equal(t, snapshot, c.cached[ck], "cached %s %s was mutated in place", ck.gvk.Kind, ck.key)
	}
}

func TestNeedsWarmLaunchTypeLabel(t *testing.T) {
	nilLabels := &sandboxv1beta1.Sandbox{}
	require.True(t, needsWarmLaunchTypeLabel(nilLabels))
	require.Nil(t, nilLabels.Labels, "read-only label check must not allocate labels map")

	missing := &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"existing": "value"}}}
	require.True(t, needsWarmLaunchTypeLabel(missing))
	require.Equal(t, map[string]string{"existing": "value"}, missing.Labels)

	cold := &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{sandboxv1beta1.SandboxLaunchTypeLabel: "cold"}}}
	require.True(t, needsWarmLaunchTypeLabel(cold))
	require.Equal(t, "cold", cold.Labels[sandboxv1beta1.SandboxLaunchTypeLabel])

	warm := &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{sandboxv1beta1.SandboxLaunchTypeLabel: sandboxv1beta1.SandboxLaunchTypeWarm}}}
	require.False(t, needsWarmLaunchTypeLabel(warm))
}

func TestWarmPoolReconcilePreservesCachedObjects(t *testing.T) {
	const (
		namespace = "default"
		poolName  = "pool"
	)
	poolNameHash := sandboxcontrollers.NameHash(poolName)
	poolKey := types.NamespacedName{Namespace: namespace, Name: poolName}
	sandboxListGVK := sandboxv1beta1.GroupVersion.WithKind("SandboxList")
	templateGVK := extensionsv1beta1.GroupVersion.WithKind("SandboxTemplate")
	warmPoolGVK := extensionsv1beta1.GroupVersion.WithKind("SandboxWarmPool")
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	newWarmPool := func(replicas int32, strategy extensionsv1beta1.SandboxWarmPoolUpdateStrategyType) *extensionsv1beta1.SandboxWarmPool {
		wp := &extensionsv1beta1.SandboxWarmPool{
			ObjectMeta: metav1.ObjectMeta{
				Name:       poolName,
				Namespace:  namespace,
				UID:        "pool-uid",
				Generation: 1,
			},
			Spec: extensionsv1beta1.SandboxWarmPoolSpec{
				Replicas:    new(replicas),
				TemplateRef: extensionsv1beta1.SandboxTemplateRef{Name: "test-template"},
			},
		}
		if strategy != "" {
			wp.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{Type: strategy}
		}
		return wp
	}

	markReady := func(sb *sandboxv1beta1.Sandbox) {
		sb.CreationTimestamp = metav1.NewTime(now.Add(-time.Minute))
		sb.Status.Conditions = []metav1.Condition{
			{
				Type:               string(sandboxv1beta1.SandboxConditionReady),
				Status:             metav1.ConditionTrue,
				LastTransitionTime: sb.CreationTimestamp,
			},
		}
	}

	t.Run("steady state reads cache without deep copy and keeps warmPool copied", func(t *testing.T) {
		scheme := newTestScheme()
		template := createTemplate(namespace)
		warmPool := newWarmPool(1, extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType)
		sb := createPoolSandbox(poolName, namespace, poolNameHash, template, "-ready")
		sb.UID = "sb-ready"
		sb.Labels[sandboxv1beta1.SandboxLaunchTypeLabel] = sandboxv1beta1.SandboxLaunchTypeWarm
		markReady(sb)
		require.NoError(t, controllerutil.SetControllerReference(warmPool, sb, scheme))

		c := newSharedCacheClient(t, scheme, warmPool, template, sb)
		r := &SandboxWarmPoolReconciler{
			Client:       c,
			Scheme:       scheme,
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			Recorder:     events.NewFakeRecorder(10),
			now:          func() time.Time { return now },
		}

		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: poolKey})
		require.NoError(t, err)
		c.assertUnchanged(t)
		require.Positive(t, c.unsafeLists[sandboxListGVK])
		require.Positive(t, c.unsafeGets[templateGVK])
		require.Zero(t, c.unsafeGets[warmPoolGVK], "SandboxWarmPool Get must remain deep-copied")
		require.Positive(t, c.safeGets[warmPoolGVK])
	})

	t.Run("label backfill and metadata sync rebind and preserve cache", func(t *testing.T) {
		scheme := newTestScheme()
		template := createTemplate(namespace)
		template.Spec.PodTemplate.ObjectMeta.Labels = map[string]string{"app": "sandbox"}
		template.Spec.PodTemplate.ObjectMeta.Annotations = map[string]string{"note": "v1"}
		warmPool := newWarmPool(0, extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType)

		sb := createPoolSandbox(poolName, namespace, poolNameHash, template, "-drift")
		sb.UID = "sb-drift"
		markReady(sb)
		require.NoError(t, controllerutil.SetControllerReference(warmPool, sb, scheme))

		// Update the template annotation so the same reconcile runs both
		// launch-type backfill and pod-metadata sync before deleting the excess
		// sandbox under replicas=0.
		template.Spec.PodTemplate.ObjectMeta.Annotations = map[string]string{"note": "v2"}

		c := newSharedCacheClient(t, scheme, warmPool, template, sb)
		r := &SandboxWarmPoolReconciler{
			Client:       c,
			Scheme:       scheme,
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			now:          func() time.Time { return now },
		}

		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: poolKey})
		require.NoError(t, err)
		c.assertUnchanged(t)

		sbKey := client.ObjectKeyFromObject(sb)
		updates := c.updatedSnapshots[sbKey]
		require.Len(t, updates, 2, "expected separate launch-type backfill and metadata sync updates")
		finalUpdated := updates[1].(*sandboxv1beta1.Sandbox)
		require.Equal(t, sandboxv1beta1.SandboxLaunchTypeWarm, finalUpdated.Labels[sandboxv1beta1.SandboxLaunchTypeLabel])
		require.Equal(t, "v2", finalUpdated.Spec.PodTemplate.ObjectMeta.Annotations["note"])

		pc, deleted := c.deletePreconditions[sbKey]
		require.True(t, deleted, "expected excess sandbox deletion")
		require.NotNil(t, pc.ResourceVersion)
		require.Equal(t, finalUpdated.ResourceVersion, *pc.ResourceVersion, "delete precondition must carry latest ResourceVersion after updates")
	})

	t.Run("orphan adoption rebinds and preserves cache", func(t *testing.T) {
		scheme := newTestScheme()
		template := createTemplate(namespace)
		warmPool := newWarmPool(0, extensionsv1beta1.OnReplenishSandboxWarmPoolUpdateStrategyType)

		orphan := createPoolSandbox(poolName, namespace, poolNameHash, template, "-orphan")
		orphan.UID = "sb-orphan"
		markReady(orphan)

		c := newSharedCacheClient(t, scheme, warmPool, template, orphan)
		r := &SandboxWarmPoolReconciler{
			Client:       c,
			Scheme:       scheme,
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			now:          func() time.Time { return now },
		}

		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: poolKey})
		require.NoError(t, err)
		c.assertUnchanged(t)

		orphanKey := client.ObjectKeyFromObject(orphan)
		updates := c.updatedSnapshots[orphanKey]
		require.Len(t, updates, 1)
		adopted := updates[0].(*sandboxv1beta1.Sandbox)
		require.Equal(t, sandboxv1beta1.SandboxLaunchTypeWarm, adopted.Labels[sandboxv1beta1.SandboxLaunchTypeLabel])
		require.True(t, metav1.IsControlledBy(adopted, warmPool))

		pc, deleted := c.deletePreconditions[orphanKey]
		require.True(t, deleted, "expected adopted excess sandbox deletion")
		require.NotNil(t, pc.ResourceVersion)
		require.Equal(t, adopted.ResourceVersion, *pc.ResourceVersion)
	})

	t.Run("failed metadata sync keeps prior accepted ResourceVersion", func(t *testing.T) {
		scheme := newTestScheme()
		template := createTemplate(namespace)
		template.Spec.PodTemplate.ObjectMeta.Annotations = map[string]string{"note": "v1"}
		warmPool := newWarmPool(0, extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType)

		sb := createPoolSandbox(poolName, namespace, poolNameHash, template, "-fail")
		sb.UID = "sb-fail"
		markReady(sb)
		require.NoError(t, controllerutil.SetControllerReference(warmPool, sb, scheme))
		template.Spec.PodTemplate.ObjectMeta.Annotations = map[string]string{"note": "v2"}

		c := newSharedCacheClient(t, scheme, warmPool, template, sb)
		var calls int
		c.onUpdate = func(obj client.Object) error {
			calls++
			if calls == 2 {
				// Simulate a client mutation/error on the rejected metadata sync.
				obj.SetResourceVersion("rejected-rv")
				return errors.New("injected update failure")
			}
			return nil
		}

		r := &SandboxWarmPoolReconciler{
			Client:       c,
			Scheme:       scheme,
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			now:          func() time.Time { return now },
		}

		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: poolKey})
		require.Error(t, err)
		c.assertUnchanged(t)

		sbKey := client.ObjectKeyFromObject(sb)
		require.Len(t, c.updatedSnapshots[sbKey], 1)
		pc, deleted := c.deletePreconditions[sbKey]
		require.True(t, deleted)
		require.NotNil(t, pc.ResourceVersion)
		require.Equal(t, c.updatedSnapshots[sbKey][0].GetResourceVersion(), *pc.ResourceVersion)
	})

	t.Run("failed launch-type backfill carries warm label into metadata sync", func(t *testing.T) {
		scheme := newTestScheme()
		template := createTemplate(namespace)
		template.Spec.PodTemplate.ObjectMeta.Annotations = map[string]string{"note": "v1"}
		warmPool := newWarmPool(0, extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType)

		sb := createPoolSandbox(poolName, namespace, poolNameHash, template, "-backfill-fail")
		sb.UID = "sb-backfill-fail"
		markReady(sb)
		require.NoError(t, controllerutil.SetControllerReference(warmPool, sb, scheme))
		template.Spec.PodTemplate.ObjectMeta.Annotations = map[string]string{"note": "v2"}

		c := newSharedCacheClient(t, scheme, warmPool, template, sb)
		var calls int
		c.onUpdate = func(obj client.Object) error {
			calls++
			if calls == 1 {
				obj.SetResourceVersion("rejected-rv")
				return errors.New("injected backfill failure")
			}
			return nil
		}

		r := &SandboxWarmPoolReconciler{
			Client:       c,
			Scheme:       scheme,
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			now:          func() time.Time { return now },
		}

		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: poolKey})
		require.Error(t, err)
		c.assertUnchanged(t)

		sbKey := client.ObjectKeyFromObject(sb)
		require.Equal(t, 2, calls)
		require.Len(t, c.updatedSnapshots[sbKey], 1)
		synced := c.updatedSnapshots[sbKey][0].(*sandboxv1beta1.Sandbox)
		require.Equal(t, sandboxv1beta1.SandboxLaunchTypeWarm, synced.Labels[sandboxv1beta1.SandboxLaunchTypeLabel])
		require.Equal(t, "v2", synced.Spec.PodTemplate.ObjectMeta.Annotations["note"])

		pc, deleted := c.deletePreconditions[sbKey]
		require.True(t, deleted)
		require.NotNil(t, pc.ResourceVersion)
		require.Equal(t, synced.ResourceVersion, *pc.ResourceVersion)
	})

	t.Run("hash-only drift and metadata sync conflict preserve cache", func(t *testing.T) {
		scheme := newTestScheme()
		template := createTemplate(namespace)
		template.Spec.PodTemplate.ObjectMeta.Annotations = map[string]string{"note": "v1"}
		warmPool := newWarmPool(2, extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType)

		hashOnly := createPoolSandbox(poolName, namespace, poolNameHash, template, "-hash-only")
		hashOnly.UID = "sb-hash-only"
		hashOnly.Labels[sandboxv1beta1.SandboxLaunchTypeLabel] = sandboxv1beta1.SandboxLaunchTypeWarm
		hashOnly.Labels[sandboxv1beta1.SandboxTemplateHashLabel] = "older-hash"
		hashOnly.Spec.PodTemplate.ObjectMeta.Labels[sandboxv1beta1.SandboxTemplateHashLabel] = "older-hash"
		hashOnly.Spec.PodTemplate.ObjectMeta.Annotations = map[string]string{"note": "v1"}
		markReady(hashOnly)
		require.NoError(t, controllerutil.SetControllerReference(warmPool, hashOnly, scheme))

		conflictSB := createPoolSandbox(poolName, namespace, poolNameHash, template, "-conflict")
		conflictSB.UID = "sb-conflict"
		conflictSB.Labels[sandboxv1beta1.SandboxLaunchTypeLabel] = sandboxv1beta1.SandboxLaunchTypeWarm
		conflictSB.Labels[sandboxv1beta1.SandboxTemplateHashLabel] = "older-hash"
		conflictSB.Spec.PodTemplate.ObjectMeta.Annotations = map[string]string{"note": "stale"}
		markReady(conflictSB)
		require.NoError(t, controllerutil.SetControllerReference(warmPool, conflictSB, scheme))

		c := newSharedCacheClient(t, scheme, warmPool, template, hashOnly, conflictSB)
		conflictAttempts := 0
		c.onUpdate = func(obj client.Object) error {
			if obj.GetName() == conflictSB.Name {
				conflictAttempts++
				return k8serrors.NewConflict(sandboxv1beta1.GroupVersion.WithResource("sandboxes").GroupResource(), obj.GetName(), errors.New("conflict"))
			}
			return nil
		}

		r := &SandboxWarmPoolReconciler{
			Client:       c,
			Scheme:       scheme,
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			now:          func() time.Time { return now },
		}

		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: poolKey})
		require.NoError(t, err)
		c.assertUnchanged(t)
		require.Empty(t, c.updatedSnapshots[client.ObjectKeyFromObject(hashOnly)])
		require.Equal(t, 1, conflictAttempts)
	})

	t.Run("scale up preserves cached template", func(t *testing.T) {
		scheme := newTestScheme()
		template := createTemplate(namespace)
		template.Spec.PodTemplate.ObjectMeta.Labels = map[string]string{"app": "sandbox"}
		template.Spec.PodTemplate.ObjectMeta.Annotations = map[string]string{"note": "v1"}
		warmPool := newWarmPool(1, extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType)

		c := newSharedCacheClient(t, scheme, warmPool, template)
		r := &SandboxWarmPoolReconciler{
			Client:                 c,
			Scheme:                 scheme,
			MaxBatchSize:           sandboxCreateDeleteMaxBatchSize,
			EnableWarmPoolEviction: true,
			now:                    func() time.Time { return now },
		}

		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: poolKey})
		require.NoError(t, err)
		c.assertUnchanged(t)

		var created sandboxv1beta1.SandboxList
		require.NoError(t, c.WithWatch.List(context.Background(), &created, client.InNamespace(namespace)))
		require.Len(t, created.Items, 1)
	})

	t.Run("stale and stuck deletions preserve cache", func(t *testing.T) {
		scheme := newTestScheme()
		template := createTemplate(namespace)
		warmPool := newWarmPool(2, extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType)

		stale := createPoolSandbox(poolName, namespace, poolNameHash, template, "-stale")
		stale.UID = "sb-stale"
		stale.Labels[sandboxv1beta1.SandboxTemplateHashLabel] = "different-hash"
		stale.Spec.PodTemplate.Spec.Containers[0].Image = "old-image"
		markReady(stale)
		require.NoError(t, controllerutil.SetControllerReference(warmPool, stale, scheme))

		stuck := createPoolSandbox(poolName, namespace, poolNameHash, template, "-stuck")
		stuck.UID = "sb-stuck"
		stuck.Labels[sandboxv1beta1.SandboxLaunchTypeLabel] = sandboxv1beta1.SandboxLaunchTypeWarm
		stuck.CreationTimestamp = metav1.NewTime(now.Add(-DefaultWarmPoolReadinessGracePeriod - time.Minute))
		require.NoError(t, controllerutil.SetControllerReference(warmPool, stuck, scheme))

		c := newSharedCacheClient(t, scheme, warmPool, template, stale, stuck)
		r := &SandboxWarmPoolReconciler{
			Client:       c,
			Scheme:       scheme,
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			now:          func() time.Time { return now },
		}

		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: poolKey})
		require.NoError(t, err)
		c.assertUnchanged(t)
		require.Contains(t, c.deletePreconditions, client.ObjectKeyFromObject(stale))
		require.Contains(t, c.deletePreconditions, client.ObjectKeyFromObject(stuck))
	})

	t.Run("concurrent excess deletions preserve uncopied cache entries", func(t *testing.T) {
		scheme := newTestScheme()
		template := createTemplate(namespace)
		warmPool := newWarmPool(1, extensionsv1beta1.OnReplenishSandboxWarmPoolUpdateStrategyType)

		// Give the unready sandbox (index 4) an older CreationTimestamp than
		// the oldest ready sandbox (index 0) while staying within the 5m
		// readiness grace period, so sorting must prefer unready-before-ready
		// rather than newest-first alone.
		ages := []time.Duration{
			3 * time.Minute,  // index 0: oldest ready -> kept
			2 * time.Minute,  // index 1: ready -> deleted
			1 * time.Minute,  // index 2: ready -> deleted
			30 * time.Second, // index 3: newest ready -> deleted
			4 * time.Minute,  // index 4: older than index 0, unready -> deleted
		}
		objs := []client.Object{warmPool, template}
		sandboxes := make([]*sandboxv1beta1.Sandbox, 0, len(ages))
		for i, age := range ages {
			sb := createPoolSandbox(poolName, namespace, poolNameHash, template, fmt.Sprintf("-excess-%d", i))
			sb.UID = types.UID(fmt.Sprintf("sb-excess-%d", i))
			sb.ResourceVersion = fmt.Sprintf("%d", 10+i)
			sb.Labels[sandboxv1beta1.SandboxLaunchTypeLabel] = sandboxv1beta1.SandboxLaunchTypeWarm
			if i < 4 {
				markReady(sb)
			}
			// Set CreationTimestamp after markReady, which overwrites it.
			sb.CreationTimestamp = metav1.NewTime(now.Add(-age))
			require.NoError(t, controllerutil.SetControllerReference(warmPool, sb, scheme))
			sandboxes = append(sandboxes, sb)
			objs = append(objs, sb)
		}

		c := newSharedCacheClient(t, scheme, objs...)
		r := &SandboxWarmPoolReconciler{
			Client:       c,
			Scheme:       scheme,
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			now:          func() time.Time { return now },
		}

		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: poolKey})
		require.NoError(t, err)
		c.assertUnchanged(t)
		require.Positive(t, c.unsafeLists[sandboxListGVK])

		// The oldest ready sandbox (index 0) must be kept; the unready sandbox
		// (index 4) and the three newest ready sandboxes (indices 1-3) must be
		// deleted with their original UID and ResourceVersion preconditions.
		require.NotContains(t, c.deletePreconditions, client.ObjectKeyFromObject(sandboxes[0]))
		for _, sb := range sandboxes[1:] {
			precond, ok := c.deletePreconditions[client.ObjectKeyFromObject(sb)]
			require.True(t, ok, "expected delete precondition for %s", sb.Name)
			require.NotNil(t, precond.UID)
			require.Equal(t, sb.UID, *precond.UID)
			require.NotNil(t, precond.ResourceVersion)
			require.Equal(t, sb.ResourceVersion, *precond.ResourceVersion)
		}
	})
}

func TestWatchMappersPreserveCachedObjects(t *testing.T) {
	const namespace = "default"
	scheme := newTestScheme()
	template := createTemplate(namespace)
	warmPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "pool-1",
			Namespace:   namespace,
			Labels:      map[string]string{"env": "test"},
			Annotations: map[string]string{"owner": "team"},
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{Name: template.Name},
		},
	}
	unboundClaim := &extensionsv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "claim-unbound",
			Namespace: namespace,
			Labels:    map[string]string{"tier": "dev"},
		},
		Spec: extensionsv1beta1.SandboxClaimSpec{
			WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: warmPool.Name},
		},
	}
	boundClaim := &extensionsv1beta1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "claim-bound",
			Namespace: namespace,
		},
		Spec: extensionsv1beta1.SandboxClaimSpec{
			WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: warmPool.Name},
		},
		Status: extensionsv1beta1.SandboxClaimStatus{
			SandboxStatus: extensionsv1beta1.SandboxStatus{Name: "sb-1"},
		},
	}

	c := newSharedCacheClient(t, scheme, template, warmPool, unboundClaim, boundClaim)
	ctx := context.Background()

	wpReconciler := &SandboxWarmPoolReconciler{Client: c, Scheme: scheme}
	poolReqs := wpReconciler.findWarmPoolsForTemplate(ctx, template)
	require.Equal(t, []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: namespace, Name: "pool-1"}}}, poolReqs)

	claimReconciler := &SandboxClaimReconciler{Client: c, Scheme: scheme}
	wpClaimReqs := claimReconciler.mapWarmPoolToClaims(ctx, warmPool)
	require.Equal(t, []ctrl.Request{{NamespacedName: types.NamespacedName{Namespace: namespace, Name: "claim-unbound"}}}, wpClaimReqs)

	tmplClaimReqs := claimReconciler.mapSandboxTemplateToClaims(ctx, template)
	require.ElementsMatch(t, []ctrl.Request{
		{NamespacedName: types.NamespacedName{Namespace: namespace, Name: "claim-unbound"}},
		{NamespacedName: types.NamespacedName{Namespace: namespace, Name: "claim-bound"}},
	}, tmplClaimReqs)

	c.assertUnchanged(t)
	warmPoolListGVK := extensionsv1beta1.GroupVersion.WithKind("SandboxWarmPoolList")
	claimListGVK := extensionsv1beta1.GroupVersion.WithKind("SandboxClaimList")
	require.Equal(t, 2, c.unsafeLists[warmPoolListGVK])
	require.Equal(t, 2, c.unsafeLists[claimListGVK])
	require.Zero(t, c.safeLists[warmPoolListGVK])
	require.Zero(t, c.safeLists[claimListGVK])
}
