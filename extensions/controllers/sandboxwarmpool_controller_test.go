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

package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandboxcontrollers "sigs.k8s.io/agent-sandbox/controllers"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// Create a test scheme with extensions types registered.
func newTestScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(sandboxv1beta1.AddToScheme(scheme))
	utilruntime.Must(extensionsv1beta1.AddToScheme(scheme))
	return scheme
}

func newFakeClient(scheme *runtime.Scheme, initialObjs ...runtime.Object) client.WithWatch {
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&extensionsv1beta1.SandboxWarmPool{}).
		WithIndex(&sandboxv1beta1.Sandbox{}, sandboxWarmPoolLabelIndex, sandboxWarmPoolLabelIndexer).
		WithIndex(&extensionsv1beta1.SandboxWarmPool{}, extensionsv1beta1.TemplateRefField, sandboxTemplateRefNameIndexer).
		WithRuntimeObjects(initialObjs...).
		Build()
}

// syncPoolExpectations simulates the informer watch catching up with every
// write the reconciler issued. The fake client is strongly consistent (writes
// are immediately visible to the next List), so after a reconcile the state a
// real watch would eventually report is already in the "cache"; dropping the
// pool's expectations mirrors that. Production observation happens in
// warmPoolSandboxEventHandler; tests that exercise cache lag use
// laggingClient and withhold this call instead.
func syncPoolExpectations(r *SandboxWarmPoolReconciler, warmPool *extensionsv1beta1.SandboxWarmPool) {
	r.exp().Forget(types.NamespacedName{Namespace: warmPool.Namespace, Name: warmPool.Name})
}

func createPoolSandbox(poolName, namespace, poolNameHash string, template *extensionsv1beta1.SandboxTemplate, suffix string) *sandboxv1beta1.Sandbox {
	templateRefHash := ""
	var podTemplateHash, sandboxBlueprintHash string
	var podSpec corev1.PodSpec

	if template != nil {
		templateRefHash = sandboxcontrollers.NameHash(template.Name)
		podSpec = *template.Spec.PodTemplate.Spec.DeepCopy()
		ApplySandboxSecureDefaults(template, &podSpec)
		// If template has a version label, we could use it as part of the hash placeholder
		if v, ok := template.Spec.PodTemplate.ObjectMeta.Labels["version"]; ok {
			podTemplateHash = "pod-hash-" + v
			sandboxBlueprintHash = "blueprint-hash-" + v
		} else {
			podTemplateJSON, _ := json.Marshal(template.Spec.PodTemplate)
			podTemplateHash = sandboxcontrollers.NameHash(string(podTemplateJSON))

			sandboxBlueprintJSON, _ := json.Marshal(template.Spec.SandboxBlueprint)
			sandboxBlueprintHash = sandboxcontrollers.NameHash(string(sandboxBlueprintJSON))
		}
	} else {
		// Fallback for tests that don't provide a template
		podSpec = corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "test-container",
					Image: "test-image",
				},
			},
		}
		podTemplateJSON, _ := json.Marshal(sandboxv1beta1.PodTemplate{Spec: podSpec})
		podTemplateHash = sandboxcontrollers.NameHash(string(podTemplateJSON))

		sandboxBlueprintJSON, _ := json.Marshal(sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{Spec: podSpec}})
		sandboxBlueprintHash = sandboxcontrollers.NameHash(string(sandboxBlueprintJSON))
	}

	return &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:              poolName + suffix,
			Namespace:         namespace,
			CreationTimestamp: metav1.Now(),
			Labels: map[string]string{
				warmPoolSandboxLabel:                                 poolNameHash,
				sandboxTemplateRefHash:                               templateRefHash,
				sandboxv1beta1.DeprecatedSandboxPodTemplateHashLabel: podTemplateHash,
				sandboxv1beta1.SandboxTemplateHashLabel:              sandboxBlueprintHash,
			},
		},
		Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
			ObjectMeta: sandboxv1beta1.PodMetadata{
				Labels: map[string]string{
					warmPoolSandboxLabel:                                 poolNameHash,
					sandboxTemplateRefHash:                               templateRefHash,
					sandboxv1beta1.DeprecatedSandboxPodTemplateHashLabel: podTemplateHash,
					sandboxv1beta1.SandboxTemplateHashLabel:              sandboxBlueprintHash,
				},
			},
			Spec: podSpec,
		}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
		},
	}
}

func createTemplate(namespace string) *extensionsv1beta1.SandboxTemplate {
	return &extensionsv1beta1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-template",
			Namespace: namespace,
		},
		Spec: extensionsv1beta1.SandboxTemplateSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "test-container",
						Image: "test-image",
					},
				},
			},
		}},
		},
	}
}

func createVolumeClaimTemplate(name string, storageClass string) sandboxv1beta1.PersistentVolumeClaimTemplate {
	return sandboxv1beta1.PersistentVolumeClaimTemplate{
		EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{Name: name},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: &storageClass,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
		},
	}
}

func TestReconcilePool(t *testing.T) {
	poolName := "test-pool"
	poolNamespace := "default"
	templateName := "test-template"
	replicas := int32(3)
	zeroReplicas := int32(0)

	template := createTemplate(poolNamespace)

	warmPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      poolName,
			Namespace: poolNamespace,
			UID:       "warmpool-uid-123",
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas: &replicas,
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{
				Name: templateName,
			},
		},
	}

	poolNameHash := sandboxcontrollers.NameHash(poolName)
	scheme := newTestScheme()

	testCases := []struct {
		name             string
		replicas         *int32
		initialObjs      []runtime.Object
		expectedReplicas int32
	}{
		{
			name:             "nil replicas defaults to 1",
			replicas:         nil,
			initialObjs:      []runtime.Object{template},
			expectedReplicas: 1,
		},
		{
			name:             "creates sandboxes when pool is empty",
			replicas:         &replicas,
			initialObjs:      []runtime.Object{template},
			expectedReplicas: replicas,
		},
		{
			name:     "creates additional sandboxes when under-provisioned",
			replicas: &replicas,
			initialObjs: []runtime.Object{
				template,
				createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-abc123"),
			},
			expectedReplicas: replicas,
		},
		{
			name:     "deletes excess sandboxes when over-provisioned",
			replicas: &replicas,
			initialObjs: []runtime.Object{
				template,
				createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-abc123"),
				createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-def456"),
				createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-ghi789"),
				createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-jkl012"),
			},
			expectedReplicas: replicas,
		},
		{
			name:     "maintains correct replica count",
			replicas: &replicas,
			initialObjs: []runtime.Object{
				template,
				createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-abc123"),
				createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-def456"),
				createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-ghi789"),
			},
			expectedReplicas: replicas,
		},
		{
			name:     "zero replicas deletes all sandboxes (empty pool)",
			replicas: &zeroReplicas,
			initialObjs: []runtime.Object{
				template,
				createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-abc123"),
				createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-def456"),
				createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-ghi789"),
			},
			expectedReplicas: zeroReplicas,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			warmPool.Spec.Replicas = tc.replicas
			r := SandboxWarmPoolReconciler{
				Client:       newFakeClient(scheme, tc.initialObjs...),
				Scheme:       scheme,
				MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			}

			ctx := context.Background()

			_, err := r.reconcilePool(ctx, warmPool)
			require.NoError(t, err)

			_, err = r.reconcilePool(ctx, warmPool)
			require.NoError(t, err)

			// Verify final state - count sandboxes with correct warm pool label
			list := &sandboxv1beta1.SandboxList{}
			err = r.List(ctx, list, &client.ListOptions{Namespace: poolNamespace})
			require.NoError(t, err)

			count := int32(0)
			for _, sb := range list.Items {
				if sb.Labels[warmPoolSandboxLabel] == poolNameHash {
					count++
				}
			}

			require.Equal(t, tc.expectedReplicas, count)
			require.Equal(t, tc.expectedReplicas, warmPool.Status.Replicas)

			expectedSelector := warmPoolSandboxLabel + "=" + poolNameHash
			require.Equal(t, expectedSelector, warmPool.Status.Selector, "Status.Selector mismatch")
		})
	}
}

func TestReconcilePool_MissingTemplate(t *testing.T) {
	poolName := "testing-pool"
	poolNamespace := "default"
	templateName := "does-not-exist"
	replicas := int32(1)
	poolUID := types.UID("warmpool-uid-1570")
	scheme := newTestScheme()
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	newPool := func() *extensionsv1beta1.SandboxWarmPool {
		return &extensionsv1beta1.SandboxWarmPool{
			ObjectMeta: metav1.ObjectMeta{
				Name:      poolName,
				Namespace: poolNamespace,
				UID:       poolUID,
			},
			Spec: extensionsv1beta1.SandboxWarmPoolSpec{
				Replicas: &replicas,
				TemplateRef: extensionsv1beta1.SandboxTemplateRef{
					Name: templateName,
				},
			},
		}
	}

	t.Run("missing template emits one warning and creates nothing", func(t *testing.T) {
		warmPool := newPool()
		recorder := events.NewFakeRecorder(16)
		r := SandboxWarmPoolReconciler{
			Client:       newFakeClient(scheme),
			Scheme:       scheme,
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			Recorder:     recorder,
		}
		ctx := context.Background()

		requeue, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Equal(t, missingTemplateRequeueDelay, requeue)
		require.Equal(t, 0, countPoolOwnedSandboxes(ctx, t, r.Client, poolNamespace, poolNameHash, poolUID))
		require.Equal(t, int32(0), warmPool.Status.Replicas)
		require.Equal(t, int32(0), warmPool.Status.ReadyReplicas)

		select {
		case e := <-recorder.Events:
			require.Contains(t, e, reasonSandboxTemplateError)
			require.Contains(t, e, corev1.EventTypeWarning)
			require.Contains(t, e, `SandboxTemplate "does-not-exist" not found`)
		default:
			t.Fatal("expected a SandboxTemplateError event for a missing template")
		}

		requeue, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Equal(t, missingTemplateRequeueDelay, requeue)
		select {
		case e := <-recorder.Events:
			t.Fatalf("unexpected duplicate event while the template is still missing: %s", e)
		default:
		}
	})

	t.Run("template appearing resumes progress and creates sandboxes", func(t *testing.T) {
		warmPool := newPool()
		recorder := events.NewFakeRecorder(16)
		r := SandboxWarmPoolReconciler{
			Client:       newFakeClient(scheme),
			Scheme:       scheme,
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			Recorder:     recorder,
		}
		ctx := context.Background()

		_, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		select {
		case e := <-recorder.Events:
			require.Contains(t, e, reasonSandboxTemplateError)
		default:
			t.Fatal("expected a SandboxTemplateError event before the template appears")
		}

		template := createTemplate(poolNamespace)
		template.Name = templateName
		require.NoError(t, r.Create(ctx, template))

		requeue, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue)
		require.Equal(t, int(replicas), countPoolOwnedSandboxes(ctx, t, r.Client, poolNamespace, poolNameHash, poolUID))

		select {
		case e := <-recorder.Events:
			require.Contains(t, e, reasonWarmPoolProgressing)
			require.Contains(t, e, corev1.EventTypeNormal)
		default:
			t.Fatal("expected a WarmPoolProgressing event once the template appears")
		}
	})

	t.Run("full pool does not warn or requeue for a missing template", func(t *testing.T) {
		warmPool := newPool()
		existing := createPoolSandbox(poolName, poolNamespace, poolNameHash, nil, "-full")
		existing.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       extensionsv1beta1.SandboxWarmPoolKind,
			Name:       poolName,
			UID:        poolUID,
			Controller: new(true),
		}}
		existing.Status.Conditions = []metav1.Condition{{
			Type:   string(sandboxv1beta1.SandboxConditionReady),
			Status: metav1.ConditionTrue,
		}}

		recorder := events.NewFakeRecorder(16)
		r := SandboxWarmPoolReconciler{
			Client:       newFakeClient(scheme, existing),
			Scheme:       scheme,
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			Recorder:     recorder,
		}
		ctx := context.Background()

		requeue, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue, "a full pool must not requeue for a missing template")
		require.Equal(t, 1, countPoolOwnedSandboxes(ctx, t, r.Client, poolNamespace, poolNameHash, poolUID))
		require.Equal(t, int32(1), warmPool.Status.Replicas)

		select {
		case e := <-recorder.Events:
			t.Fatalf("a full pool must not emit an event for a missing template: %s", e)
		default:
		}
	})

	// A short pool (create deficit) whose member is unschedulable past grace,
	// and whose template is missing, has two independent blockers. Both
	// warnings must fire together. Restoring the template clears only the
	// template reason: the unschedulable hold stays, so nothing is emitted
	// and the held sandbox is not replaced.
	t.Run("short pool with unschedulable member and missing template emits both warnings", func(t *testing.T) {
		short := int32(2)
		warmPool := newPool()
		warmPool.Spec.Replicas = &short

		base := time.Now().Truncate(time.Second)
		held := createPoolSandbox(poolName, poolNamespace, poolNameHash, nil, "-held")
		held.UID = "uid-held"
		held.CreationTimestamp = metav1.Time{Time: base.Add(-10 * time.Minute)}
		held.Status.Conditions = []metav1.Condition{
			{
				Type:   string(sandboxv1beta1.SandboxConditionReady),
				Status: metav1.ConditionFalse,
			},
			{
				Type:               string(sandboxv1beta1.SandboxConditionPodScheduled),
				Status:             metav1.ConditionFalse,
				Reason:             corev1.PodReasonUnschedulable,
				LastTransitionTime: metav1.NewTime(base),
			},
		}
		held.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       extensionsv1beta1.SandboxWarmPoolKind,
			Name:       poolName,
			UID:        poolUID,
			Controller: new(true),
		}}

		recorder := events.NewFakeRecorder(16)
		r := SandboxWarmPoolReconciler{
			Client:       newFakeClient(scheme, held),
			Scheme:       scheme,
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			Recorder:     recorder,
			now:          func() time.Time { return base },
		}
		ctx := context.Background()

		requeue, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Equal(t, min(missingTemplateRequeueDelay, DefaultUnschedulableRecheckInterval), requeue)
		require.Equal(t, 1, countPoolOwnedSandboxes(ctx, t, r.Client, poolNamespace, poolNameHash, poolUID),
			"the unschedulable member is held and the missing template blocks the deficit create")

		seen := map[string]bool{}
		for range 2 {
			select {
			case e := <-recorder.Events:
				require.Contains(t, e, corev1.EventTypeWarning)
				switch {
				case strings.Contains(e, reasonSandboxTemplateError):
					seen[reasonSandboxTemplateError] = true
				case strings.Contains(e, reasonWarmPoolNotProgressing):
					seen[reasonWarmPoolNotProgressing] = true
				default:
					t.Fatalf("unexpected event: %s", e)
				}
			default:
				t.Fatal("expected SandboxTemplateError and WarmPoolNotProgressing warnings")
			}
		}
		require.True(t, seen[reasonSandboxTemplateError], "missing template must warn while the pool is short")
		require.True(t, seen[reasonWarmPoolNotProgressing], "unschedulable member past grace must warn alongside the missing template")
		select {
		case e := <-recorder.Events:
			t.Fatalf("unexpected extra event: %s", e)
		default:
		}

		template := createTemplate(poolNamespace)
		template.Name = templateName
		require.NoError(t, r.Create(ctx, template))

		_, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: poolNamespace, Name: held.Name}, &sandboxv1beta1.Sandbox{}),
			"restoring the template must leave the unschedulable hold in place")
		select {
		case e := <-recorder.Events:
			t.Fatalf("restoring the template must emit nothing while the unschedulable hold remains: %s", e)
		default:
		}
	})
}

func TestReconcilePoolControllerRef(t *testing.T) {
	poolName := "test-pool"
	poolNamespace := "default"
	templateName := "test-template"
	replicas := int32(2)

	template := createTemplate(poolNamespace)
	scheme := newTestScheme()

	warmPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      poolName,
			Namespace: poolNamespace,
			UID:       "warmpool-uid-123",
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas: &replicas,
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{
				Name: templateName,
			},
		},
	}

	poolNameHash := sandboxcontrollers.NameHash(poolName)

	createSandboxWithOwner := func(suffix string, ownerUID string) *sandboxv1beta1.Sandbox {
		sb := createPoolSandbox(poolName, poolNamespace, poolNameHash, template, suffix)
		if ownerUID != "" {
			sb.OwnerReferences = []metav1.OwnerReference{
				{
					APIVersion: extensionsv1beta1.GroupVersion.String(),
					Kind:       extensionsv1beta1.SandboxWarmPoolKind,
					Name:       poolName,
					UID:        types.UID(ownerUID),
					Controller: new(true),
				},
			}
		}
		return sb
	}

	createSandboxWithDifferentController := func(suffix string) *sandboxv1beta1.Sandbox {
		sb := createPoolSandbox(poolName, poolNamespace, poolNameHash, template, suffix)
		sb.OwnerReferences = []metav1.OwnerReference{
			{
				APIVersion: "apps/v1",
				Kind:       "ReplicaSet",
				Name:       "other-controller",
				UID:        "other-uid-456",
				Controller: new(true),
			},
		}
		return sb
	}

	testCases := []struct {
		name             string
		initialObjs      []runtime.Object
		expectedReplicas int32
	}{
		{
			name: "adopts orphaned sandboxes with no controller reference",
			initialObjs: []runtime.Object{
				template,
				createSandboxWithOwner("-abc123", ""),
				createSandboxWithOwner("-def456", ""),
			},
			expectedReplicas: replicas,
		},
		{
			name: "includes sandboxes with correct controller reference",
			initialObjs: []runtime.Object{
				template,
				createSandboxWithOwner("-abc123", "warmpool-uid-123"),
				createSandboxWithOwner("-def456", "warmpool-uid-123"),
			},
			expectedReplicas: replicas,
		},
		{
			name: "ignores sandboxes with different controller reference",
			initialObjs: []runtime.Object{
				template,
				createSandboxWithDifferentController("-abc123"),
				createSandboxWithDifferentController("-def456"),
			},
			expectedReplicas: replicas,
		},
		{
			name: "handles mix of owned, orphaned, and foreign sandboxes",
			initialObjs: []runtime.Object{
				template,
				createSandboxWithOwner("-abc123", "warmpool-uid-123"),
				createSandboxWithOwner("-def456", ""),
				createSandboxWithDifferentController("-ghi789"),
			},
			expectedReplicas: replicas,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			r := SandboxWarmPoolReconciler{
				Client:       newFakeClient(scheme, tc.initialObjs...),
				Scheme:       scheme,
				MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			}

			ctx := context.Background()

			_, err := r.reconcilePool(ctx, warmPool)
			require.NoError(t, err)

			_, err = r.reconcilePool(ctx, warmPool)
			require.NoError(t, err)

			list := &sandboxv1beta1.SandboxList{}
			err = r.List(ctx, list, &client.ListOptions{Namespace: poolNamespace})
			require.NoError(t, err)

			ownedCount := int32(0)
			for _, sb := range list.Items {
				if sb.Labels[warmPoolSandboxLabel] == poolNameHash {
					controllerRef := metav1.GetControllerOf(&sb)
					if controllerRef != nil && controllerRef.UID == warmPool.UID {
						ownedCount++
						require.Equal(t, sandboxv1beta1.SandboxLaunchTypeWarm, sb.Labels[sandboxv1beta1.SandboxLaunchTypeLabel],
							"sandbox %s should have warm launch type label", sb.Name)
					}
				}
			}

			require.Equal(t, tc.expectedReplicas, ownedCount, "owned sandbox count mismatch")
			require.Equal(t, tc.expectedReplicas, warmPool.Status.Replicas, "status replicas mismatch")
		})
	}
}

// TestReconcileAdoptsOnlyForLiveWarmPool runs reconcilePool with a cached
// WarmPool that looks live, while the API server's copy is being deleted,
// gone, or recreated with a new UID. An unowned Sandbox carrying the pool
// label must stay unowned unless the API server's copy is live.
func TestReconcileAdoptsOnlyForLiveWarmPool(t *testing.T) {
	poolName := "test-pool"
	poolNamespace := "default"
	replicas := int32(1)
	scheme := newTestScheme()
	template := createTemplate(poolNamespace)
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	cachedPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      poolName,
			Namespace: poolNamespace,
			UID:       "warmpool-uid-123",
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas: &replicas,
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{
				Name: template.Name,
			},
		},
	}
	deletingPool := cachedPool.DeepCopy()
	deletingPool.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	deletingPool.Finalizers = []string{metav1.FinalizerOrphanDependents}
	recreatedPool := cachedPool.DeepCopy()
	recreatedPool.UID = "recreated-warmpool-uid"

	testCases := []struct {
		name        string
		apiPool     *extensionsv1beta1.SandboxWarmPool
		wantAdopted bool
	}{
		{name: "warm pool is being deleted", apiPool: deletingPool},
		{name: "warm pool is gone"},
		{name: "warm pool was recreated with a new UID", apiPool: recreatedPool},
		{name: "warm pool is live", apiPool: cachedPool, wantAdopted: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			orphan := createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-orphan")
			var apiObjs []runtime.Object
			if tc.apiPool != nil {
				apiObjs = append(apiObjs, tc.apiPool.DeepCopy())
			}
			r := SandboxWarmPoolReconciler{
				Client:       newFakeClient(scheme, template, cachedPool.DeepCopy(), orphan),
				APIReader:    newFakeClient(scheme, apiObjs...),
				Scheme:       scheme,
				MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			}
			ctx := context.Background()
			pool := cachedPool.DeepCopy()

			_, err := r.reconcilePool(ctx, pool)
			require.NoError(t, err)
			_, err = r.reconcilePool(ctx, pool)
			require.NoError(t, err)

			list := &sandboxv1beta1.SandboxList{}
			require.NoError(t, r.List(ctx, list, &client.ListOptions{Namespace: poolNamespace}))
			require.Len(t, list.Items, 1, "pool must not create a replacement while the orphan is still present")

			live := &sandboxv1beta1.Sandbox{}
			require.NoError(t, r.Get(ctx, types.NamespacedName{Name: orphan.Name, Namespace: poolNamespace}, live))
			if !tc.wantAdopted {
				require.Empty(t, live.OwnerReferences, "expected sandbox %q to stay unowned", live.Name)
				return
			}
			ownerRef := metav1.GetControllerOf(live)
			require.NotNil(t, ownerRef, "expected sandbox %q to be adopted", live.Name)
			require.Equal(t, cachedPool.UID, ownerRef.UID)
			require.Equal(t, sandboxv1beta1.SandboxLaunchTypeWarm, live.Labels[sandboxv1beta1.SandboxLaunchTypeLabel])
		})
	}
}

func TestReconcilePoolReturnsErrorWhenWarmPoolReadFails(t *testing.T) {
	poolName := "test-pool"
	poolNamespace := "default"
	replicas := int32(1)
	scheme := newTestScheme()
	template := createTemplate(poolNamespace)
	poolNameHash := sandboxcontrollers.NameHash(poolName)
	warmPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      poolName,
			Namespace: poolNamespace,
			UID:       "warmpool-uid-123",
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas: &replicas,
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{
				Name: template.Name,
			},
		},
	}
	orphanA := createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-orphan-a")
	orphanB := createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-orphan-b")
	var gets atomic.Int32
	r := SandboxWarmPoolReconciler{
		Client: newFakeClient(scheme, template, warmPool.DeepCopy(), orphanA, orphanB),
		APIReader: interceptor.NewClient(newFakeClient(scheme), interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				gets.Add(1)
				return errors.New("apiserver unavailable")
			},
		}),
		Scheme:       scheme,
		MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
	}

	_, err := r.reconcilePool(context.Background(), warmPool.DeepCopy())
	require.ErrorContains(t, err, "apiserver unavailable")
	require.Equal(t, 1, strings.Count(err.Error(), "apiserver unavailable"), "read error must be joined once, not once per orphan")
	require.Equal(t, int32(1), gets.Load(), "WarmPool API read must happen once per reconcile, not once per orphan")

	for _, name := range []string{orphanA.Name, orphanB.Name} {
		live := &sandboxv1beta1.Sandbox{}
		require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: name, Namespace: poolNamespace}, live))
		require.Empty(t, live.OwnerReferences, "expected sandbox %q to stay unowned", name)
	}
}

// Several pools may share one SandboxTemplate (for example a small and a large
// pool). Each must size, scale and clean up on its own.
func TestReconcilePoolsSharingTemplate(t *testing.T) {
	namespace := "default"
	template := createTemplate(namespace)
	scheme := newTestScheme()

	poolA, poolB := newTestPool("pool-a", template.Name, 3), newTestPool("pool-b", template.Name, 2)
	hashA, hashB := sandboxcontrollers.NameHash(poolA.Name), sandboxcontrollers.NameHash(poolB.Name)

	r := SandboxWarmPoolReconciler{
		Client:       newFakeClient(scheme, template),
		Scheme:       scheme,
		MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
	}
	ctx := context.Background()
	names := func(poolNameHash string) []string {
		return poolSandboxNames(ctx, t, r.Client, namespace, poolNameHash)
	}

	settlePool(ctx, t, &r, poolA)
	settlePool(ctx, t, &r, poolB)
	require.Equal(t, 3, countPoolOwnedSandboxes(ctx, t, r.Client, namespace, hashA, poolA.UID))
	require.Equal(t, 2, countPoolOwnedSandboxes(ctx, t, r.Client, namespace, hashB, poolB.UID))
	namesA, namesB := names(hashA), names(hashB)

	// Reconciling an already converged pool leaves both pools untouched.
	settlePool(ctx, t, &r, poolA)
	settlePool(ctx, t, &r, poolB)
	require.ElementsMatch(t, namesA, names(hashA))
	require.ElementsMatch(t, namesB, names(hashB))

	// Scaling one pool down does not touch the other.
	poolA.Spec.Replicas = new(int32(1))
	settlePool(ctx, t, &r, poolA)
	require.Equal(t, 1, countPoolOwnedSandboxes(ctx, t, r.Client, namespace, hashA, poolA.UID))
	require.ElementsMatch(t, namesB, names(hashB))
	namesA = names(hashA)

	// Emptying one pool does not touch the other either.
	poolB.Spec.Replicas = new(int32(0))
	settlePool(ctx, t, &r, poolB)
	require.Empty(t, names(hashB))
	require.ElementsMatch(t, namesA, names(hashA))
}

func TestPoolLabelValueInIntegration(t *testing.T) {
	poolName := "test-pool"
	poolNamespace := "default"
	templateName := "test-template"
	replicas := int32(3)

	ctx := context.Background()
	scheme := newTestScheme()

	t.Run("all created sandboxes have correct labels from template", func(t *testing.T) {
		template := &extensionsv1beta1.SandboxTemplate{
			ObjectMeta: metav1.ObjectMeta{
				Name:      templateName,
				Namespace: poolNamespace,
			},
			Spec: extensionsv1beta1.SandboxTemplateSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
				ObjectMeta: sandboxv1beta1.PodMetadata{
					Labels: map[string]string{
						"pod-label": "from-podtemplate",
						"version":   "2.0",
					},
					Annotations: map[string]string{
						"pod-annotation": "from-podtemplate",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "test-container",
							Image: "test-image:latest",
						},
					},
				},
			}},
			},
		}

		warmPool := &extensionsv1beta1.SandboxWarmPool{
			ObjectMeta: metav1.ObjectMeta{
				Name:      poolName,
				Namespace: poolNamespace,
				UID:       "warmpool-uid-123",
			},
			Spec: extensionsv1beta1.SandboxWarmPoolSpec{
				Replicas: &replicas,
				TemplateRef: extensionsv1beta1.SandboxTemplateRef{
					Name: templateName,
				},
			},
		}

		r := SandboxWarmPoolReconciler{
			Client:                 newFakeClient(scheme, template),
			Scheme:                 scheme,
			MaxBatchSize:           sandboxCreateDeleteMaxBatchSize,
			EnableWarmPoolEviction: true,
		}

		expectedPoolNameHash := sandboxcontrollers.NameHash(poolName)

		_, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)

		list := &sandboxv1beta1.SandboxList{}
		err = r.List(ctx, list, &client.ListOptions{Namespace: poolNamespace})
		require.NoError(t, err)
		require.Len(t, list.Items, int(replicas))

		for _, sb := range list.Items {
			require.Equal(t, expectedPoolNameHash, sb.Labels[warmPoolSandboxLabel],
				"sandbox %s should have correct warm pool label", sb.Name)
			require.Equal(t, sandboxcontrollers.NameHash(templateName), sb.Labels[sandboxTemplateRefHash],
				"sandbox %s should have correct template ref label", sb.Name)
			require.Equal(t, sandboxv1beta1.SandboxLaunchTypeWarm, sb.Labels[sandboxv1beta1.SandboxLaunchTypeLabel],
				"sandbox %s should have warm launch type label", sb.Name)

			// Verify pod template labels are propagated into the sandbox's pod template
			require.Equal(t, "2.0", sb.Spec.PodTemplate.ObjectMeta.Labels["version"])
			require.Equal(t, "from-podtemplate", sb.Spec.PodTemplate.ObjectMeta.Labels["pod-label"])

			// Verify pod template annotations
			require.Equal(t, "from-podtemplate", sb.Spec.PodTemplate.ObjectMeta.Annotations["pod-annotation"])
			require.Equal(t, "true", sb.Spec.PodTemplate.ObjectMeta.Annotations[autoscalerSafeToEvictAnnotation])
		}
	})
}

func TestCreatePoolSandboxPropagatesVolumeClaimTemplates(t *testing.T) {
	poolName := "test-pool"
	poolNamespace := "default"
	templateName := "test-template"
	replicas := int32(1)

	ctx := context.Background()
	scheme := newTestScheme()

	template := &extensionsv1beta1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      templateName,
			Namespace: poolNamespace,
		},
		Spec: extensionsv1beta1.SandboxTemplateSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "app", Image: "test-image"},
				},
			},
		},
			VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{
				{
					EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{Name: "data"},
					Spec: corev1.PersistentVolumeClaimSpec{
						AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
						Resources: corev1.VolumeResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceStorage: resource.MustParse("1Gi"),
							},
						},
					},
				},
				{
					EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{Name: "cache"},
					Spec: corev1.PersistentVolumeClaimSpec{
						AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
						Resources: corev1.VolumeResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceStorage: resource.MustParse("500Mi"),
							},
						},
					},
				},
			},
			PersistentVolumeClaimRetentionPolicy: &sandboxv1beta1.PersistentVolumeClaimRetentionPolicy{
				WhenDeleted: sandboxv1beta1.PersistentVolumeClaimRetentionPolicyRetain,
			}},
		},
	}

	warmPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      poolName,
			Namespace: poolNamespace,
			UID:       "warmpool-uid-vct",
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas: &replicas,
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{
				Name: templateName,
			},
		},
	}

	r := SandboxWarmPoolReconciler{
		Client:       newFakeClient(scheme, template),
		Scheme:       scheme,
		MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
	}

	_, err := r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)

	list := &sandboxv1beta1.SandboxList{}
	err = r.List(ctx, list, &client.ListOptions{Namespace: poolNamespace})
	require.NoError(t, err)
	require.Len(t, list.Items, 1)

	sb := list.Items[0]
	require.Len(t, sb.Spec.VolumeClaimTemplates, 2, "sandbox should have 2 volumeClaimTemplates")
	require.Equal(t, "data", sb.Spec.VolumeClaimTemplates[0].Name)
	require.Equal(t, "cache", sb.Spec.VolumeClaimTemplates[1].Name)
	require.Nil(t, sb.Spec.PersistentVolumeClaimRetentionPolicy,
		"an unclaimed pool member should not carry the template's Retain policy")
	require.Equal(t, templateName, sb.Annotations[sandboxv1beta1.SandboxTemplateRefAnnotation],
		"sandbox should have template ref annotation for metrics")
}

func TestCreatePoolSandboxAppliesSecureDefaults(t *testing.T) {
	poolName := "test-pool"
	poolNamespace := "default"
	templateName := "test-template"
	replicas := int32(1)

	ctx := context.Background()
	scheme := newTestScheme()
	trueValue := true

	tests := []struct {
		name             string
		templateSpec     corev1.PodSpec
		management       extensionsv1beta1.NetworkPolicyManagement
		networkPolicy    *extensionsv1beta1.NetworkPolicySpec
		wantAutomount    bool
		wantDNSPolicy    corev1.DNSPolicy
		wantDNSConfigNil bool
	}{
		{
			name: "defaults automount token off and isolates DNS for managed template with no network policy",
			templateSpec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "app", Image: "test-image"}},
			},
			wantAutomount: false,
			wantDNSPolicy: corev1.DNSNone,
		},
		{
			name: "preserves explicit automount token setting when enabled",
			templateSpec: corev1.PodSpec{
				AutomountServiceAccountToken: &trueValue,
				Containers:                   []corev1.Container{{Name: "app", Image: "test-image"}},
			},
			wantAutomount: true,
			wantDNSPolicy: corev1.DNSNone,
		},
		{
			name: "does not isolate DNS when network policy management is unmanaged",
			templateSpec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "app", Image: "test-image"}},
			},
			management:       extensionsv1beta1.NetworkPolicyManagementUnmanaged,
			wantAutomount:    false,
			wantDNSConfigNil: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			template := &extensionsv1beta1.SandboxTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name:      templateName,
					Namespace: poolNamespace,
				},
				Spec: extensionsv1beta1.SandboxTemplateSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: tt.templateSpec,
				}}, NetworkPolicyManagement: tt.management,
					NetworkPolicy: tt.networkPolicy,
				},
			}

			warmPool := &extensionsv1beta1.SandboxWarmPool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      poolName,
					Namespace: poolNamespace,
					UID:       "warmpool-uid-secure-defaults",
				},
				Spec: extensionsv1beta1.SandboxWarmPoolSpec{
					Replicas:    &replicas,
					TemplateRef: extensionsv1beta1.SandboxTemplateRef{Name: templateName},
				},
			}

			r := SandboxWarmPoolReconciler{
				Client:       newFakeClient(scheme, template),
				Scheme:       scheme,
				MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			}

			_, err := r.reconcilePool(ctx, warmPool)
			require.NoError(t, err)

			list := &sandboxv1beta1.SandboxList{}
			err = r.List(ctx, list, &client.ListOptions{Namespace: poolNamespace})
			require.NoError(t, err)
			require.Len(t, list.Items, 1)

			podSpec := list.Items[0].Spec.PodTemplate.Spec
			require.NotNil(t, podSpec.AutomountServiceAccountToken)
			require.Equal(t, tt.wantAutomount, *podSpec.AutomountServiceAccountToken)
			require.Equal(t, tt.wantDNSPolicy, podSpec.DNSPolicy)
			if tt.wantDNSConfigNil {
				require.Nil(t, podSpec.DNSConfig)
			} else {
				require.Equal(t, &corev1.PodDNSConfig{Nameservers: []string{"8.8.8.8", "1.1.1.1"}}, podSpec.DNSConfig)
			}
		})
	}
}

func TestReconcilePoolReadyReplicas(t *testing.T) {
	poolName := "test-pool"
	poolNamespace := "default"
	templateName := "test-template"
	replicas := int32(3)

	template := createTemplate(poolNamespace)
	scheme := newTestScheme()

	warmPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      poolName,
			Namespace: poolNamespace,
			UID:       "warmpool-uid-123",
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas: &replicas,
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{
				Name: templateName,
			},
		},
	}

	poolNameHash := sandboxcontrollers.NameHash(poolName)

	createSandboxWithReadyCondition := func(suffix string, ready metav1.ConditionStatus) *sandboxv1beta1.Sandbox {
		sb := createPoolSandbox(poolName, poolNamespace, poolNameHash, template, suffix)
		sb.Status.Conditions = []metav1.Condition{
			{
				Type:   string(sandboxv1beta1.SandboxConditionReady),
				Status: ready,
			},
		}
		return sb
	}

	testCases := []struct {
		name                  string
		initialObjs           []runtime.Object
		expectedReadyReplicas int32
	}{
		{
			name: "no sandboxes ready",
			initialObjs: []runtime.Object{
				template,
				createSandboxWithReadyCondition("-abc123", metav1.ConditionFalse),
				createSandboxWithReadyCondition("-def456", metav1.ConditionUnknown),
				createSandboxWithReadyCondition("-ghi789", metav1.ConditionFalse),
			},
			expectedReadyReplicas: 0,
		},
		{
			name: "some sandboxes ready",
			initialObjs: []runtime.Object{
				template,
				createSandboxWithReadyCondition("-abc123", metav1.ConditionTrue),
				createSandboxWithReadyCondition("-def456", metav1.ConditionFalse),
				createSandboxWithReadyCondition("-ghi789", metav1.ConditionTrue),
			},
			expectedReadyReplicas: 2,
		},
		{
			name: "all sandboxes ready",
			initialObjs: []runtime.Object{
				template,
				createSandboxWithReadyCondition("-abc123", metav1.ConditionTrue),
				createSandboxWithReadyCondition("-def456", metav1.ConditionTrue),
				createSandboxWithReadyCondition("-ghi789", metav1.ConditionTrue),
			},
			expectedReadyReplicas: 3,
		},
		{
			name: "sandboxes with no ready condition",
			initialObjs: []runtime.Object{
				template,
				createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-abc123"),
				createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-def456"),
				createSandboxWithReadyCondition("-ghi789", metav1.ConditionTrue),
			},
			expectedReadyReplicas: 1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			r := SandboxWarmPoolReconciler{
				Client: newFakeClient(scheme, tc.initialObjs...),
				Scheme: scheme,
			}

			ctx := context.Background()

			_, err := r.reconcilePool(ctx, warmPool)
			require.NoError(t, err)
			_, err = r.reconcilePool(ctx, warmPool)
			require.NoError(t, err)

			require.Equal(t, tc.expectedReadyReplicas, warmPool.Status.ReadyReplicas)
		})
	}
}

func TestReconcilePoolSetsObservedGeneration(t *testing.T) {
	poolName := "test-pool"
	poolNamespace := "default"
	templateName := "test-template"
	replicas := int32(2)

	template := createTemplate(poolNamespace)
	scheme := newTestScheme()
	poolNameHash := sandboxcontrollers.NameHash(poolName)

	warmPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:       poolName,
			Namespace:  poolNamespace,
			UID:        "warmpool-uid-123",
			Generation: 4,
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas:    &replicas,
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{Name: templateName},
		},
	}
	readySandbox := func(suffix string) *sandboxv1beta1.Sandbox {
		sb := createPoolSandbox(poolName, poolNamespace, poolNameHash, template, suffix)
		sb.Status.Conditions = []metav1.Condition{{
			Type:   string(sandboxv1beta1.SandboxConditionReady),
			Status: metav1.ConditionTrue,
		}}
		return sb
	}

	r := SandboxWarmPoolReconciler{
		Client: newFakeClient(scheme, template, readySandbox("-a"), readySandbox("-b")),
		Scheme: scheme,
	}
	_, err := r.reconcilePool(context.Background(), warmPool)
	require.NoError(t, err)

	require.Equal(t, warmPool.Generation, warmPool.Status.ObservedGeneration,
		"observedGeneration should track the pool's metadata.generation")
}

func TestUpdateStatusClearsZeroValues(t *testing.T) {
	ctx := context.Background()
	scheme := newTestScheme()
	warmPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pool",
			Namespace: "default",
		},
		Status: extensionsv1beta1.SandboxWarmPoolStatus{
			Replicas:      3,
			ReadyReplicas: 2,
			Selector:      "agents.x-k8s.io/warm-pool=test",
		},
	}

	r := SandboxWarmPoolReconciler{
		Client: newFakeClient(scheme, warmPool),
		Scheme: scheme,
	}

	desired := warmPool.DeepCopy()
	desired.Status.Replicas = 0
	desired.Status.ReadyReplicas = 0

	oldStatus := warmPool.Status
	err := r.updateStatus(ctx, &oldStatus, desired)
	require.NoError(t, err)

	var updated extensionsv1beta1.SandboxWarmPool
	err = r.Get(ctx, types.NamespacedName{Name: warmPool.Name, Namespace: warmPool.Namespace}, &updated)
	require.NoError(t, err)
	require.Equal(t, int32(0), updated.Status.Replicas)
	require.Equal(t, int32(0), updated.Status.ReadyReplicas)
	require.Equal(t, desired.Status.Selector, updated.Status.Selector)
}

func TestReconcilePoolGCStuckSandboxes(t *testing.T) {
	poolName := "test-pool"
	poolNamespace := "default"
	templateName := "test-template"
	replicas := int32(2)

	template := createTemplate(poolNamespace)
	scheme := newTestScheme()

	warmPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      poolName,
			Namespace: poolNamespace,
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas: &replicas,
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{
				Name: templateName,
			},
		},
	}

	poolNameHash := sandboxcontrollers.NameHash(poolName)

	createSandboxWithAge := func(suffix string, ready metav1.ConditionStatus, age time.Duration) *sandboxv1beta1.Sandbox {
		sb := createPoolSandbox(poolName, poolNamespace, poolNameHash, template, suffix)
		sb.CreationTimestamp = metav1.Time{Time: time.Now().Add(-age)}
		sb.Status.Conditions = []metav1.Condition{
			{
				Type:   string(sandboxv1beta1.SandboxConditionReady),
				Status: ready,
			},
		}
		return sb
	}

	t.Run("deletes non-ready sandbox older than grace period", func(t *testing.T) {
		r := SandboxWarmPoolReconciler{
			Client: newFakeClient(scheme,
				template,
				createSandboxWithAge("-stuck", metav1.ConditionFalse, 10*time.Minute),
				createSandboxWithAge("-healthy", metav1.ConditionTrue, 10*time.Minute),
			),
			Scheme:       scheme,
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
		}

		ctx := context.Background()
		_, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)

		// First pass: the stuck sandbox is deleted. Its replacement is NOT
		// created in the same pass: a just-deleted sandbox still occupies
		// capacity as terminating until the deletion is observed, so the
		// create path holds to keep the population bounded by spec.replicas
		// (#1215).
		list := &sandboxv1beta1.SandboxList{}
		err = r.List(ctx, list, &client.ListOptions{Namespace: poolNamespace})
		require.NoError(t, err)

		poolCount := int32(0)
		for _, sb := range list.Items {
			if sb.Labels[warmPoolSandboxLabel] == poolNameHash {
				poolCount++
			}
		}
		require.Equal(t, replicas-1, poolCount, "stuck sandbox should be deleted without a same-pass replacement")

		// Second pass (the fake client's "cache" observed the deletion): the
		// replacement is created. Should have: 1 healthy (kept) + 1 newly
		// created replacement = 2.
		_, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)

		list = &sandboxv1beta1.SandboxList{}
		err = r.List(ctx, list, &client.ListOptions{Namespace: poolNamespace})
		require.NoError(t, err)

		poolCount = 0
		for _, sb := range list.Items {
			if sb.Labels[warmPoolSandboxLabel] == poolNameHash {
				poolCount++
			}
		}
		require.Equal(t, replicas, poolCount)
	})

	t.Run("keeps non-ready sandbox within grace period", func(t *testing.T) {
		r := SandboxWarmPoolReconciler{
			Client: newFakeClient(scheme,
				template,
				createSandboxWithAge("-starting", metav1.ConditionFalse, 2*time.Minute),
				createSandboxWithAge("-healthy", metav1.ConditionTrue, 10*time.Minute),
			),
			Scheme:       scheme,
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
		}

		ctx := context.Background()
		_, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)

		// Both should be kept (one healthy, one still within grace period)
		list := &sandboxv1beta1.SandboxList{}
		err = r.List(ctx, list, &client.ListOptions{Namespace: poolNamespace})
		require.NoError(t, err)

		poolCount := int32(0)
		for _, sb := range list.Items {
			if sb.Labels[warmPoolSandboxLabel] == poolNameHash {
				poolCount++
			}
		}
		require.Equal(t, replicas, poolCount)
		require.Equal(t, replicas, warmPool.Status.Replicas)
	})
}

func TestReconcilePool_TemplateUpdateRollout(t *testing.T) {
	poolName := "test-pool"
	poolNamespace := "default"
	templateName := "test-template"
	replicas := int32(2)

	testCases := []struct {
		name                 string
		strategy             extensionsv1beta1.SandboxWarmPoolUpdateStrategyType
		expectedUpdatedImage bool
	}{
		{
			name:                 "Recreate strategy updates all pod images immediately",
			strategy:             extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType,
			expectedUpdatedImage: true,
		},
		{
			name:                 "OnReplenish strategy retains original pod images until manual deletion",
			strategy:             extensionsv1beta1.OnReplenishSandboxWarmPoolUpdateStrategyType,
			expectedUpdatedImage: false,
		},
		{
			name:                 "Default strategy (empty string) behaves like OnReplenish and does not update all immediately",
			strategy:             "",
			expectedUpdatedImage: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Create initial SandboxTemplate
			template := &extensionsv1beta1.SandboxTemplate{
				TypeMeta: metav1.TypeMeta{
					APIVersion: extensionsv1beta1.GroupVersion.String(),
					Kind:       extensionsv1beta1.SandboxTemplateKind,
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      templateName,
					Namespace: poolNamespace,
				},
				Spec: extensionsv1beta1.SandboxTemplateSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "test-container",
								Image: "image-v1",
							},
						},
					},
				}},
				},
			}

			warmPool := &extensionsv1beta1.SandboxWarmPool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      poolName,
					Namespace: poolNamespace,
					UID:       "warmpool-uid-123",
				},
				Spec: extensionsv1beta1.SandboxWarmPoolSpec{
					Replicas: &replicas,
					TemplateRef: extensionsv1beta1.SandboxTemplateRef{
						Name: templateName,
					},
					UpdateStrategy: &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
						Type: tc.strategy,
					},
				},
			}

			scheme := newTestScheme()
			r := SandboxWarmPoolReconciler{
				Client:       newFakeClient(scheme, template, warmPool),
				Scheme:       scheme,
				MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			}

			ctx := context.Background()

			// Initial reconciliation to create the sandboxes
			_, err := r.reconcilePool(ctx, warmPool)
			require.NoError(t, err)
			syncPoolExpectations(&r, warmPool)

			// Get initial hash label
			template, _, initialHash, err := r.fetchTemplateAndHash(ctx, warmPool)
			require.NoError(t, err)

			// Verify sandboxes exist with initial image and hash
			sandboxes := &sandboxv1beta1.SandboxList{}
			err = r.List(ctx, sandboxes, client.InNamespace(poolNamespace))
			require.NoError(t, err)
			require.Len(t, sandboxes.Items, int(replicas))
			for _, sb := range sandboxes.Items {
				require.Equal(t, "image-v1", sb.Spec.PodTemplate.Spec.Containers[0].Image)
				require.Equal(t, initialHash, sb.Labels[sandboxv1beta1.SandboxTemplateHashLabel], "Sandbox should have initial sandbox blueprint hash label")
			}

			// Update the SandboxTemplate content
			updatedTemplate := template.DeepCopy()
			updatedTemplate.Spec.PodTemplate.Spec.Containers[0].Image = "image-v2"
			err = r.Update(ctx, updatedTemplate)
			require.NoError(t, err)

			// Get new expected hash label
			_, _, updatedHash, err := r.fetchTemplateAndHash(ctx, warmPool)
			require.NoError(t, err)
			require.NotEqual(t, initialHash, updatedHash, "Hashes should differ after template update")

			// Reconcile again to trigger rollout (or lack thereof). Under the
			// Recreate strategy the first pass deletes the stale sandboxes;
			// the replacements are created on the next pass, after the
			// deletions have been observed (create gating counts terminating
			// sandboxes against the target, #1215).
			_, err = r.reconcilePool(ctx, warmPool)
			require.NoError(t, err)
			syncPoolExpectations(&r, warmPool)
			_, err = r.reconcilePool(ctx, warmPool)
			require.NoError(t, err)
			syncPoolExpectations(&r, warmPool)

			// Verify state after update
			err = r.List(ctx, sandboxes, client.InNamespace(poolNamespace))
			require.NoError(t, err)
			require.Len(t, sandboxes.Items, int(replicas))

			if tc.expectedUpdatedImage {
				// For Recreate strategy, all should be updated
				for _, sb := range sandboxes.Items {
					require.Equal(t, "image-v2", sb.Spec.PodTemplate.Spec.Containers[0].Image, "Sandbox should have updated image")
					require.Equal(t, updatedHash, sb.Labels[sandboxv1beta1.SandboxTemplateHashLabel], "Sandbox should have updated sandbox blueprint hash label")
				}
				t.Log("Verified: All sandboxes updated immediately with Recreate strategy")
			} else {
				// For OnReplenish (default), all should still be v1
				for _, sb := range sandboxes.Items {
					require.Equal(t, "image-v1", sb.Spec.PodTemplate.Spec.Containers[0].Image, "Sandbox should retain original image")
					require.Equal(t, initialHash, sb.Labels[sandboxv1beta1.SandboxTemplateHashLabel], "Sandbox should retain original sandbox blueprint hash label")
				}
				t.Log("Verified: Sandboxes retained original image after update with OnReplenish strategy")

				// Now manually delete one sandbox to test replenishment
				sbToDelete := &sandboxes.Items[0]
				err = r.Delete(ctx, sbToDelete)
				require.NoError(t, err)

				// Reconcile to trigger replenishment
				_, err = r.reconcilePool(ctx, warmPool)
				require.NoError(t, err)
				syncPoolExpectations(&r, warmPool)

				// Verify that we have 2 sandboxes: one old (v1) and one new (v2)
				err = r.List(ctx, sandboxes, client.InNamespace(poolNamespace))
				require.NoError(t, err)
				require.Len(t, sandboxes.Items, int(replicas))

				v1Count, v2Count := 0, 0
				for _, sb := range sandboxes.Items {
					switch sb.Spec.PodTemplate.Spec.Containers[0].Image {
					case "image-v1":
						v1Count++
						require.Equal(t, initialHash, sb.Labels[sandboxv1beta1.SandboxTemplateHashLabel])
					case "image-v2":
						v2Count++
						require.Equal(t, updatedHash, sb.Labels[sandboxv1beta1.SandboxTemplateHashLabel])
					}
				}
				require.Equal(t, 1, v1Count, "Should have one remaining v1 sandbox")
				require.Equal(t, 1, v2Count, "Should have one newly created v2 sandbox")
				t.Log("Verified: New sandbox picking up updated template during replenishment in OnReplenish mode")
			}
		})
	}
}

// Updating one template must roll out only the pools that reference it.
// TestFindWarmPoolsForTemplate covers which pools the update enqueues.
func TestReconcilePool_TemplateUpdateDoesNotAffectOtherPools(t *testing.T) {
	namespace := "default"
	scheme := newTestScheme()

	templateA, templateB := createTemplate(namespace), createTemplate(namespace)
	templateA.Name, templateB.Name = "template-a", "template-b"
	poolA := newTestPool("pool-a", templateA.Name, 2)
	poolB := newTestPool("pool-b", templateB.Name, 2)
	for _, pool := range []*extensionsv1beta1.SandboxWarmPool{poolA, poolB} {
		pool.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
			Type: extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType,
		}
	}
	hashA, hashB := sandboxcontrollers.NameHash(poolA.Name), sandboxcontrollers.NameHash(poolB.Name)

	r := SandboxWarmPoolReconciler{
		Client:       newFakeClient(scheme, templateA, templateB),
		Scheme:       scheme,
		MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
	}
	ctx := context.Background()
	names := func(poolNameHash string) []string {
		return poolSandboxNames(ctx, t, r.Client, namespace, poolNameHash)
	}

	settlePool(ctx, t, &r, poolA)
	settlePool(ctx, t, &r, poolB)
	namesA, namesB := names(hashA), names(hashB)
	require.Len(t, namesA, 2)
	require.Len(t, namesB, 2)

	updated := &extensionsv1beta1.SandboxTemplate{}
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(templateA), updated))
	updated.Spec.PodTemplate.Spec.Containers[0].Image = "image-v2"
	require.NoError(t, r.Update(ctx, updated))

	settlePool(ctx, t, &r, poolA)
	settlePool(ctx, t, &r, poolB)

	// Pool A's sandboxes are all replacements that run the new image.
	newNamesA := names(hashA)
	require.Len(t, newNamesA, 2)
	for _, name := range newNamesA {
		require.NotContains(t, namesA, name, "pool A sandbox should have been recreated")
		sb := &sandboxv1beta1.Sandbox{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, sb))
		require.Equal(t, "image-v2", sb.Spec.PodTemplate.Spec.Containers[0].Image)
	}

	// Pool B keeps its original sandboxes.
	require.ElementsMatch(t, namesB, names(hashB))
}

func TestReconcilePool_TemplateRefUpdate_SameSpec(t *testing.T) {
	poolName := "test-pool"
	poolNamespace := "default"
	templateName1 := "test-template-1"
	templateName2 := "test-template-2"
	replicas := int32(2)

	// Create initial SandboxTemplate
	template1 := &extensionsv1beta1.SandboxTemplate{
		TypeMeta: metav1.TypeMeta{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       extensionsv1beta1.SandboxTemplateKind,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      templateName1,
			Namespace: poolNamespace,
		},
		Spec: extensionsv1beta1.SandboxTemplateSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "test-container",
						Image: "image-v1",
					},
				},
			},
		}},
		},
	}

	warmPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      poolName,
			Namespace: poolNamespace,
			UID:       "warmpool-uid-123",
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas: &replicas,
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{
				Name: templateName1,
			},
			UpdateStrategy: &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
				Type: extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType,
			},
		},
	}

	scheme := newTestScheme()
	r := SandboxWarmPoolReconciler{
		Client:       newFakeClient(scheme, template1, warmPool),
		Scheme:       scheme,
		MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
	}

	ctx := context.Background()

	// Initial reconcile
	_, err := r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	syncPoolExpectations(&r, warmPool)

	sandboxes := &sandboxv1beta1.SandboxList{}
	err = r.List(ctx, sandboxes, client.InNamespace(poolNamespace))
	require.NoError(t, err)
	require.Len(t, sandboxes.Items, int(replicas))

	initialSandboxNames := make(map[string]bool)
	for _, sb := range sandboxes.Items {
		initialSandboxNames[sb.Name] = true
	}

	// Create new SandboxTemplate with SAME spec
	template2 := &extensionsv1beta1.SandboxTemplate{
		TypeMeta: metav1.TypeMeta{
			APIVersion: extensionsv1beta1.GroupVersion.String(),
			Kind:       extensionsv1beta1.SandboxTemplateKind,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      templateName2,
			Namespace: poolNamespace,
		},
		Spec: *template1.Spec.DeepCopy(),
	}
	err = r.Create(ctx, template2)
	require.NoError(t, err)

	// Update WarmPool to point to template2
	warmPool.Spec.TemplateRef.Name = templateName2
	err = r.Update(ctx, warmPool)
	require.NoError(t, err)

	// Reconcile again to trigger rollout. The first pass deletes the stale
	// sandboxes; replacements are created on the following pass, once the
	// deletions have been observed (terminating sandboxes count against the
	// create target, #1215).
	_, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	syncPoolExpectations(&r, warmPool)
	_, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)

	// Verify state after update
	err = r.List(ctx, sandboxes, client.InNamespace(poolNamespace))
	require.NoError(t, err)
	require.Len(t, sandboxes.Items, int(replicas))

	for _, sb := range sandboxes.Items {
		// Sandboxes should be recreated (new names) because TemplateRef changed
		require.False(t, initialSandboxNames[sb.Name], "Sandbox should have been recreated with new name")
		require.Equal(t, sandboxcontrollers.NameHash(templateName2), sb.Labels[sandboxTemplateRefHash], "Sandbox should have updated template ref hash label")
		require.Equal(t, templateName2, sb.Annotations[sandboxv1beta1.SandboxTemplateRefAnnotation], "Sandbox should have updated template ref annotation")
		// The pod spec is identical, so the image remains image-v1
		require.Equal(t, "image-v1", sb.Spec.PodTemplate.Spec.Containers[0].Image, "Sandbox should retain original image since spec is identical")
	}
}

func TestFindWarmPoolsForTemplate(t *testing.T) {
	namespace := "default"
	templateName := "test-template"

	template := &extensionsv1beta1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      templateName,
			Namespace: namespace,
		},
	}

	wp1 := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pool-1",
			Namespace: namespace,
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{
				Name: templateName,
			},
		},
	}

	wp2 := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pool-2",
			Namespace: namespace,
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{
				Name: "other-template",
			},
		},
	}

	scheme := newTestScheme()
	r := SandboxWarmPoolReconciler{
		Client: newFakeClient(scheme, wp1, wp2),
		Scheme: scheme,
	}

	requests := r.findWarmPoolsForTemplate(context.Background(), template)

	require.Len(t, requests, 1)
	require.Equal(t, "pool-1", requests[0].Name)
	require.Equal(t, namespace, requests[0].Namespace)
}

func TestComparePodSpecsNormalization(t *testing.T) {
	falseVal := false
	trueVal := true

	tests := []struct {
		name           string
		templateSpec   corev1.PodSpec
		actualSpec     corev1.PodSpec
		secureByDef    bool
		expectedResult bool // true if they should be considered equal
	}{
		{
			name: "Identical specs should match",
			templateSpec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "test", Image: "img"}},
			},
			actualSpec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "test", Image: "img"}},
			},
			secureByDef:    true,
			expectedResult: true,
		},
		{
			name: "AutomountServiceAccountToken nil in template vs false in actual should match",
			templateSpec: corev1.PodSpec{
				AutomountServiceAccountToken: nil,
			},
			actualSpec: corev1.PodSpec{
				AutomountServiceAccountToken: &falseVal,
			},
			secureByDef:    true,
			expectedResult: true,
		},
		{
			name: "AutomountServiceAccountToken true in template vs false in actual should NOT match (drift)",
			templateSpec: corev1.PodSpec{
				AutomountServiceAccountToken: &trueVal,
			},
			actualSpec: corev1.PodSpec{
				AutomountServiceAccountToken: &falseVal,
			},
			secureByDef:    true,
			expectedResult: false,
		},
		{
			name: "DNSPolicy empty in template vs DNSNone in actual (SecureByDefault) should match",
			templateSpec: corev1.PodSpec{
				DNSPolicy: "",
			},
			actualSpec: corev1.PodSpec{
				DNSPolicy: corev1.DNSNone,
				DNSConfig: &corev1.PodDNSConfig{
					Nameservers: []string{"8.8.8.8", "1.1.1.1"},
				},
			},
			secureByDef:    true,
			expectedResult: true,
		},
		{
			name: "DNSPolicy drift from Default to ClusterFirst should NOT match",
			templateSpec: corev1.PodSpec{
				DNSPolicy: corev1.DNSClusterFirst,
			},
			actualSpec: corev1.PodSpec{
				DNSPolicy: corev1.DNSDefault,
			},
			secureByDef:    false,
			expectedResult: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			template := &extensionsv1beta1.SandboxTemplate{
				Spec: extensionsv1beta1.SandboxTemplateSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: tt.templateSpec,
				}},
				},
			}
			if tt.secureByDef {
				template.Spec.NetworkPolicyManagement = extensionsv1beta1.NetworkPolicyManagementManaged
			} else {
				template.Spec.NetworkPolicyManagement = extensionsv1beta1.NetworkPolicyManagementUnmanaged
			}

			// We need to apply the SAME defaults to the 'actual' spec in the test
			// if we want to simulate a sandbox that was created with those defaults.
			actualSpecCopy := tt.actualSpec.DeepCopy()
			// Only apply if it's NOT a drift test case where we WANT them to be different
			if tt.expectedResult {
				ApplySandboxSecureDefaults(template, actualSpecCopy)
			}

			result := comparePodSpecs(template, actualSpecCopy)
			if result != tt.expectedResult {
				t.Errorf("comparePodSpecs() = %v, want %v", result, tt.expectedResult)
			}
		})
	}
}

func TestReconcilePool_TemplateUpdate_DNSPolicy(t *testing.T) {
	poolName := "test-pool"
	poolNamespace := "default"
	templateName := "test-template"
	replicas := int32(2)

	ctx := context.Background()
	scheme := newTestScheme()

	// Create initial SandboxTemplate with default DNS
	template := &extensionsv1beta1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      templateName,
			Namespace: poolNamespace,
		},
		Spec: extensionsv1beta1.SandboxTemplateSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "test", Image: "img"},
				},
				DNSPolicy: corev1.DNSDefault,
			},
		}}, NetworkPolicyManagement: extensionsv1beta1.NetworkPolicyManagementUnmanaged,
		},
	}

	warmPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      poolName,
			Namespace: poolNamespace,
			UID:       "warmpool-uid-123",
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas: &replicas,
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{
				Name: templateName,
			},
			UpdateStrategy: &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
				Type: extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType,
			},
		},
	}

	r := SandboxWarmPoolReconciler{
		Client:       newFakeClient(scheme, template, warmPool),
		Scheme:       scheme,
		MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
	}

	// Initial reconcile to create sandboxes
	_, err := r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	syncPoolExpectations(&r, warmPool)

	// Verify initial state
	sandboxes := &sandboxv1beta1.SandboxList{}
	err = r.List(ctx, sandboxes, client.InNamespace(poolNamespace))
	require.NoError(t, err)
	require.Len(t, sandboxes.Items, int(replicas))
	for _, sb := range sandboxes.Items {
		require.Equal(t, corev1.DNSDefault, sb.Spec.PodTemplate.Spec.DNSPolicy)
	}

	// Update SandboxTemplate to change DNSPolicy
	updatedTemplate := template.DeepCopy()
	updatedTemplate.Spec.PodTemplate.Spec.DNSPolicy = corev1.DNSClusterFirst
	err = r.Update(ctx, updatedTemplate)
	require.NoError(t, err)

	// Reconcile again, should trigger rollout: the first pass deletes the
	// stale sandboxes, the second (after the deletions are observed) creates
	// the replacements (#1215).
	_, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	syncPoolExpectations(&r, warmPool)
	_, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)

	// Verify that sandboxes now have the updated DNSPolicy
	err = r.List(ctx, sandboxes, client.InNamespace(poolNamespace))
	require.NoError(t, err)
	require.Len(t, sandboxes.Items, int(replicas))
	for _, sb := range sandboxes.Items {
		require.Equal(t, corev1.DNSClusterFirst, sb.Spec.PodTemplate.Spec.DNSPolicy, "Sandbox should have updated DNSPolicy")
	}
}

func TestIsSandboxStale_OrphanedSandboxVetting(t *testing.T) {
	poolName := "test-pool"
	poolNamespace := "default"
	templateName := "test-template"
	ctx := context.Background()
	scheme := newTestScheme()

	template := &extensionsv1beta1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      templateName,
			Namespace: poolNamespace,
		},
		Spec: extensionsv1beta1.SandboxTemplateSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "app", Image: "genuine-image"},
				},
			},
		}},
		},
	}

	currentSandboxBlueprintHash, err := computeSandboxBlueprintHash(template)
	require.NoError(t, err)
	templateRefHash := SandboxTemplateRefHash(template.Name)

	r := &SandboxWarmPoolReconciler{Scheme: scheme}
	vettedHashes := make(map[string]bool)

	// Case 1: Orphaned sandbox with matching hash label but modified PodSpec (Spoofed).
	// Should be detected as stale because unowned sandboxes must undergo full vetting.
	spoofedSpec := template.Spec.PodTemplate.Spec.DeepCopy()
	spoofedSpec.Containers[0].Image = "malicious-image"

	spoofedOrphan := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "spoofed-orphan",
			Namespace: poolNamespace,
			Labels: map[string]string{
				sandboxv1beta1.SandboxTemplateHashLabel: currentSandboxBlueprintHash,
				sandboxTemplateRefHash:                  templateRefHash,
				warmPoolSandboxLabel:                    sandboxcontrollers.NameHash(poolName),
			},
		},
		Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{Spec: *spoofedSpec}}},
	}

	isStaleSpoofed := r.isSandboxStale(ctx, spoofedOrphan, template, currentSandboxBlueprintHash, vettedHashes)
	require.True(t, isStaleSpoofed, "Orphaned sandbox with spoofed hash but modified PodSpec should be stale")

	// Case 2: Orphaned sandbox with matching hash label and genuine/fully vetted PodSpec.
	// Should be evaluated as fresh (not stale) after passing full semantic comparison.
	genuineSpec := template.Spec.PodTemplate.Spec.DeepCopy()
	ApplySandboxSecureDefaults(template, genuineSpec)

	genuineOrphan := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "genuine-orphan",
			Namespace: poolNamespace,
			Labels: map[string]string{
				sandboxv1beta1.SandboxTemplateHashLabel: currentSandboxBlueprintHash,
				sandboxTemplateRefHash:                  templateRefHash,
				warmPoolSandboxLabel:                    sandboxcontrollers.NameHash(poolName),
			},
		},
		Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{Spec: *genuineSpec}}},
	}

	isStaleGenuine := r.isSandboxStale(ctx, genuineOrphan, template, currentSandboxBlueprintHash, vettedHashes)
	require.False(t, isStaleGenuine, "Orphaned sandbox with genuine fully vetted PodSpec should be fresh")
}

func TestSlowStartBatch(t *testing.T) {
	tests := []struct {
		name               string
		count              int
		initialBatchSize   int
		failAtIndices      *int
		cancelContextAtIdx *int
		expectedSuccess    int
		expectError        bool
		expectedCallCount  int
		expectedErrMsgs    []string
	}{
		{
			name:              "all succeed with batch trimming (count=14)",
			count:             14,
			initialBatchSize:  1,
			expectedSuccess:   14,
			expectedCallCount: 14,
		},
		{
			name:              "zero count",
			count:             0,
			initialBatchSize:  1,
			expectedSuccess:   0,
			expectedCallCount: 0,
		},
		{
			name:              "early exit on failure",
			count:             14,
			initialBatchSize:  1,
			failAtIndices:     new(5),
			expectedSuccess:   6, // index 0, 1, 2, 3, 4, and 6 succeeds, 5 fails - 6 successful calls
			expectError:       true,
			expectedCallCount: 7, // 1 + 2 + 4 = 7 calls in total.
			expectedErrMsgs:   []string{"injected error at idx 5"},
		},
		{
			name:               "context canceled in middle of batch",
			count:              14,
			initialBatchSize:   1,
			cancelContextAtIdx: new(2), // cancels during batch 2 (indices 1, 2)
			expectedSuccess:    3,      // indices 0, 1, 2 complete successfully before cancellation aborts batch 3
			expectError:        true,
			expectedCallCount:  3,
			expectedErrMsgs:    []string{"context canceled"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var callCount atomic.Int32
			ctx, cancel := context.WithCancel(context.Background())
			successes, err := slowStartBatch(ctx, tt.count, tt.initialBatchSize, func(idx int) error {
				callCount.Add(1)
				if tt.cancelContextAtIdx != nil && *tt.cancelContextAtIdx == idx {
					cancel()
				}
				if tt.failAtIndices != nil && *tt.failAtIndices == idx {
					return fmt.Errorf("injected error at idx %d", idx)
				}
				return nil
			})

			if tt.expectError {
				require.Error(t, err)
				for _, expectedErrMsg := range tt.expectedErrMsgs {
					require.Contains(t, err.Error(), expectedErrMsg)
				}
			} else {
				require.NoError(t, err)
			}

			require.Equal(t, tt.expectedSuccess, successes)
			require.Equal(t, int32(tt.expectedCallCount), callCount.Load())
		})
	}
}

func TestReconcilePool_EvictionOverride(t *testing.T) {
	poolName := "test-pool"
	poolNamespace := "default"
	templateName := "test-template"
	replicas := int32(1)

	ctx := context.Background()
	scheme := newTestScheme()

	testCases := []struct {
		name                string
		controllerEnable    bool
		templateAnnotations map[string]string
		expectedEvictionVal string
	}{
		{
			name:                "controller true sets eviction annotation to true by default",
			controllerEnable:    true,
			expectedEvictionVal: "true",
		},
		{
			name:                "controller false does not set eviction annotation by default",
			controllerEnable:    false,
			expectedEvictionVal: "",
		},
		{
			name:             "controller true respects explicit template value false",
			controllerEnable: true,
			templateAnnotations: map[string]string{
				autoscalerSafeToEvictAnnotation: "false",
			},
			expectedEvictionVal: "false",
		},
		{
			name:             "controller false respects explicit template value false",
			controllerEnable: false,
			templateAnnotations: map[string]string{
				autoscalerSafeToEvictAnnotation: "false",
			},
			expectedEvictionVal: "false",
		},
		{
			name:             "controller true respects explicit template value true",
			controllerEnable: true,
			templateAnnotations: map[string]string{
				autoscalerSafeToEvictAnnotation: "true",
			},
			expectedEvictionVal: "true",
		},
		{
			name:             "controller false respects explicit template value true",
			controllerEnable: false,
			templateAnnotations: map[string]string{
				autoscalerSafeToEvictAnnotation: "true",
			},
			expectedEvictionVal: "true",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			warmPool := &extensionsv1beta1.SandboxWarmPool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      poolName,
					Namespace: poolNamespace,
					UID:       "warmpool-uid-123",
				},
				Spec: extensionsv1beta1.SandboxWarmPoolSpec{
					Replicas: &replicas,
					TemplateRef: extensionsv1beta1.SandboxTemplateRef{
						Name: templateName,
					},
				},
			}

			testTemplate := createTemplate(poolNamespace)
			if tc.templateAnnotations != nil {
				testTemplate.Spec.PodTemplate.ObjectMeta.Annotations = tc.templateAnnotations
			}

			r := SandboxWarmPoolReconciler{
				Client:                 newFakeClient(scheme, testTemplate),
				Scheme:                 scheme,
				MaxBatchSize:           sandboxCreateDeleteMaxBatchSize,
				EnableWarmPoolEviction: tc.controllerEnable,
			}

			_, err := r.reconcilePool(ctx, warmPool)
			require.NoError(t, err)

			list := &sandboxv1beta1.SandboxList{}
			err = r.List(ctx, list, &client.ListOptions{Namespace: poolNamespace})
			require.NoError(t, err)
			require.Len(t, list.Items, 1)

			sb := list.Items[0]
			val, exists := sb.Spec.PodTemplate.ObjectMeta.Annotations[autoscalerSafeToEvictAnnotation]
			if tc.expectedEvictionVal != "" {
				require.True(t, exists, "expected eviction annotation to exist")
				require.Equal(t, tc.expectedEvictionVal, val)
			} else {
				require.False(t, exists, "expected eviction annotation to NOT exist")
			}
		})
	}
}

func TestReconcilePool_TemplateUpdateRecreate(t *testing.T) {
	poolNamespace := "default"
	templateName := "test-template"

	trueVal := true
	falseVal := false
	replicas := int32(1)

	baseSandboxBlueprint := sandboxv1beta1.SandboxBlueprint{
		PodTemplate: sandboxv1beta1.PodTemplate{
			Spec: corev1.PodSpec{
				AutomountServiceAccountToken: &falseVal,
				Containers:                   []corev1.Container{{Name: "app", Image: "image-v1"}},
			},
		},
	}

	testCases := []struct {
		name                string
		updateBaseFn        func(*sandboxv1beta1.SandboxBlueprint)
		updateFn            func(*extensionsv1beta1.SandboxTemplate)
		verifyFn            func(*testing.T, sandboxv1beta1.Sandbox)
		expectRecreation    bool
		expectInPlaceUpdate bool
	}{
		{
			name:             "Template spec unchanged should NOT recreate",
			expectRecreation: false,
		},
		{
			name: "Pod template annotation drift should update in place",
			updateFn: func(tmpl *extensionsv1beta1.SandboxTemplate) {
				if tmpl.Spec.PodTemplate.ObjectMeta.Annotations == nil {
					tmpl.Spec.PodTemplate.ObjectMeta.Annotations = make(map[string]string)
				}
				tmpl.Spec.PodTemplate.ObjectMeta.Annotations["new-annotation"] = "value"
			},
			expectInPlaceUpdate: true,
		},
		{
			name: "Pod template label drift should update in place",
			updateFn: func(tmpl *extensionsv1beta1.SandboxTemplate) {
				if tmpl.Spec.PodTemplate.ObjectMeta.Labels == nil {
					tmpl.Spec.PodTemplate.ObjectMeta.Labels = make(map[string]string)
				}
				tmpl.Spec.PodTemplate.ObjectMeta.Labels["new-label"] = "value"
			},
			expectInPlaceUpdate: true,
		},
		{
			name: "Pod template label removal should update in place",
			updateBaseFn: func(bp *sandboxv1beta1.SandboxBlueprint) {
				bp.PodTemplate.ObjectMeta.Labels = map[string]string{"old-label": "value"}
			},
			updateFn: func(tmpl *extensionsv1beta1.SandboxTemplate) {
				delete(tmpl.Spec.PodTemplate.ObjectMeta.Labels, "old-label")
			},
			expectInPlaceUpdate: true,
		},
		{
			name: "VCT annotation drift should NOT recreate",
			updateBaseFn: func(bp *sandboxv1beta1.SandboxBlueprint) {
				bp.VolumeClaimTemplates = []sandboxv1beta1.PersistentVolumeClaimTemplate{
					createVolumeClaimTemplate("data", "standard"),
				}
			},
			updateFn: func(tmpl *extensionsv1beta1.SandboxTemplate) {
				if tmpl.Spec.SandboxBlueprint.VolumeClaimTemplates[0].EmbeddedObjectMetadata.Annotations == nil {
					tmpl.Spec.SandboxBlueprint.VolumeClaimTemplates[0].EmbeddedObjectMetadata.Annotations = make(map[string]string)
				}
				tmpl.Spec.SandboxBlueprint.VolumeClaimTemplates[0].EmbeddedObjectMetadata.Annotations["new-annotation"] = "value"
			},
			expectRecreation: false,
		},
		{
			name: "VCT label drift should NOT recreate",
			updateBaseFn: func(bp *sandboxv1beta1.SandboxBlueprint) {
				bp.VolumeClaimTemplates = []sandboxv1beta1.PersistentVolumeClaimTemplate{
					createVolumeClaimTemplate("data", "standard"),
				}
			},
			updateFn: func(tmpl *extensionsv1beta1.SandboxTemplate) {
				if tmpl.Spec.SandboxBlueprint.VolumeClaimTemplates[0].EmbeddedObjectMetadata.Labels == nil {
					tmpl.Spec.SandboxBlueprint.VolumeClaimTemplates[0].EmbeddedObjectMetadata.Labels = make(map[string]string)
				}
				tmpl.Spec.SandboxBlueprint.VolumeClaimTemplates[0].EmbeddedObjectMetadata.Labels["new-label"] = "value"
			},
			expectRecreation: false,
		},
		{
			name: "PVC retention policy change should NOT recreate",
			updateBaseFn: func(bp *sandboxv1beta1.SandboxBlueprint) {
				bp.VolumeClaimTemplates = []sandboxv1beta1.PersistentVolumeClaimTemplate{
					createVolumeClaimTemplate("data", "standard"),
				}
			},
			updateFn: func(tmpl *extensionsv1beta1.SandboxTemplate) {
				tmpl.Spec.PersistentVolumeClaimRetentionPolicy = &sandboxv1beta1.PersistentVolumeClaimRetentionPolicy{
					WhenDeleted: sandboxv1beta1.PersistentVolumeClaimRetentionPolicyRetain,
				}
			},
			verifyFn: func(t *testing.T, sb sandboxv1beta1.Sandbox) {
				require.Nil(t, sb.Spec.PersistentVolumeClaimRetentionPolicy)
			},
			expectRecreation: false,
		},
		{
			name: "Image change should recreate",
			updateFn: func(tmpl *extensionsv1beta1.SandboxTemplate) {
				tmpl.Spec.PodTemplate.Spec.Containers[0].Image = "image-v2"
			},
			verifyFn: func(t *testing.T, sb sandboxv1beta1.Sandbox) {
				require.Equal(t, "image-v2", sb.Spec.PodTemplate.Spec.Containers[0].Image)
			},
			expectRecreation: true,
		},
		{
			name: "VCT addition should recreate",
			updateFn: func(tmpl *extensionsv1beta1.SandboxTemplate) {
				tmpl.Spec.SandboxBlueprint.VolumeClaimTemplates = []sandboxv1beta1.PersistentVolumeClaimTemplate{
					createVolumeClaimTemplate("data", "standard"),
				}
			},
			verifyFn: func(t *testing.T, sb sandboxv1beta1.Sandbox) {
				require.Len(t, sb.Spec.SandboxBlueprint.VolumeClaimTemplates, 1)
				require.Equal(t, "data", sb.Spec.SandboxBlueprint.VolumeClaimTemplates[0].Name)
			},
			expectRecreation: true,
		},
		{
			name: "VCT spec change should recreate",
			updateBaseFn: func(bp *sandboxv1beta1.SandboxBlueprint) {
				bp.VolumeClaimTemplates = []sandboxv1beta1.PersistentVolumeClaimTemplate{createVolumeClaimTemplate("data", "standard")}
			},
			updateFn: func(tmpl *extensionsv1beta1.SandboxTemplate) {
				newSC := "fast-ssd"
				tmpl.Spec.SandboxBlueprint.VolumeClaimTemplates[0].Spec.StorageClassName = &newSC
			},
			verifyFn: func(t *testing.T, sb sandboxv1beta1.Sandbox) {
				require.Len(t, sb.Spec.SandboxBlueprint.VolumeClaimTemplates, 1)
				require.Equal(t, "fast-ssd", *sb.Spec.SandboxBlueprint.VolumeClaimTemplates[0].Spec.StorageClassName)
			},
			expectRecreation: true,
		},
		{
			name: "VCT removal should recreate",
			updateBaseFn: func(bp *sandboxv1beta1.SandboxBlueprint) {
				bp.VolumeClaimTemplates = []sandboxv1beta1.PersistentVolumeClaimTemplate{createVolumeClaimTemplate("data", "standard")}
			},
			updateFn: func(tmpl *extensionsv1beta1.SandboxTemplate) {
				tmpl.Spec.SandboxBlueprint.VolumeClaimTemplates = nil
			},
			verifyFn: func(t *testing.T, sb sandboxv1beta1.Sandbox) {
				require.Empty(t, sb.Spec.SandboxBlueprint.VolumeClaimTemplates)
			},
			expectRecreation: true,
		},
		{
			name: "Service addition should recreate",
			updateFn: func(tmpl *extensionsv1beta1.SandboxTemplate) {
				tmpl.Spec.SandboxBlueprint.Service = &trueVal
			},
			verifyFn: func(t *testing.T, sb sandboxv1beta1.Sandbox) {
				require.NotNil(t, sb.Spec.SandboxBlueprint.Service)
				require.True(t, *sb.Spec.SandboxBlueprint.Service)
			},
			expectRecreation: true,
		},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			initialSandboxBlueprint := (&baseSandboxBlueprint).DeepCopy()
			if tt.updateBaseFn != nil {
				tt.updateBaseFn(initialSandboxBlueprint)
			}

			template := &extensionsv1beta1.SandboxTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name:      templateName,
					Namespace: poolNamespace,
				},
				Spec: extensionsv1beta1.SandboxTemplateSpec{
					NetworkPolicyManagement: extensionsv1beta1.NetworkPolicyManagementUnmanaged,
					SandboxBlueprint:        *initialSandboxBlueprint,
				},
			}

			warmPool := &extensionsv1beta1.SandboxWarmPool{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: poolNamespace,
					UID:       "warmpool-uid-456",
				},
				Spec: extensionsv1beta1.SandboxWarmPoolSpec{
					Replicas:    &replicas,
					TemplateRef: extensionsv1beta1.SandboxTemplateRef{Name: templateName},
					UpdateStrategy: &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
						Type: extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType,
					},
				},
			}

			scheme := newTestScheme()
			r := SandboxWarmPoolReconciler{
				Client:       newFakeClient(scheme, template, warmPool),
				Scheme:       scheme,
				MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			}

			ctx := context.Background()

			// Initial reconcile
			_, err := r.reconcilePool(ctx, warmPool)
			require.NoError(t, err)
			syncPoolExpectations(&r, warmPool)

			sandboxes := &sandboxv1beta1.SandboxList{}
			err = r.List(ctx, sandboxes, client.InNamespace(poolNamespace))
			require.NoError(t, err)
			require.Len(t, sandboxes.Items, int(replicas), "expected warm sandbox after initial reconcile")

			// Capture initial sandboxblueprint hash
			_, _, initialHash, err := r.fetchTemplateAndHash(ctx, warmPool)
			require.NoError(t, err)

			// Capture initial sandbox names to verify recreation later
			initialName := sandboxes.Items[0].Name

			// Apply the template drift
			if tt.updateFn != nil {
				updatedTemplate := template.DeepCopy()
				tt.updateFn(updatedTemplate)
				err = r.Update(ctx, updatedTemplate)
				require.NoError(t, err)
			}

			// Capture updated sandbox blueprint hash after template update
			currentTemplate, updatedPodTemplateHash, updatedHash, err := r.fetchTemplateAndHash(ctx, warmPool)
			require.NoError(t, err)
			if tt.expectRecreation || tt.expectInPlaceUpdate {
				require.NotEqual(t, initialHash, updatedHash, "sandbox blueprint hash should change after template update")
			}

			// Recreate strategy should delete the stale sandbox on the first
			// pass and create the fresh one on the next pass, after the
			// deletion has been observed (#1215).
			_, err = r.reconcilePool(ctx, warmPool)
			require.NoError(t, err)
			syncPoolExpectations(&r, warmPool)
			_, err = r.reconcilePool(ctx, warmPool)
			require.NoError(t, err)

			err = r.List(ctx, sandboxes, client.InNamespace(poolNamespace))
			require.NoError(t, err)
			require.Len(t, sandboxes.Items, int(replicas), "expected same replica count after recreation")

			for _, sb := range sandboxes.Items {
				switch {
				case tt.expectRecreation:
					require.Equal(t, updatedHash, sb.Labels[sandboxv1beta1.SandboxTemplateHashLabel],
						"recreated sandbox should carry the updated sandbox blueprint hash")
					require.NotEqual(t, initialName, sb.Name, "recreated sandbox should have a new name")
				case tt.expectInPlaceUpdate:
					require.Equal(t, initialName, sb.Name, "sandbox should be updated in place, not recreated")
					require.Equal(t, updatedHash, sb.Labels[sandboxv1beta1.SandboxTemplateHashLabel],
						"updated sandbox should carry the updated sandbox blueprint hash")
					require.Equal(t, updatedPodTemplateHash, sb.Labels[sandboxv1beta1.DeprecatedSandboxPodTemplateHashLabel])
					fresh, err := r.buildSandboxCR(warmPool, sandboxcontrollers.NameHash(warmPool.Name), currentTemplate, updatedPodTemplateHash, updatedHash)
					require.NoError(t, err)
					require.Equal(t, fresh.Spec.PodTemplate.ObjectMeta, sb.Spec.PodTemplate.ObjectMeta,
						"updated sandbox should carry the pod metadata of a newly created one")
				default:
					require.Equal(t, initialHash, sb.Labels[sandboxv1beta1.SandboxTemplateHashLabel],
						"unchanged sandbox should retain the initial sandbox blueprint hash")
					require.Equal(t, initialName, sb.Name, "unchanged sandbox should retain the same name")
				}
				if tt.verifyFn != nil {
					tt.verifyFn(t, sb)
				}
			}
		})
	}
}

func TestReconcilePool_TemplatePodMetadataDriftOnReplenish(t *testing.T) {
	ctx := context.Background()
	template := createTemplate("default")
	warmPool := newTestPool("test-pool", template.Name, 1)
	warmPool.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{Type: extensionsv1beta1.OnReplenishSandboxWarmPoolUpdateStrategyType}
	scheme := newTestScheme()
	r := SandboxWarmPoolReconciler{Client: newFakeClient(scheme, template, warmPool), Scheme: scheme, MaxBatchSize: sandboxCreateDeleteMaxBatchSize}
	settlePool(ctx, t, &r, warmPool)
	_, _, initialHash, err := r.fetchTemplateAndHash(ctx, warmPool)
	require.NoError(t, err)

	updatedTemplate := template.DeepCopy()
	updatedTemplate.Spec.PodTemplate.ObjectMeta.Labels = map[string]string{"new-label": "value"}
	require.NoError(t, r.Update(ctx, updatedTemplate))
	settlePool(ctx, t, &r, warmPool)

	sandboxes := &sandboxv1beta1.SandboxList{}
	require.NoError(t, r.List(ctx, sandboxes, client.InNamespace("default")))
	require.Len(t, sandboxes.Items, 1)
	require.Equal(t, initialHash, sandboxes.Items[0].Labels[sandboxv1beta1.SandboxTemplateHashLabel])
	require.NotContains(t, sandboxes.Items[0].Spec.PodTemplate.ObjectMeta.Labels, "new-label",
		"OnReplenish should leave existing sandboxes unchanged")
}

func TestReconcilePool_PodMetadataSyncSkipsCurrentSandboxes(t *testing.T) {
	ctx := context.Background()
	template := createTemplate("default")
	warmPool := newTestPool("test-pool", template.Name, 1)
	warmPool.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{Type: extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType}
	scheme := newTestScheme()
	r := SandboxWarmPoolReconciler{Client: newFakeClient(scheme, template, warmPool), Scheme: scheme, MaxBatchSize: sandboxCreateDeleteMaxBatchSize}
	settlePool(ctx, t, &r, warmPool)

	sandboxes := &sandboxv1beta1.SandboxList{}
	require.NoError(t, r.List(ctx, sandboxes, client.InNamespace("default")))
	require.Len(t, sandboxes.Items, 1)
	sb := &sandboxes.Items[0]
	sb.Spec.PodTemplate.ObjectMeta.Labels["direct-label"] = "value"
	require.NoError(t, r.Update(ctx, sb))
	settlePool(ctx, t, &r, warmPool)

	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(sb), sb))
	require.Equal(t, "value", sb.Spec.PodTemplate.ObjectMeta.Labels["direct-label"],
		"a sandbox at the current template hash should not be rewritten")
}

func TestReconcilePool_PodMetadataUpdateFailureKeepsSandbox(t *testing.T) {
	updateErr := errors.New("update failed")
	conflictErr := k8serrors.NewConflict(sandboxv1beta1.GroupVersion.WithResource("sandboxes").GroupResource(), "sandbox", errors.New("object was modified"))

	testCases := []struct {
		name      string
		updateErr error
		wantErr   error
	}{
		{name: "conflict waits for the next reconcile", updateErr: conflictErr, wantErr: nil},
		{name: "other errors are returned", updateErr: updateErr, wantErr: updateErr},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			template := createTemplate("default")
			warmPool := newTestPool("test-pool", template.Name, 1)
			warmPool.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{Type: extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType}
			scheme := newTestScheme()
			c := interceptor.NewClient(newFakeClient(scheme, template, warmPool), interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*sandboxv1beta1.Sandbox); ok {
						return tt.updateErr
					}
					return c.Update(ctx, obj, opts...)
				},
			})
			r := SandboxWarmPoolReconciler{Client: c, Scheme: scheme, MaxBatchSize: sandboxCreateDeleteMaxBatchSize}
			settlePool(ctx, t, &r, warmPool)
			poolNameHash := sandboxcontrollers.NameHash(warmPool.Name)
			before := poolSandboxNames(ctx, t, r.Client, "default", poolNameHash)
			require.Len(t, before, 1)

			updatedTemplate := template.DeepCopy()
			updatedTemplate.Spec.PodTemplate.ObjectMeta.Labels = map[string]string{"new-label": "value"}
			require.NoError(t, r.Update(ctx, updatedTemplate))
			_, err := r.reconcilePool(ctx, warmPool)
			require.ErrorIs(t, err, tt.wantErr)
			require.Equal(t, before, poolSandboxNames(ctx, t, r.Client, "default", poolNameHash),
				"a failed update must not make the pool create a replacement")
		})
	}
}

func TestComputeSandboxBlueprintHash(t *testing.T) {
	namespace := "default"

	template := createTemplate(namespace)

	diffImage := template.DeepCopy()
	diffImage.Spec.PodTemplate.Spec.Containers[0].Image = "image-v2"

	withVCT := template.DeepCopy()
	withVCT.Spec.VolumeClaimTemplates = []sandboxv1beta1.PersistentVolumeClaimTemplate{createVolumeClaimTemplate("data", "standard")}

	svcEnabled := template.DeepCopy()
	svcEnabled.Spec.Service = new(true)

	testCases := []struct {
		name        string
		template    *extensionsv1beta1.SandboxTemplate
		equalToBase bool
	}{
		{
			name:        "same template produces same hash",
			template:    template.DeepCopy(),
			equalToBase: true,
		},
		{
			name:        "pod spec change produces different hash",
			template:    diffImage,
			equalToBase: false,
		},
		{
			name:        "VCT addition produces different hash",
			template:    withVCT,
			equalToBase: false,
		},
		{
			name:        "Service toggle produces different hash",
			template:    svcEnabled,
			equalToBase: false,
		},
	}

	currentSandboxHash, err := computeSandboxBlueprintHash(template)
	require.NoError(t, err)
	require.NotEmpty(t, currentSandboxHash)

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			sandboxHash, err := computeSandboxBlueprintHash(tt.template)
			require.NoError(t, err)
			require.NotEmpty(t, sandboxHash)
			if tt.equalToBase {
				require.Equal(t, currentSandboxHash, sandboxHash)
			} else {
				require.NotEqual(t, currentSandboxHash, sandboxHash)
			}
		})
	}
}

func TestCompareSandboxBlueprint(t *testing.T) {
	falseVal := false
	trueVal := true

	basePodTemplate := sandboxv1beta1.PodTemplate{
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: &falseVal,
			Containers:                   []corev1.Container{{Name: "app", Image: "image-v1"}},
		},
	}

	testCases := []struct {
		name                     string
		templateSandboxBlueprint sandboxv1beta1.SandboxBlueprint
		actualSandboxBlueprint   sandboxv1beta1.SandboxBlueprint
		expectedResult           bool
	}{
		{
			name:                     "Identical sandbox blueprint with no VCTs and no service should match",
			templateSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: basePodTemplate},
			actualSandboxBlueprint:   sandboxv1beta1.SandboxBlueprint{PodTemplate: basePodTemplate},
			expectedResult:           true,
		},
		{
			name: "Identical sandbox blueprint with VCTs should match",
			templateSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate:          basePodTemplate,
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{createVolumeClaimTemplate("data", "standard")},
			},
			actualSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate:          basePodTemplate,
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{createVolumeClaimTemplate("data", "standard")},
			},
			expectedResult: true,
		},
		{
			name: "Identical sandbox blueprint with service enabled should match",
			templateSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate:          basePodTemplate,
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{createVolumeClaimTemplate("data", "standard")},
				Service:              &trueVal,
			},
			actualSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate:          basePodTemplate,
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{createVolumeClaimTemplate("data", "standard")},
				Service:              &trueVal,
			},
			expectedResult: true,
		},
		{
			name: "VCT label drift should match",
			templateSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate:          basePodTemplate,
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{createVolumeClaimTemplate("data", "standard")},
			},
			actualSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: basePodTemplate,
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{
					{
						EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{
							Name:   "data",
							Labels: map[string]string{"extra": "label"},
						},
						Spec: createVolumeClaimTemplate("data", "standard").Spec,
					},
				},
			},
			expectedResult: true,
		},
		{
			name: "VCT annotation drift should match",
			templateSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate:          basePodTemplate,
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{createVolumeClaimTemplate("data", "standard")},
			},
			actualSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: basePodTemplate,
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{
					{
						EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{
							Name:        "data",
							Annotations: map[string]string{"extra": "annotation"},
						},
						Spec: createVolumeClaimTemplate("data", "standard").Spec,
					},
				},
			},
			expectedResult: true,
		},
		{
			name: "Pod spec image drift should NOT match",
			templateSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{
						AutomountServiceAccountToken: &falseVal,
						Containers:                   []corev1.Container{{Name: "app", Image: "image-v1"}},
					},
				},
			},
			actualSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{
						AutomountServiceAccountToken: &falseVal,
						Containers:                   []corev1.Container{{Name: "app", Image: "image-v2"}},
					},
				},
			},
			expectedResult: false,
		},
		{
			name: "VCT count drift should NOT match",
			templateSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: basePodTemplate,
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{
					createVolumeClaimTemplate("data", "standard"),
					createVolumeClaimTemplate("cache", "standard"),
				},
			},
			actualSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate:          basePodTemplate,
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{createVolumeClaimTemplate("data", "standard")},
			},
			expectedResult: false,
		},
		{
			name: "VCTs reordered should NOT match",
			templateSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: basePodTemplate,
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{
					createVolumeClaimTemplate("data", "standard"),
					createVolumeClaimTemplate("cache", "standard"),
				},
			},
			actualSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: basePodTemplate,
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{
					createVolumeClaimTemplate("cache", "standard"),
					createVolumeClaimTemplate("data", "standard"),
				},
			},
			expectedResult: false,
		},
		{
			name: "VCT name drift should NOT match",
			templateSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate:          basePodTemplate,
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{createVolumeClaimTemplate("data", "standard")},
			},
			actualSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate:          basePodTemplate,
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{createVolumeClaimTemplate("renamed-data", "standard")},
			},
			expectedResult: false,
		},
		{
			name: "VCT spec storage class drift should NOT match",
			templateSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate:          basePodTemplate,
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{createVolumeClaimTemplate("data", "standard")},
			},
			actualSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate:          basePodTemplate,
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{createVolumeClaimTemplate("data", "fast-ssd")},
			},
			expectedResult: false,
		},
		{
			name: "Service enabled vs disabled should NOT match",
			templateSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: basePodTemplate,
				Service:     &trueVal,
			},
			actualSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: basePodTemplate,
				Service:     &falseVal,
			},
			expectedResult: false,
		},
		{
			name: "Service set vs nil should NOT match",
			templateSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: basePodTemplate,
				Service:     &trueVal,
			},
			actualSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: basePodTemplate,
				Service:     nil,
			},
			expectedResult: false,
		},
		{
			name: "Failed Pod policy drift should NOT match",
			templateSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate:     basePodTemplate,
				FailedPodPolicy: sandboxv1beta1.FailedPodPolicyRecreate,
			},
			actualSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate:     basePodTemplate,
				FailedPodPolicy: sandboxv1beta1.FailedPodPolicyRetain,
			},
			expectedResult: false,
		},
		{
			name: "Failed Pod policy Retain and omitted policy should match",
			templateSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate:     basePodTemplate,
				FailedPodPolicy: sandboxv1beta1.FailedPodPolicyRetain,
			},
			actualSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: basePodTemplate,
			},
			expectedResult: true,
		},
		{
			name: "PVC retention policy should NOT be compared",
			templateSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: basePodTemplate,
				PersistentVolumeClaimRetentionPolicy: &sandboxv1beta1.PersistentVolumeClaimRetentionPolicy{
					WhenDeleted: sandboxv1beta1.PersistentVolumeClaimRetentionPolicyRetain,
				},
			},
			actualSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: basePodTemplate,
			},
			expectedResult: true,
		},
		{
			name: "Failed Pod policy omitted policy and Retain should match",
			templateSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: basePodTemplate,
			},
			actualSandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate:     basePodTemplate,
				FailedPodPolicy: sandboxv1beta1.FailedPodPolicyRetain,
			},
			expectedResult: true,
		},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			template := &extensionsv1beta1.SandboxTemplate{
				Spec: extensionsv1beta1.SandboxTemplateSpec{
					NetworkPolicyManagement: extensionsv1beta1.NetworkPolicyManagementUnmanaged,
					SandboxBlueprint:        tt.templateSandboxBlueprint,
				},
			}
			result := compareSandboxBlueprint(template, &tt.actualSandboxBlueprint)
			require.Equal(t, tt.expectedResult, result)
		})
	}
}

// TestSandboxBlueprintFieldsAreCompared verifies that compareSandboxBlueprint()
// accounts for all fields in the SandboxBlueprint struct. A field missing from the
// comparison logic is not tracked for drift, so a warm sandbox will not be detected
// as stale when that field changes.
// PersistentVolumeClaimRetentionPolicy is listed but deliberately not compared:
// a pool member doesn't carry it, and the claim controller applies it at handover.
func TestSandboxBlueprintFieldsAreCompared(t *testing.T) {
	expectedFields := []string{"PodTemplate", "VolumeClaimTemplates", "PersistentVolumeClaimRetentionPolicy", "Service", "FailedPodPolicy"}

	var actualFields []string
	blueprintType := reflect.TypeFor[sandboxv1beta1.SandboxBlueprint]()
	for field := range blueprintType.Fields() {
		actualFields = append(actualFields, field.Name)
	}

	slices.Sort(expectedFields)
	slices.Sort(actualFields)

	require.Equal(t, expectedFields, actualFields,
		"SandboxBlueprint fields have changed. Update compareSandboxBlueprint() in "+
			"sandboxwarmpool_controller.go to compare the new field for staleness detection (or document "+
			"why it is skipped), then update the expected field list in this test to include it.")
}

// adoptSandboxByClaim simulates a SandboxClaim adopting a warm sandbox by
// replacing its controller reference.
func adoptSandboxByClaim(ctx context.Context, t *testing.T, c client.Client, sb *sandboxv1beta1.Sandbox, claimUID string) {
	t.Helper()
	sb.OwnerReferences = []metav1.OwnerReference{
		{
			APIVersion: "extensions.agents.x-k8s.io/v1beta1",
			Kind:       "SandboxClaim",
			Name:       "claim-" + claimUID,
			UID:        types.UID(claimUID),
			Controller: new(true),
		},
	}
	require.NoError(t, c.Update(ctx, sb))
}

// countPoolOwnedSandboxes returns how many sandboxes carry the pool label and
// are controlled by the given warm pool.
func countPoolOwnedSandboxes(ctx context.Context, t *testing.T, c client.Client, namespace, poolNameHash string, poolUID types.UID) int {
	t.Helper()
	list := &sandboxv1beta1.SandboxList{}
	require.NoError(t, c.List(ctx, list, &client.ListOptions{Namespace: namespace}))
	count := 0
	for i := range list.Items {
		sb := &list.Items[i]
		if sb.Labels[warmPoolSandboxLabel] != poolNameHash {
			continue
		}
		if ref := metav1.GetControllerOf(sb); ref != nil && ref.UID == poolUID {
			count++
		}
	}
	return count
}

// poolSandboxNames returns the names of the sandboxes that carry the pool label.
// Tests compare names rather than counts so that a pool deleting and recreating
// another pool's sandboxes cannot go unnoticed.
func poolSandboxNames(ctx context.Context, t *testing.T, c client.Client, namespace, poolNameHash string) []string {
	t.Helper()
	list := &sandboxv1beta1.SandboxList{}
	require.NoError(t, c.List(ctx, list, &client.ListOptions{Namespace: namespace}))
	var names []string
	for _, sb := range list.Items {
		if sb.Labels[warmPoolSandboxLabel] == poolNameHash {
			names = append(names, sb.Name)
		}
	}
	return names
}

// newTestPool returns a pool that references the named template.
func newTestPool(name, templateName string, replicas int32) *extensionsv1beta1.SandboxWarmPool {
	return &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name + "-uid")},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas:    &replicas,
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{Name: templateName},
		},
	}
}

// settlePool reconciles the pool twice so it converges. Under Recreate the
// first pass deletes stale sandboxes and the second creates the replacements.
func settlePool(ctx context.Context, t *testing.T, r *SandboxWarmPoolReconciler, pool *extensionsv1beta1.SandboxWarmPool) {
	t.Helper()
	for range 2 {
		_, err := r.reconcilePool(ctx, pool)
		require.NoError(t, err)
		syncPoolExpectations(r, pool)
	}
}

func newReplenishTestPool(replicas int32) *extensionsv1beta1.SandboxWarmPool {
	return &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pool",
			Namespace: "default",
			UID:       "warmpool-uid-replenish",
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas: &replicas,
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{
				Name: "test-template",
			},
		},
	}
}

func TestReconcilePoolReplenishDelay(t *testing.T) {
	poolNamespace := "default"
	poolNameHash := sandboxcontrollers.NameHash("test-pool")
	replicas := int32(3)
	scheme := newTestScheme()
	ctx := context.Background()

	newReconciler := func(delay time.Duration, now *time.Time, initialObjs ...runtime.Object) *SandboxWarmPoolReconciler {
		return &SandboxWarmPoolReconciler{
			Client:         newFakeClient(scheme, initialObjs...),
			Scheme:         scheme,
			MaxBatchSize:   sandboxCreateDeleteMaxBatchSize,
			ReplenishDelay: delay,
			now:            func() time.Time { return *now },
		}
	}

	// fillPool reconciles until the pool is at the desired size and asserts no requeue is requested.
	fillPool := func(t *testing.T, r *SandboxWarmPoolReconciler, warmPool *extensionsv1beta1.SandboxWarmPool) {
		t.Helper()
		requeue, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue, "initial pool fill must not be deferred")
		syncPoolExpectations(r, warmPool)
		requeue, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue)
		syncPoolExpectations(r, warmPool)
		require.Equal(t, int(replicas), countPoolOwnedSandboxes(ctx, t, r.Client, poolNamespace, poolNameHash, warmPool.UID))
	}

	// adoptN simulates a claim burst adopting n pool-owned sandboxes.
	adoptN := func(t *testing.T, r *SandboxWarmPoolReconciler, warmPool *extensionsv1beta1.SandboxWarmPool, n int) {
		t.Helper()
		list := &sandboxv1beta1.SandboxList{}
		require.NoError(t, r.List(ctx, list, &client.ListOptions{Namespace: poolNamespace}))
		adopted := 0
		for i := range list.Items {
			if adopted == n {
				break
			}
			sb := &list.Items[i]
			if sb.Labels[warmPoolSandboxLabel] != poolNameHash {
				continue
			}
			if ref := metav1.GetControllerOf(sb); ref == nil || ref.UID != warmPool.UID {
				continue
			}
			adoptSandboxByClaim(ctx, t, r.Client, sb, fmt.Sprintf("claim-uid-%d", adopted))
			adopted++
		}
		require.Equal(t, n, adopted, "expected to adopt %d sandboxes", n)
	}

	t.Run("zero delay (default) replaces adopted members immediately", func(t *testing.T) {
		now := time.Now()
		warmPool := newReplenishTestPool(replicas)
		r := newReconciler(0, &now, createTemplate(poolNamespace))
		fillPool(t, r, warmPool)

		adoptN(t, r, warmPool, 2)

		requeue, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue, "no requeue expected when delay is disabled")
		require.Equal(t, int(replicas), countPoolOwnedSandboxes(ctx, t, r.Client, poolNamespace, poolNameHash, warmPool.UID),
			"replacements must be created in the same reconcile when delay is disabled")
	})

	t.Run("delay defers replacement creation until the window elapses", func(t *testing.T) {
		const delay = 5 * time.Second
		now := time.Now()
		warmPool := newReplenishTestPool(replicas)
		r := newReconciler(delay, &now, createTemplate(poolNamespace))
		fillPool(t, r, warmPool)

		adoptN(t, r, warmPool, 2)

		// Drop detected: no creates, requeue after the full delay.
		requeue, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Equal(t, delay, requeue)
		require.Equal(t, 1, countPoolOwnedSandboxes(ctx, t, r.Client, poolNamespace, poolNameHash, warmPool.UID),
			"no replacements may be created inside the deferral window")
		require.Equal(t, int32(1), warmPool.Status.Replicas, "status must stay truthful while deferring")

		// Mid-window reconcile: still deferred, requeue for the remainder.
		now = now.Add(2 * time.Second)
		requeue, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Equal(t, 3*time.Second, requeue)
		require.Equal(t, 1, countPoolOwnedSandboxes(ctx, t, r.Client, poolNamespace, poolNameHash, warmPool.UID))

		// After the window: replacements are created in one batch.
		now = now.Add(4 * time.Second)
		requeue, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue)
		require.Equal(t, int(replicas), countPoolOwnedSandboxes(ctx, t, r.Client, poolNamespace, poolNameHash, warmPool.UID))
		syncPoolExpectations(r, warmPool)

		// Steady state afterwards: full pool, no requeue.
		requeue, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue)
		require.Equal(t, replicas, warmPool.Status.Replicas)
	})

	t.Run("further drops re-arm the hold", func(t *testing.T) {
		const delay = 5 * time.Second
		now := time.Now()
		warmPool := newReplenishTestPool(replicas)
		r := newReconciler(delay, &now, createTemplate(poolNamespace))
		fillPool(t, r, warmPool)

		adoptN(t, r, warmPool, 1)
		requeue, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Equal(t, delay, requeue)

		// A second adoption 3s into the window re-arms the hold for a full delay.
		now = now.Add(3 * time.Second)
		adoptN(t, r, warmPool, 1)
		requeue, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Equal(t, delay, requeue, "hold must re-arm on a further drop")
		require.Equal(t, 1, countPoolOwnedSandboxes(ctx, t, r.Client, poolNamespace, poolNameHash, warmPool.UID))

		// Only after the re-armed window elapses do replacements get created.
		now = now.Add(delay + time.Second)
		requeue, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue)
		require.Equal(t, int(replicas), countPoolOwnedSandboxes(ctx, t, r.Client, poolNamespace, poolNameHash, warmPool.UID))
	})

	t.Run("GC still deletes stuck sandboxes while replacement is deferred", func(t *testing.T) {
		const delay = 5 * time.Second
		now := time.Now()
		warmPool := newReplenishTestPool(replicas)
		template := createTemplate(poolNamespace)

		// Start with a full pool of ready, old sandboxes so GC age checks apply.
		makeSandbox := func(suffix string) *sandboxv1beta1.Sandbox {
			sb := createPoolSandbox("test-pool", poolNamespace, poolNameHash, template, suffix)
			sb.CreationTimestamp = metav1.Time{Time: now.Add(-time.Hour)}
			sb.Status.Conditions = []metav1.Condition{{
				Type:   string(sandboxv1beta1.SandboxConditionReady),
				Status: metav1.ConditionTrue,
			}}
			return sb
		}
		r := newReconciler(delay, &now, template,
			makeSandbox("-aaa"), makeSandbox("-bbb"), makeSandbox("-ccc"))

		// Baseline observation: pool is full, nothing created or deferred.
		requeue, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue)
		require.Equal(t, replicas, warmPool.Status.Replicas)

		// One member becomes stuck (not ready, far past the readiness grace period).
		stuck := &sandboxv1beta1.Sandbox{}
		require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: poolNamespace, Name: "test-pool-aaa"}, stuck))
		stuck.Status.Conditions = []metav1.Condition{{
			Type:   string(sandboxv1beta1.SandboxConditionReady),
			Status: metav1.ConditionFalse,
		}}
		require.NoError(t, r.Update(ctx, stuck))

		// GC must delete the stuck sandbox even though its replacement is
		// deferred. The just-deleted member still occupies capacity as
		// terminating this pass, so the hold's wake-up (not a create) is what
		// this reconcile schedules.
		requeue, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Equal(t, delay, requeue, "replacement of the GC'd sandbox should be deferred")
		err = r.Get(ctx, types.NamespacedName{Namespace: poolNamespace, Name: "test-pool-aaa"}, &sandboxv1beta1.Sandbox{})
		require.True(t, k8serrors.IsNotFound(err), "stuck sandbox must be GC'd despite the deferral")
		require.Equal(t, 2, countPoolOwnedSandboxes(ctx, t, r.Client, poolNamespace, poolNameHash, warmPool.UID))
		require.Equal(t, int32(2), warmPool.Status.Replicas)
		require.Equal(t, int32(2), warmPool.Status.ReadyReplicas)

		// After the window the replacement is created.
		now = now.Add(delay + time.Second)
		requeue, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue)
		require.Equal(t, int(replicas), countPoolOwnedSandboxes(ctx, t, r.Client, poolNamespace, poolNameHash, warmPool.UID))
	})
}

func TestObserveMembersForReplenish(t *testing.T) {
	key := types.NamespacedName{Namespace: "default", Name: "test-pool"}
	base := time.Now()

	t.Run("disabled delay never defers and keeps no state", func(t *testing.T) {
		r := &SandboxWarmPoolReconciler{}
		require.Zero(t, r.observeMembersForReplenish(key, 3, 5, base))
		require.Zero(t, r.observeMembersForReplenish(key, 0, 5, base))
		require.Nil(t, r.replenishState)
	})

	t.Run("state machine", func(t *testing.T) {
		const delay = 10 * time.Second
		r := &SandboxWarmPoolReconciler{ReplenishDelay: delay}

		// First observation: deficit but no baseline -> immediate.
		require.Zero(t, r.observeMembersForReplenish(key, 0, 5, base))

		// Creates recorded -> baseline rises to 5; a stale read of 3 counts as a
		// drop and defers instead of duplicating creates.
		r.noteReplenishCreates(key, 5)
		require.Equal(t, delay, r.observeMembersForReplenish(key, 3, 5, base))

		// Mid-window with no further drop: remaining time, not a fresh window.
		require.Equal(t, 6*time.Second, r.observeMembersForReplenish(key, 3, 5, base.Add(4*time.Second)))

		// Further drop re-arms the full window.
		require.Equal(t, delay, r.observeMembersForReplenish(key, 1, 5, base.Add(6*time.Second)))

		// Window elapsed -> create immediately.
		require.Zero(t, r.observeMembersForReplenish(key, 1, 5, base.Add(17*time.Second)))

		// Full pool clears any hold even if a drop is observed simultaneously.
		require.Equal(t, delay, r.observeMembersForReplenish(key, 0, 5, base.Add(18*time.Second)))
		require.Zero(t, r.observeMembersForReplenish(key, 5, 5, base.Add(19*time.Second)))
		// A drop observed after the full-pool reset arms a fresh hold.
		require.Equal(t, delay, r.observeMembersForReplenish(key, 4, 5, base.Add(19*time.Second)))

		// Forget removes the baseline: next observation is immediate again.
		r.forgetReplenishState(key)
		require.Zero(t, r.observeMembersForReplenish(key, 0, 5, base.Add(30*time.Second)))
	})

	t.Run("noteReplenishCreates ignores unknown pools and disabled delay", func(t *testing.T) {
		r := &SandboxWarmPoolReconciler{}
		r.noteReplenishCreates(key, 3) // no-op, delay disabled
		require.Nil(t, r.replenishState)

		r = &SandboxWarmPoolReconciler{ReplenishDelay: time.Second}
		r.noteReplenishCreates(key, 3) // no-op, pool never observed
		require.Nil(t, r.replenishState[key])
	})
}

func TestTakeRefillTokens(t *testing.T) {
	key := types.NamespacedName{Namespace: "default", Name: "test-pool"}
	base := time.Now()

	t.Run("rate zero bypasses the bucket and keeps no state", func(t *testing.T) {
		r := &SandboxWarmPoolReconciler{}
		granted, wait := r.takeRefillTokens(key, 300, base)
		require.Equal(t, int32(300), granted)
		require.Zero(t, wait)
		require.Nil(t, r.refillState)
	})

	t.Run("non-positive want is a passthrough", func(t *testing.T) {
		r := &SandboxWarmPoolReconciler{MaxRefillRate: 5}
		granted, wait := r.takeRefillTokens(key, 0, base)
		require.Equal(t, int32(0), granted)
		require.Zero(t, wait)
		require.Nil(t, r.refillState, "no bucket may be allocated for a zero-deficit pool")
	})

	t.Run("new bucket starts full and grants at most capacity", func(t *testing.T) {
		r := &SandboxWarmPoolReconciler{MaxRefillRate: 4}
		granted, wait := r.takeRefillTokens(key, 10, base)
		require.Equal(t, int32(4), granted, "capacity is one second of creates")
		require.Equal(t, 250*time.Millisecond, wait, "next token accrues in 1/rate")
	})

	t.Run("tokens accrue with elapsed time and cap at one second of creates", func(t *testing.T) {
		r := &SandboxWarmPoolReconciler{MaxRefillRate: 2}
		granted, _ := r.takeRefillTokens(key, 5, base) // drain the initial 2
		require.Equal(t, int32(2), granted)

		// No time passed: nothing accrued.
		granted, wait := r.takeRefillTokens(key, 3, base)
		require.Equal(t, int32(0), granted)
		require.Equal(t, 500*time.Millisecond, wait)

		// Half a second: exactly one token.
		granted, wait = r.takeRefillTokens(key, 3, base.Add(500*time.Millisecond))
		require.Equal(t, int32(1), granted)
		require.Equal(t, 500*time.Millisecond, wait)

		// A long idle period accrues only up to capacity (no banked burst).
		granted, wait = r.takeRefillTokens(key, 5, base.Add(time.Hour))
		require.Equal(t, int32(2), granted)
		require.Equal(t, 500*time.Millisecond, wait)
	})

	t.Run("fractional rate paces below one create per second", func(t *testing.T) {
		r := &SandboxWarmPoolReconciler{MaxRefillRate: 0.5}
		granted, wait := r.takeRefillTokens(key, 2, base)
		require.Equal(t, int32(1), granted, "capacity floor is one token")
		require.Equal(t, 2*time.Second, wait, "next token at 1/rate")
	})

	t.Run("rates beyond int32 range cannot wrap the grant negative", func(t *testing.T) {
		// A finite rate above MaxInt32 passes the flag validation (which only
		// rejects NaN/Inf/negative); the bucket capacity then exceeds what an
		// int32 can hold, and an unconditional float64->int32 narrowing is
		// implementation-defined — on amd64 it wraps the grant to MinInt32:
		// no creates and no pacing requeue (arm64 happens to saturate). The
		// grant must clamp to the request instead, on every platform.
		r := &SandboxWarmPoolReconciler{MaxRefillRate: 1e18}
		granted, wait := r.takeRefillTokens(key, 300, base)
		require.Equal(t, int32(300), granted, "the whole request fits in the bucket")
		require.Zero(t, wait)

		// And again with a drained-then-huge accrual, for the accrue path.
		granted, wait = r.takeRefillTokens(key, 250, base.Add(time.Hour))
		require.Equal(t, int32(250), granted)
		require.Zero(t, wait)
	})

	t.Run("refund returns unspent tokens up to capacity", func(t *testing.T) {
		r := &SandboxWarmPoolReconciler{MaxRefillRate: 2}
		granted, _ := r.takeRefillTokens(key, 2, base) // drain the initial 2
		require.Equal(t, int32(2), granted)

		// Refunding what was taken restores the full grant for the same instant.
		r.refundRefillTokens(key, 2)
		granted, _ = r.takeRefillTokens(key, 5, base)
		require.Equal(t, int32(2), granted)

		// Refunds cannot bank beyond capacity.
		r.refundRefillTokens(key, 100)
		granted, _ = r.takeRefillTokens(key, 5, base)
		require.Equal(t, int32(2), granted)

		// Refunds for pools without a bucket (or with pacing disabled) are no-ops.
		r.refundRefillTokens(types.NamespacedName{Namespace: "default", Name: "other"}, 3)
		require.Nil(t, r.refillState[types.NamespacedName{Namespace: "default", Name: "other"}])
		rOff := &SandboxWarmPoolReconciler{}
		rOff.refundRefillTokens(key, 3)
		require.Nil(t, rOff.refillState)
	})

	t.Run("forgetReplenishState clears the bucket", func(t *testing.T) {
		r := &SandboxWarmPoolReconciler{MaxRefillRate: 2}
		granted, _ := r.takeRefillTokens(key, 5, base)
		require.Equal(t, int32(2), granted)
		r.forgetReplenishState(key)
		require.Nil(t, r.refillState[key])
		// Re-observation starts with a fresh full bucket.
		granted, _ = r.takeRefillTokens(key, 5, base)
		require.Equal(t, int32(2), granted)
	})
}

func TestReconcilePoolMaxRefillRate(t *testing.T) {
	poolNamespace := "default"
	poolNameHash := sandboxcontrollers.NameHash("test-pool")
	scheme := newTestScheme()
	ctx := context.Background()

	newReconciler := func(rate float64, delay time.Duration, now *time.Time, initialObjs ...runtime.Object) *SandboxWarmPoolReconciler {
		return &SandboxWarmPoolReconciler{
			Client:         newFakeClient(scheme, initialObjs...),
			Scheme:         scheme,
			MaxBatchSize:   sandboxCreateDeleteMaxBatchSize,
			ReplenishDelay: delay,
			MaxRefillRate:  rate,
			now:            func() time.Time { return *now },
		}
	}

	countOwned := func(t *testing.T, r *SandboxWarmPoolReconciler, warmPool *extensionsv1beta1.SandboxWarmPool) int {
		t.Helper()
		return countPoolOwnedSandboxes(ctx, t, r.Client, poolNamespace, poolNameHash, warmPool.UID)
	}

	t.Run("rate zero fills the whole deficit in one reconcile and keeps no bucket state", func(t *testing.T) {
		now := time.Now()
		warmPool := newReplenishTestPool(3)
		r := newReconciler(0, 0, &now, createTemplate(poolNamespace))

		requeue, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue)
		require.Equal(t, 3, countOwned(t, r, warmPool))
		require.Nil(t, r.refillState, "unshaped path must not allocate refill state")
	})

	t.Run("rate paces creates across reconciles with token-timed requeues", func(t *testing.T) {
		// replicas=5, rate=2/s (bucket capacity 2): expect 2, 0, 1, 2 creates
		// as the clock advances, with 500ms token waits in between.
		now := time.Now()
		warmPool := newReplenishTestPool(5)
		r := newReconciler(2, 0, &now, createTemplate(poolNamespace))

		// Pass 1: full bucket grants one second of creates, remainder paced.
		// A partial grant emits Sandbox watch events, so the next reconcile
		// is watch-driven rather than a timed requeue that would race the
		// cache and risk duplicate creates.
		requeue, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue, "partial grant relies on the Sandbox watch, not a timed requeue")
		require.Equal(t, 2, countOwned(t, r, warmPool))
		syncPoolExpectations(r, warmPool)

		// Pass 2, same instant: bucket empty, zero creates, same wait.
		requeue, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Equal(t, 500*time.Millisecond, requeue)
		require.Equal(t, 2, countOwned(t, r, warmPool), "no creates may happen with an empty bucket")

		// Pass 3, +500ms: exactly one token accrued. Partial grant again, so
		// the watch (not a timer) drives the next reconcile.
		now = now.Add(500 * time.Millisecond)
		requeue, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue)
		require.Equal(t, 3, countOwned(t, r, warmPool))
		syncPoolExpectations(r, warmPool)

		// Pass 4, +2s: accrual caps at capacity, which covers the remaining
		// deficit exactly — no further requeue.
		now = now.Add(2 * time.Second)
		requeue, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue)
		require.Equal(t, 5, countOwned(t, r, warmPool))
		syncPoolExpectations(r, warmPool)

		// Steady state: full pool, nothing to pace.
		requeue, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue)
		require.Equal(t, 5, countOwned(t, r, warmPool))
	})

	t.Run("pacing composes with the expectations gate: unobserved creates defer the grant and refund the tokens", func(t *testing.T) {
		// Same shape as pass 1 above, but the watch never observes the two
		// creates (no syncPoolExpectations): the next pass's token grant must
		// be refused by the expectations gate — and refunded, so the paced
		// stream is not starved for creates that never spent API budget.
		now := time.Now()
		warmPool := newReplenishTestPool(5)
		r := newReconciler(2, 0, &now, createTemplate(poolNamespace))

		requeue, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue, "partial grant relies on the Sandbox watch, not a timed requeue")
		require.Equal(t, 2, countOwned(t, r, warmPool))

		// Tokens have accrued, but the two creates are still unobserved: the
		// gate refuses the granted pass and schedules the expectations
		// fallback instead.
		now = now.Add(time.Second)
		requeue, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Equal(t, expectationsPendingRequeueDelay, requeue)
		require.Equal(t, 2, countOwned(t, r, warmPool), "no creates may be issued while prior creates are unobserved")

		// Once the watch catches up, the refunded tokens are spent at once —
		// the gate skip cost no bucket capacity.
		syncPoolExpectations(r, warmPool)
		requeue, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue, "partial grant relies on the Sandbox watch, not a timed requeue")
		require.Equal(t, 4, countOwned(t, r, warmPool))
	})

	t.Run("replenish delay defers the start, rate shapes the flow", func(t *testing.T) {
		const delay = 5 * time.Second
		now := time.Now()
		warmPool := newReplenishTestPool(3)
		template := createTemplate(poolNamespace)

		// Start from a full pool of ready members so only the adoption drop
		// exercises the delay+rate interaction (initial fill would otherwise
		// consume the bucket).
		makeSandbox := func(suffix string) *sandboxv1beta1.Sandbox {
			sb := createPoolSandbox("test-pool", poolNamespace, poolNameHash, template, suffix)
			sb.CreationTimestamp = metav1.Time{Time: now.Add(-time.Hour)}
			sb.Status.Conditions = []metav1.Condition{{
				Type:   string(sandboxv1beta1.SandboxConditionReady),
				Status: metav1.ConditionTrue,
			}}
			return sb
		}
		r := newReconciler(1, delay, &now, template,
			makeSandbox("-aaa"), makeSandbox("-bbb"), makeSandbox("-ccc"))

		// Baseline: full pool, no hold, no pacing.
		requeue, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue)

		// A claim burst adopts two members.
		list := &sandboxv1beta1.SandboxList{}
		require.NoError(t, r.List(ctx, list, &client.ListOptions{Namespace: poolNamespace}))
		adopted := 0
		for i := range list.Items {
			if adopted == 2 {
				break
			}
			sb := &list.Items[i]
			if ref := metav1.GetControllerOf(sb); ref == nil || ref.UID != warmPool.UID {
				continue
			}
			adoptSandboxByClaim(ctx, t, r.Client, sb, fmt.Sprintf("claim-uid-%d", adopted))
			adopted++
		}
		require.Equal(t, 2, adopted)

		// Drop observed: the hold defers the START — zero creates, no tokens
		// consumed, status stays truthful.
		requeue, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Equal(t, delay, requeue)
		require.Equal(t, 1, countOwned(t, r, warmPool))
		require.Equal(t, int32(1), warmPool.Status.Replicas)
		require.Nil(t, r.refillState[types.NamespacedName{Namespace: poolNamespace, Name: "test-pool"}],
			"the bucket must not be touched while the hold is active")

		// Mid-window: still deferred for the remainder.
		now = now.Add(2 * time.Second)
		requeue, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Equal(t, 3*time.Second, requeue)
		require.Equal(t, 1, countOwned(t, r, warmPool))

		// Hold expired: the rate now shapes the FLOW — one create per second,
		// starting with at most one second's worth (capacity 1). The partial
		// grant's own watch event drives the next reconcile (no timer).
		now = now.Add(3500 * time.Millisecond)
		requeue, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue, "partial grant relies on the Sandbox watch, not a timed requeue")
		require.Equal(t, 2, countOwned(t, r, warmPool))
		syncPoolExpectations(r, warmPool)

		// Next token: pool back to full, stream stops. Status keeps
		// reporting the observed (pre-create) count, exactly as in the
		// unshaped path.
		now = now.Add(time.Second)
		requeue, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue)
		require.Equal(t, 3, countOwned(t, r, warmPool))
		require.Equal(t, int32(2), warmPool.Status.Replicas, "status reflects the count observed at pass start")
		syncPoolExpectations(r, warmPool)

		// Steady state: the next pass observes the full pool.
		requeue, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue)
		require.Equal(t, 3, countOwned(t, r, warmPool))
		require.Equal(t, int32(3), warmPool.Status.Replicas)
	})

	t.Run("GC of stuck members proceeds while refill is paced", func(t *testing.T) {
		now := time.Now()
		warmPool := newReplenishTestPool(2)
		template := createTemplate(poolNamespace)

		// One healthy ready member and one stuck member past the readiness
		// grace period; deficit after GC is 1, granted from the full bucket.
		healthy := createPoolSandbox("test-pool", poolNamespace, poolNameHash, template, "-aaa")
		healthy.CreationTimestamp = metav1.Time{Time: now.Add(-time.Hour)}
		healthy.Status.Conditions = []metav1.Condition{{
			Type:   string(sandboxv1beta1.SandboxConditionReady),
			Status: metav1.ConditionTrue,
		}}
		stuck := createPoolSandbox("test-pool", poolNamespace, poolNameHash, template, "-bbb")
		stuck.CreationTimestamp = metav1.Time{Time: now.Add(-time.Hour)}
		stuck.Status.Conditions = []metav1.Condition{{
			Type:   string(sandboxv1beta1.SandboxConditionReady),
			Status: metav1.ConditionFalse,
		}}
		r := newReconciler(1, 0, &now, template, healthy, stuck)

		// First pass: the stuck sandbox is GC'd; it still occupies capacity
		// as terminating, so the replacement waits for the next pass.
		requeue, err := r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue)
		err = r.Get(ctx, types.NamespacedName{Namespace: poolNamespace, Name: "test-pool-bbb"}, &sandboxv1beta1.Sandbox{})
		require.True(t, k8serrors.IsNotFound(err), "stuck sandbox must be GC'd regardless of pacing")
		require.Equal(t, 1, countOwned(t, r, warmPool))

		// Second pass (deletion observed): the replacement fits in the
		// initial full bucket, so pacing does not delay it.
		requeue, err = r.reconcilePool(ctx, warmPool)
		require.NoError(t, err)
		require.Zero(t, requeue, "replacement fits in the initial bucket")
		require.Equal(t, 2, countOwned(t, r, warmPool))
	})
}

func TestReconcileFlushesStatusOnReconcilePoolError(t *testing.T) {
	const poolName = "test-pool"
	const poolNamespace = "default"
	const templateName = "test-template"
	poolNameHash := sandboxcontrollers.NameHash(poolName)
	scheme := newTestScheme()
	ctx := context.Background()

	newPoolAndSandboxes := func(replicas int32) (*extensionsv1beta1.SandboxWarmPool, *extensionsv1beta1.SandboxTemplate, []*sandboxv1beta1.Sandbox) {
		template := createTemplate(poolNamespace)
		warmPool := &extensionsv1beta1.SandboxWarmPool{
			ObjectMeta: metav1.ObjectMeta{
				Name:       poolName,
				Namespace:  poolNamespace,
				UID:        "warmpool-uid-1850",
				Generation: 2,
			},
			Spec: extensionsv1beta1.SandboxWarmPoolSpec{
				Replicas:    &replicas,
				TemplateRef: extensionsv1beta1.SandboxTemplateRef{Name: templateName},
			},
		}
		makeReady := func(suffix string) *sandboxv1beta1.Sandbox {
			sb := createPoolSandbox(poolName, poolNamespace, poolNameHash, template, suffix)
			sb.UID = types.UID("uid" + suffix)
			sb.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: extensionsv1beta1.GroupVersion.String(),
				Kind:       extensionsv1beta1.SandboxWarmPoolKind,
				Name:       poolName,
				UID:        warmPool.UID,
				Controller: new(true),
			}}
			sb.Status.Conditions = []metav1.Condition{{
				Type:   string(sandboxv1beta1.SandboxConditionReady),
				Status: metav1.ConditionTrue,
			}}
			return sb
		}
		return warmPool, template, []*sandboxv1beta1.Sandbox{makeReady("-aaa"), makeReady("-bbb")}
	}

	t.Run("flushes status.replicas and status.readyReplicas when slowStartBatch create fails mid-batch", func(t *testing.T) {
		warmPool, template, existing := newPoolAndSandboxes(4)
		createErr := errors.New("apf throttled: 429 Too Many Requests")
		var creates atomic.Int32

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&extensionsv1beta1.SandboxWarmPool{}).
			WithIndex(&sandboxv1beta1.Sandbox{}, sandboxWarmPoolLabelIndex, sandboxWarmPoolLabelIndexer).
			WithIndex(&extensionsv1beta1.SandboxWarmPool{}, extensionsv1beta1.TemplateRefField, sandboxTemplateRefNameIndexer).
			WithRuntimeObjects(warmPool, template, existing[0], existing[1]).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*sandboxv1beta1.Sandbox); ok {
						if creates.Add(1) == 2 {
							return createErr
						}
					}
					return c.Create(ctx, obj, opts...)
				},
			}).
			Build()

		r := &SandboxWarmPoolReconciler{
			Client:       baseClient,
			Scheme:       scheme,
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
		}

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: poolNamespace, Name: poolName}})
		require.ErrorIs(t, err, createErr)

		var updated extensionsv1beta1.SandboxWarmPool
		require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: poolNamespace, Name: poolName}, &updated))
		require.Equal(t, int32(2), updated.Status.Replicas, "observed active replicas must be persisted despite create batch error")
		require.Equal(t, int32(2), updated.Status.ReadyReplicas, "observed ready replicas must be persisted despite create batch error")
		require.Equal(t, int64(2), updated.Status.ObservedGeneration)
		require.Equal(t, warmPoolSandboxLabel+"="+poolNameHash, updated.Status.Selector)
	})

	t.Run("joins reconcilePool and updateStatus errors when both fail", func(t *testing.T) {
		warmPool, template, existing := newPoolAndSandboxes(4)
		createErr := errors.New("apf throttled: 429 Too Many Requests")
		statusErr := errors.New("status patch failed")

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&extensionsv1beta1.SandboxWarmPool{}).
			WithIndex(&sandboxv1beta1.Sandbox{}, sandboxWarmPoolLabelIndex, sandboxWarmPoolLabelIndexer).
			WithIndex(&extensionsv1beta1.SandboxWarmPool{}, extensionsv1beta1.TemplateRefField, sandboxTemplateRefNameIndexer).
			WithRuntimeObjects(warmPool, template, existing[0], existing[1]).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*sandboxv1beta1.Sandbox); ok {
						return createErr
					}
					return c.Create(ctx, obj, opts...)
				},
				SubResourcePatch: func(_ context.Context, _ client.Client, _ string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
					return statusErr
				},
			}).
			Build()

		r := &SandboxWarmPoolReconciler{
			Client:       baseClient,
			Scheme:       scheme,
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
		}

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: poolNamespace, Name: poolName}})
		require.ErrorIs(t, err, createErr)
		require.ErrorIs(t, err, statusErr)
	})

	t.Run("does not overwrite existing status when initial Sandbox list fails", func(t *testing.T) {
		warmPool, template, existing := newPoolAndSandboxes(2)
		warmPool.Status = extensionsv1beta1.SandboxWarmPoolStatus{
			Replicas:           2,
			ReadyReplicas:      2,
			ObservedGeneration: 2,
			Selector:           warmPoolSandboxLabel + "=" + poolNameHash,
		}
		listErr := errors.New("informer list failed")
		var statusPatches atomic.Int32

		baseClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&extensionsv1beta1.SandboxWarmPool{}).
			WithIndex(&sandboxv1beta1.Sandbox{}, sandboxWarmPoolLabelIndex, sandboxWarmPoolLabelIndexer).
			WithIndex(&extensionsv1beta1.SandboxWarmPool{}, extensionsv1beta1.TemplateRefField, sandboxTemplateRefNameIndexer).
			WithRuntimeObjects(warmPool, template, existing[0], existing[1]).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*sandboxv1beta1.SandboxList); ok {
						return listErr
					}
					return c.List(ctx, list, opts...)
				},
				SubResourcePatch: func(ctx context.Context, c client.Client, _ string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					statusPatches.Add(1)
					return c.Status().Patch(ctx, obj, patch, opts...)
				},
			}).
			Build()

		r := &SandboxWarmPoolReconciler{
			Client:       baseClient,
			Scheme:       scheme,
			MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
		}

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: poolNamespace, Name: poolName}})
		require.ErrorIs(t, err, listErr)
		require.Zero(t, statusPatches.Load(), "updateStatus must be a no-op when reconcilePool fails before mutating status")
	})
}

// A SandboxClaim can adopt a pool member after the pool listed it. The pool's
// delete of that member must then fail instead of deleting the claim's workload.
func TestReconcilePool_SkipsDeleteOfSandboxAdoptedAfterList(t *testing.T) {
	type member struct {
		suffix      string
		age         time.Duration
		ready       bool
		oldTemplate bool
	}
	testCases := []struct {
		name     string
		recreate bool
		members  []member
		victim   string
		survivor string
	}{
		{
			name:     "excess scale-down",
			members:  []member{{suffix: "-a", age: 10 * time.Minute, ready: true}, {suffix: "-b", age: 5 * time.Minute, ready: true}},
			victim:   "test-pool-b",
			survivor: "test-pool-a",
		},
		{
			name:     "stuck past readiness grace",
			members:  []member{{suffix: "-s", age: 10 * time.Minute}, {suffix: "-y", age: time.Minute}},
			victim:   "test-pool-s",
			survivor: "test-pool-y",
		},
		{
			name:     "stale under Recreate",
			recreate: true,
			members:  []member{{suffix: "-x", age: 10 * time.Minute, ready: true, oldTemplate: true}, {suffix: "-f", age: 5 * time.Minute, ready: true}},
			victim:   "test-pool-x",
			survivor: "test-pool-f",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := newTestScheme()
			const poolName = "test-pool"
			const poolNamespace = "default"
			poolNameHash := sandboxcontrollers.NameHash(poolName)

			warmPool := newTestPool(poolName, "test-template", 1)
			if tc.recreate {
				warmPool.Spec.UpdateStrategy = &extensionsv1beta1.SandboxWarmPoolUpdateStrategy{
					Type: extensionsv1beta1.RecreateSandboxWarmPoolUpdateStrategyType,
				}
			}
			oldTemplate := createTemplate(poolNamespace)
			template := oldTemplate.DeepCopy()
			if tc.recreate {
				template.Spec.PodTemplate.Spec.Containers[0].Image = "test-image-v2"
			}

			objs := []runtime.Object{warmPool, template}
			for _, m := range tc.members {
				src := template
				if m.oldTemplate {
					src = oldTemplate
				}
				sb := createPoolSandbox(poolName, poolNamespace, poolNameHash, src, m.suffix)
				sb.UID = types.UID("uid" + m.suffix)
				sb.CreationTimestamp = metav1.Time{Time: time.Now().Add(-m.age)}
				sb.Labels[sandboxv1beta1.SandboxLaunchTypeLabel] = sandboxv1beta1.SandboxLaunchTypeWarm
				sb.OwnerReferences = []metav1.OwnerReference{{
					APIVersion: extensionsv1beta1.GroupVersion.String(),
					Kind:       extensionsv1beta1.SandboxWarmPoolKind,
					Name:       poolName,
					UID:        warmPool.UID,
					Controller: new(true),
				}}
				if m.ready {
					sb.Status.Conditions = []metav1.Condition{{
						Type:   string(sandboxv1beta1.SandboxConditionReady),
						Status: metav1.ConditionTrue,
					}}
				}
				objs = append(objs, sb)
			}

			claim := &extensionsv1beta1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: poolNamespace, UID: "claim-uid"},
				Spec:       extensionsv1beta1.SandboxClaimSpec{WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: poolName}},
			}
			var adopted atomic.Bool
			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&extensionsv1beta1.SandboxWarmPool{}).
				WithIndex(&sandboxv1beta1.Sandbox{}, sandboxWarmPoolLabelIndex, sandboxWarmPoolLabelIndexer).
				WithIndex(&extensionsv1beta1.SandboxWarmPool{}, extensionsv1beta1.TemplateRefField, sandboxTemplateRefNameIndexer).
				WithRuntimeObjects(objs...).
				WithInterceptorFuncs(interceptor.Funcs{
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						if obj.GetName() == tc.victim && adopted.CompareAndSwap(false, true) {
							live := &sandboxv1beta1.Sandbox{}
							if err := c.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
								return err
							}
							if err := (&SandboxClaimReconciler{Client: c, Scheme: scheme}).completeAdoption(ctx, claim, live); err != nil {
								return err
							}
						}
						return c.Delete(ctx, obj, opts...)
					},
				}).
				Build()

			r := &SandboxWarmPoolReconciler{
				Client:       c,
				Scheme:       scheme,
				MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
			}
			poolKey := types.NamespacedName{Namespace: poolNamespace, Name: poolName}
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: poolKey})
			require.NoError(t, err)

			victim := &sandboxv1beta1.Sandbox{}
			require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: poolNamespace, Name: tc.victim}, victim))
			require.True(t, metav1.IsControlledBy(victim, claim), "the claim must keep the adopted sandbox")
			require.True(t, r.exp().SatisfiedExpectations(poolKey), "a failed delete must roll back its expectation")
			require.Equal(t, []string{tc.survivor}, poolSandboxNames(ctx, t, c, poolNamespace, poolNameHash))
		})
	}
}

func TestReconcilePoolFinishedSandboxBackoff(t *testing.T) {
	const (
		poolName      = "test-pool"
		poolNamespace = "default"
		templateName  = "test-template"
	)
	replicas := int32(2)
	template := createTemplate(poolNamespace)
	scheme := newTestScheme()
	poolNameHash := sandboxcontrollers.NameHash(poolName)
	ctx := context.Background()

	warmPool := &extensionsv1beta1.SandboxWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      poolName,
			Namespace: poolNamespace,
			UID:       "warmpool-uid-finished-backoff",
		},
		Spec: extensionsv1beta1.SandboxWarmPoolSpec{
			Replicas:    &replicas,
			TemplateRef: extensionsv1beta1.SandboxTemplateRef{Name: templateName},
		},
	}

	now := time.Now()
	initial := createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-initial")
	initial.CreationTimestamp = metav1.Time{Time: now.Add(-10 * time.Second)}
	initial.Status.Conditions = []metav1.Condition{
		{
			Type:   string(sandboxv1beta1.SandboxConditionReady),
			Status: metav1.ConditionFalse,
			Reason: sandboxv1beta1.SandboxReasonPodFailed,
		},
		{
			Type:   string(sandboxv1beta1.SandboxConditionFinished),
			Status: metav1.ConditionTrue,
			Reason: sandboxv1beta1.SandboxReasonPodFailed,
		},
	}
	healthy := createPoolSandbox(poolName, poolNamespace, poolNameHash, template, "-healthy")
	healthy.CreationTimestamp = metav1.Time{Time: now.Add(-10 * time.Second)}
	healthy.Status.Conditions = []metav1.Condition{{
		Type:   string(sandboxv1beta1.SandboxConditionReady),
		Status: metav1.ConditionTrue,
	}}

	r := &SandboxWarmPoolReconciler{
		Client:       newFakeClient(scheme, template, initial, healthy),
		Scheme:       scheme,
		MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
		now:          func() time.Time { return now },
	}

	listSandboxes := func(t *testing.T) []sandboxv1beta1.Sandbox {
		t.Helper()
		list := &sandboxv1beta1.SandboxList{}
		require.NoError(t, r.List(ctx, list, &client.ListOptions{Namespace: poolNamespace}))
		return list.Items
	}

	markFinished := func(t *testing.T, sb *sandboxv1beta1.Sandbox) {
		t.Helper()
		sb.CreationTimestamp = metav1.NewTime(now)
		sb.Status.Conditions = []metav1.Condition{
			{
				Type:   string(sandboxv1beta1.SandboxConditionReady),
				Status: metav1.ConditionFalse,
				Reason: sandboxv1beta1.SandboxReasonPodFailed,
			},
			{
				Type:   string(sandboxv1beta1.SandboxConditionFinished),
				Status: metav1.ConditionTrue,
				Reason: sandboxv1beta1.SandboxReasonPodFailed,
			},
		}
		require.NoError(t, r.Update(ctx, sb))
	}

	markAllReady := func(t *testing.T) {
		t.Helper()
		for _, sb := range listSandboxes(t) {
			sbCopy := sb
			sbCopy.Status.Conditions = []metav1.Condition{{
				Type:   string(sandboxv1beta1.SandboxConditionReady),
				Status: metav1.ConditionTrue,
			}}
			require.NoError(t, r.Update(ctx, &sbCopy))
		}
	}

	// First failure deletes the finished sandbox and defers its replacement by 5s,
	// leaving the healthy member in place.
	requeue, err := r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.Equal(t, finishedBackoffBase, requeue)
	require.Equal(t, 1, countPoolOwnedSandboxes(ctx, t, r.Client, poolNamespace, poolNameHash, warmPool.UID))

	// Mid-backoff (t=2s), a claim adopts the remaining Ready member. Its
	// replacement is created immediately while the finished slot stays held
	// for the remaining 3s.
	now = now.Add(2 * time.Second)
	remaining := listSandboxes(t)
	require.Len(t, remaining, 1)
	require.NoError(t, r.Delete(ctx, &remaining[0]))
	requeue, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.Equal(t, finishedBackoffBase-2*time.Second, requeue)
	require.Equal(t, 1, countPoolOwnedSandboxes(ctx, t, r.Client, poolNamespace, poolNameHash, warmPool.UID))
	syncPoolExpectations(r, warmPool)
	markAllReady(t)

	// Once the 5s backoff elapses, the controller creates the held replacement.
	now = now.Add(3 * time.Second)
	requeue, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.Zero(t, requeue)
	require.Equal(t, 2, countPoolOwnedSandboxes(ctx, t, r.Client, poolNamespace, poolNameHash, warmPool.UID))
	syncPoolExpectations(r, warmPool)
	markAllReady(t)

	// A second failure within 10m doubles the backoff to 10s.
	markFinished(t, &listSandboxes(t)[0])
	requeue, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.Equal(t, 2*finishedBackoffBase, requeue)
	require.Equal(t, 1, countPoolOwnedSandboxes(ctx, t, r.Client, poolNamespace, poolNameHash, warmPool.UID))

	// Once the 10s backoff elapses, the controller creates the second replacement.
	now = now.Add(2 * finishedBackoffBase)
	requeue, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.Zero(t, requeue)
	require.Equal(t, 2, countPoolOwnedSandboxes(ctx, t, r.Client, poolNamespace, poolNameHash, warmPool.UID))
	syncPoolExpectations(r, warmPool)
	markAllReady(t)

	// Simulate claim adoptions mid-window so the pool does not stay
	// continuously full and Ready, then verify backoff decays 10m after the
	// last finished deletion.
	now = now.Add(6 * time.Minute)
	require.NoError(t, r.Delete(ctx, &listSandboxes(t)[0]))
	_, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	syncPoolExpectations(r, warmPool)
	markAllReady(t)

	now = now.Add(finishedBackoffResetAfter - 6*time.Minute)
	markFinished(t, &listSandboxes(t)[0])
	requeue, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.Equal(t, finishedBackoffBase, requeue, "backoff must decay 10m after the last finished deletion")
}

// TestObserveFinishedBackoffGrowsWhenMembersExitOutOfPhase covers a pool whose
// members exit a few seconds apart, so one replacement slot is always held.
// The backoff must still grow when a replacement exits.
func TestObserveFinishedBackoffGrowsWhenMembersExitOutOfPhase(t *testing.T) {
	r := &SandboxWarmPoolReconciler{}
	key := types.NamespacedName{Namespace: "default", Name: "test-pool"}
	start := time.Now()
	const desiredReplicas = int32(2)

	// t=0s: the first member exits and the backoff starts at the base delay.
	_, _, delay, failures := r.observeFinishedBackoff(key, 1, 1, desiredReplicas, start)
	require.Equal(t, finishedBackoffBase, delay)
	require.Equal(t, 1, failures)

	// t=3s: the second member exits inside that delay, so the delay does not grow.
	_, _, delay, _ = r.observeFinishedBackoff(key, 1, 0, desiredReplicas, start.Add(3*time.Second))
	require.Zero(t, delay)

	// t=7s: the first member's replacement, created at t=5s, exits while the
	// second member's slot is still held until t=8s.
	_, _, delay, failures = r.observeFinishedBackoff(key, 1, 0, desiredReplicas, start.Add(7*time.Second))
	require.Equal(t, 2*finishedBackoffBase, delay, "a replacement that exits must grow the backoff while another slot is held")
	require.Equal(t, 2, failures)
}
