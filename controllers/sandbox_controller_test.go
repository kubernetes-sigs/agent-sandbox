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
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	asmetrics "sigs.k8s.io/agent-sandbox/internal/metrics"
)

func newFakeClient(initialObjs ...runtime.Object) client.WithWatch {
	return fake.NewClientBuilder().
		WithScheme(Scheme).
		WithStatusSubresource(&sandboxv1beta1.Sandbox{}).
		WithIndex(&corev1.Pod{}, podSandboxNameHashIndex, podSandboxNameHashIndexer).
		WithRuntimeObjects(initialObjs...).
		Build()
}

func newFakeClientWithInterceptor(funcs interceptor.Funcs, initialObjs ...runtime.Object) client.WithWatch {
	return fake.NewClientBuilder().
		WithScheme(Scheme).
		WithStatusSubresource(&sandboxv1beta1.Sandbox{}).
		WithIndex(&corev1.Pod{}, podSandboxNameHashIndex, podSandboxNameHashIndexer).
		WithRuntimeObjects(initialObjs...).
		WithInterceptorFuncs(funcs).
		Build()
}

// invalidServiceNameError mirrors the apiserver's rejection of a Service whose
// metadata.name exceeds the 63-character DNS-1035 label limit. The fake client
// does not run apiserver name validation, so tests inject this via an
// interceptor to reproduce the real permanent-failure path.
func invalidServiceNameError(name string) error {
	return k8serrors.NewInvalid(
		schema.GroupKind{Kind: "Service"},
		name,
		field.ErrorList{
			field.Invalid(field.NewPath("metadata.name"), name, "must be no more than 63 characters"),
		},
	)
}

func TestRoutingSeparatesSharedTrackingHashes(t *testing.T) {
	r := newWbReconciler(t, newFakeClient(), 0)
	names := []string{"uid-test-q2bwbl8g3yg6", "uid-test-6n6kyj5mu5r4"}
	sharedHash := NameHash(names[0])
	var pods []*corev1.Pod
	var services []*corev1.Service
	var sandboxes []*sandboxv1beta1.Sandbox
	for _, name := range names {
		require.Equal(t, sharedHash, NameHash(name), "fixture names must collide")
		sb, _ := postAdoptionFixture()
		sb.Name = name
		sb.UID = types.UID(name + "-uid")
		sb.Spec.Service = new(true)
		sb.Spec.PodTemplate.ObjectMeta.Labels = map[string]string{sandboxv1beta1.SandboxUIDLabel: names[0] + "-uid"}
		_, err := r.reconcileChildResources(t.Context(), sb, nil)
		require.NoError(t, err)
		pod := &corev1.Pod{}
		service := &corev1.Service{}
		require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(sb), pod))
		require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(sb), service))
		pods = append(pods, pod)
		services = append(services, service)
		sandboxes = append(sandboxes, sb)
	}
	for i, service := range services {
		assert.Equal(t, map[string]string{sandboxv1beta1.SandboxUIDLabel: string(sandboxes[i].UID)}, service.Spec.Selector)
		selected := &corev1.PodList{}
		require.NoError(t, r.List(t.Context(), selected, client.InNamespace(service.Namespace), client.MatchingLabels(service.Spec.Selector)))
		require.Len(t, selected.Items, 1)
		assert.Equal(t, pods[i].Name, selected.Items[0].Name)
		assert.Equal(t, sharedHash, selected.Items[0].Labels[sandboxv1beta1.SandboxNameHashLabel], "discovery label remains compatible")

		selector, err := labels.Parse(sandboxes[i].Status.LabelSelector)
		require.NoError(t, err)
		hash, hasHash := selector.RequiresExactMatch(sandboxv1beta1.SandboxNameHashLabel)
		assert.True(t, hasHash, "snapshot clients must still find the name hash in status")
		assert.Equal(t, sharedHash, hash)
		require.NoError(t, r.List(t.Context(), selected, client.InNamespace(service.Namespace), client.MatchingLabelsSelector{Selector: selector}))
		require.Len(t, selected.Items, 1, "combined status selector must exclude the colliding Sandbox")
		assert.Equal(t, pods[i].Name, selected.Items[0].Name)
	}
}

func TestRoutingMigrationOrdersWritesAndRetries(t *testing.T) {
	for _, failKind := range []string{"service", "pod", "none"} {
		t.Run(failKind, func(t *testing.T) {
			sb, pod := postAdoptionFixture()
			pod.UID = "retained-pod-uid"
			delete(pod.Labels, sandboxv1beta1.SandboxUIDLabel)
			sb.Spec.Service = new(true)
			sb.Status.LabelSelector = sandboxv1beta1.SandboxNameHashLabel + "=" + NameHash(sb.Name)
			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name: sb.Name, Namespace: sb.Namespace, UID: "retained-service-uid",
					Labels:          map[string]string{sandboxv1beta1.SandboxNameHashLabel: NameHash(sb.Name)},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sb.Name)},
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: corev1.ClusterIPNone,
					Selector:  map[string]string{sandboxv1beta1.SandboxNameHashLabel: NameHash(sb.Name)},
					Ports:     servicePortsForSandbox(sb),
				},
			}
			injected := errors.New("injected routing write failure")
			fail := true
			var writes []string
			cl := newFakeClientWithInterceptor(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					switch obj.(type) {
					case *corev1.Service:
						writes = append(writes, "service")
						livePod := &corev1.Pod{}
						require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pod), livePod))
						require.Equal(t, string(sb.UID), livePod.Labels[sandboxv1beta1.SandboxUIDLabel], "Pod identity must be persisted before migrating the Service")
						if fail && failKind == "service" {
							return injected
						}
					case *corev1.Pod:
						writes = append(writes, "pod")
						live := &corev1.Service{}
						require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sb), live))
						require.Equal(t, service.Spec.Selector, live.Spec.Selector, "legacy routing must remain while the Pod is labeled")
						if fail && failKind == "pod" {
							return injected
						}
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}, sb, pod, service)
			r := newWbReconciler(t, cl, time.Second)
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
			if failKind == "none" {
				require.NoError(t, err)
				assert.Equal(t, []string{"pod", "service"}, writes)
			} else {
				require.ErrorIs(t, err, injected)
				assert.Equal(t, sb.Status.LabelSelector, getWbSandbox(t, cl).Status.LabelSelector, "failed migration must preserve the previous selector")
				if failKind == "service" {
					assert.Equal(t, []string{"pod", "service"}, writes)
					assert.Equal(t, string(sb.UID), getWbPod(t, cl).Labels[sandboxv1beta1.SandboxUIDLabel])
				} else {
					assert.Equal(t, []string{"pod"}, writes)
					assert.Empty(t, getWbPod(t, cl).Labels[sandboxv1beta1.SandboxUIDLabel])
				}
				live := &corev1.Service{}
				require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(sb), live))
				assert.Equal(t, service.Spec.Selector, live.Spec.Selector)
				selected := &corev1.PodList{}
				require.NoError(t, cl.List(t.Context(), selected, client.InNamespace(sb.Namespace), client.MatchingLabels(live.Spec.Selector)))
				require.Len(t, selected.Items, 1, "failed migration must keep selecting the existing Pod")
				assert.Equal(t, pod.UID, selected.Items[0].UID)
			}
			fail = false
			wbReconcile(t, r)
			live := &corev1.Service{}
			require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(sb), live))
			assert.Equal(t, service.UID, live.UID)
			assert.Equal(t, corev1.ClusterIPNone, live.Spec.ClusterIP)
			assert.Equal(t, map[string]string{sandboxv1beta1.SandboxUIDLabel: string(sb.UID)}, live.Spec.Selector)
			assert.Equal(t, string(sb.UID), getWbPod(t, cl).Labels[sandboxv1beta1.SandboxUIDLabel], "routing metadata cannot be deferred")
			assert.Equal(t, pod.UID, getWbPod(t, cl).UID, "migration must not recreate the Pod")
			status := getWbSandbox(t, cl).Status
			assert.Equal(t, sb.Name+"."+sb.Namespace+".svc.cluster.local", status.ServiceFQDN)
			assert.Equal(t, sandboxv1beta1.SandboxNameHashLabel+"="+NameHash(sb.Name)+","+sandboxv1beta1.SandboxUIDLabel+"="+string(sb.UID), status.LabelSelector)
			writes = nil
			wbReconcile(t, r)
			assert.Empty(t, writes, "completed migration must not repeat routing writes")
		})
	}
}

func TestServiceReconcileWithStaleCache(t *testing.T) {
	for _, mode := range []string{"owned-enabled", "owned-unset", "adoptable", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			sb, pod := postAdoptionFixture()
			delete(pod.Labels, sandboxv1beta1.SandboxUIDLabel)
			sb.Spec.Service = new(true)
			sb.Status.LabelSelector = sandboxv1beta1.SandboxNameHashLabel + "=" + NameHash(sb.Name)
			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name: sb.Name, Namespace: sb.Namespace,
					Labels:          map[string]string{sandboxv1beta1.SandboxNameHashLabel: NameHash(sb.Name)},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sb.Name)},
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: corev1.ClusterIPNone,
					Selector:  map[string]string{sandboxv1beta1.SandboxNameHashLabel: NameHash(sb.Name)},
					Ports:     servicePortsForSandbox(sb),
				},
			}
			switch mode {
			case "owned-unset":
				sb.Spec.Service = nil
			case "adoptable":
				service.OwnerReferences = nil
			case "disabled":
				sb.Spec.Service = new(false)
			}
			var cached *corev1.Service
			serviceWrites := 0
			cl := newFakeClientWithInterceptor(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if svc, ok := obj.(*corev1.Service); ok {
						if serviceWrites > 0 && cached != nil {
							// Model an informer that has not observed the previous write yet.
							cached.DeepCopyInto(svc)
							cached = nil
							return nil
						}
						if err := c.Get(ctx, key, svc, opts...); err != nil {
							return err
						}
						cached = svc.DeepCopy()
						return nil
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*corev1.Service); ok {
						serviceWrites++
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*corev1.Service); ok {
						serviceWrites++
					}
					return c.Update(ctx, obj, opts...)
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*corev1.Service); ok {
						serviceWrites++
					}
					return c.Delete(ctx, obj, opts...)
				},
			}, sb, pod, service)
			r := newWbReconciler(t, cl, 0)
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
			require.NoError(t, err, "cache lag must not cause a second, stale Service write")
			assert.Equal(t, 1, serviceWrites)
			status := getWbSandbox(t, cl).Status
			ready := meta.FindStatusCondition(status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
			require.NotNil(t, ready)
			assert.Equal(t, metav1.ConditionTrue, ready.Status, "healthy Sandbox must not become unready: %s", ready.Message)
			assert.Equal(t, sandboxv1beta1.SandboxNameHashLabel+"="+NameHash(sb.Name)+","+sandboxv1beta1.SandboxUIDLabel+"="+string(sb.UID), status.LabelSelector)
			cached = nil
			live := &corev1.Service{}
			err = cl.Get(t.Context(), client.ObjectKeyFromObject(service), live)
			if mode == "disabled" {
				assert.True(t, k8serrors.IsNotFound(err))
				assert.Empty(t, status.Service)
			} else {
				require.NoError(t, err)
				assert.Equal(t, map[string]string{sandboxv1beta1.SandboxUIDLabel: string(sb.UID)}, live.Spec.Selector)
				assert.True(t, metav1.IsControlledBy(live, sb))
			}
		})
	}
}

func routingConflictFixture() (*sandboxv1beta1.Sandbox, *corev1.Pod, *corev1.Service) {
	sb, pod := postAdoptionFixture()
	sb.Spec.Service = new(true)
	delete(pod.Labels, sandboxv1beta1.SandboxUIDLabel)
	pod.UID = "retained-pod"
	pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
		Type: corev1.PodScheduled, Status: corev1.ConditionTrue,
	})
	oldTransition := metav1.NewTime(time.Now().Add(-time.Hour))
	sb.Status = sandboxv1beta1.SandboxStatus{
		Service: sb.Name, ServiceFQDN: sb.Name + "." + sb.Namespace + ".svc.cluster.local",
		LabelSelector: sandboxv1beta1.SandboxNameHashLabel + "=" + NameHash(sb.Name),
		PodIPs:        []string{"10.0.0.9"}, NodeName: pod.Spec.NodeName,
		Conditions: []metav1.Condition{
			{Type: "Ready", Status: metav1.ConditionTrue, Reason: sandboxv1beta1.SandboxReasonDependenciesReady,
				ObservedGeneration: sb.Generation - 1, LastTransitionTime: oldTransition},
			{Type: "PodScheduled", Status: metav1.ConditionTrue, Reason: sandboxv1beta1.SandboxReasonPodScheduled,
				ObservedGeneration: sb.Generation - 1, LastTransitionTime: oldTransition},
		},
	}
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: sb.Name, Namespace: sb.Namespace, UID: "retained-service",
			Labels:          map[string]string{sandboxv1beta1.SandboxNameHashLabel: NameHash(sb.Name)},
			OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sb.Name)},
		},
		Spec: corev1.ServiceSpec{
			ClusterIP: corev1.ClusterIPNone,
			Selector:  map[string]string{sandboxv1beta1.SandboxNameHashLabel: NameHash(sb.Name)},
			Ports:     servicePortsForSandbox(sb),
		},
	}
	return sb, pod, service
}

func TestRoutingConflictsAcrossReconciles(t *testing.T) {
	for _, mode := range []string{"service", "pod", "both", "service-adoption", "pod-adoption", "service-metadata"} {
		for _, ready := range []bool{true, false} {
			for _, window := range []time.Duration{0, time.Second} {
				t.Run(fmt.Sprintf("%s/ready=%t/window=%s", mode, ready, window), func(t *testing.T) {
					sb, pod, service := routingConflictFixture()
					if !ready {
						pod.Status.Conditions[0].Status = corev1.ConditionFalse
					}
					switch mode {
					case "service-adoption":
						service.OwnerReferences = nil
					case "pod-adoption":
						pod.OwnerReferences = nil
					case "service-metadata":
						service.Spec.Selector = map[string]string{sandboxv1beta1.SandboxUIDLabel: string(sb.UID)}
						service.Labels = nil
						service.Spec.Ports = []corev1.ServicePort{{Port: 81}}
					}
					var cachedPod *corev1.Pod
					var cachedService *corev1.Service
					stale := false
					statusWrites := 0
					cl := newFakeClientWithInterceptor(interceptor.Funcs{
						Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
							switch obj := obj.(type) {
							case *corev1.Pod:
								if stale && (mode == "pod" || mode == "both" || mode == "pod-adoption") {
									cachedPod.DeepCopyInto(obj)
									return nil
								}
								if err := c.Get(ctx, key, obj, opts...); err != nil {
									return err
								}
								if cachedPod == nil {
									cachedPod = obj.DeepCopy()
								}
								return nil
							case *corev1.Service:
								if stale && mode != "pod" && mode != "pod-adoption" {
									cachedService.DeepCopyInto(obj)
									return nil
								}
								if err := c.Get(ctx, key, obj, opts...); err != nil {
									return err
								}
								if cachedService == nil {
									cachedService = obj.DeepCopy()
								}
								return nil
							}
							return c.Get(ctx, key, obj, opts...)
						},
						SubResourcePatch: func(ctx context.Context, c client.Client, name string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
							statusWrites++
							return c.SubResource(name).Patch(ctx, obj, patch, opts...)
						},
					}, sb, pod, service)
					r := newWbReconciler(t, cl, window)
					req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)}
					_, err := r.Reconcile(t.Context(), req)
					require.NoError(t, err)
					before := getWbSandbox(t, cl)
					assert.Equal(t, ready, meta.IsStatusConditionTrue(before.Status.Conditions, "Ready"))
					before.Generation++
					require.NoError(t, cl.Update(t.Context(), before))
					statusWrites = 0
					stale = true
					for range 3 {
						_, err = r.Reconcile(t.Context(), req)
						require.True(t, k8serrors.IsConflict(err), "conflict must remain an error to trigger retry: %v", err)
						assert.Equal(t, before.Status, getWbSandbox(t, cl).Status)
					}
					assert.Zero(t, statusWrites, "conflict passes must not write status")
					stale = false
					_, err = r.Reconcile(t.Context(), req)
					require.NoError(t, err)
					after := getWbSandbox(t, cl)
					assert.Equal(t, ready, meta.IsStatusConditionTrue(after.Status.Conditions, "Ready"))
					assert.Equal(t, after.Generation, meta.FindStatusCondition(after.Status.Conditions, "Ready").ObservedGeneration)
					assert.Equal(t, pod.UID, getWbPod(t, cl).UID)
					live := &corev1.Service{}
					require.NoError(t, cl.Get(t.Context(), req.NamespacedName, live))
					assert.Equal(t, service.UID, live.UID)
					assert.Equal(t, map[string]string{sandboxv1beta1.SandboxUIDLabel: string(sb.UID)}, live.Spec.Selector)
				})
			}
		}
	}
}

func TestRoutingConflictWithOtherErrors(t *testing.T) {
	for _, kind := range []string{"pod", "service"} {
		for _, permanent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/permanent=%t", kind, permanent), func(t *testing.T) {
				sb, pod, service := routingConflictFixture()
				sb.Spec.VolumeClaimTemplates = []sandboxv1beta1.PersistentVolumeClaimTemplate{{
					EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{Name: "data"},
				}}
				var realErr error = k8serrors.NewForbidden(corev1.Resource("persistentvolumeclaims"), "data", errors.New("PVC permission denied"))
				if permanent {
					realErr = k8serrors.NewInvalid(schema.GroupKind{Kind: "PersistentVolumeClaim"}, "data",
						field.ErrorList{field.Invalid(field.NewPath("spec"), "", "invalid PVC configuration")})
				}
				conflict := k8serrors.NewConflict(corev1.Resource(kind+"s"), sb.Name, errors.New("stale routing write"))
				failPatch := true
				cl := newFakeClientWithInterceptor(interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
							return realErr
						}
						return c.Create(ctx, obj, opts...)
					},
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						_, isPod := obj.(*corev1.Pod)
						_, isService := obj.(*corev1.Service)
						if failPatch && ((kind == "pod" && isPod) || (kind == "service" && isService)) {
							return conflict
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				}, sb, pod, service)
				r := newWbReconciler(t, cl, 0)
				req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)}
				before := getWbSandbox(t, cl).Status
				_, err := r.Reconcile(t.Context(), req)
				require.ErrorIs(t, err, conflict)
				require.ErrorIs(t, err, realErr, "the real error must not be silently discarded")
				assert.Equal(t, before, getWbSandbox(t, cl).Status, "any routing conflict defers the status write")
				failPatch = false
				_, err = r.Reconcile(t.Context(), req)
				if permanent {
					require.NoError(t, err, "validation errors should not retry once the conflict is resolved")
				} else {
					require.ErrorIs(t, err, realErr)
				}
				ready := meta.FindStatusCondition(getWbSandbox(t, cl).Status.Conditions, "Ready")
				require.NotNil(t, ready)
				assert.Equal(t, metav1.ConditionFalse, ready.Status)
				assert.Contains(t, ready.Message, realErr.Error(), "the next nonconflicting pass must publish the real failure")
			})
		}
	}
}

func TestRoutingConflictRechecksOwnership(t *testing.T) {
	for _, kind := range []string{"pod", "service"} {
		t.Run(kind, func(t *testing.T) {
			sb, pod, service := routingConflictFixture()
			changed := false
			cl := newFakeClientWithInterceptor(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					_, isPod := obj.(*corev1.Pod)
					_, isService := obj.(*corev1.Service)
					if !changed && ((kind == "pod" && isPod) || (kind == "service" && isService)) {
						live := obj.DeepCopyObject().(client.Object)
						require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), live))
						owner := sandboxControllerRef("replacement")
						owner.UID = "replacement-uid"
						live.SetOwnerReferences([]metav1.OwnerReference{owner})
						require.NoError(t, c.Update(ctx, live))
						changed = true
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}, sb, pod, service)
			r := newWbReconciler(t, cl, 0)
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)}
			before := getWbSandbox(t, cl).Status
			_, err := r.Reconcile(t.Context(), req)
			require.True(t, k8serrors.IsConflict(err), "ownership race must reject the patch: %v", err)
			assert.Equal(t, before, getWbSandbox(t, cl).Status)
			_, err = r.Reconcile(t.Context(), req)
			require.ErrorContains(t, err, "owned by")
			ready := meta.FindStatusCondition(getWbSandbox(t, cl).Status.Conditions, "Ready")
			require.NotNil(t, ready)
			assert.Equal(t, metav1.ConditionFalse, ready.Status)
			assert.Contains(t, ready.Message, "owned by")
			var live client.Object = &corev1.Service{}
			if kind == "pod" {
				live = &corev1.Pod{}
			}
			require.NoError(t, cl.Get(t.Context(), req.NamespacedName, live))
			assert.Equal(t, types.UID("replacement-uid"), metav1.GetControllerOf(live).UID)
		})
	}
}

func TestRoutingConflictLifecycle(t *testing.T) {
	for _, mode := range []string{"suspend", "disable-service", "failed-pod", "failed-pod-recreate", "expire-on-retry"} {
		t.Run(mode, func(t *testing.T) {
			sb, pod, service := routingConflictFixture()
			switch mode {
			case "suspend":
				sb.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
			case "disable-service":
				sb.Spec.Service = new(false)
			case "failed-pod", "failed-pod-recreate":
				pod.Status.Phase = corev1.PodFailed
				if mode == "failed-pod-recreate" {
					sb.Spec.FailedPodPolicy = sandboxv1beta1.FailedPodPolicyRecreate
				}
			}
			failPatch := true
			cl := newFakeClientWithInterceptor(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					_, isPod := obj.(*corev1.Pod)
					_, isService := obj.(*corev1.Service)
					if failPatch && ((mode == "disable-service" && isPod) || (mode != "disable-service" && isService)) {
						return k8serrors.NewConflict(corev1.Resource("routing"), obj.GetName(), errors.New("stale version"))
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}, sb, pod, service)
			r := newWbReconciler(t, cl, 0)
			now := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
			r.recreateBackoff.now = func() time.Time { return now }
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)}
			before := getWbSandbox(t, cl).Status
			_, err := r.Reconcile(t.Context(), req)
			require.True(t, k8serrors.IsConflict(err), "must retry: %v", err)
			assert.Equal(t, before, getWbSandbox(t, cl).Status)
			if mode == "suspend" || mode == "failed-pod-recreate" {
				assert.True(t, k8serrors.IsNotFound(cl.Get(t.Context(), req.NamespacedName, &corev1.Pod{})), "conflict must not block Pod deletion")
			}
			if mode == "disable-service" {
				assert.True(t, k8serrors.IsNotFound(cl.Get(t.Context(), req.NamespacedName, &corev1.Service{})), "conflict must not block Service deletion")
			}
			if mode == "expire-on-retry" {
				live := getWbSandbox(t, cl)
				live.Spec.ShutdownTime = new(metav1.NewTime(time.Now().Add(-time.Minute)))
				require.NoError(t, cl.Update(t.Context(), live))
			}
			failPatch = false
			result, err := r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			status := getWbSandbox(t, cl).Status
			ready := meta.FindStatusCondition(status.Conditions, "Ready")
			require.NotNil(t, ready)
			switch mode {
			case "suspend":
				assert.True(t, meta.IsStatusConditionTrue(status.Conditions, "Suspended"))
				assert.Equal(t, sandboxv1beta1.SandboxReasonSuspended, ready.Reason)
				assert.Empty(t, status.PodIPs)
				assert.Empty(t, status.NodeName)
			case "disable-service":
				assert.Empty(t, status.Service)
				assert.Empty(t, status.ServiceFQDN)
			case "failed-pod":
				assert.Equal(t, sandboxv1beta1.SandboxReasonPodFailed, ready.Reason)
			case "failed-pod-recreate":
				assert.Equal(t, metav1.ConditionFalse, ready.Status)
				require.Equal(t, recreateBackoffBase, result.RequeueAfter, "Service conflict must not discard recreation backoff")
				require.True(t, k8serrors.IsNotFound(cl.Get(t.Context(), req.NamespacedName, &corev1.Pod{})), "replacement must wait for backoff")
				now = now.Add(recreateBackoffBase)
				_, err = r.Reconcile(t.Context(), req)
				require.NoError(t, err)
				replacement := getWbPod(t, cl)
				assert.True(t, isOwnedBySandbox(replacement, sb))
				assert.Equal(t, string(sb.UID), replacement.Labels[sandboxv1beta1.SandboxUIDLabel])
			case "expire-on-retry":
				assert.Equal(t, sandboxv1beta1.SandboxReasonExpired, ready.Reason)
			}
		})
	}
}

func TestServiceReconcileContinuesAfterPodError(t *testing.T) {
	for _, mode := range []string{"create", "legacy", "uid", "unowned"} {
		t.Run(mode, func(t *testing.T) {
			sb, pod := postAdoptionFixture()
			sb.Spec.Service = new(true)
			sb.Spec.PodTemplate.Spec.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: 8080}}
			delete(pod.Labels, sandboxv1beta1.SandboxUIDLabel)
			sb.Status.LabelSelector = sandboxv1beta1.SandboxNameHashLabel + "=" + NameHash(sb.Name)
			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name: sb.Name, Namespace: sb.Namespace,
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sb.Name)},
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: corev1.ClusterIPNone,
					Selector:  map[string]string{sandboxv1beta1.SandboxNameHashLabel: NameHash(sb.Name)},
				},
			}
			if mode == "uid" {
				service.Spec.Selector = map[string]string{sandboxv1beta1.SandboxUIDLabel: string(sb.UID)}
				sb.Status.LabelSelector = sandboxv1beta1.SandboxUIDLabel + "=" + string(sb.UID)
			}
			if mode == "unowned" {
				service.OwnerReferences = nil
				service.Labels = map[string]string{sandboxv1beta1.SandboxAdoptableLabel: "true"}
			}
			objects := []runtime.Object{sb}
			if mode != "create" {
				objects = append(objects, pod, service)
			}
			injected := k8serrors.NewForbidden(corev1.Resource("pods"), pod.Name, errors.New("injected Pod write rejection"))
			fail := true
			cl := newFakeClientWithInterceptor(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*corev1.Pod); ok && fail {
						return injected
					}
					return c.Create(ctx, obj, opts...)
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*corev1.Pod); ok && fail {
						return injected
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}, objects...)
			r := newWbReconciler(t, cl, 0)
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)}
			_, err := r.Reconcile(t.Context(), req)
			require.ErrorIs(t, err, injected)
			status := getWbSandbox(t, cl).Status
			assert.Equal(t, sb.Status.LabelSelector, status.LabelSelector)
			ready := meta.FindStatusCondition(status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
			require.NotNil(t, ready)
			assert.Equal(t, metav1.ConditionFalse, ready.Status)
			assert.Contains(t, ready.Message, injected.Error())
			live := &corev1.Service{}
			require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(sb), live))
			switch mode {
			case "unowned":
				assert.Empty(t, live.OwnerReferences, "adoption must wait for Pod reconciliation")
				assert.Equal(t, service.Spec, live.Spec)
			default:
				assert.True(t, metav1.IsControlledBy(live, sb))
				assert.Equal(t, servicePortsForSandbox(sb), live.Spec.Ports, "Pod errors must not block Service ports")
				assert.Equal(t, NameHash(sb.Name), live.Labels[sandboxv1beta1.SandboxNameHashLabel])
				if mode == "create" {
					assert.Equal(t, map[string]string{sandboxv1beta1.SandboxUIDLabel: string(sb.UID)}, live.Spec.Selector)
				} else {
					assert.Equal(t, service.Spec.Selector, live.Spec.Selector, "Pod errors must preserve existing routing")
				}
			}

			fail = false
			_, err = r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(sb), live))
			assert.True(t, metav1.IsControlledBy(live, sb))
			assert.Equal(t, map[string]string{sandboxv1beta1.SandboxUIDLabel: string(sb.UID)}, live.Spec.Selector)
			assert.Equal(t, servicePortsForSandbox(sb), live.Spec.Ports)
			assert.Equal(t, sandboxv1beta1.SandboxNameHashLabel+"="+NameHash(sb.Name)+","+sandboxv1beta1.SandboxUIDLabel+"="+string(sb.UID), getWbSandbox(t, cl).Status.LabelSelector)
		})
	}
}

func TestServiceCreationFailurePreservesStatusSelector(t *testing.T) {
	sb, pod := postAdoptionFixture()
	sb.Spec.Service = new(true)
	sb.Status.LabelSelector = sandboxv1beta1.SandboxNameHashLabel + "=" + NameHash(sb.Name)
	injected := errors.New("injected Service creation failure")
	cl := newFakeClientWithInterceptor(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*corev1.Service); ok {
				return injected
			}
			return c.Create(ctx, obj, opts...)
		},
	}, sb, pod)
	r := newWbReconciler(t, cl, 0)
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
	require.ErrorIs(t, err, injected)
	assert.Equal(t, sb.Status.LabelSelector, getWbSandbox(t, cl).Status.LabelSelector)
}

func TestDisabledServiceDeletionFollowsPodLifecycle(t *testing.T) {
	for _, mode := range []string{"update", "create", "recreate", "suspend"} {
		for _, failDelete := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fail-delete=%t", mode, failDelete), func(t *testing.T) {
				sb, pod := postAdoptionFixture()
				sb.Spec.Service = new(false)
				sb.Status.Service = sb.Name
				sb.Status.ServiceFQDN = sb.Name + "." + sb.Namespace + ".svc.cluster.local"
				delete(pod.Labels, sandboxv1beta1.SandboxUIDLabel)
				service := &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name: sb.Name, Namespace: sb.Namespace,
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sb.Name)},
					},
					Spec: corev1.ServiceSpec{Selector: map[string]string{sandboxv1beta1.SandboxNameHashLabel: NameHash(sb.Name)}},
				}
				objects := []runtime.Object{sb, service}
				wantWrites := []string{"patch-pod", "delete-service"}
				switch mode {
				case "create":
					wantWrites = []string{"create-pod", "delete-service"}
				case "recreate":
					sb.Spec.FailedPodPolicy = sandboxv1beta1.FailedPodPolicyRecreate
					pod.Status.Phase = corev1.PodFailed
					wantWrites = []string{"delete-pod", "delete-service"}
				case "suspend":
					sb.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
					wantWrites = []string{"delete-pod", "delete-service"}
				}
				if mode != "create" {
					objects = append(objects, pod)
				}
				deleteErr := k8serrors.NewForbidden(corev1.Resource("services"), sb.Name, errors.New("injected Service deletion failure"))
				var writes []string
				cl := newFakeClientWithInterceptor(interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if _, isPod := obj.(*corev1.Pod); isPod {
							writes = append(writes, "create-pod")
						}
						return c.Create(ctx, obj, opts...)
					},
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						switch obj.(type) {
						case *corev1.Service:
							writes = append(writes, "patch-service")
							return errors.New("Service patches are not permitted")
						case *corev1.Pod:
							writes = append(writes, "patch-pod")
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						switch obj.(type) {
						case *corev1.Pod:
							writes = append(writes, "delete-pod")
						case *corev1.Service:
							writes = append(writes, "delete-service")
							if failDelete {
								return deleteErr
							}
						}
						return c.Delete(ctx, obj, opts...)
					},
				}, objects...)
				r := newWbReconciler(t, cl, time.Second)
				req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)}

				_, err := r.Reconcile(t.Context(), req)
				assert.Equal(t, wantWrites, writes)
				if mode == "create" || mode == "update" {
					livePod := getWbPod(t, cl)
					assert.Equal(t, string(sb.UID), livePod.Labels[sandboxv1beta1.SandboxUIDLabel])
					assert.Equal(t, NameHash(sb.Name), livePod.Labels[sandboxv1beta1.SandboxNameHashLabel], "legacy Service still matches the Pod until deletion succeeds")
				} else {
					assert.True(t, k8serrors.IsNotFound(cl.Get(t.Context(), client.ObjectKeyFromObject(pod), &corev1.Pod{})))
				}
				if failDelete {
					require.ErrorIs(t, err, deleteErr)
					status := getWbSandbox(t, cl).Status
					ready := meta.FindStatusCondition(status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
					require.NotNil(t, ready)
					assert.Equal(t, metav1.ConditionFalse, ready.Status)
					assert.Contains(t, ready.Message, deleteErr.Error())
					live := &corev1.Service{}
					require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(service), live))
					assert.Equal(t, service.Spec.Selector, live.Spec.Selector)
					failDelete = false
					writes = nil
					_, err = r.Reconcile(t.Context(), req)
				}
				require.NoError(t, err)
				assert.True(t, k8serrors.IsNotFound(cl.Get(t.Context(), client.ObjectKeyFromObject(service), &corev1.Service{})))
				status := getWbSandbox(t, cl).Status
				assert.Empty(t, status.Service)
				assert.Empty(t, status.ServiceFQDN)
			})
		}
	}
}

func TestDisabledServiceDeletionContinuesAfterPodError(t *testing.T) {
	for _, mode := range []string{"patch-error", "multiple-pods"} {
		t.Run(mode, func(t *testing.T) {
			sb, pod := postAdoptionFixture()
			sb.Spec.Service = new(false)
			delete(pod.Labels, sandboxv1beta1.SandboxUIDLabel)
			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name: sb.Name, Namespace: sb.Namespace,
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sb.Name)},
				},
			}
			objects := []runtime.Object{sb, pod, service}
			if mode == "multiple-pods" {
				second := pod.DeepCopy()
				second.Name += "-second"
				objects = append(objects, second)
			}
			injected := errors.New("injected Pod patch failure")
			cl := newFakeClientWithInterceptor(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, isPod := obj.(*corev1.Pod); isPod {
						return injected
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}, objects...)
			r := newWbReconciler(t, cl, 0)
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
			if mode == "patch-error" {
				require.ErrorIs(t, err, injected)
			} else {
				require.NoError(t, err)
				ready := wbReadyCondition(getWbSandbox(t, cl))
				require.NotNil(t, ready)
				assert.Equal(t, sandboxv1beta1.SandboxReasonMultiplePods, ready.Reason)
			}
			assert.True(t, k8serrors.IsNotFound(cl.Get(t.Context(), client.ObjectKeyFromObject(service), &corev1.Service{})))
		})
	}
}

func TestServiceRoutingFailurePreservesObservedPodState(t *testing.T) {
	sb, pod := postAdoptionFixture()
	delete(pod.Labels, sandboxv1beta1.SandboxUIDLabel)
	legacySelector := sandboxv1beta1.SandboxNameHashLabel + "=" + NameHash(sb.Name)
	sb.Status.LabelSelector = legacySelector
	pod.Status.Phase = corev1.PodSucceeded
	pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{Type: corev1.PodScheduled, Status: corev1.ConditionTrue})
	pod.Status.PodIPs = []corev1.PodIP{{IP: "10.244.0.5"}}
	pod.Spec.NodeName = "node-1"
	sb.Status.PodIPs = []string{"10.244.0.5"}
	sb.Status.NodeName = pod.Spec.NodeName
	finishedAt := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	sb.Status.Conditions = []metav1.Condition{{
		Type:               string(sandboxv1beta1.SandboxConditionFinished),
		Status:             metav1.ConditionTrue,
		Reason:             sandboxv1beta1.SandboxReasonPodSucceeded,
		LastTransitionTime: finishedAt,
		ObservedGeneration: sb.Generation,
	}}
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: sb.Name, Namespace: sb.Namespace,
			OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sb.Name)},
		},
		Spec: corev1.ServiceSpec{Selector: map[string]string{sandboxv1beta1.SandboxNameHashLabel: NameHash(sb.Name)}},
	}
	injected := errors.New("injected routing write failure")
	fail := true
	cl := newFakeClientWithInterceptor(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, isService := obj.(*corev1.Service); isService && fail {
				return injected
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}, sb, pod, service)
	r := newWbReconciler(t, cl, 0)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)}

	_, err := r.Reconcile(t.Context(), req)
	require.ErrorIs(t, err, injected)
	status := getWbSandbox(t, cl).Status
	assert.Equal(t, legacySelector, status.LabelSelector)
	assert.Equal(t, sb.Status.PodIPs, status.PodIPs)
	assert.Equal(t, sb.Status.NodeName, status.NodeName)
	scheduled := meta.FindStatusCondition(status.Conditions, string(sandboxv1beta1.SandboxConditionPodScheduled))
	require.NotNil(t, scheduled)
	assert.Equal(t, metav1.ConditionTrue, scheduled.Status)
	finished := meta.FindStatusCondition(status.Conditions, string(sandboxv1beta1.SandboxConditionFinished))
	require.NotNil(t, finished)
	assert.Equal(t, metav1.ConditionTrue, finished.Status)
	assert.Equal(t, finishedAt, finished.LastTransitionTime)
	ready := meta.FindStatusCondition(status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
	require.NotNil(t, ready)
	assert.Equal(t, "Error seen: failed to patch owned service: "+injected.Error(), ready.Message)
	assert.Equal(t, string(sb.UID), getWbPod(t, cl).Labels[sandboxv1beta1.SandboxUIDLabel])

	fail = false
	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	status = getWbSandbox(t, cl).Status
	assert.Equal(t, sandboxv1beta1.SandboxNameHashLabel+"="+NameHash(sb.Name)+","+sandboxv1beta1.SandboxUIDLabel+"="+string(sb.UID), status.LabelSelector)
	assert.Equal(t, string(sb.UID), getWbPod(t, cl).Labels[sandboxv1beta1.SandboxUIDLabel])
	assert.Equal(t, sb.Status.PodIPs, status.PodIPs)
	assert.Equal(t, sb.Status.NodeName, status.NodeName)
	finished = meta.FindStatusCondition(status.Conditions, string(sandboxv1beta1.SandboxConditionFinished))
	require.NotNil(t, finished)
	assert.Equal(t, metav1.ConditionTrue, finished.Status)
	assert.Equal(t, finishedAt, finished.LastTransitionTime, "recovery must not restart the finished TTL")
}

func TestPodLifecycleContinuesWithConflictingService(t *testing.T) {
	for _, mode := range []string{"create", "recreate"} {
		t.Run(mode, func(t *testing.T) {
			sb, pod := postAdoptionFixture()
			sb.Spec.Service = new(true)
			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name: sb.Name, Namespace: sb.Namespace,
					Labels: map[string]string{sandboxv1beta1.SandboxNameHashLabel: NameHash(sb.Name)},
				},
				Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.10"},
			}
			objects := []runtime.Object{sb, service}
			if mode == "recreate" {
				sb.Spec.FailedPodPolicy = sandboxv1beta1.FailedPodPolicyRecreate
				pod.Status.Phase = corev1.PodFailed
				objects = append(objects, pod)
			}
			cl := newFakeClient(objects...)
			r := newWbReconciler(t, cl, 0)

			requeueAfter, err := r.reconcileChildResources(t.Context(), sb, nil)
			require.ErrorContains(t, err, "ClusterIP")
			if mode == "recreate" {
				assert.Equal(t, recreateBackoffBase, requeueAfter)
				assert.True(t, k8serrors.IsNotFound(cl.Get(t.Context(), client.ObjectKeyFromObject(pod), &corev1.Pod{})))
			} else {
				livePod := getWbPod(t, cl)
				assert.True(t, isOwnedBySandbox(livePod, sb))
				assert.Equal(t, string(sb.UID), livePod.Labels[sandboxv1beta1.SandboxUIDLabel])
			}
			liveService := &corev1.Service{}
			require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(service), liveService))
			assert.Empty(t, liveService.OwnerReferences)
			assert.Equal(t, service.Spec, liveService.Spec)
		})
	}
}

func TestSuspensionContinuesAfterRoutingFailure(t *testing.T) {
	for _, mode := range []string{"service-patch", "service-adoption"} {
		t.Run(mode, func(t *testing.T) {
			sb, pod := postAdoptionFixture()
			delete(pod.Labels, sandboxv1beta1.SandboxUIDLabel)
			sb.Spec.Service = new(true)
			sb.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
			pod.Status.PodIPs = []corev1.PodIP{{IP: "10.244.0.5"}}
			pod.Spec.NodeName = "node-1"
			sb.Status.PodIPs = []string{"10.244.0.5"}
			sb.Status.NodeName = pod.Spec.NodeName
			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name: sb.Name, Namespace: sb.Namespace,
					Labels:          map[string]string{sandboxv1beta1.SandboxNameHashLabel: NameHash(sb.Name)},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sb.Name)},
				},
				Spec: corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone, Selector: map[string]string{sandboxv1beta1.SandboxNameHashLabel: NameHash(sb.Name)}},
			}
			injected := errors.New("injected routing write failure")
			wantError := injected.Error()
			if mode == "service-adoption" {
				service.OwnerReferences = nil
				service.Spec.ClusterIP = "10.96.0.10"
				wantError = "ClusterIP"
			}
			cl := newFakeClientWithInterceptor(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, isService := obj.(*corev1.Service); isService {
						return injected
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}, sb, pod, service)
			r := newWbReconciler(t, cl, 0)
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)}

			_, err := r.Reconcile(t.Context(), req)
			require.ErrorContains(t, err, wantError)
			assert.True(t, k8serrors.IsNotFound(cl.Get(t.Context(), client.ObjectKeyFromObject(pod), &corev1.Pod{})), "suspension must delete the Pod despite the Service error")
			status := getWbSandbox(t, cl).Status
			assert.Equal(t, sb.Status.PodIPs, status.PodIPs)
			assert.Equal(t, sb.Status.NodeName, status.NodeName)
			suspended := meta.FindStatusCondition(status.Conditions, string(sandboxv1beta1.SandboxConditionSuspended))
			require.NotNil(t, suspended)
			assert.Equal(t, metav1.ConditionFalse, suspended.Status, "suspension completes only after Pod absence is observed")

			_, err = r.Reconcile(t.Context(), req)
			require.ErrorContains(t, err, wantError)
			status = getWbSandbox(t, cl).Status
			assert.Empty(t, status.PodIPs)
			assert.Empty(t, status.NodeName)
			suspended = meta.FindStatusCondition(status.Conditions, string(sandboxv1beta1.SandboxConditionSuspended))
			require.NotNil(t, suspended)
			assert.Equal(t, metav1.ConditionTrue, suspended.Status)
			ready := meta.FindStatusCondition(status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
			require.NotNil(t, ready)
			assert.Equal(t, metav1.ConditionFalse, ready.Status)
			assert.Contains(t, ready.Message, wantError)
			live := &corev1.Service{}
			require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(service), live))
			assert.Equal(t, service.Spec.Selector, live.Spec.Selector)
		})
	}
}

func TestRoutingMigrationRejectsConcurrentOwnershipChange(t *testing.T) {
	for _, kind := range []string{"service", "pod"} {
		t.Run(kind, func(t *testing.T) {
			sb, pod := postAdoptionFixture()
			delete(pod.Labels, sandboxv1beta1.SandboxUIDLabel)
			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name: sb.Name, Namespace: sb.Namespace,
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sb.Name)},
				},
				Spec: corev1.ServiceSpec{Selector: map[string]string{sandboxv1beta1.SandboxNameHashLabel: NameHash(sb.Name)}},
			}
			cl := newFakeClientWithInterceptor(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					current := obj.DeepCopyObject().(client.Object)
					require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), current))
					owner := sandboxControllerRef("replacement")
					owner.UID = "replacement-uid"
					current.SetOwnerReferences([]metav1.OwnerReference{owner})
					require.NoError(t, c.Update(ctx, current))
					return c.Patch(ctx, obj, patch, opts...)
				},
			}, sb, pod, service)
			r := newWbReconciler(t, cl, 0)
			var err error
			if kind == "service" {
				_, err = r.reconcileService(t.Context(), sb, NameHash(sb.Name), true)
			} else {
				_, _, err = r.reconcilePod(t.Context(), sb, NameHash(sb.Name), nil)
			}
			require.True(t, k8serrors.IsConflict(err), "stale routing write must conflict, got %v", err)
			require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(sb), pod))
			assert.Empty(t, pod.Labels[sandboxv1beta1.SandboxUIDLabel])
			require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(sb), service))
			assert.Equal(t, map[string]string{sandboxv1beta1.SandboxNameHashLabel: NameHash(sb.Name)}, service.Spec.Selector)
		})
	}
}

func TestRoutingMigrationWithSuspendedOrFailedPod(t *testing.T) {
	for _, mode := range []string{"suspended", "failed"} {
		t.Run(mode, func(t *testing.T) {
			sb, pod := postAdoptionFixture()
			delete(pod.Labels, sandboxv1beta1.SandboxUIDLabel)
			sb.Status.LabelSelector = sandboxv1beta1.SandboxNameHashLabel + "=" + NameHash(sb.Name)
			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name: sb.Name, Namespace: sb.Namespace, UID: "retained-service-uid",
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sb.Name)},
				},
				Spec: corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone, Selector: map[string]string{sandboxv1beta1.SandboxNameHashLabel: NameHash(sb.Name)}},
			}
			objects := []runtime.Object{sb, pod, service}
			switch mode {
			case "suspended":
				sb.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
			case "failed":
				sb.Spec.FailedPodPolicy = sandboxv1beta1.FailedPodPolicyRecreate
				pod.Status.Phase = corev1.PodFailed
			}
			r := newWbReconciler(t, newFakeClient(objects...), 0)
			requeueAfter, err := r.reconcileChildResources(t.Context(), sb, nil)
			require.NoError(t, err)
			if mode == "failed" {
				assert.Equal(t, recreateBackoffBase, requeueAfter)
			}
			live := &corev1.Service{}
			require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(sb), live))
			assert.Equal(t, service.UID, live.UID, "nil service setting must preserve the existing Service")
			assert.Equal(t, map[string]string{sandboxv1beta1.SandboxUIDLabel: string(sb.UID)}, live.Spec.Selector)
			assert.Equal(t, sandboxv1beta1.SandboxNameHashLabel+"="+NameHash(sb.Name)+","+sandboxv1beta1.SandboxUIDLabel+"="+string(sb.UID), sb.Status.LabelSelector)
			selected := &corev1.PodList{}
			require.NoError(t, r.List(t.Context(), selected, client.InNamespace(sb.Namespace), client.MatchingLabels(live.Spec.Selector)))
			assert.Empty(t, selected.Items)
		})
	}
}

func TestRoutingMigrationWaitsForUnambiguousPod(t *testing.T) {
	for _, serviceState := range []string{"legacy", "uid", "absent"} {
		t.Run(serviceState, func(t *testing.T) {
			sb, pod := postAdoptionFixture()
			sb.Spec.Service = new(true)
			delete(pod.Labels, sandboxv1beta1.SandboxUIDLabel)
			sb.Status.LabelSelector = sandboxv1beta1.SandboxNameHashLabel + "=" + NameHash(sb.Name)
			second := pod.DeepCopy()
			second.Name += "-second"
			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name: sb.Name, Namespace: sb.Namespace, UID: "retained-service-uid",
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sb.Name)},
				},
				Spec: corev1.ServiceSpec{Selector: map[string]string{sandboxv1beta1.SandboxNameHashLabel: NameHash(sb.Name)}},
			}
			if serviceState == "uid" {
				service.Spec.Selector = map[string]string{sandboxv1beta1.SandboxUIDLabel: string(sb.UID)}
				sb.Status.LabelSelector = sandboxv1beta1.SandboxUIDLabel + "=" + string(sb.UID)
			}
			objects := []runtime.Object{sb, pod, second}
			if serviceState == "absent" {
				sb.Status.LabelSelector = ""
			} else {
				objects = append(objects, service)
			}
			cl := newFakeClient(objects...)
			r := newWbReconciler(t, cl, 0)
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)}

			_, err := r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			status := getWbSandbox(t, cl).Status
			assert.Equal(t, sb.Status.LabelSelector, status.LabelSelector, "ambiguity must preserve the previous status selector")
			liveService := &corev1.Service{}
			err = cl.Get(t.Context(), client.ObjectKeyFromObject(service), liveService)
			if serviceState == "absent" {
				require.True(t, k8serrors.IsNotFound(err), "ambiguity must not create a Service")
			} else {
				require.NoError(t, err)
				assert.Equal(t, service.Spec, liveService.Spec, "ambiguity must leave the existing Service unchanged")
				assert.Equal(t, service.UID, liveService.UID)
			}
			ready := meta.FindStatusCondition(status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
			require.NotNil(t, ready)
			assert.Equal(t, metav1.ConditionFalse, ready.Status)
			assert.Equal(t, sandboxv1beta1.SandboxReasonMultiplePods, ready.Reason)
			for _, original := range []*corev1.Pod{pod, second} {
				livePod := &corev1.Pod{}
				require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(original), livePod))
				assert.Equal(t, original.Labels, livePod.Labels, "ambiguity must not choose or label a Pod")
			}

			// Simulate an operator resolving the duplicate ownership.
			require.NoError(t, cl.Delete(t.Context(), second))
			_, err = r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(service), liveService))
			assert.Equal(t, map[string]string{sandboxv1beta1.SandboxUIDLabel: string(sb.UID)}, liveService.Spec.Selector)
			assert.Equal(t, string(sb.UID), getWbPod(t, cl).Labels[sandboxv1beta1.SandboxUIDLabel])
			status = getWbSandbox(t, cl).Status
			assert.Equal(t, sandboxv1beta1.SandboxNameHashLabel+"="+NameHash(sb.Name)+","+sandboxv1beta1.SandboxUIDLabel+"="+string(sb.UID), status.LabelSelector)
			ready = meta.FindStatusCondition(status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
			require.NotNil(t, ready)
			assert.NotEqual(t, sandboxv1beta1.SandboxReasonMultiplePods, ready.Reason)
		})
	}
}

func TestRoutingIdentitySurvivesReservedMetadataAndClaimAdoption(t *testing.T) {
	sb, pod := postAdoptionFixture()
	sb.Spec.PodTemplate.ObjectMeta.Labels = map[string]string{sandboxv1beta1.SandboxUIDLabel: "other-uid"}
	pod.Labels[sandboxv1beta1.SandboxUIDLabel] = "other-uid"
	pod.Annotations[sandboxv1beta1.SandboxPropagatedLabelsAnnotation] = sandboxv1beta1.SandboxUIDLabel
	cl := newFakeClient(sb, pod)
	r := newWbReconciler(t, cl, time.Second)
	wbReconcile(t, r)
	assert.Equal(t, string(sb.UID), getWbPod(t, cl).Labels[sandboxv1beta1.SandboxUIDLabel])
	assert.Equal(t, sb.UID, getWbSandbox(t, cl).UID)
	assert.NotContains(t, getWbPod(t, cl).Labels, sandboxv1beta1.SandboxWarmPoolLabel)
	sb.Spec.Service = new(true)
	_, err := r.reconcileService(t.Context(), sb, NameHash(sb.Name), true)
	require.NoError(t, err)

	// Reusing a name does not authorize relabeling a previous incarnation's Pod.
	replacement := sb.DeepCopy()
	replacement.UID = "replacement-uid"
	_, _, err = r.reconcilePod(t.Context(), replacement, NameHash(sb.Name), nil)
	require.ErrorContains(t, err, "owned by")
	assert.Equal(t, string(sb.UID), getWbPod(t, cl).Labels[sandboxv1beta1.SandboxUIDLabel])
	_, err = r.reconcileService(t.Context(), replacement, NameHash(sb.Name), true)
	require.ErrorContains(t, err, "owned by")
}

func TestRoutingRequiresPersistedSandboxUID(t *testing.T) {
	sb, _ := postAdoptionFixture()
	sb.UID = ""
	sb.Spec.Service = new(true)
	r := newWbReconciler(t, newFakeClient(), 0)
	_, _, podErr := r.reconcilePod(t.Context(), sb, NameHash(sb.Name), nil)
	_, serviceErr := r.reconcileService(t.Context(), sb, NameHash(sb.Name), true)
	require.ErrorContains(t, podErr, "without a UID")
	require.ErrorContains(t, serviceErr, "without a UID")
}

const overlongSandboxName = "sandbox-name-deliberately-exceeding-the-sixty-three-char-service-label-limit"

const sandboxUID = types.UID("test-sandbox-uid")

func sandboxControllerRef(name string) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion:         sandboxv1beta1.GroupVersion.String(),
		Kind:               sandboxv1beta1.SandboxKind,
		Name:               name,
		UID:                sandboxUID,
		Controller:         new(true),
		BlockOwnerDeletion: new(true),
	}
}

func TestComputeConditions(t *testing.T) {
	r := &SandboxReconciler{}

	gen := int64(1)
	sbWithMode := func(mode sandboxv1beta1.SandboxOperatingMode) *sandboxv1beta1.Sandbox {
		return &sandboxv1beta1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "test-sandbox",
				UID:        "test-uid",
				Generation: gen,
			},
			Spec: sandboxv1beta1.SandboxSpec{OperatingMode: mode},
		}
	}

	sbWithModeAndSvcReq := func(mode sandboxv1beta1.SandboxOperatingMode) *sandboxv1beta1.Sandbox {
		sb := sbWithMode(mode)
		sb.Spec.Service = new(true)
		return sb
	}

	// ownedPod stamps the controller ownerRef pointing at the fixture sandbox.
	// Conditions that mirror Pod state (Finished, PodScheduled) only trust a Pod
	// this Sandbox owns, so fixtures standing in for the real backing Pod need it.
	ownedPod := func(pod *corev1.Pod) *corev1.Pod {
		pod.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: sandboxv1beta1.GroupVersion.String(),
			Kind:       sandboxv1beta1.SandboxKind,
			Name:       "test-sandbox",
			UID:        "test-uid",
			Controller: new(true),
		}}
		return pod
	}

	// waitingContainer is a container the kubelet reports as waiting. lastExit,
	// when set, is the reason of its previous termination.
	waitingContainer := func(name, reason string, restarts int32, lastExit string) corev1.ContainerStatus {
		cs := corev1.ContainerStatus{
			Name:         name,
			RestartCount: restarts,
			State:        corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: "kubelet detail that changes on every backoff"}},
		}
		if lastExit != "" {
			cs.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{Reason: lastExit, ExitCode: 1}
		}
		return cs
	}

	// terminatedContainer is a container the kubelet reports as exited, after
	// earlier restarts.
	terminatedContainer := func(name, reason string, exitCode, restarts int32) corev1.ContainerStatus {
		return corev1.ContainerStatus{
			Name:         name,
			RestartCount: restarts,
			State:        corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: reason, ExitCode: exitCode}},
		}
	}

	withRestartPolicy := func(policy corev1.RestartPolicy, pod *corev1.Pod) *corev1.Pod {
		pod.Spec.RestartPolicy = policy
		return pod
	}

	// restartOnExitCode42 is a container that overrides the Pod's restart
	// policy with Never, except for exit code 42, on which it takes action.
	restartOnExitCode42 := func(name string, action corev1.ContainerRestartRuleAction) corev1.Container {
		return corev1.Container{
			Name:          name,
			Image:         "app",
			RestartPolicy: new(corev1.ContainerRestartPolicyNever),
			RestartPolicyRules: []corev1.ContainerRestartRule{{
				Action:    action,
				ExitCodes: &corev1.ContainerRestartRuleOnExitCodes{Operator: corev1.ContainerRestartRuleOnExitCodesOpIn, Values: []int32{42}},
			}},
		}
	}

	// throughPodCache returns the Pod as the controller reads it from its
	// informer cache, after PodCacheTransform.
	throughPodCache := func(pod *corev1.Pod) *corev1.Pod {
		cached, err := PodCacheTransform(pod)
		if err != nil {
			t.Fatalf("PodCacheTransform: %v", err)
		}
		return cached.(*corev1.Pod)
	}

	// probeKilledContainer is a container running again after restarts whose
	// previous run lasted ran and ended with lastExit (a startup probe kill reads
	// Completed/0 when the program exits on SIGTERM, Error/137 when it does not).
	// started is nil when the kubelet reports no started field.
	probeKilledContainer := func(restarts int32, lastExit string, exitCode int32, ran time.Duration, started *bool) corev1.ContainerStatus {
		finished := metav1.NewTime(time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC))
		return corev1.ContainerStatus{
			Name:         "app",
			RestartCount: restarts,
			Started:      started,
			State:        corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: finished}},
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				Reason: lastExit, ExitCode: exitCode, StartedAt: metav1.NewTime(finished.Add(-ran)), FinishedAt: finished,
			}},
		}
	}
	notStarted, isStarted := new(false), new(true)

	podWithContainerState := func(phase corev1.PodPhase, ready bool, containers ...corev1.ContainerStatus) *corev1.Pod {
		readyStatus := corev1.ConditionFalse
		if ready {
			readyStatus = corev1.ConditionTrue
		}
		return &corev1.Pod{Status: corev1.PodStatus{
			Phase:             phase,
			PodIPs:            []corev1.PodIP{{IP: "10.244.0.1"}},
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: readyStatus}},
			ContainerStatuses: containers,
		}}
	}

	// A permanent apiserver validation error (a derived Service name over the
	// 63-character limit) must map to Ready=False/InvalidConfiguration rather than
	// the generic ReconcilerError.
	invalidNameErr := invalidServiceNameError("too-long-service-name")

	testCases := []struct {
		name               string
		sandbox            *sandboxv1beta1.Sandbox
		err                error
		svc                *corev1.Service
		pod                *corev1.Pod
		podErr             error
		expectedConditions []metav1.Condition
	}{
		{
			name:    "1. Provisioning - No dependencies",
			sandbox: sbWithModeAndSvcReq(sandboxv1beta1.SandboxOperatingModeRunning),
			svc:     nil,
			pod:     nil,
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "False", ObservedGeneration: gen, Reason: "PodAbsent", Message: "Sandbox has no backing Pod"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod does not exist; Service does not exist"},
			},
		},
		{
			name:    "2. Provisioning - Partial dependencies (missing Pod)",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			svc:     &corev1.Service{},
			pod:     nil,
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "False", ObservedGeneration: gen, Reason: "PodAbsent", Message: "Sandbox has no backing Pod"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod does not exist; Service Exists"},
			},
		},
		{
			name:    "3. Pod Pending",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			svc:     &corev1.Service{},
			pod:     ownedPod(&corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodPending}}),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod exists with phase: Pending; Service Exists"},
			},
		},
		{
			name:    "4. Pod Running but not Ready",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			svc:     &corev1.Service{},
			pod: ownedPod(&corev1.Pod{
				Status: corev1.PodStatus{
					Phase:  corev1.PodRunning,
					PodIPs: []corev1.PodIP{{IP: "10.244.0.1"}},
					Conditions: []corev1.PodCondition{
						{Type: corev1.PodScheduled, Status: corev1.ConditionTrue},
						{Type: corev1.PodReady, Status: corev1.ConditionFalse},
					},
				},
			}),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "True", ObservedGeneration: gen, Reason: "PodScheduled"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod is Running but not Ready; Service Exists"},
			},
		},
		{
			name:    "5. Pod ready but no IP yet",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			svc:     &corev1.Service{},
			pod: ownedPod(&corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{
							Type:   corev1.PodReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			}),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod is Ready but has no podIPs yet; Service Exists"},
			},
		},
		{
			name:    "6. Suspended by user - Pod still terminating",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeSuspended),
			svc:     &corev1.Service{},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "test-sandbox-pod",
					Namespace:         "default",
					DeletionTimestamp: new(metav1.Now()),
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: sandboxv1beta1.GroupVersion.String(),
							Kind:       "Sandbox",
							Name:       "test-sandbox",
							UID:        "test-uid",
							Controller: new(true),
						},
					},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{Type: corev1.PodReady, Status: corev1.ConditionTrue},
					},
				},
			},
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "PodTerminating", Message: "Pod is terminating. Sandbox is suspending"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "SandboxSuspended", Message: "Sandbox is suspending"},
			},
		},
		{
			name:    "6b. Suspended by user - Pod not owned",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeSuspended),
			svc:     &corev1.Service{},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox-pod",
					Namespace: "default",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{Type: corev1.PodReady, Status: corev1.ConditionTrue},
					},
				},
			},
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "PodNotOwned", Message: "Refused to delete pod because it is not owned by this sandbox"},
				{Type: "PodScheduled", Status: "False", ObservedGeneration: gen, Reason: "PodAbsent", Message: "Sandbox has no backing Pod"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "SandboxSuspended", Message: "Sandbox is suspending"},
			},
		},
		{
			name:    "6c. Suspended - owned pod present but delete failed stays terminating (not Unknown)",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeSuspended),
			svc:     &corev1.Service{},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox-pod",
					Namespace: "default",
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: sandboxv1beta1.GroupVersion.String(),
							Kind:       "Sandbox",
							Name:       "test-sandbox",
							UID:        "test-uid",
							Controller: new(true),
						},
					},
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			},
			// reconcilePod returns the still-present pod alongside the delete error, so
			// we know the pod exists and must not report it as terminated/unknown.
			podErr: errors.New("failed to delete pod: boom"),
			err:    errors.New("failed to delete pod: boom"),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "PodTerminating", Message: "Pod is terminating. Sandbox is suspending"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "ReconcilerError", Message: "Error seen: failed to delete pod: boom"},
			},
		},
		{
			// Suspend deletes the Pod and the kubelet moves it to a terminal phase.
			// Finished keeps the value recorded before the suspend instead.
			name: "6d. Suspending keeps the recorded Finished while the Pod terminates",
			sandbox: func() *sandboxv1beta1.Sandbox {
				sb := sbWithMode(sandboxv1beta1.SandboxOperatingModeSuspended)
				sb.Status.Conditions = []metav1.Condition{{Type: "Finished", Status: "False", Reason: "NotFinished", Message: "Pod has not reached a terminal phase"}}
				return sb
			}(),
			svc: &corev1.Service{},
			pod: ownedPod(&corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodFailed}}),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "PodTerminating", Message: "Pod is terminating. Sandbox is suspending"},
				{Type: "Finished", Status: "False", ObservedGeneration: gen, Reason: "NotFinished", Message: "Pod has not reached a terminal phase"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "SandboxSuspended", Message: "Sandbox is suspending"},
			},
		},
		{
			name:    "7. Fully suspended - Pod deleted",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeSuspended),
			svc:     &corev1.Service{},
			pod:     nil,
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "True", ObservedGeneration: gen, Reason: "PodTerminated", Message: "Pod has been terminated. Sandbox is suspended"},
				{Type: "PodScheduled", Status: "False", ObservedGeneration: gen, Reason: "PodAbsent", Message: "Sandbox has no backing Pod"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "SandboxSuspended", Message: "Sandbox is suspended"},
			},
		},
		{
			// Deleting the Pod on suspend doesn't undo a finished run, so a
			// SandboxClaim's ttlSecondsAfterFinished keeps running.
			name: "7d. Fully suspended keeps a Finished recorded before the suspend",
			sandbox: func() *sandboxv1beta1.Sandbox {
				sb := sbWithMode(sandboxv1beta1.SandboxOperatingModeSuspended)
				sb.Status.Conditions = []metav1.Condition{{Type: "Finished", Status: "True", Reason: "PodSucceeded", Message: "Pod completed successfully"}}
				return sb
			}(),
			svc: &corev1.Service{},
			pod: nil,
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "True", ObservedGeneration: gen, Reason: "PodTerminated", Message: "Pod has been terminated. Sandbox is suspended"},
				{Type: "Finished", Status: "True", ObservedGeneration: gen, Reason: "PodSucceeded", Message: "Pod completed successfully"},
				{Type: "PodScheduled", Status: "False", ObservedGeneration: gen, Reason: "PodAbsent", Message: "Sandbox has no backing Pod"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "SandboxSuspended", Message: "Sandbox is suspended"},
			},
		},
		{
			name:    "7b. Suspended - pod reconcile failed reports Unknown",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeSuspended),
			svc:     &corev1.Service{},
			pod:     nil,
			// reconcilePod failed, so a nil pod does not prove the pod is gone.
			podErr: errors.New("pod get failed"),
			err:    errors.New("pod get failed"),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "Unknown", ObservedGeneration: gen, Reason: "PodStateUnknown", Message: "Pod state is unknown. Sandbox suspension cannot be confirmed"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod state is unknown. Pod scheduling cannot be determined"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "ReconcilerError", Message: "Error seen: pod get failed"},
			},
		},
		{
			// A failed pod lookup must not be mistaken for a confirmed absent pod:
			// PodScheduled reports Unknown rather than PodAbsent, which would
			// imply the sandbox has no backing pod.
			name:    "7c. Running - pod reconcile failed keeps PodScheduled as Unknown",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			svc:     &corev1.Service{},
			pod:     nil,
			podErr:  errors.New("pod list failed"),
			err:     errors.New("pod list failed"),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod state is unknown. Pod scheduling cannot be determined"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "ReconcilerError", Message: "Error seen: pod list failed"},
			},
		},
		{
			// A True -> False -> True round trip would move lastTransitionTime,
			// restarting a SandboxClaim's TTL and counting the finish twice.
			name: "7e. Running - pod reconcile failed keeps a recorded Finished",
			sandbox: func() *sandboxv1beta1.Sandbox {
				sb := sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning)
				sb.Status.Conditions = []metav1.Condition{{Type: "Finished", Status: "True", Reason: "PodSucceeded", Message: "Pod completed successfully"}}
				return sb
			}(),
			svc:    &corev1.Service{},
			pod:    nil,
			podErr: errors.New("pod get failed"),
			err:    errors.New("pod get failed"),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "Finished", Status: "True", ObservedGeneration: gen, Reason: "PodSucceeded", Message: "Pod completed successfully"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod state is unknown. Pod scheduling cannot be determined"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "ReconcilerError", Message: "Error seen: pod get failed"},
			},
		},
		{
			// Deleting the Pod or evicting it through the API moves it to Failed
			// before the kubelet removes it. That doesn't mean the workload finished.
			name: "7f. Running - terminating Pod keeps the recorded Finished",
			sandbox: func() *sandboxv1beta1.Sandbox {
				sb := sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning)
				sb.Status.Conditions = []metav1.Condition{{Type: "Finished", Status: "False", Reason: "NotFinished", Message: "Pod has not reached a terminal phase"}}
				return sb
			}(),
			svc: &corev1.Service{},
			pod: ownedPod(&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: new(metav1.Now())},
				Status: corev1.PodStatus{
					Phase:      corev1.PodFailed,
					Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}},
				},
			}),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "Finished", Status: "False", ObservedGeneration: gen, Reason: "NotFinished", Message: "Pod has not reached a terminal phase"},
				{Type: "PodScheduled", Status: "True", ObservedGeneration: gen, Reason: "PodScheduled"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "PodTerminating", Message: "Pod is terminating"},
			},
		},
		{
			// Resuming resets a Finished kept through the suspend.
			name: "8. Resuming - Pod missing",
			sandbox: func() *sandboxv1beta1.Sandbox {
				sb := sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning)
				sb.Status.Conditions = []metav1.Condition{
					{Type: "Suspended", Status: "True"},
					{Type: "Finished", Status: "True", Reason: "PodSucceeded", Message: "Pod completed successfully"},
				}
				return sb
			}(),
			svc: &corev1.Service{},
			pod: nil,
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "Finished", Status: "False", ObservedGeneration: gen, Reason: "NotFinished", Message: "Sandbox has no backing Pod"},
				{Type: "PodScheduled", Status: "False", ObservedGeneration: gen, Reason: "PodAbsent", Message: "Sandbox has no backing Pod"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod does not exist; Service Exists"},
			},
		},
		{
			name: "9. Recreate recovery clears Finished when failed pod was deleted",
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Generation: gen},
				Spec: sandboxv1beta1.SandboxSpec{
					SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{FailedPodPolicy: sandboxv1beta1.FailedPodPolicyRecreate},
					OperatingMode:    sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			svc: &corev1.Service{},
			pod: nil,
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "False", ObservedGeneration: gen, Reason: "PodAbsent", Message: "Sandbox has no backing Pod"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod does not exist; Service Exists"},
			},
		},
		{
			name:    "10. Unresponsive - Pod Status Unknown",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			svc:     &corev1.Service{},
			pod:     ownedPod(&corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodUnknown}}),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod exists with phase: Unknown; Service Exists"},
			},
		},
		{
			name:    "11. Pod Failed",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			svc:     &corev1.Service{},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{
						{APIVersion: sandboxv1beta1.GroupVersion.String(), Kind: "Sandbox", Name: "test-sandbox", UID: "test-uid", Controller: new(true)},
					},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodFailed,
					Conditions: []corev1.PodCondition{
						{Type: corev1.PodScheduled, Status: corev1.ConditionTrue},
					},
				},
			},
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "Finished", Status: "True", ObservedGeneration: gen, Reason: "PodFailed", Message: "Pod failed"},
				{Type: "PodScheduled", Status: "True", ObservedGeneration: gen, Reason: "PodScheduled"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "PodFailed", Message: "Pod failed"},
			},
		},
		{
			name:    "12. Pod Succeeded",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			svc:     &corev1.Service{},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{
						{APIVersion: sandboxv1beta1.GroupVersion.String(), Kind: "Sandbox", Name: "test-sandbox", UID: "test-uid", Controller: new(true)},
					},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodSucceeded,
					Conditions: []corev1.PodCondition{
						{Type: corev1.PodScheduled, Status: corev1.ConditionTrue},
					},
				},
			},
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "Finished", Status: "True", ObservedGeneration: gen, Reason: "PodSucceeded", Message: "Pod completed successfully"},
				{Type: "PodScheduled", Status: "True", ObservedGeneration: gen, Reason: "PodScheduled"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "PodSucceeded", Message: "Pod completed successfully"},
			},
		},
		{
			name:    "12b. Foreign terminal pod does not drive Finished",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeSuspended),
			svc:     &corev1.Service{},
			// A Succeeded pod not owned by this Sandbox (occupying the name while
			// suspended) must not produce a Finished condition on this Sandbox.
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox-pod", Namespace: "default"},
				Status:     corev1.PodStatus{Phase: corev1.PodSucceeded},
			},
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "PodNotOwned", Message: "Refused to delete pod because it is not owned by this sandbox"},
				{Type: "PodScheduled", Status: "False", ObservedGeneration: gen, Reason: "PodAbsent", Message: "Sandbox has no backing Pod"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "SandboxSuspended", Message: "Sandbox is suspending"},
			},
		},
		{
			name:    "13. Reconciler error takes precedence",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			err:     errors.New("something went wrong"),
			svc:     nil,
			pod:     nil,
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "False", ObservedGeneration: gen, Reason: "PodAbsent", Message: "Sandbox has no backing Pod"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "ReconcilerError", Message: "Error seen: something went wrong"},
			},
		},
		{
			name:    "14. Pod unschedulable - reason and message mirrored verbatim",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			svc:     &corev1.Service{},
			pod: ownedPod(&corev1.Pod{Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				Conditions: []corev1.PodCondition{
					{
						Type:    corev1.PodScheduled,
						Status:  corev1.ConditionFalse,
						Reason:  corev1.PodReasonUnschedulable,
						Message: "0/3 nodes are available: 3 Insufficient cpu.",
					},
				},
			}}),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "False", ObservedGeneration: gen, Reason: "Unschedulable", Message: "0/3 nodes are available: 3 Insufficient cpu."},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod exists with phase: Pending; Service Exists"},
			},
		},
		{
			name:    "15. Pod scheduling gated - reason passed through",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			svc:     &corev1.Service{},
			pod: ownedPod(&corev1.Pod{Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				Conditions: []corev1.PodCondition{
					{
						Type:    corev1.PodScheduled,
						Status:  corev1.ConditionFalse,
						Reason:  corev1.PodReasonSchedulingGated,
						Message: "Scheduling is blocked due to non-empty scheduling gates",
					},
				},
			}}),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "False", ObservedGeneration: gen, Reason: "SchedulingGated", Message: "Scheduling is blocked due to non-empty scheduling gates"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod exists with phase: Pending; Service Exists"},
			},
		},
		{
			name:    "16. Pod not scheduled with empty reason - fallback reason keeps condition valid",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			svc:     &corev1.Service{},
			pod: ownedPod(&corev1.Pod{Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				Conditions: []corev1.PodCondition{
					{
						Type:   corev1.PodScheduled,
						Status: corev1.ConditionFalse,
					},
				},
			}}),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "False", ObservedGeneration: gen, Reason: "PodSchedulingUnknown"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod exists with phase: Pending; Service Exists"},
			},
		},
		{
			name:    "16. Multiple owned Pods message excludes joined transient errors",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			err: errors.Join(
				errors.New("failed to reconcile PVC: temporary error"),
				&multipleSandboxPodsError{count: 2},
			),
			podErr: &multipleSandboxPodsError{count: 2},
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod state is unknown. Pod scheduling cannot be determined"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "MultiplePods", Message: "multiple Pods (2) are controlled by this Sandbox; refusing to choose or create a Pod"},
			},
		},
		{
			// A permanent apiserver Invalid error (e.g. a derived Service name over
			// the 63-character limit) is reported as InvalidConfiguration, not the
			// generic ReconcilerError, so operators get an actionable reason.
			name:    "17. Invalid child-resource name reports InvalidConfiguration",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			err:     invalidNameErr,
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "False", ObservedGeneration: gen, Reason: "PodAbsent", Message: "Sandbox has no backing Pod"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "InvalidConfiguration", Message: invalidNameErr.Error()},
			},
		},
		{
			name:    "18. Container waiting on image pull names the container and reason",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod:     ownedPod(podWithContainerState(corev1.PodPending, false, waitingContainer("app", "ImagePullBackOff", 0, ""))),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: `Pod exists with phase: Pending; container "app" is waiting: ImagePullBackOff`},
			},
		},
		{
			name:    "19. Init container failure is reported before container state",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod: ownedPod(func() *corev1.Pod {
				pod := podWithContainerState(corev1.PodPending, false, waitingContainer("app", "PodInitializing", 0, ""))
				pod.Status.InitContainerStatuses = []corev1.ContainerStatus{waitingContainer("setup", "CreateContainerConfigError", 0, "")}
				return pod
			}()),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: `Pod exists with phase: Pending; init container "setup" is waiting: CreateContainerConfigError`},
			},
		},
		{
			name:    "20. CrashLoopBackOff reports last exit without the restart count or kubelet message",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod:     ownedPod(podWithContainerState(corev1.PodRunning, false, waitingContainer("app", "CrashLoopBackOff", 3, "Error"))),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: `Pod is Running but not Ready; container "app" is in CrashLoopBackOff (last exit: Error)`},
			},
		},
		{
			name:    "21. Normal container startup adds no detail",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod:     ownedPod(podWithContainerState(corev1.PodPending, false, waitingContainer("app", "ContainerCreating", 0, ""))),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod exists with phase: Pending"},
			},
		},
		{
			name:    "22. Container state of a Pod the Sandbox does not own is not reported",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod:     podWithContainerState(corev1.PodPending, false, waitingContainer("app", "ImagePullBackOff", 0, "")),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "False", ObservedGeneration: gen, Reason: "PodAbsent", Message: "Sandbox has no backing Pod"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod exists with phase: Pending"},
			},
		},
		{
			name:    "23. CrashLoopBackOff without a last exit reason omits the detail",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod:     ownedPod(podWithContainerState(corev1.PodRunning, false, waitingContainer("app", "CrashLoopBackOff", 4, ""))),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: `Pod is Running but not Ready; container "app" is in CrashLoopBackOff`},
			},
		},
		{
			name:    "24. Terminating unscheduled pod reports PodTerminating on PodScheduled",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			svc:     &corev1.Service{},
			pod: ownedPod(&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					DeletionTimestamp: new(metav1.Now()),
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
					Conditions: []corev1.PodCondition{
						{
							Type:    corev1.PodScheduled,
							Status:  corev1.ConditionFalse,
							Reason:  corev1.PodReasonUnschedulable,
							Message: "0/3 nodes are available: 3 Insufficient cpu.",
						},
					},
				},
			}),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "False", ObservedGeneration: gen, Reason: "PodTerminating", Message: "Pod is terminating"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "PodTerminating", Message: "Pod is terminating"},
			},
		},
		{
			name:    "25. Terminating scheduled pod keeps PodScheduled=True",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			svc:     &corev1.Service{},
			pod: ownedPod(&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					DeletionTimestamp: new(metav1.Now()),
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{Type: corev1.PodScheduled, Status: corev1.ConditionTrue},
					},
				},
			}),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "True", ObservedGeneration: gen, Reason: "PodScheduled"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "PodTerminating", Message: "Pod is terminating"},
			},
		},
		{
			name:    "26. Running Ready Pod with deletionTimestamp is not ready",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod: ownedPod(&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					DeletionTimestamp: new(metav1.Now()),
				},
				Status: corev1.PodStatus{
					Phase:  corev1.PodRunning,
					PodIPs: []corev1.PodIP{{IP: "10.244.0.1"}},
					Conditions: []corev1.PodCondition{
						{Type: corev1.PodScheduled, Status: corev1.ConditionTrue},
						{Type: corev1.PodReady, Status: corev1.ConditionTrue},
					},
				},
			}),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "True", ObservedGeneration: gen, Reason: "PodScheduled"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "PodTerminating", Message: "Pod is terminating"},
			},
		},
		{
			name:    "27. Terminating Failed Pod stays PodTerminating",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			svc:     &corev1.Service{},
			pod: ownedPod(&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					DeletionTimestamp: new(metav1.Now()),
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodFailed,
					Conditions: []corev1.PodCondition{
						{Type: corev1.PodScheduled, Status: corev1.ConditionTrue},
					},
				},
			}),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "True", ObservedGeneration: gen, Reason: "PodScheduled"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "PodTerminating", Message: "Pod is terminating"},
			},
		},
		{
			// Between restarts the kubelet reports the container as terminated
			// for most of the backoff, not as waiting/CrashLoopBackOff.
			name:    "28. Crash-looping container between restarts is reported as CrashLoopBackOff",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod:     ownedPod(withRestartPolicy(corev1.RestartPolicyAlways, podWithContainerState(corev1.PodRunning, false, terminatedContainer("app", "Error", 1, 3)))),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: `Pod is Running but not Ready; container "app" is in CrashLoopBackOff (last exit: Error)`},
			},
		},
		{
			// The kubelet reports StartedAt as the Unix epoch for a container
			// that failed to start, so the run length must not reset the backoff.
			name:    "29. Container that failed to start between restarts is reported as CrashLoopBackOff",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod: ownedPod(withRestartPolicy(corev1.RestartPolicyAlways, func() *corev1.Pod {
				cs := terminatedContainer("app", "StartError", 128, 3)
				cs.State.Terminated.StartedAt = metav1.NewTime(time.Unix(0, 0))
				cs.State.Terminated.FinishedAt = metav1.NewTime(time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC))
				return podWithContainerState(corev1.PodRunning, false, cs)
			}())),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: `Pod is Running but not Ready; container "app" is in CrashLoopBackOff (last exit: StartError)`},
			},
		},
		{
			name:    "30. First exit before any restart adds no detail",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod:     ownedPod(withRestartPolicy(corev1.RestartPolicyAlways, podWithContainerState(corev1.PodRunning, false, terminatedContainer("app", "Error", 1, 0)))),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod is Running but not Ready"},
			},
		},
		{
			// The kubelet resets the backoff after a long run, so this exit
			// is restarted like a first exit despite earlier restarts.
			name:    "31. Exit after a run that reset the backoff adds no detail",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod: ownedPod(withRestartPolicy(corev1.RestartPolicyAlways, func() *corev1.Pod {
				cs := terminatedContainer("app", "Error", 1, 3)
				started := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
				cs.State.Terminated.StartedAt = metav1.NewTime(started)
				cs.State.Terminated.FinishedAt = metav1.NewTime(started.Add(crashLoopBackOffResetPeriod))
				return podWithContainerState(corev1.PodRunning, false, cs)
			}())),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod is Running but not Ready"},
			},
		},
		{
			name:    "32. Successful exit under restartPolicy OnFailure is not reported",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod:     ownedPod(withRestartPolicy(corev1.RestartPolicyOnFailure, podWithContainerState(corev1.PodRunning, false, terminatedContainer("app", "Completed", 0, 2)))),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod is Running but not Ready"},
			},
		},
		{
			name:    "33. Init container that completed after earlier failures is not reported",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod: ownedPod(withRestartPolicy(corev1.RestartPolicyAlways, func() *corev1.Pod {
				pod := podWithContainerState(corev1.PodPending, false, waitingContainer("app", "ContainerCreating", 0, ""))
				pod.Status.InitContainerStatuses = []corev1.ContainerStatus{terminatedContainer("setup", "Completed", 0, 2)}
				return pod
			}())),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod exists with phase: Pending"},
			},
		},
		{
			name:    "34. Init container failing repeatedly is reported as CrashLoopBackOff",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod: ownedPod(withRestartPolicy(corev1.RestartPolicyAlways, func() *corev1.Pod {
				pod := podWithContainerState(corev1.PodPending, false, waitingContainer("app", "PodInitializing", 0, ""))
				pod.Status.InitContainerStatuses = []corev1.ContainerStatus{terminatedContainer("setup", "Error", 1, 2)}
				return pod
			}())),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: `Pod exists with phase: Pending; init container "setup" is in CrashLoopBackOff (last exit: Error)`},
			},
		},
		{
			// A startup probe that never passes kills the container every run; between
			// kills it is running with started=false, not waiting/CrashLoopBackOff.
			name:    "35. Container killed by its startup probe is reported while it runs again",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod:     ownedPod(podWithContainerState(corev1.PodRunning, false, probeKilledContainer(3, "Completed", 0, 300*time.Second, notStarted))),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: `Pod is Running but not Ready; container "app" is in CrashLoopBackOff (last exit: Completed)`},
			},
		},
		{
			name:    "36. Container that ignores the probe's SIGTERM is reported with its kill",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod:     ownedPod(podWithContainerState(corev1.PodRunning, false, probeKilledContainer(3, "Error", 137, 300*time.Second, notStarted))),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: `Pod is Running but not Ready; container "app" is in CrashLoopBackOff (last exit: Error)`},
			},
		},
		{
			name:    "37. Container restarted twice by its startup probe is reported",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod:     ownedPod(podWithContainerState(corev1.PodRunning, false, probeKilledContainer(2, "Completed", 0, 8*time.Second, notStarted))),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: `Pod is Running but not Ready; container "app" is in CrashLoopBackOff (last exit: Completed)`},
			},
		},
		{
			// A slow start is not a failure.
			name:    "38. First start still inside its startup probe adds no detail",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod:     ownedPod(podWithContainerState(corev1.PodRunning, false, corev1.ContainerStatus{Name: "app", Started: notStarted, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}})),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod is Running but not Ready"},
			},
		},
		{
			name:    "39. Restart after a run long enough to reset the backoff adds no detail",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod:     ownedPod(podWithContainerState(corev1.PodRunning, false, probeKilledContainer(2, "Error", 1, 2*time.Hour, notStarted))),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod is Running but not Ready"},
			},
		},
		{
			// Its startup probe passed; readiness is the readiness probe's business.
			name:    "40. Started container that is not ready adds no detail",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod:     ownedPod(podWithContainerState(corev1.PodRunning, false, probeKilledContainer(3, "Error", 1, 5*time.Second, isStarted))),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod is Running but not Ready"},
			},
		},
		{
			name:    "41. Container without a started field adds no detail",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod:     ownedPod(podWithContainerState(corev1.PodRunning, false, probeKilledContainer(3, "Error", 1, 5*time.Second, nil))),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod is Running but not Ready"},
			},
		},
		{
			// One exit (a transient error, a node reboot) gets no backoff from the
			// kubelet, so a container back inside its startup-probe window is not
			// yet in a loop.
			name:    "42. Container restarted once and inside its startup probe adds no detail",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod:     ownedPod(podWithContainerState(corev1.PodRunning, false, probeKilledContainer(1, "Completed", 0, 8*time.Second, notStarted))),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod is Running but not Ready"},
			},
		},
		{
			name:    "43. Successful exit under restartPolicy Always between restarts is reported as CrashLoopBackOff",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod:     ownedPod(withRestartPolicy(corev1.RestartPolicyAlways, podWithContainerState(corev1.PodRunning, false, terminatedContainer("app", "Completed", 0, 2)))),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: `Pod is Running but not Ready; container "app" is in CrashLoopBackOff (last exit: Completed)`},
			},
		},
		{
			// The controller reads Pods from its cache, so the restart policy
			// must survive PodCacheTransform.
			name:    "44. Successful exit under restartPolicy Always is reported for a Pod read from the cache",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod:     ownedPod(throughPodCache(withRestartPolicy(corev1.RestartPolicyAlways, podWithContainerState(corev1.PodRunning, false, terminatedContainer("app", "Completed", 0, 2))))),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: `Pod is Running but not Ready; container "app" is in CrashLoopBackOff (last exit: Completed)`},
			},
		},
		{
			// Pins that the cache keeps the policy rather than the empty
			// policy falling back to Always.
			name:    "45. Successful exit under restartPolicy OnFailure is not reported for a Pod read from the cache",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod:     ownedPod(throughPodCache(withRestartPolicy(corev1.RestartPolicyOnFailure, podWithContainerState(corev1.PodRunning, false, terminatedContainer("app", "Completed", 0, 2))))),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod is Running but not Ready"},
			},
		},
		{
			// The apiserver defaults an empty restartPolicy to Always.
			name:    "46. Successful exit without a restartPolicy is treated as Always",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod:     ownedPod(podWithContainerState(corev1.PodRunning, false, terminatedContainer("app", "Completed", 0, 2))),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: `Pod is Running but not Ready; container "app" is in CrashLoopBackOff (last exit: Completed)`},
			},
		},
		{
			// A native sidecar (an init container with restartPolicy Always) is
			// restarted after a successful exit too.
			name:    "47. Native sidecar exiting successfully between restarts is reported for a Pod read from the cache",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod: ownedPod(throughPodCache(func() *corev1.Pod {
				pod := withRestartPolicy(corev1.RestartPolicyAlways, podWithContainerState(corev1.PodRunning, false))
				pod.Spec.InitContainers = []corev1.Container{{Name: "proxy", Image: "proxy", RestartPolicy: new(corev1.ContainerRestartPolicyAlways)}}
				pod.Status.InitContainerStatuses = []corev1.ContainerStatus{terminatedContainer("proxy", "Completed", 0, 2)}
				return pod
			}())),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: `Pod is Running but not Ready; init container "proxy" is in CrashLoopBackOff (last exit: Completed)`},
			},
		},
		{
			// An ordinary init container runs to completion: a successful exit
			// after earlier failures is not restarted, beside a native sidecar too.
			name:    "48. Init container exiting successfully is not reported for a Pod read from the cache",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod: ownedPod(throughPodCache(func() *corev1.Pod {
				pod := withRestartPolicy(corev1.RestartPolicyAlways, podWithContainerState(corev1.PodRunning, false))
				pod.Spec.InitContainers = []corev1.Container{
					{Name: "proxy", Image: "proxy", RestartPolicy: new(corev1.ContainerRestartPolicyAlways)},
					{Name: "setup", Image: "setup"},
				}
				pod.Status.InitContainerStatuses = []corev1.ContainerStatus{
					{Name: "proxy", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
					terminatedContainer("setup", "Completed", 0, 2),
				}
				return pod
			}())),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod is Running but not Ready"},
			},
		},
		{
			// A container's restartPolicy overrides the Pod's; an exit code no
			// restartPolicyRules entry matches falls back to it (Never here).
			name:    "49. Exit unmatched by the container's restart rules under its restartPolicy Never is not reported for a Pod read from the cache",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod: ownedPod(throughPodCache(func() *corev1.Pod {
				pod := withRestartPolicy(corev1.RestartPolicyAlways, podWithContainerState(corev1.PodRunning, false, terminatedContainer("app", "Error", 1, 2)))
				pod.Spec.Containers = []corev1.Container{restartOnExitCode42("app", corev1.ContainerRestartRuleActionRestart)}
				return pod
			}())),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: "Pod is Running but not Ready"},
			},
		},
		{
			// An exit code a Restart rule matches is restarted whatever the Pod's
			// and the container's restartPolicy.
			name:    "50. Exit matched by a container Restart rule is reported under restartPolicy Never for a Pod read from the cache",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod: ownedPod(throughPodCache(func() *corev1.Pod {
				pod := withRestartPolicy(corev1.RestartPolicyNever, podWithContainerState(corev1.PodRunning, false, terminatedContainer("app", "Error", 42, 2)))
				pod.Spec.Containers = []corev1.Container{restartOnExitCode42("app", corev1.ContainerRestartRuleActionRestart)}
				return pod
			}())),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: `Pod is Running but not Ready; container "app" is in CrashLoopBackOff (last exit: Error)`},
			},
		},
		{
			// A RestartAllContainers rule restarts the container too (its
			// feature gate is on by default since Kubernetes v1.36).
			name:    "51. Exit matched by a container RestartAllContainers rule is reported for a Pod read from the cache",
			sandbox: sbWithMode(sandboxv1beta1.SandboxOperatingModeRunning),
			pod: ownedPod(throughPodCache(func() *corev1.Pod {
				pod := withRestartPolicy(corev1.RestartPolicyNever, podWithContainerState(corev1.PodRunning, false, terminatedContainer("app", "Error", 42, 2)))
				pod.Spec.Containers = []corev1.Container{restartOnExitCode42("app", corev1.ContainerRestartRuleActionRestartAllContainers)}
				return pod
			}())),
			expectedConditions: []metav1.Condition{
				{Type: "Suspended", Status: "False", ObservedGeneration: gen, Reason: "NotSuspended", Message: "Sandbox is not suspended"},
				{Type: "PodScheduled", Status: "Unknown", ObservedGeneration: gen, Reason: "PodSchedulingUnknown", Message: "Pod has not reported a PodScheduled condition yet"},
				{Type: "Ready", Status: "False", ObservedGeneration: gen, Reason: "DependenciesNotReady", Message: `Pod is Running but not Ready; container "app" is in CrashLoopBackOff (last exit: Error)`},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			conditions := r.computeConditions(tc.sandbox, tc.err, tc.svc, tc.pod, tc.podErr)
			opts := []cmp.Option{
				cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
			}
			if diff := cmp.Diff(tc.expectedConditions, conditions, opts...); diff != "" {
				t.Fatalf("unexpected conditions (-want,+got):\n%s", diff)
			}
		})
	}
}

// TestReconcileInvalidServiceNameSurfacesConditionWithoutRequeue is a regression
// test for a Sandbox whose name yields a Service name over Kubernetes'
// 63-character limit. The apiserver permanently rejects the Service create, and
// the controller must surface that as Ready=False/InvalidConfiguration WITHOUT
// returning the error from Reconcile -- returning it would trigger a
// rate-limited requeue and error-level logging on a create that can never
// succeed, hot-looping until the Sandbox is recreated.
func TestReconcileInvalidServiceNameSurfacesConditionWithoutRequeue(t *testing.T) {
	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       overlongSandboxName,
			Namespace:  "default",
			UID:        sandboxUID,
			Generation: 1,
		},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				Service: ptr.To(true), // nolint:modernize
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "main"}},
					},
				},
			},
			OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
		},
	}

	// The fake client does not enforce apiserver name validation, so inject the
	// Service name-length rejection the real apiserver would return -- and only
	// for names over the limit, so the test proves it is the overlong derived
	// name (not just any Service create) that trips the permanent-failure path.
	fc := interceptor.NewClient(newFakeClient(sandbox), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if svc, ok := obj.(*corev1.Service); ok && len(svc.Name) > 63 {
				return invalidServiceNameError(svc.Name)
			}
			return c.Create(ctx, obj, opts...)
		},
	})

	r := &SandboxReconciler{
		Client: fc,
		Scheme: Scheme,
		Tracer: asmetrics.NewNoOp(),
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: sandbox.Name, Namespace: sandbox.Namespace}}

	res, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err, "permanent Invalid error must not be returned from Reconcile (would hot-loop)")
	require.Zero(t, res.RequeueAfter, "must not schedule a requeue for a permanent misconfiguration")

	updated := &sandboxv1beta1.Sandbox{}
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, updated))
	ready := meta.FindStatusCondition(updated.Status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
	require.NotNil(t, ready)
	require.Equal(t, metav1.ConditionFalse, ready.Status)
	require.Equal(t, sandboxv1beta1.SandboxReasonInvalidConfiguration, ready.Reason)
	require.Contains(t, ready.Message, "must be no more than 63 characters")
	require.Empty(t, updated.Status.Service, "a rejected Service create must not be reflected in status.Service")
}

func TestResolvePodName(t *testing.T) {
	testCases := []struct {
		name        string
		annotations map[string]string
		wantPodName string
	}{
		{
			name:        "no annotations",
			annotations: nil,
			wantPodName: "my-sandbox",
		},
		{
			name:        "annotation not present",
			annotations: map[string]string{"other": "value"},
			wantPodName: "my-sandbox",
		},
		{
			name:        "annotation present but empty",
			annotations: map[string]string{sandboxv1beta1.SandboxPodNameAnnotation: ""},
			wantPodName: "my-sandbox",
		},
		{
			name:        "annotation present with warm pool pod name",
			annotations: map[string]string{sandboxv1beta1.SandboxPodNameAnnotation: "warmpool-abc-xyz"},
			wantPodName: "warmpool-abc-xyz",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			sandbox := &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "my-sandbox",
					Namespace:   "default",
					Annotations: tc.annotations,
				},
			}
			got := resolvePodName(sandbox)
			require.Equal(t, tc.wantPodName, got)
		})
	}
}

func TestReconcile(t *testing.T) {
	sandboxName := "sandbox-name"
	sandboxNs := "sandbox-ns"
	nameHash := NameHash(sandboxName)
	testCases := []struct {
		name                 string
		initialObjs          []runtime.Object
		sandboxSpec          sandboxv1beta1.SandboxSpec
		sandboxAnnotations   map[string]string
		reconcileCount       int
		deletionTimestamp    *metav1.Time
		wantStatus           sandboxv1beta1.SandboxStatus
		wantObjs             []client.Object
		wantDeletedObjs      []client.Object
		wantSurvivingObjs    []client.Object
		expectSandboxDeleted bool
	}{
		{
			name: "minimal sandbox spec creates Pod but not Service by default",
			// Input sandbox spec
			sandboxSpec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "test-container",
						},
					},
				},
			}},
			},
			// Verify Sandbox status
			wantStatus: sandboxv1beta1.SandboxStatus{
				LabelSelector: sandboxv1beta1.SandboxNameHashLabel + "=" + nameHash + "," + sandboxv1beta1.SandboxUIDLabel + "=" + string(sandboxUID),
				Conditions: []metav1.Condition{
					{
						Type:               "Suspended",
						Status:             "False",
						ObservedGeneration: 1,
						Reason:             "NotSuspended",
						Message:            "Sandbox is not suspended",
					},
					{
						Type:               "PodScheduled",
						Status:             "Unknown",
						ObservedGeneration: 1,
						Reason:             sandboxv1beta1.SandboxReasonPodSchedulingUnknown,
						Message:            "Pod has not reported a PodScheduled condition yet",
					},
					{
						Type:               "Ready",
						Status:             "False",
						ObservedGeneration: 1,
						Reason:             sandboxv1beta1.SandboxReasonDependenciesNotReady,
						Message:            "Pod exists with phase: ",
					},
				},
			},
			wantObjs: []client.Object{
				// Verify Pod
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
						},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name: "test-container",
							},
						},
					},
				},
			},
		},
		{
			name: "minimal sandbox spec with Pod and Service",
			// Input sandbox spec
			sandboxSpec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{Service: new(true),
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name: "test-container",
							},
						},
					},
				}},
			},
			// Verify Sandbox status
			wantStatus: sandboxv1beta1.SandboxStatus{
				Service:       sandboxName,
				ServiceFQDN:   "sandbox-name.sandbox-ns.svc.cluster.local",
				LabelSelector: sandboxv1beta1.SandboxNameHashLabel + "=" + nameHash + "," + sandboxv1beta1.SandboxUIDLabel + "=" + string(sandboxUID),
				Conditions: []metav1.Condition{
					{
						Type:               string(sandboxv1beta1.SandboxConditionSuspended),
						Status:             metav1.ConditionFalse,
						ObservedGeneration: 1,
						Reason:             "NotSuspended",
						Message:            "Sandbox is not suspended",
					},
					{
						Type:               string(sandboxv1beta1.SandboxConditionPodScheduled),
						Status:             metav1.ConditionUnknown,
						ObservedGeneration: 1,
						Reason:             sandboxv1beta1.SandboxReasonPodSchedulingUnknown,
						Message:            "Pod has not reported a PodScheduled condition yet",
					},
					{
						Type:               string(sandboxv1beta1.SandboxConditionReady),
						Status:             metav1.ConditionFalse,
						ObservedGeneration: 1,
						Reason:             sandboxv1beta1.SandboxReasonDependenciesNotReady,
						Message:            "Pod exists with phase: ; Service Exists",
					},
				},
			},
			wantObjs: []client.Object{
				// Verify Pod
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
						},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name: "test-container",
							},
						},
					},
				},
				// Verify Service
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
						},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.ServiceSpec{
						Selector: map[string]string{
							sandboxv1beta1.SandboxUIDLabel: string(sandboxUID),
						},
						ClusterIP: "None",
					},
				},
			},
		},
		{
			name: "sandbox spec with PVC, Pod, and Service",
			// Input sandbox spec
			sandboxSpec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{Service: new(true),
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name: "test-container",
							},
						},
					},
					ObjectMeta: sandboxv1beta1.PodMetadata{
						Labels: map[string]string{
							"custom-label": "label-val",
						},
						Annotations: map[string]string{
							"custom-annotation": "anno-val",
						},
					},
				},
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{
					{
						EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{
							Name:        "my-pvc",
							Labels:      map[string]string{"custom-label": "label-val"},
							Annotations: map[string]string{"custom-annotation": "anno-val"},
						},
						Spec: corev1.PersistentVolumeClaimSpec{
							AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
							Resources: corev1.VolumeResourceRequirements{
								Requests: corev1.ResourceList{
									"storage": resource.MustParse("10Gi"),
								},
							},
						},
					},
				}},
			},
			// Verify Sandbox status
			wantStatus: sandboxv1beta1.SandboxStatus{
				Service:       sandboxName,
				ServiceFQDN:   "sandbox-name.sandbox-ns.svc.cluster.local",
				LabelSelector: sandboxv1beta1.SandboxNameHashLabel + "=" + nameHash + "," + sandboxv1beta1.SandboxUIDLabel + "=" + string(sandboxUID),
				Conditions: []metav1.Condition{
					{
						Type:               string(sandboxv1beta1.SandboxConditionSuspended),
						Status:             metav1.ConditionFalse,
						ObservedGeneration: 1,
						Reason:             "NotSuspended",
						Message:            "Sandbox is not suspended",
					},
					{
						Type:               string(sandboxv1beta1.SandboxConditionPodScheduled),
						Status:             metav1.ConditionUnknown,
						ObservedGeneration: 1,
						Reason:             sandboxv1beta1.SandboxReasonPodSchedulingUnknown,
						Message:            "Pod has not reported a PodScheduled condition yet",
					},
					{
						Type:               string(sandboxv1beta1.SandboxConditionReady),
						Status:             metav1.ConditionFalse,
						ObservedGeneration: 1,
						Reason:             sandboxv1beta1.SandboxReasonDependenciesNotReady,
						Message:            "Pod exists with phase: ; Service Exists",
					},
				},
			},
			wantObjs: []client.Object{
				// Verify Pod
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
							"custom-label":                      "label-val",
						},
						Annotations: map[string]string{
							"custom-annotation":                      "anno-val",
							"agents.x-k8s.io/propagated-labels":      "custom-label",
							"agents.x-k8s.io/propagated-annotations": "custom-annotation",
						},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name: "test-container",
							},
						},
						Volumes: []corev1.Volume{
							{
								Name: "my-pvc",
								VolumeSource: corev1.VolumeSource{
									PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
										ClaimName: "my-pvc-sandbox-name",
										ReadOnly:  false,
									},
								},
							},
						},
					},
				},
				// Verify Service
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
						},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.ServiceSpec{
						Selector: map[string]string{
							sandboxv1beta1.SandboxUIDLabel: string(sandboxUID),
						},
						ClusterIP: "None",
					},
				},
				// Verify PVC
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "my-pvc-sandbox-name",
						Namespace: sandboxNs,
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
							"custom-label":                      "label-val",
						},
						Annotations:     map[string]string{"custom-annotation": "anno-val"},
						ResourceVersion: "1",
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.PersistentVolumeClaimSpec{
						AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
						Resources: corev1.VolumeResourceRequirements{
							Requests: corev1.ResourceList{
								"storage": resource.MustParse("10Gi"),
							},
						},
					},
				},
			},
		},
		{
			name: "sandbox with existing pod propagates PodIPs",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      sandboxName,
						Namespace: sandboxNs,
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel:  nameHash,
							sandboxv1beta1.SandboxAdoptableLabel: "true",
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
						NodeName:   "node-1",
					},
					Status: corev1.PodStatus{
						PodIPs: []corev1.PodIP{{IP: "10.244.0.5"}, {IP: "fd00::5"}},
						Phase:  corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{Type: corev1.PodScheduled, Status: corev1.ConditionTrue},
							{Type: corev1.PodReady, Status: corev1.ConditionTrue},
						},
					},
				},
			},
			sandboxSpec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{Service: new(true),
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
				}},
			},
			wantStatus: sandboxv1beta1.SandboxStatus{
				Service:       sandboxName,
				ServiceFQDN:   "sandbox-name.sandbox-ns.svc.cluster.local",
				LabelSelector: sandboxv1beta1.SandboxNameHashLabel + "=" + nameHash + "," + sandboxv1beta1.SandboxUIDLabel + "=" + string(sandboxUID),
				PodIPs:        []string{"10.244.0.5", "fd00::5"},
				NodeName:      "node-1",
				Conditions: []metav1.Condition{
					{
						Type:               "Suspended",
						Status:             "False",
						ObservedGeneration: 1,
						Reason:             "NotSuspended",
						Message:            "Sandbox is not suspended",
					},
					{
						Type:               "PodScheduled",
						Status:             "True",
						ObservedGeneration: 1,
						Reason:             sandboxv1beta1.SandboxReasonPodScheduled,
					},
					{
						Type:               "Ready",
						Status:             "True",
						ObservedGeneration: 1,
						Reason:             sandboxv1beta1.SandboxReasonDependenciesReady,
						Message:            "Pod is Ready; Service Exists",
					},
				},
			},
			wantObjs: []client.Object{
				// Verifying Service exists (Pod was verified indirectly via state, and owner reference is added in reconcilePod test suite)
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
						},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.ServiceSpec{
						Selector: map[string]string{
							sandboxv1beta1.SandboxUIDLabel: string(sandboxUID),
						},
						ClusterIP: "None",
					},
				},
			},
		},
		{
			name: "sandbox with existing pod carrying legacy tracking label propagates PodIPs when adoptable label is absent",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      sandboxName,
						Namespace: sandboxNs,
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
					Status: corev1.PodStatus{
						PodIPs: []corev1.PodIP{{IP: "10.244.0.5"}, {IP: "fd00::5"}},
						Phase:  corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{Type: corev1.PodScheduled, Status: corev1.ConditionTrue},
							{Type: corev1.PodReady, Status: corev1.ConditionTrue},
						},
					},
				},
			},
			sandboxSpec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{Service: new(true),
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
				}},
			},
			wantStatus: sandboxv1beta1.SandboxStatus{
				Service:       sandboxName,
				ServiceFQDN:   "sandbox-name.sandbox-ns.svc.cluster.local",
				LabelSelector: sandboxv1beta1.SandboxNameHashLabel + "=" + nameHash + "," + sandboxv1beta1.SandboxUIDLabel + "=" + string(sandboxUID),
				PodIPs:        []string{"10.244.0.5", "fd00::5"},
				Conditions: []metav1.Condition{
					{
						Type:               "Suspended",
						Status:             "False",
						ObservedGeneration: 1,
						Reason:             "NotSuspended",
						Message:            "Sandbox is not suspended",
					},
					{
						Type:               "PodScheduled",
						Status:             "True",
						ObservedGeneration: 1,
						Reason:             sandboxv1beta1.SandboxReasonPodScheduled,
					},
					{
						Type:               "Ready",
						Status:             "True",
						ObservedGeneration: 1,
						Reason:             sandboxv1beta1.SandboxReasonDependenciesReady,
						Message:            "Pod is Ready; Service Exists",
					},
				},
			},
			wantObjs: []client.Object{
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
						},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.ServiceSpec{
						Selector: map[string]string{
							sandboxv1beta1.SandboxUIDLabel: string(sandboxUID),
						},
						ClusterIP: "None",
					},
				},
			},
		},
		{
			name: "sandbox with existing ready pod becomes Ready without Service by default",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      sandboxName,
						Namespace: sandboxNs,
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel:  nameHash,
							sandboxv1beta1.SandboxAdoptableLabel: "true",
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
						NodeName:   "node-2",
					},
					Status: corev1.PodStatus{
						PodIPs: []corev1.PodIP{{IP: "10.244.0.5"}},
						Phase:  corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{Type: corev1.PodScheduled, Status: corev1.ConditionTrue},
							{Type: corev1.PodReady, Status: corev1.ConditionTrue},
						},
					},
				},
			},
			sandboxSpec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
			}},
			},
			wantStatus: sandboxv1beta1.SandboxStatus{
				LabelSelector: sandboxv1beta1.SandboxNameHashLabel + "=" + nameHash + "," + sandboxv1beta1.SandboxUIDLabel + "=" + string(sandboxUID),
				PodIPs:        []string{"10.244.0.5"},
				NodeName:      "node-2",
				Conditions: []metav1.Condition{
					{
						Type:               "Suspended",
						Status:             "False",
						ObservedGeneration: 1,
						Reason:             "NotSuspended",
						Message:            "Sandbox is not suspended",
					},
					{
						Type:               "PodScheduled",
						Status:             "True",
						ObservedGeneration: 1,
						Reason:             sandboxv1beta1.SandboxReasonPodScheduled,
					},
					{
						Type:               "Ready",
						Status:             "True",
						ObservedGeneration: 1,
						Reason:             sandboxv1beta1.SandboxReasonDependenciesReady,
						Message:            "Pod is Ready",
					},
				},
			},
		},
		{
			name:           "sandbox expired with retain policy",
			reconcileCount: 2,
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
				},
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
				},
			},
			sandboxSpec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "test-container",
						},
					},
				},
			}}, Lifecycle: sandboxv1beta1.Lifecycle{
				ShutdownTime:   new(metav1.NewTime(time.Now().Add(-1 * time.Hour))),
				ShutdownPolicy: ptr.To(sandboxv1beta1.ShutdownPolicyRetain),
			},
			},
			wantStatus: sandboxv1beta1.SandboxStatus{
				Conditions: []metav1.Condition{
					{
						Type:               string(sandboxv1beta1.SandboxConditionReady),
						Status:             "False",
						ObservedGeneration: 1,
						Reason:             sandboxv1beta1.SandboxReasonExpired,
						Message:            "Sandbox has expired",
					},
					{
						Type:               string(sandboxv1beta1.SandboxConditionPodScheduled),
						Status:             metav1.ConditionFalse,
						ObservedGeneration: 1,
						Reason:             sandboxv1beta1.SandboxReasonExpired,
						Message:            "Sandbox has expired",
					},
				},
			},
			wantDeletedObjs: []client.Object{
				&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: sandboxName, Namespace: sandboxNs}},
				&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: sandboxName, Namespace: sandboxNs}},
			},
		},
		{
			name:           "sandbox expired with retain policy deletes adopted warm pool pod",
			reconcileCount: 2,
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "warmpool-abc-xyz",
						Namespace:       sandboxNs,
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
				},
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
				},
			},
			sandboxAnnotations: map[string]string{
				sandboxv1beta1.SandboxPodNameAnnotation: "warmpool-abc-xyz",
			},
			sandboxSpec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "test-container",
						},
					},
				},
			}}, Lifecycle: sandboxv1beta1.Lifecycle{
				ShutdownTime:   new(metav1.NewTime(time.Now().Add(-1 * time.Hour))),
				ShutdownPolicy: ptr.To(sandboxv1beta1.ShutdownPolicyRetain),
			},
			},
			wantStatus: sandboxv1beta1.SandboxStatus{
				Conditions: []metav1.Condition{
					{
						Type:               "Ready",
						Status:             "False",
						ObservedGeneration: 1,
						Reason:             "SandboxExpired",
						Message:            "Sandbox has expired",
					},
					{
						Type:               "PodScheduled",
						Status:             "False",
						ObservedGeneration: 1,
						Reason:             "SandboxExpired",
						Message:            "Sandbox has expired",
					},
				},
			},
			wantDeletedObjs: []client.Object{
				&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "warmpool-abc-xyz", Namespace: sandboxNs}},
				&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: sandboxName, Namespace: sandboxNs}},
			},
		},
		{
			name:           "sandbox expired with delete policy",
			reconcileCount: 2,
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
				},
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
				},
			},
			sandboxSpec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "test-container",
						},
					},
				},
			}}, Lifecycle: sandboxv1beta1.Lifecycle{
				ShutdownTime:   new(metav1.NewTime(time.Now().Add(-30 * time.Minute))),
				ShutdownPolicy: ptr.To(sandboxv1beta1.ShutdownPolicyDelete),
			},
			},
			wantDeletedObjs: []client.Object{
				&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: sandboxName, Namespace: sandboxNs}},
				&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: sandboxName, Namespace: sandboxNs}},
				&sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: sandboxName, Namespace: sandboxNs}},
			},
			expectSandboxDeleted: true,
		},
		{
			name:           "sandbox expired skips deletion of pod owned by different controller",
			reconcileCount: 2,
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      sandboxName,
						Namespace: sandboxNs,
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion:         "apps/v1",
								Kind:               "Deployment",
								Name:               "other-deployment",
								UID:                "other-uid",
								Controller:         new(true),
								BlockOwnerDeletion: new(true),
							},
						},
					},
				},
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
				},
			},
			sandboxSpec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
			}}, Lifecycle: sandboxv1beta1.Lifecycle{
				ShutdownTime:   new(metav1.NewTime(time.Now().Add(-1 * time.Hour))),
				ShutdownPolicy: ptr.To(sandboxv1beta1.ShutdownPolicyRetain),
			},
			},
			wantStatus: sandboxv1beta1.SandboxStatus{
				Conditions: []metav1.Condition{
					{
						Type:               "Ready",
						Status:             "False",
						ObservedGeneration: 1,
						Reason:             "SandboxExpired",
						Message:            "Sandbox has expired",
					},
					{
						Type:               "PodScheduled",
						Status:             "False",
						ObservedGeneration: 1,
						Reason:             "SandboxExpired",
						Message:            "Sandbox has expired",
					},
				},
			},
			// Pod should NOT be deleted (owned by other), Service SHOULD be deleted (owned by sandbox)
			wantDeletedObjs: []client.Object{
				&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: sandboxName, Namespace: sandboxNs}},
			},
			wantSurvivingObjs: []client.Object{
				&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: sandboxName, Namespace: sandboxNs}},
			},
		},
		{
			name:           "sandbox expired skips deletion of unowned pod",
			reconcileCount: 2,
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      sandboxName,
						Namespace: sandboxNs,
						// No owner references
					},
				},
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
				},
			},
			sandboxSpec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
			}}, Lifecycle: sandboxv1beta1.Lifecycle{
				ShutdownTime:   new(metav1.NewTime(time.Now().Add(-1 * time.Hour))),
				ShutdownPolicy: ptr.To(sandboxv1beta1.ShutdownPolicyRetain),
			},
			},
			wantStatus: sandboxv1beta1.SandboxStatus{
				Conditions: []metav1.Condition{
					{
						Type:               "Ready",
						Status:             "False",
						ObservedGeneration: 1,
						Reason:             "SandboxExpired",
						Message:            "Sandbox has expired",
					},
					{
						Type:               "PodScheduled",
						Status:             "False",
						ObservedGeneration: 1,
						Reason:             "SandboxExpired",
						Message:            "Sandbox has expired",
					},
				},
			},
			wantDeletedObjs: []client.Object{
				&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: sandboxName, Namespace: sandboxNs}},
			},
			wantSurvivingObjs: []client.Object{
				&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: sandboxName, Namespace: sandboxNs}},
			},
		},
		{
			name: "sandbox expired with no matching pod or service",
			sandboxSpec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
			}}, Lifecycle: sandboxv1beta1.Lifecycle{
				ShutdownTime:   new(metav1.NewTime(time.Now().Add(-1 * time.Hour))),
				ShutdownPolicy: ptr.To(sandboxv1beta1.ShutdownPolicyRetain),
			},
			},
			wantStatus: sandboxv1beta1.SandboxStatus{
				Conditions: []metav1.Condition{
					{
						Type:               "Ready",
						Status:             "False",
						ObservedGeneration: 1,
						Reason:             "SandboxExpired",
						Message:            "Sandbox has expired",
					},
					{
						Type:               "PodScheduled",
						Status:             "False",
						ObservedGeneration: 1,
						Reason:             "SandboxExpired",
						Message:            "Sandbox has expired",
					},
				},
			},
		},
		{
			// Regression: while the Pod is still terminating (kept alive here by a
			// finalizer), Suspended must be False/PodTerminating — not True — and
			// lastTransitionTime must not be stamped prematurely. This exercises the
			// real reconcilePod path (which the computeSuspendedCondition unit test
			// bypasses by forcing a non-nil pod).
			name: "suspend with a still-terminating pod reports Suspended=False/PodTerminating",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						Finalizers:      []string{"agents.x-k8s.io/test-hold"},
						Labels:          map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
				},
			},
			sandboxSpec: sandboxv1beta1.SandboxSpec{
				OperatingMode: sandboxv1beta1.SandboxOperatingModeSuspended,
				SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
					PodTemplate: sandboxv1beta1.PodTemplate{
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
					},
				},
			},
			wantStatus: sandboxv1beta1.SandboxStatus{
				LabelSelector: sandboxv1beta1.SandboxNameHashLabel + "=" + nameHash + "," + sandboxv1beta1.SandboxUIDLabel + "=" + string(sandboxUID),
				Conditions: []metav1.Condition{
					{
						Type:               "Suspended",
						Status:             "False",
						ObservedGeneration: 1,
						Reason:             "PodTerminating",
						Message:            "Pod is terminating. Sandbox is suspending",
					},
					{
						Type:               "PodScheduled",
						Status:             "Unknown",
						ObservedGeneration: 1,
						Reason:             sandboxv1beta1.SandboxReasonPodSchedulingUnknown,
						Message:            "Pod has not reported a PodScheduled condition yet",
					},
					{
						Type:               "Ready",
						Status:             "False",
						ObservedGeneration: 1,
						Reason:             sandboxv1beta1.SandboxReasonSuspended,
						Message:            "Sandbox is suspending",
					},
				},
			},
			wantSurvivingObjs: []client.Object{
				&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: sandboxName, Namespace: sandboxNs}},
			},
		},
		{
			name: "suspend with no pod reports Suspended=True/PodTerminated",
			sandboxSpec: sandboxv1beta1.SandboxSpec{
				OperatingMode: sandboxv1beta1.SandboxOperatingModeSuspended,
				SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
					PodTemplate: sandboxv1beta1.PodTemplate{
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
					},
				},
			},
			wantStatus: sandboxv1beta1.SandboxStatus{
				Conditions: []metav1.Condition{
					{
						Type:               "Suspended",
						Status:             "True",
						ObservedGeneration: 1,
						Reason:             "PodTerminated",
						Message:            "Pod has been terminated. Sandbox is suspended",
					},
					{
						Type:               "PodScheduled",
						Status:             "False",
						ObservedGeneration: 1,
						Reason:             sandboxv1beta1.SandboxReasonPodAbsent,
						Message:            "Sandbox has no backing Pod",
					},
					{
						Type:               "Ready",
						Status:             "False",
						ObservedGeneration: 1,
						Reason:             sandboxv1beta1.SandboxReasonSuspended,
						Message:            "Sandbox is suspended",
					},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			sb := &sandboxv1beta1.Sandbox{}
			sb.Name = sandboxName
			sb.Namespace = sandboxNs
			sb.UID = sandboxUID
			sb.Generation = 1
			if tc.deletionTimestamp != nil {
				sb.DeletionTimestamp = tc.deletionTimestamp
				sb.Finalizers = []string{"test-finalizer"}
			}
			sb.Spec = tc.sandboxSpec
			if tc.sandboxAnnotations != nil {
				sb.Annotations = tc.sandboxAnnotations
			}
			r := SandboxReconciler{
				Client:        newFakeClient(append(tc.initialObjs, sb)...),
				Scheme:        Scheme,
				Tracer:        asmetrics.NewNoOp(),
				ClusterDomain: "cluster.local",
			}

			reconcileCount := tc.reconcileCount
			if reconcileCount == 0 {
				reconcileCount = 1
			}
			var err error
			for range reconcileCount {
				_, err = r.Reconcile(t.Context(), ctrl.Request{
					NamespacedName: types.NamespacedName{
						Name:      sandboxName,
						Namespace: sandboxNs,
					},
				})
				require.NoError(t, err)
			}
			// Validate Sandbox status or deletion
			liveSandbox := &sandboxv1beta1.Sandbox{}
			err = r.Get(t.Context(), types.NamespacedName{Name: sandboxName, Namespace: sandboxNs}, liveSandbox)
			if tc.expectSandboxDeleted {
				require.True(t, k8serrors.IsNotFound(err))
			} else {
				require.NoError(t, err)
				opts := []cmp.Option{
					cmpopts.IgnoreFields(metav1.Condition{}, "LastTransitionTime"),
				}
				if diff := cmp.Diff(tc.wantStatus, liveSandbox.Status, opts...); diff != "" {
					t.Fatalf("unexpected sandbox status (-want,+got):\n%s", diff)
				}
			}
			// Validate the other objects from the "cluster" (fake client)
			for _, obj := range tc.wantObjs {
				liveObj := obj.DeepCopyObject().(client.Object)
				err = r.Get(t.Context(), types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}, liveObj)
				require.NoError(t, err)
				require.Equal(t, obj, liveObj)
			}
			for _, obj := range tc.wantDeletedObjs {
				liveObj := obj.DeepCopyObject().(client.Object)
				err = r.Get(t.Context(), types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}, liveObj)
				require.True(t, k8serrors.IsNotFound(err))
			}
			for _, obj := range tc.wantSurvivingObjs {
				liveObj := obj.DeepCopyObject().(client.Object)
				err = r.Get(t.Context(), types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}, liveObj)
				require.NoError(t, err, "expected object %q/%q to survive but it was deleted or not found",
					obj.GetNamespace(), obj.GetName())
			}
		})
	}
}

func TestReconcilePod(t *testing.T) {
	sandboxName := "sandbox-name"
	sandboxNs := "sandbox-ns"
	nameHash := "name-hash"
	// Resource names can be 253 characters, well past the 63 character label value limit.
	longClaimName := strings.Repeat("c", 253)
	sandboxObj := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sandboxName,
			Namespace: sandboxNs,
			UID:       sandboxUID,
		},
		Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name: "test-container",
					},
				},
			},
			ObjectMeta: sandboxv1beta1.PodMetadata{
				Labels: map[string]string{
					"custom-label": "label-val",
				},
				Annotations: map[string]string{
					"custom-annotation": "anno-val",
				},
			},
		}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
		},
	}
	testCases := []struct {
		name                   string
		initialObjs            []runtime.Object
		sandbox                *sandboxv1beta1.Sandbox
		wantPod                *corev1.Pod
		expectErr              bool
		wantSandboxAnnotations map[string]string
		wantPodSurvives        string // if set, verify this pod still exists after reconcile
		// wantPodDeleting: reconcilePod is expected to return a still-terminating Pod
		// (non-nil) and the Pod should exist in the cluster with a DeletionTimestamp set.
		// Used for the suspend path, where the Pod is deleted but not yet gone.
		wantPodDeleting bool
	}{
		{
			name: "updates label and owner reference if Pod already exists",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxAdoptableLabel: "true",
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name: "foo",
							},
						},
					},
				},
			},
			sandbox: sandboxObj,
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:       string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel:  nameHash,
						"custom-label":                       "label-val",
						sandboxv1beta1.SandboxAdoptableLabel: "true",
					},
					Annotations: map[string]string{
						"custom-annotation":                      "anno-val",
						"agents.x-k8s.io/propagated-labels":      "custom-label",
						"agents.x-k8s.io/propagated-annotations": "custom-annotation",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "foo",
						},
					},
				},
			},
			// Reconciling an existing pod must not write the pod name annotation on the Sandbox as it is no longer written by the controller.
			wantSandboxAnnotations: map[string]string{},
		},
		{
			name: "persists owner reference when adopting unowned pod whose labels are already correct",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel:  nameHash,
							"custom-label":                       "label-val",
							sandboxv1beta1.SandboxAdoptableLabel: "true",
						},
						Annotations: map[string]string{
							"custom-annotation":                      "anno-val",
							"agents.x-k8s.io/propagated-labels":      "custom-label",
							"agents.x-k8s.io/propagated-annotations": "custom-annotation",
						},
						// No OwnerReferences : simulates a pre-created pod whose
						// labels/annotations already match the sandbox spec exactly.
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
				},
			},
			sandbox: sandboxObj,
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:       string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel:  nameHash,
						"custom-label":                       "label-val",
						sandboxv1beta1.SandboxAdoptableLabel: "true",
					},
					Annotations: map[string]string{
						"custom-annotation":                      "anno-val",
						"agents.x-k8s.io/propagated-labels":      "custom-label",
						"agents.x-k8s.io/propagated-annotations": "custom-annotation",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
			},
		},
		{
			name: "adopts unowned pod carrying legacy tracking label when adoptable label is absent",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
							"custom-label":                      "label-val",
						},
						Annotations: map[string]string{
							"custom-annotation":                      "anno-val",
							"agents.x-k8s.io/propagated-labels":      "custom-label",
							"agents.x-k8s.io/propagated-annotations": "custom-annotation",
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
				},
			},
			sandbox: sandboxObj,
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
						"custom-label":                      "label-val",
					},
					Annotations: map[string]string{
						"custom-annotation":                      "anno-val",
						"agents.x-k8s.io/propagated-labels":      "custom-label",
						"agents.x-k8s.io/propagated-annotations": "custom-annotation",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
			},
		},
		{
			name:    "reconcilePod creates a new Pod",
			sandbox: sandboxObj,
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
						"custom-label":                      "label-val",
					},
					Annotations: map[string]string{
						"custom-annotation":                      "anno-val",
						"agents.x-k8s.io/propagated-labels":      "custom-label",
						"agents.x-k8s.io/propagated-annotations": "custom-annotation",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "test-container",
						},
					},
				},
			},
			// Reconciling a new pod must not write the pod name annotation on the Sandbox as it is no longer written by the controller.
			wantSandboxAnnotations: map[string]string{},
		},
		{
			name: "drops user-supplied system-reserved labels and annotations to prevent hijacking",
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
					ObjectMeta: sandboxv1beta1.PodMetadata{
						Labels: map[string]string{
							// Attacker attempts to hijack another Sandbox's routing label
							// and to spoof an extensions-prefixed system label.
							sandboxv1beta1.SandboxNameHashLabel:          "malicious-hijacked-hash",
							extensionsv1beta1.SandboxIDLabel:             "malicious-claim-uid",
							"extensions.agents.x-k8s.io/warm-pool-spoof": "evil",
							"custom-label": "label-val",
						},
						Annotations: map[string]string{
							"agents.x-k8s.io/pod-name":       "malicious-pod-name",
							asmetrics.TraceContextAnnotation: "spoofed-trace",
							"custom-annotation":              "anno-val",
						},
					},
				}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel: string(sandboxUID),
						// System label is set by the controller, not the attacker's value.
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
						"custom-label":                      "label-val",
					},
					Annotations: map[string]string{
						"custom-annotation":                      "anno-val",
						"agents.x-k8s.io/propagated-labels":      "custom-label",
						"agents.x-k8s.io/propagated-annotations": "custom-annotation",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
			},
		},
		{
			name: "scrubs stale system labels/annotations recorded by an older controller",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
							"custom-label":                      "label-val",
							// A system label an older controller propagated and recorded.
							"agents.x-k8s.io/evil": "x",
						},
						Annotations: map[string]string{
							"custom-annotation": "anno-val",
							// Older controller recorded system keys in the propagated lists.
							"agents.x-k8s.io/propagated-labels":      "custom-label,agents.x-k8s.io/evil",
							"agents.x-k8s.io/propagated-annotations": "custom-annotation,agents.x-k8s.io/pod-name,opentelemetry.io/trace-context",
							"agents.x-k8s.io/pod-name":               "leftover",
							asmetrics.TraceContextAnnotation:         "spoofed-trace",
						},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
				},
			},
			sandbox: sandboxObj,
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
						"custom-label":                      "label-val",
					},
					Annotations: map[string]string{
						"custom-annotation":                      "anno-val",
						"agents.x-k8s.io/propagated-labels":      "custom-label",
						"agents.x-k8s.io/propagated-annotations": "custom-annotation",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
			},
		},
		{
			name: "does not propagate system labels from Sandbox metadata to Pod",
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					Labels: map[string]string{
						sandboxv1beta1.SandboxWarmPoolLabel: "pool-hash",
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
					ObjectMeta: sandboxv1beta1.PodMetadata{Labels: map[string]string{"custom-label": "label-val"}},
				}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
						"custom-label":                      "label-val",
					},
					Annotations: map[string]string{
						"agents.x-k8s.io/propagated-labels": "custom-label",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
			},
		},
		{
			name: "does not propagate system labels from Sandbox PodTemplate to Pod",
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
					ObjectMeta: sandboxv1beta1.PodMetadata{
						Labels: map[string]string{
							"custom-label":                      "label-val",
							sandboxv1beta1.SandboxWarmPoolLabel: "pool-hash",
						},
					},
				}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
						"custom-label":                      "label-val",
					},
					Annotations: map[string]string{
						"agents.x-k8s.io/propagated-labels": "custom-label",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
			},
		},
		{
			name: "does not propagate template-ref-hash from Sandbox metadata to Pod",
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					Labels: map[string]string{
						sandboxv1beta1.SandboxTemplateRefHashLabel: "da1fd924",
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
					ObjectMeta: sandboxv1beta1.PodMetadata{Labels: map[string]string{"custom-label": "label-val"}},
				}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
						"custom-label":                      "label-val",
					},
					Annotations: map[string]string{
						"agents.x-k8s.io/propagated-labels": "custom-label",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
			},
		},
		{
			name: "propagates warm pool label from Sandbox owner reference to Pod",
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					Labels: map[string]string{
						sandboxv1beta1.SandboxWarmPoolLabel: NameHash("my-warm-pool"),
					},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: extensionsv1beta1.GroupVersion.String(),
							Kind:       extensionsv1beta1.SandboxWarmPoolKind,
							Name:       "my-warm-pool",
							UID:        "pool-uid",
							Controller: new(true),
						},
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
					ObjectMeta: sandboxv1beta1.PodMetadata{Labels: map[string]string{"custom-label": "label-val"}},
				}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
						sandboxv1beta1.SandboxWarmPoolLabel: NameHash("my-warm-pool"),
						"custom-label":                      "label-val",
					},
					Annotations: map[string]string{
						"agents.x-k8s.io/propagated-labels": "custom-label",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
			},
		},
		{
			name: "removes warm pool label from Pod when Sandbox is no longer owned by SandboxWarmPool",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel:  nameHash,
							sandboxv1beta1.SandboxWarmPoolLabel:  "pool-hash",
							"custom-label":                       "label-val",
							sandboxv1beta1.SandboxAdoptableLabel: "true",
						},
						Annotations: map[string]string{
							"agents.x-k8s.io/propagated-labels": "custom-label",
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
					ObjectMeta: sandboxv1beta1.PodMetadata{Labels: map[string]string{"custom-label": "label-val"}},
				}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:       string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel:  nameHash,
						"custom-label":                       "label-val",
						sandboxv1beta1.SandboxAdoptableLabel: "true",
					},
					Annotations: map[string]string{
						"agents.x-k8s.io/propagated-labels": "custom-label",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
			},
		},
		{
			name: "adds warm pool label to existing Pod when Sandbox is owned by SandboxWarmPool",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel:  nameHash,
							"custom-label":                       "label-val",
							sandboxv1beta1.SandboxAdoptableLabel: "true",
						},
						Annotations: map[string]string{
							"agents.x-k8s.io/propagated-labels": "custom-label",
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					Labels: map[string]string{
						sandboxv1beta1.SandboxWarmPoolLabel: NameHash("my-warm-pool"),
					},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: extensionsv1beta1.GroupVersion.String(),
							Kind:       extensionsv1beta1.SandboxWarmPoolKind,
							Name:       "my-warm-pool",
							UID:        "pool-uid",
							Controller: new(true),
						},
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
					ObjectMeta: sandboxv1beta1.PodMetadata{Labels: map[string]string{"custom-label": "label-val"}},
				}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:       string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel:  nameHash,
						sandboxv1beta1.SandboxWarmPoolLabel:  NameHash("my-warm-pool"),
						"custom-label":                       "label-val",
						sandboxv1beta1.SandboxAdoptableLabel: "true",
					},
					Annotations: map[string]string{
						"agents.x-k8s.io/propagated-labels": "custom-label",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
			},
		},
		{
			name: "propagates template-ref-hash label from Sandbox labels to new Pod",
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					Labels: map[string]string{
						sandboxv1beta1.SandboxTemplateRefHashLabel: "da1fd924",
					},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: extensionsv1beta1.GroupVersion.String(),
							Kind:       extensionsv1beta1.SandboxClaimKind,
							Name:       "my-claim",
							UID:        "claim-uid",
							Controller: new(true),
						},
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
					ObjectMeta: sandboxv1beta1.PodMetadata{Labels: map[string]string{"custom-label": "label-val"}},
				}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:             string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel:        nameHash,
						"custom-label":                             "label-val",
						sandboxv1beta1.SandboxTemplateRefHashLabel: "da1fd924",
					},
					Annotations: map[string]string{
						"agents.x-k8s.io/propagated-labels":          "custom-label",
						extensionsv1beta1.SandboxClaimNameAnnotation: "my-claim",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
			},
		},
		{
			name: "adds template-ref-hash label to existing Pod during reconciliation",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
							"custom-label":                      "label-val",
						},
						Annotations: map[string]string{
							"agents.x-k8s.io/propagated-labels": "custom-label",
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					Labels: map[string]string{
						sandboxv1beta1.SandboxTemplateRefHashLabel: "da1fd924",
					},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: extensionsv1beta1.GroupVersion.String(),
							Kind:       extensionsv1beta1.SandboxClaimKind,
							Name:       "my-claim",
							UID:        "claim-uid",
							Controller: new(true),
						},
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
					ObjectMeta: sandboxv1beta1.PodMetadata{Labels: map[string]string{"custom-label": "label-val"}},
				}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:             string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel:        nameHash,
						"custom-label":                             "label-val",
						sandboxv1beta1.SandboxTemplateRefHashLabel: "da1fd924",
					},
					Annotations: map[string]string{
						"agents.x-k8s.io/propagated-labels":          "custom-label",
						extensionsv1beta1.SandboxClaimNameAnnotation: "my-claim",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
			},
		},
		{
			name: "propagates claim UID label from Sandbox labels to new Pod",
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					Labels: map[string]string{
						extensionsv1beta1.SandboxIDLabel: "claim-uid",
					},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: extensionsv1beta1.GroupVersion.String(),
							Kind:       extensionsv1beta1.SandboxClaimKind,
							Name:       "my-claim",
							UID:        "claim-uid",
							Controller: new(true),
						},
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
					ObjectMeta: sandboxv1beta1.PodMetadata{Labels: map[string]string{"custom-label": "label-val"}},
				}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
						"custom-label":                      "label-val",
						extensionsv1beta1.SandboxIDLabel:    "claim-uid",
					},
					Annotations: map[string]string{
						"agents.x-k8s.io/propagated-labels":          "custom-label",
						extensionsv1beta1.SandboxClaimNameAnnotation: "my-claim",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
			},
			wantSandboxAnnotations: map[string]string{},
		},
		{
			name: "adds claim UID label to existing Pod during reconciliation",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
							"custom-label":                      "label-val",
						},
						Annotations: map[string]string{
							"agents.x-k8s.io/propagated-labels": "custom-label",
						},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					Labels: map[string]string{
						extensionsv1beta1.SandboxIDLabel: "claim-uid",
					},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: extensionsv1beta1.GroupVersion.String(),
							Kind:       extensionsv1beta1.SandboxClaimKind,
							Name:       "my-claim",
							UID:        "claim-uid",
							Controller: new(true),
						},
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
					ObjectMeta: sandboxv1beta1.PodMetadata{Labels: map[string]string{"custom-label": "label-val"}},
				}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
						"custom-label":                      "label-val",
						extensionsv1beta1.SandboxIDLabel:    "claim-uid",
					},
					Annotations: map[string]string{
						"agents.x-k8s.io/propagated-labels":          "custom-label",
						extensionsv1beta1.SandboxClaimNameAnnotation: "my-claim",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
			},
			wantSandboxAnnotations: map[string]string{},
		},
		{
			name: "both warm-pool-sandbox and template-ref-hash coexist on Pod",
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					Labels: map[string]string{
						sandboxv1beta1.SandboxWarmPoolLabel:        NameHash("my-warm-pool"),
						sandboxv1beta1.SandboxTemplateRefHashLabel: "da1fd924",
					},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: extensionsv1beta1.GroupVersion.String(),
							Kind:       extensionsv1beta1.SandboxWarmPoolKind,
							Name:       "my-warm-pool",
							UID:        "pool-uid",
							Controller: new(true),
						},
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
					ObjectMeta: sandboxv1beta1.PodMetadata{Labels: map[string]string{"custom-label": "label-val"}},
				}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:             string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel:        nameHash,
						"custom-label":                             "label-val",
						sandboxv1beta1.SandboxWarmPoolLabel:        NameHash("my-warm-pool"),
						sandboxv1beta1.SandboxTemplateRefHashLabel: "da1fd924",
					},
					Annotations: map[string]string{
						"agents.x-k8s.io/propagated-labels": "custom-label",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
			},
		},
		{
			name: "removes template-ref-hash label from Pod when Sandbox is not owned by extensions controller",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel:        nameHash,
							"custom-label":                             "label-val",
							sandboxv1beta1.SandboxTemplateRefHashLabel: "da1fd924",
						},
						Annotations: map[string]string{
							"agents.x-k8s.io/propagated-labels": "custom-label",
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
					ObjectMeta: sandboxv1beta1.PodMetadata{Labels: map[string]string{"custom-label": "label-val"}},
				}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
						"custom-label":                      "label-val",
					},
					Annotations: map[string]string{
						"agents.x-k8s.io/propagated-labels": "custom-label",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
			},
		},
		{
			name: "removes template-ref-hash label from Pod when absent from Sandbox labels but still extensions-owned",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel:        nameHash,
							"custom-label":                             "label-val",
							sandboxv1beta1.SandboxTemplateRefHashLabel: "da1fd924",
						},
						Annotations: map[string]string{
							"agents.x-k8s.io/propagated-labels": "custom-label",
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: extensionsv1beta1.GroupVersion.String(),
							Kind:       extensionsv1beta1.SandboxClaimKind,
							Name:       "my-claim",
							UID:        "claim-uid",
							Controller: new(true),
						},
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
					ObjectMeta: sandboxv1beta1.PodMetadata{Labels: map[string]string{"custom-label": "label-val"}},
				}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
						"custom-label":                      "label-val",
					},
					Annotations: map[string]string{
						"agents.x-k8s.io/propagated-labels":          "custom-label",
						extensionsv1beta1.SandboxClaimNameAnnotation: "my-claim",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
			},
		},
		{
			name: "sets full claim name annotation on new Pod and ignores a template value for it",
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: extensionsv1beta1.GroupVersion.String(),
							Kind:       extensionsv1beta1.SandboxClaimKind,
							Name:       longClaimName,
							UID:        "claim-uid",
							Controller: new(true),
						},
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
					ObjectMeta: sandboxv1beta1.PodMetadata{Annotations: map[string]string{
						"custom-annotation":                          "anno-val",
						extensionsv1beta1.SandboxClaimNameAnnotation: "spoofed",
					}},
				}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					Labels: map[string]string{
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
						sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
					},
					Annotations: map[string]string{
						"custom-annotation":                          "anno-val",
						"agents.x-k8s.io/propagated-annotations":     "custom-annotation",
						extensionsv1beta1.SandboxClaimNameAnnotation: longClaimName,
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
			},
		},
		{
			name: "replaces a stale claim name annotation on existing Pod",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels:          map[string]string{"agents.x-k8s.io/sandbox-name-hash": nameHash},
						Annotations:     map[string]string{extensionsv1beta1.SandboxClaimNameAnnotation: "old-claim"},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: extensionsv1beta1.GroupVersion.String(),
							Kind:       extensionsv1beta1.SandboxClaimKind,
							Name:       "my-claim",
							UID:        "claim-uid",
							Controller: new(true),
						},
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
				}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
						sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
					},
					Annotations:     map[string]string{extensionsv1beta1.SandboxClaimNameAnnotation: "my-claim"},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
			},
		},
		{
			name: "removes claim name annotation from existing Pod when a warm pool owns the Sandbox",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels:          map[string]string{"agents.x-k8s.io/sandbox-name-hash": nameHash},
						Annotations: map[string]string{
							"custom-annotation":                          "anno-val",
							"agents.x-k8s.io/propagated-annotations":     "custom-annotation",
							extensionsv1beta1.SandboxClaimNameAnnotation: "my-claim",
						},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: extensionsv1beta1.GroupVersion.String(),
							Kind:       extensionsv1beta1.SandboxWarmPoolKind,
							Name:       "my-warm-pool",
							UID:        "pool-uid",
							Controller: new(true),
						},
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
					ObjectMeta: sandboxv1beta1.PodMetadata{Annotations: map[string]string{"custom-annotation": "anno-val"}},
				}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
						sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
					},
					Annotations: map[string]string{
						"custom-annotation":                      "anno-val",
						"agents.x-k8s.io/propagated-annotations": "custom-annotation",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
			},
		},
		{
			// Suspend deletes the owned Pod but keeps reporting it (as terminating)
			// until it is actually gone. The finalizer keeps the fake-client Pod alive
			// with a DeletionTimestamp after Delete, mimicking a real termination grace
			// period; reconcilePod returns the (still-present) Pod so the Suspended
			// condition can report PodTerminating.
			name: "marks owned pod for deletion when mode is Suspended (still terminating)",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Finalizers:      []string{"agents.x-k8s.io/test-hold"},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
				},
				Spec: sandboxv1beta1.SandboxSpec{
					OperatingMode: sandboxv1beta1.SandboxOperatingModeSuspended,
				},
			},
			wantPodDeleting: true,
		},
		{
			name: "no-op if mode is Suspended and pod does not exist",
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					UID:       sandboxUID,
					Name:      sandboxName,
					Namespace: sandboxNs,
				},
				Spec: sandboxv1beta1.SandboxSpec{
					OperatingMode: sandboxv1beta1.SandboxOperatingModeSuspended,
				},
			},
			wantPod: nil,
		},
		{
			name: "adopts existing pod via annotation - pod gets label and owner reference",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "adopted-pod-name",
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxAdoptableLabel: "true",
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name: "existing-container",
							},
						},
					},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					Annotations: map[string]string{
						sandboxv1beta1.SandboxPodNameAnnotation: "adopted-pod-name",
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name: "test-container",
							},
						},
					},
				}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "adopted-pod-name",
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:       string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel:  nameHash,
						sandboxv1beta1.SandboxAdoptableLabel: "true",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "existing-container",
						},
					},
				},
			},
			expectErr: false,
		},
		{
			name: "refuses to modify pod owned by a different controller",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						// Add a controller reference to a different controller
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion:         "apps/v1",
								Kind:               "Deployment",
								Name:               "some-other-controller",
								UID:                "some-other-uid",
								Controller:         new(true),
								BlockOwnerDeletion: new(true),
							},
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name: "foo",
							},
						},
					},
				},
			},
			sandbox:   sandboxObj,
			wantPod:   nil,
			expectErr: true,
		},
		{
			name: "refuses to delete annotated pod owned by a different controller",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "victim-pod",
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion:         "apps/v1",
								Kind:               "Deployment",
								Name:               "other-deployment",
								UID:                "other-uid",
								Controller:         new(true),
								BlockOwnerDeletion: new(true),
							},
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "c"}},
					},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					UID:       sandboxUID,
					Name:      sandboxName,
					Namespace: sandboxNs,
					Annotations: map[string]string{
						sandboxv1beta1.SandboxPodNameAnnotation: "victim-pod",
						"other-annotation":                      "keep-me",
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{
					OperatingMode: sandboxv1beta1.SandboxOperatingModeSuspended,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "victim-pod",
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion:         "apps/v1",
							Kind:               "Deployment",
							Name:               "other-deployment",
							UID:                "other-uid",
							Controller:         new(true),
							BlockOwnerDeletion: new(true),
						},
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "c"}},
				},
			},
			expectErr:              false,
			wantSandboxAnnotations: map[string]string{"other-annotation": "keep-me"},
			wantPodSurvives:        "victim-pod",
		},
		{
			name: "refuses to delete annotated pod with no controller reference",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "unowned-pod",
						Namespace:       sandboxNs,
						ResourceVersion: "1",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "c"}},
					},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					UID:       sandboxUID,
					Name:      sandboxName,
					Namespace: sandboxNs,
					Annotations: map[string]string{
						sandboxv1beta1.SandboxPodNameAnnotation: "unowned-pod",
						"other-annotation":                      "keep-me",
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{
					OperatingMode: sandboxv1beta1.SandboxOperatingModeSuspended,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "unowned-pod",
					Namespace:       sandboxNs,
					ResourceVersion: "1",
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "c"}},
				},
			},
			expectErr:              false,
			wantSandboxAnnotations: map[string]string{"other-annotation": "keep-me"},
			wantPodSurvives:        "unowned-pod",
		},
		{
			name: "deletes annotated pod owned by this sandbox",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "owned-pod",
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Finalizers:      []string{"agents.x-k8s.io/test-hold"},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "c"}},
					},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					Annotations: map[string]string{
						sandboxv1beta1.SandboxPodNameAnnotation: "owned-pod",
						"other-annotation":                      "keep-me",
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{
					OperatingMode: sandboxv1beta1.SandboxOperatingModeSuspended,
				},
			},
			wantPodDeleting: true,
			expectErr:       false,
			wantSandboxAnnotations: map[string]string{
				"other-annotation":                      "keep-me",
				sandboxv1beta1.SandboxPodNameAnnotation: "owned-pod",
			},
		},
		{
			name: "refuses to adopt annotated pod owned by a different controller",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "foreign-pod",
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion:         "apps/v1",
								Kind:               "Deployment",
								Name:               "other-deployment",
								UID:                "other-uid",
								Controller:         new(true),
								BlockOwnerDeletion: new(true),
							},
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "c"}},
					},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					UID:       sandboxUID,
					Name:      sandboxName,
					Namespace: sandboxNs,
					Annotations: map[string]string{
						sandboxv1beta1.SandboxPodNameAnnotation: "foreign-pod",
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
				}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod:                nil,
			expectErr:              true,
			wantSandboxAnnotations: map[string]string{},
		},
		{
			name: "refuses to delete unowned annotated pod and removes annotation when mode is Suspended",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "annotated-pod-name",
						Namespace:       sandboxNs,
						ResourceVersion: "1",
					},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					UID:       sandboxUID,
					Name:      sandboxName,
					Namespace: sandboxNs,
					Annotations: map[string]string{
						sandboxv1beta1.SandboxPodNameAnnotation: "annotated-pod-name",
						"other-annotation":                      "other-value",
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{
					OperatingMode: sandboxv1beta1.SandboxOperatingModeSuspended,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "annotated-pod-name",
					Namespace:       sandboxNs,
					ResourceVersion: "1",
				},
			},
			expectErr:              false,
			wantSandboxAnnotations: map[string]string{"other-annotation": "other-value"},
			wantPodSurvives:        "annotated-pod-name",
		},
		{
			name: "reconcilePod deletes label and annotation removed from sandbox",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
							"remove-label":                      "value",
							"keep-label":                        "value",
							"agents.x-k8s.io/system-label":      "value",
						},
						Annotations: map[string]string{
							"remove-annotation":                      "value",
							"keep-annotation":                        "value",
							"kubernetes.io/system-annotation":        "value",
							"agents.x-k8s.io/propagated-labels":      "remove-label,keep-label",
							"agents.x-k8s.io/propagated-annotations": "remove-annotation,keep-annotation",
						},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					ObjectMeta: sandboxv1beta1.PodMetadata{
						Labels: map[string]string{
							"keep-label": "value",
						},
						Annotations: map[string]string{
							"keep-annotation": "value",
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
				}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
						"keep-label":                        "value",
						"agents.x-k8s.io/system-label":      "value",
					},
					Annotations: map[string]string{
						"keep-annotation":                        "value",
						"kubernetes.io/system-annotation":        "value",
						"agents.x-k8s.io/propagated-labels":      "keep-label",
						"agents.x-k8s.io/propagated-annotations": "keep-annotation",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
			},
		},
		{
			name: "refuses to adopt unowned pod that lacks pool authorization label",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "adopted-pod-name",
						Namespace:       sandboxNs,
						ResourceVersion: "1",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "existing-container"}},
					},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					Annotations: map[string]string{
						sandboxv1beta1.SandboxPodNameAnnotation: "adopted-pod-name",
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
				}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod:                nil,
			expectErr:              true,
			wantSandboxAnnotations: map[string]string{sandboxv1beta1.SandboxPodNameAnnotation: "adopted-pod-name"},
		},
		{
			name:        "propagates and normalizes created-by label value go-client",
			initialObjs: []runtime.Object{},
			sandbox: func() *sandboxv1beta1.Sandbox {
				sb := sandboxObj.DeepCopy()
				sb.Labels = map[string]string{
					sandboxv1beta1.CreatedByLabel: "go-client",
				}
				return sb
			}(),
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
						"custom-label":                      "label-val",
						sandboxv1beta1.CreatedByLabel:       "go-client",
					},
					Annotations: map[string]string{
						"custom-annotation":                      "anno-val",
						"agents.x-k8s.io/propagated-labels":      "custom-label",
						"agents.x-k8s.io/propagated-annotations": "custom-annotation",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
			},
		},
		{
			name:        "normalizes invalid created-by label to unknown",
			initialObjs: []runtime.Object{},
			sandbox: func() *sandboxv1beta1.Sandbox {
				sb := sandboxObj.DeepCopy()
				sb.Labels = map[string]string{
					sandboxv1beta1.CreatedByLabel: "invalid-user-value-which-is-too-long-or-custom",
				}
				return sb
			}(),
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
						"custom-label":                      "label-val",
						sandboxv1beta1.CreatedByLabel:       "unknown",
					},
					Annotations: map[string]string{
						"custom-annotation":                      "anno-val",
						"agents.x-k8s.io/propagated-labels":      "custom-label",
						"agents.x-k8s.io/propagated-annotations": "custom-annotation",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
			},
		},
		{
			name: "updates and normalizes created-by label on existing Pod",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel:  nameHash,
							"custom-label":                       "label-val",
							sandboxv1beta1.SandboxAdoptableLabel: "true",
							sandboxv1beta1.CreatedByLabel:        "controller",
						},
						Annotations: map[string]string{
							"custom-annotation":                      "anno-val",
							"agents.x-k8s.io/propagated-labels":      "custom-label",
							"agents.x-k8s.io/propagated-annotations": "custom-annotation",
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
				},
			},
			sandbox: func() *sandboxv1beta1.Sandbox {
				sb := sandboxObj.DeepCopy()
				sb.Labels = map[string]string{
					sandboxv1beta1.CreatedByLabel: "python-client",
				}
				return sb
			}(),
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:       string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel:  nameHash,
						"custom-label":                       "label-val",
						sandboxv1beta1.SandboxAdoptableLabel: "true",
						sandboxv1beta1.CreatedByLabel:        "python-client",
					},
					Annotations: map[string]string{
						"custom-annotation":                      "anno-val",
						"agents.x-k8s.io/propagated-labels":      "custom-label",
						"agents.x-k8s.io/propagated-annotations": "custom-annotation",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
			},
		},
		{
			name: "removes created-by label from existing Pod when Sandbox lacks it",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel:  nameHash,
							"custom-label":                       "label-val",
							sandboxv1beta1.SandboxAdoptableLabel: "true",
							sandboxv1beta1.CreatedByLabel:        "go-client",
						},
						Annotations: map[string]string{
							"custom-annotation":                      "anno-val",
							"agents.x-k8s.io/propagated-labels":      "custom-label",
							"agents.x-k8s.io/propagated-annotations": "custom-annotation",
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
				},
			},
			sandbox: sandboxObj,
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:       string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel:  nameHash,
						"custom-label":                       "label-val",
						sandboxv1beta1.SandboxAdoptableLabel: "true",
					},
					Annotations: map[string]string{
						"custom-annotation":                      "anno-val",
						"agents.x-k8s.io/propagated-labels":      "custom-label",
						"agents.x-k8s.io/propagated-annotations": "custom-annotation",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
			},
		},
		{
			name: "Failed pod with default Retain policy is retained",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
						},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
					Status: corev1.PodStatus{Phase: corev1.PodFailed},
				},
			},
			sandbox: sandboxObj,
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
						"custom-label":                      "label-val",
					},
					Annotations: map[string]string{
						"custom-annotation":                      "anno-val",
						"agents.x-k8s.io/propagated-labels":      "custom-label",
						"agents.x-k8s.io/propagated-annotations": "custom-annotation",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
				Status: corev1.PodStatus{Phase: corev1.PodFailed},
			},
		},
		{
			name: "Failed pod with Recreate policy is deleted and annotation cleared",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
						},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
					Status: corev1.PodStatus{Phase: corev1.PodFailed},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					Annotations: map[string]string{
						sandboxv1beta1.SandboxPodNameAnnotation: sandboxName,
						"other-annotation":                      "keep-me",
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
					FailedPodPolicy: sandboxv1beta1.FailedPodPolicyRecreate,
					PodTemplate: sandboxv1beta1.PodTemplate{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "test-container"}},
						},
					}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod: nil,
			wantSandboxAnnotations: map[string]string{
				"other-annotation": "keep-me",
			},
		},
		{
			name: "Failed pod already being deleted for Recreate clears annotation without deleting again",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:              sandboxName,
						Namespace:         sandboxNs,
						ResourceVersion:   "1",
						DeletionTimestamp: new(metav1.NewTime(time.Now())),
						Finalizers:        []string{"test-finalizer"},
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
						},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
					Status: corev1.PodStatus{Phase: corev1.PodFailed},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					Annotations: map[string]string{
						sandboxv1beta1.SandboxPodNameAnnotation: sandboxName,
						"other-annotation":                      "keep-me",
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
					FailedPodPolicy: sandboxv1beta1.FailedPodPolicyRecreate,
					PodTemplate: sandboxv1beta1.PodTemplate{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "test-container"}},
						},
					}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod:         nil,
			wantPodSurvives: sandboxName,
			wantSandboxAnnotations: map[string]string{
				"other-annotation": "keep-me",
			},
		},
		{
			name: "Failed pod with Recreate policy owned by another controller is not deleted",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion:         "apps/v1",
								Kind:               "Deployment",
								Name:               "other-deployment",
								UID:                "other-uid",
								Controller:         new(true),
								BlockOwnerDeletion: new(true),
							},
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
					Status: corev1.PodStatus{Phase: corev1.PodFailed},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					Annotations: map[string]string{
						sandboxv1beta1.SandboxPodNameAnnotation: sandboxName,
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
					FailedPodPolicy: sandboxv1beta1.FailedPodPolicyRecreate,
					PodTemplate: sandboxv1beta1.PodTemplate{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "test-container"}},
						},
					}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod:                nil,
			expectErr:              true,
			wantPodSurvives:        sandboxName,
			wantSandboxAnnotations: map[string]string{
				// owned-by-other path clears the pod-name annotation
			},
		},
		{
			name: "Succeeded pod with Recreate policy is retained",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
						},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
					Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
					FailedPodPolicy: sandboxv1beta1.FailedPodPolicyRecreate,
					PodTemplate: sandboxv1beta1.PodTemplate{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "test-container"}},
						},
						ObjectMeta: sandboxv1beta1.PodMetadata{
							Labels: map[string]string{
								"custom-label": "label-val",
							},
							Annotations: map[string]string{
								"custom-annotation": "anno-val",
							},
						},
					}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxUIDLabel:      string(sandboxUID),
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
						"custom-label":                      "label-val",
					},
					Annotations: map[string]string{
						"custom-annotation":                      "anno-val",
						"agents.x-k8s.io/propagated-labels":      "custom-label",
						"agents.x-k8s.io/propagated-annotations": "custom-annotation",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
				Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
			},
		},
		{
			// Suspended is evaluated before FailedPodPolicy, so a Failed pod
			// under Recreate still takes the suspend delete path: the pod is
			// marked for deletion and returned (annotation kept) rather than
			// being cleared for recreate.
			name: "Failed pod with Recreate policy while Suspended uses suspend delete path",
			initialObjs: []runtime.Object{
				&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Finalizers:      []string{"agents.x-k8s.io/test-hold"},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Status: corev1.PodStatus{Phase: corev1.PodFailed},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					Annotations: map[string]string{
						sandboxv1beta1.SandboxPodNameAnnotation: sandboxName,
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{
					SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{FailedPodPolicy: sandboxv1beta1.FailedPodPolicyRecreate},
					OperatingMode:    sandboxv1beta1.SandboxOperatingModeSuspended,
				},
			},
			wantPodDeleting: true,
			wantSandboxAnnotations: map[string]string{
				sandboxv1beta1.SandboxPodNameAnnotation: sandboxName,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			sandbox := tc.sandbox.DeepCopy()

			r := SandboxReconciler{
				Client:        newFakeClient(append(tc.initialObjs, sandbox)...),
				Scheme:        Scheme,
				Tracer:        asmetrics.NewNoOp(),
				ClusterDomain: "cluster.local",
			}

			pod, _, err := r.reconcilePod(t.Context(), sandbox, nameHash, nil)
			if tc.expectErr {
				require.Error(t, err)
				// Verify that any initially unowned Pod remains unowned (never adopted)
				for _, obj := range tc.initialObjs {
					if initialPod, ok := obj.(*corev1.Pod); ok {
						if len(initialPod.OwnerReferences) == 0 {
							livePod := &corev1.Pod{}
							err = r.Get(t.Context(), types.NamespacedName{Name: initialPod.Name, Namespace: initialPod.Namespace}, livePod)
							require.NoError(t, err)
							assert.Empty(t, livePod.OwnerReferences, "expected Pod %q to remain unowned after failed reconcile", livePod.Name)
						}
					}
				}
			} else {
				require.NoError(t, err)
			}
			if tc.wantPodDeleting {
				// reconcilePod returns the still-terminating Pod (pre-delete snapshot),
				// and the Pod still exists in the cluster marked for deletion.
				require.NotNil(t, pod, "expected reconcilePod to return the terminating pod")
				livePod := &corev1.Pod{}
				err = r.Get(t.Context(), types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}, livePod)
				require.NoError(t, err, "expected the terminating pod to still exist")
				require.NotNil(t, livePod.DeletionTimestamp, "expected the pod to be marked for deletion")
			} else {
				require.Equal(t, tc.wantPod, pod)

				// Validate the Pod from the "cluster" (fake client)
				if tc.wantPod != nil {
					livePod := &corev1.Pod{}
					err = r.Get(t.Context(), types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}, livePod)
					require.NoError(t, err)
					require.Equal(t, tc.wantPod, livePod)
				} else if !tc.expectErr {
					if tc.wantPodSurvives != "" {
						// Pod should still exist (ownership check blocked deletion)
						livePod := &corev1.Pod{}
						err = r.Get(t.Context(), types.NamespacedName{Name: tc.wantPodSurvives, Namespace: sandboxNs}, livePod)
						require.NoError(t, err, "expected pod %q to survive but it was deleted", tc.wantPodSurvives)
					} else {
						// When wantPod is nil and no error expected, verify pod doesn't exist
						livePod := &corev1.Pod{}
						podName := sandboxName
						if annotatedPod, exists := tc.sandbox.Annotations[sandboxv1beta1.SandboxPodNameAnnotation]; exists && annotatedPod != "" {
							podName = annotatedPod
						}
						err = r.Get(t.Context(), types.NamespacedName{Name: podName, Namespace: sandboxNs}, livePod)
						require.True(t, k8serrors.IsNotFound(err))
					}
				}
			}

			if tc.wantSandboxAnnotations != nil {
				liveSandbox := &sandboxv1beta1.Sandbox{}
				err = r.Get(t.Context(), types.NamespacedName{Name: sandbox.Name, Namespace: sandbox.Namespace}, liveSandbox)
				require.NoError(t, err)
				if len(tc.wantSandboxAnnotations) == 0 {
					require.Empty(t, liveSandbox.Annotations)
				} else {
					require.Equal(t, tc.wantSandboxAnnotations, liveSandbox.Annotations)
				}
			}
		})
	}
}

func TestReconcilePodRecoversOwnedPodWhenTrackedPodIsMissing(t *testing.T) {
	const (
		sandboxName = "sandbox-name"
		sandboxNs   = "sandbox-ns"
		nameHash    = "name-hash"
		survivor    = "warm-pod-survivor"
	)

	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sandboxName,
			Namespace: sandboxNs,
			UID:       sandboxUID,
			Annotations: map[string]string{
				sandboxv1beta1.SandboxPodNameAnnotation: "warm-pod-missing",
			},
		},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
				},
			},
			OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
		},
	}
	ownedSurvivor := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            survivor,
			Namespace:       sandboxNs,
			Labels:          map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash},
			OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
	}

	r := &SandboxReconciler{
		Client:        newFakeClient(sandbox, ownedSurvivor),
		Scheme:        Scheme,
		Tracer:        asmetrics.NewNoOp(),
		ClusterDomain: "cluster.local",
	}

	pod, _, err := r.reconcilePod(t.Context(), sandbox.DeepCopy(), nameHash, nil)
	require.NoError(t, err)
	require.NotNil(t, pod)
	assert.Equal(t, survivor, pod.Name)

	createdPod := &corev1.Pod{}
	err = r.Get(t.Context(), types.NamespacedName{Name: sandboxName, Namespace: sandboxNs}, createdPod)
	require.True(t, k8serrors.IsNotFound(err), "must not create a second Pod when an owned survivor exists")

	liveSandbox := &sandboxv1beta1.Sandbox{}
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(sandbox), liveSandbox))
	assert.Empty(t, liveSandbox.Annotations[sandboxv1beta1.SandboxPodNameAnnotation])
}

func TestReconcilePodPrefersOwnedPodOverStaleAdoptionTarget(t *testing.T) {
	const (
		sandboxName = "sandbox-name"
		sandboxNs   = "sandbox-ns"
		nameHash    = "name-hash"
		survivor    = "owned-survivor"
		staleTarget = "stale-adoption-target"
	)

	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sandboxName,
			Namespace: sandboxNs,
			UID:       sandboxUID,
			Annotations: map[string]string{
				sandboxv1beta1.SandboxPodNameAnnotation: staleTarget,
			},
		},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
				},
			},
			OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
		},
	}
	ownedSurvivor := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            survivor,
			Namespace:       sandboxNs,
			Labels:          map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash},
			OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
	}
	staleAdoptionTarget := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      staleTarget,
			Namespace: sandboxNs,
			Labels:    map[string]string{sandboxv1beta1.SandboxAdoptableLabel: "true"},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
	}

	r := &SandboxReconciler{
		Client:        newFakeClient(sandbox, ownedSurvivor, staleAdoptionTarget),
		Scheme:        Scheme,
		Tracer:        asmetrics.NewNoOp(),
		ClusterDomain: "cluster.local",
	}

	pod, _, err := r.reconcilePod(t.Context(), sandbox.DeepCopy(), nameHash, nil)
	require.NoError(t, err)
	require.NotNil(t, pod)
	assert.Equal(t, survivor, pod.Name)

	liveTarget := &corev1.Pod{}
	require.NoError(t, r.Get(t.Context(), types.NamespacedName{Name: staleTarget, Namespace: sandboxNs}, liveTarget))
	assert.Empty(t, liveTarget.OwnerReferences, "stale target must not be adopted when an owned Pod already exists")

	liveSandbox := &sandboxv1beta1.Sandbox{}
	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(sandbox), liveSandbox))
	assert.Empty(t, liveSandbox.Annotations[sandboxv1beta1.SandboxPodNameAnnotation])
}

func TestReconcilePodFailsClosedForMultipleOwnedPods(t *testing.T) {
	const (
		sandboxName = "sandbox-name"
		sandboxNs   = "sandbox-ns"
		nameHash    = "name-hash"
	)

	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: sandboxName, Namespace: sandboxNs, UID: sandboxUID},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
				},
			},
			OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
		},
	}
	ownedPod := func(name string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:            name,
				Namespace:       sandboxNs,
				Labels:          map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash},
				OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
		}
	}
	first := ownedPod("owned-pod-a")
	second := ownedPod("owned-pod-b")
	r := &SandboxReconciler{
		Client:        newFakeClient(sandbox, first, second),
		Scheme:        Scheme,
		Tracer:        asmetrics.NewNoOp(),
		ClusterDomain: "cluster.local",
	}

	pod, _, err := r.reconcilePod(t.Context(), sandbox.DeepCopy(), nameHash, nil)
	require.Error(t, err)
	assert.Nil(t, pod)
	assert.Contains(t, err.Error(), "multiple Pods")

	createdPod := &corev1.Pod{}
	err = r.Get(t.Context(), types.NamespacedName{Name: sandboxName, Namespace: sandboxNs}, createdPod)
	require.True(t, k8serrors.IsNotFound(err), "must not create another Pod while ownership is ambiguous")
	for _, name := range []string{first.Name, second.Name} {
		livePod := &corev1.Pod{}
		require.NoError(t, r.Get(t.Context(), types.NamespacedName{Name: name, Namespace: sandboxNs}, livePod))
	}
}

func TestReconcileChildResourcesSurfacesMultipleOwnedPods(t *testing.T) {
	const (
		sandboxName = "sandbox-name"
		sandboxNs   = "sandbox-ns"
	)
	nameHash := NameHash(sandboxName)
	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       sandboxName,
			Namespace:  sandboxNs,
			UID:        sandboxUID,
			Generation: 3,
		},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
				},
			},
			OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
		},
	}
	ownedPod := func(name string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:            name,
				Namespace:       sandboxNs,
				Labels:          map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash},
				OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
			},
		}
	}
	recorder := events.NewFakeRecorder(2)
	sandbox.Status.PodIPs = []string{"10.244.0.5"}
	sandbox.Status.NodeName = "old-node"
	r := &SandboxReconciler{
		Client:        newFakeClient(sandbox, ownedPod("owned-pod-a"), ownedPod("owned-pod-b")),
		Scheme:        Scheme,
		Recorder:      recorder,
		Tracer:        asmetrics.NewNoOp(),
		ClusterDomain: "cluster.local",
	}

	_, err := r.reconcileChildResources(t.Context(), sandbox, nil)
	require.NoError(t, err)
	ready := meta.FindStatusCondition(sandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
	require.NotNil(t, ready)
	assert.Equal(t, metav1.ConditionFalse, ready.Status)
	assert.Equal(t, sandboxv1beta1.SandboxReasonMultiplePods, ready.Reason)
	assert.Contains(t, ready.Message, "multiple Pods (2)")
	assert.Nil(t, sandbox.Status.PodIPs)
	assert.Empty(t, sandbox.Status.NodeName)

	service := &corev1.Service{}
	err = r.Get(t.Context(), types.NamespacedName{Name: sandboxName, Namespace: sandboxNs}, service)
	require.True(t, k8serrors.IsNotFound(err), "must not create a routing Service for an ambiguous Pod mapping")

	select {
	case event := <-recorder.Events:
		assert.Contains(t, event, corev1.EventTypeWarning)
		assert.Contains(t, event, sandboxv1beta1.SandboxReasonMultiplePods)
	default:
		t.Fatal("expected a warning Event for the Pod mapping conflict")
	}

	// The conflict is watch-driven and does not return an error or emit a new
	// Event on every reconcile while the Ready condition already reports it.
	_, err = r.reconcileChildResources(t.Context(), sandbox, nil)
	require.NoError(t, err)
	select {
	case event := <-recorder.Events:
		t.Fatalf("unexpected duplicate Event: %s", event)
	default:
	}
}

func TestSandboxOwnedPodsRequiresOwnerUID(t *testing.T) {
	sandbox := &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{UID: sandboxUID}}
	pods := []corev1.Pod{
		{ObjectMeta: metav1.ObjectMeta{Name: "owned", OwnerReferences: []metav1.OwnerReference{sandboxControllerRef("sandbox")}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "old-incarnation", OwnerReferences: []metav1.OwnerReference{{UID: "old-sandbox-uid", Controller: new(true)}}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "unowned"}},
	}

	owned := sandboxOwnedPods(pods, sandbox)
	require.Len(t, owned, 1)
	assert.Equal(t, "owned", owned[0].Name)
}

func TestReconcilePodWaitsForOwnedTerminatingPod(t *testing.T) {
	const (
		sandboxName = "sandbox-name"
		sandboxNs   = "sandbox-ns"
		nameHash    = "name-hash"
	)

	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: sandboxName, Namespace: sandboxNs, UID: sandboxUID},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
				},
			},
			OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
		},
	}
	deletionTime := metav1.Now()
	terminatingPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "terminating-owned-pod",
			Namespace:         sandboxNs,
			Labels:            map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash},
			OwnerReferences:   []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
			Finalizers:        []string{"agents.x-k8s.io/test-hold"},
			DeletionTimestamp: &deletionTime,
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
	}
	r := &SandboxReconciler{
		Client:        newFakeClient(sandbox, terminatingPod),
		Scheme:        Scheme,
		Tracer:        asmetrics.NewNoOp(),
		ClusterDomain: "cluster.local",
	}

	pod, _, err := r.reconcilePod(t.Context(), sandbox.DeepCopy(), nameHash, nil)
	require.NoError(t, err)
	require.NotNil(t, pod)
	assert.Equal(t, terminatingPod.Name, pod.Name)

	createdPod := &corev1.Pod{}
	err = r.Get(t.Context(), types.NamespacedName{Name: sandboxName, Namespace: sandboxNs}, createdPod)
	require.True(t, k8serrors.IsNotFound(err), "must wait for the owned terminating Pod instead of overlapping it")
}

func TestRecreateBackoffDelayDoublesAndCaps(t *testing.T) {
	key := types.NamespacedName{Namespace: "ns", Name: "sb"}
	now := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	b := recreateBackoff{now: func() time.Time { return now }}

	require.Zero(t, b.delay(key))

	b.recordFailure(key, "pod-1")
	require.Equal(t, recreateBackoffBase, b.delay(key))

	now = now.Add(recreateBackoffBase)
	require.Zero(t, b.delay(key))

	b.recordFailure(key, "pod-2")
	require.Equal(t, 2*recreateBackoffBase, b.delay(key))

	// Advance through several failures until the cap is hit.
	for range 10 {
		now = now.Add(b.delay(key))
		b.recordFailure(key, "another-pod")
	}
	require.Equal(t, recreateBackoffMax, b.delay(key))
}

func TestRecreateBackoffClearRestartsDelay(t *testing.T) {
	key := types.NamespacedName{Namespace: "ns", Name: "sb"}
	now := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	b := recreateBackoff{now: func() time.Time { return now }}

	b.recordFailure(key, "pod-1")
	require.Equal(t, recreateBackoffBase, b.delay(key))

	b.clear(key)
	require.Zero(t, b.delay(key))

	b.recordFailure(key, "pod-2")
	require.Equal(t, recreateBackoffBase, b.delay(key), "clear should restart at the base delay")
}

func TestRecreateBackoffRunningObservationUsesControllerTime(t *testing.T) {
	key := types.NamespacedName{Namespace: "ns", Name: "sb"}
	now := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	b := recreateBackoff{now: func() time.Time { return now }}
	b.recordFailure(key, "failed-pod")

	require.Equal(t, recreateBackoffResetAfter, b.observeRunning(key, "replacement-pod"))
	now = now.Add(4 * time.Minute)
	require.Equal(t, recreateBackoffResetAfter-4*time.Minute, b.observeRunning(key, "replacement-pod"))

	b.resetRunningObservation(key)
	now = now.Add(time.Minute)
	require.Equal(t, recreateBackoffResetAfter, b.observeRunning(key, "replacement-pod"),
		"a non-Running observation must restart the stable-Running window")
}

func TestRecreateBackoffRunningObservationRestartsForNewPodUID(t *testing.T) {
	key := types.NamespacedName{Namespace: "ns", Name: "sb"}
	now := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	b := recreateBackoff{now: func() time.Time { return now }}
	b.recordFailure(key, "failed-pod")
	b.observeRunning(key, "replacement-1")
	now = now.Add(4 * time.Minute)

	require.Equal(t, recreateBackoffResetAfter, b.observeRunning(key, "replacement-2"),
		"a different replacement Pod must get its own stable-Running window")
}

func TestReconcileFailedPodPolicyRetain(t *testing.T) {
	for _, policy := range []sandboxv1beta1.FailedPodPolicy{"", sandboxv1beta1.FailedPodPolicyRetain} {
		t.Run(string(policy), func(t *testing.T) {
			sandbox, failedPod := recreatePolicySandboxAndFailedPod()
			sandbox.Spec.FailedPodPolicy = policy
			r := SandboxReconciler{
				Client:        newFakeClient(failedPod, sandbox),
				Scheme:        Scheme,
				Tracer:        asmetrics.NewNoOp(),
				ClusterDomain: "cluster.local",
			}

			pod, requeueAfter, err := r.reconcilePod(t.Context(), sandbox, NameHash(sandbox.Name), nil)
			require.NoError(t, err)
			require.NotNil(t, pod)
			require.Zero(t, requeueAfter)
			require.Equal(t, failedPod.UID, pod.UID)
			require.Equal(t, corev1.PodFailed, pod.Status.Phase)

			livePod := &corev1.Pod{}
			require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(failedPod), livePod))
			require.Equal(t, failedPod.UID, livePod.UID)
			require.True(t, livePod.DeletionTimestamp.IsZero())
		})
	}
}

func TestReconcileFailedPodPolicyRecreateCreatesReplacement(t *testing.T) {
	sandboxName := "sandbox-name"
	sandboxNs := "sandbox-ns"
	nameHash := "name-hash"

	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sandboxName,
			Namespace: sandboxNs,
			UID:       sandboxUID,
			Annotations: map[string]string{
				sandboxv1beta1.SandboxPodNameAnnotation: sandboxName,
			},
		},
		Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
			FailedPodPolicy: sandboxv1beta1.FailedPodPolicyRecreate,
			PodTemplate: sandboxv1beta1.PodTemplate{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
				ObjectMeta: sandboxv1beta1.PodMetadata{
					Labels: map[string]string{"custom-label": "label-val"},
				},
			}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
		},
	}
	failedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            sandboxName,
			Namespace:       sandboxNs,
			UID:             "failed-pod-uid",
			ResourceVersion: "1",
			Labels:          map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash},
			OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
		Status: corev1.PodStatus{Phase: corev1.PodFailed},
	}

	tracer := &mockTracer{}
	recorder := events.NewFakeRecorder(2)
	now := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	r := SandboxReconciler{
		Client:        newFakeClient(failedPod, sandbox),
		Scheme:        Scheme,
		Recorder:      recorder,
		Tracer:        tracer,
		ClusterDomain: "cluster.local",
	}
	r.recreateBackoff.now = func() time.Time { return now }

	pod, requeueAfter, err := r.reconcilePod(t.Context(), sandbox, nameHash, nil)
	require.NoError(t, err)
	require.Nil(t, pod)
	require.Equal(t, recreateBackoffBase, requeueAfter)
	require.Contains(t, tracer.events, mockTracerEvent{
		name: "FailedPodDeletedForRecreate",
		attrs: map[string]string{
			"pod.Name": sandboxName,
		},
	})
	event := drainEvent(t, recorder)
	assert.Contains(t, event, corev1.EventTypeNormal)
	assert.Contains(t, event, recreateBackoffEventReason)
	assert.Contains(t, event, recreateBackoffBase.String())

	livePod := &corev1.Pod{}
	err = r.Get(t.Context(), types.NamespacedName{Name: sandboxName, Namespace: sandboxNs}, livePod)
	require.True(t, k8serrors.IsNotFound(err))

	liveSandbox := &sandboxv1beta1.Sandbox{}
	require.NoError(t, r.Get(t.Context(), types.NamespacedName{Name: sandboxName, Namespace: sandboxNs}, liveSandbox))
	_, hasAnnotation := liveSandbox.Annotations[sandboxv1beta1.SandboxPodNameAnnotation]
	require.False(t, hasAnnotation)

	// Create is gated by recreate backoff until the delay elapses.
	replacement, requeueAfter, err := r.reconcilePod(t.Context(), liveSandbox, nameHash, nil)
	require.NoError(t, err)
	require.Nil(t, replacement)
	require.Equal(t, recreateBackoffBase, requeueAfter)
	assertNoEvent(t, recorder)

	now = now.Add(recreateBackoffBase)
	replacement, requeueAfter, err = r.reconcilePod(t.Context(), liveSandbox, nameHash, nil)
	require.NoError(t, err)
	require.Zero(t, requeueAfter)
	require.NotNil(t, replacement)
	require.Equal(t, sandboxName, replacement.Name)
	require.Equal(t, string(sandbox.UID), replacement.Labels[sandboxv1beta1.SandboxUIDLabel])
	require.Equal(t, corev1.PodPhase(""), replacement.Status.Phase)
	require.Equal(t, []metav1.OwnerReference{sandboxControllerRef(sandboxName)}, replacement.OwnerReferences)
}

func TestReconcileFailedPodPolicyRecreateDoesNotBumpOnDeleteNotFound(t *testing.T) {
	sandboxName := "sandbox-name"
	sandboxNs := "sandbox-ns"
	nameHash := "name-hash"
	sandbox, failedPod := recreatePolicySandboxAndFailedPod()
	key := types.NamespacedName{Namespace: sandboxNs, Name: sandboxName}

	now := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	recorder := events.NewFakeRecorder(1)
	r := SandboxReconciler{
		Client: newFakeClientWithInterceptor(interceptor.Funcs{
			Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
				return k8serrors.NewNotFound(corev1.SchemeGroupVersion.WithResource("pods").GroupResource(), obj.GetName())
			},
		}, failedPod, sandbox),
		Scheme:        Scheme,
		Recorder:      recorder,
		Tracer:        asmetrics.NewNoOp(),
		ClusterDomain: "cluster.local",
	}
	r.recreateBackoff.now = func() time.Time { return now }
	r.recreateBackoff.recordFailure(key, "previous-pod")
	require.Equal(t, recreateBackoffBase, r.recreateBackoff.delay(key))

	pod, requeueAfter, err := r.reconcilePod(t.Context(), sandbox, nameHash, nil)
	require.NoError(t, err)
	require.Nil(t, pod)
	require.Equal(t, recreateBackoffBase, requeueAfter, "NotFound delete must not double-count the failure")
	require.Equal(t, recreateBackoffBase, r.recreateBackoff.delay(key))
	assertNoEvent(t, recorder)
}

func TestReconcileFailedPodPolicyRecreateBackoffSurvivesBriefRunning(t *testing.T) {
	sandboxName := "sandbox-name"
	sandboxNs := "sandbox-ns"
	nameHash := "name-hash"
	sandbox, failedPod := recreatePolicySandboxAndFailedPod()

	now := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	r := SandboxReconciler{
		Client:        newFakeClient(failedPod, sandbox),
		Scheme:        Scheme,
		Tracer:        asmetrics.NewNoOp(),
		ClusterDomain: "cluster.local",
	}
	r.recreateBackoff.now = func() time.Time { return now }

	pod, requeueAfter, err := r.reconcilePod(t.Context(), sandbox, nameHash, nil)
	require.NoError(t, err)
	require.Nil(t, pod)
	require.Equal(t, recreateBackoffBase, requeueAfter)

	liveSandbox := &sandboxv1beta1.Sandbox{}
	require.NoError(t, r.Get(t.Context(), types.NamespacedName{Name: sandboxName, Namespace: sandboxNs}, liveSandbox))
	now = now.Add(recreateBackoffBase)
	replacement, requeueAfter, err := r.reconcilePod(t.Context(), liveSandbox, nameHash, nil)
	require.NoError(t, err)
	require.Zero(t, requeueAfter)
	require.NotNil(t, replacement)

	running := replacement.DeepCopy()
	running.Status.Phase = corev1.PodRunning
	// A long Pending or image-pull period must not count toward stable Running.
	running.Status.StartTime = &metav1.Time{Time: now.Add(-time.Hour)}
	require.NoError(t, r.Status().Update(t.Context(), running))

	observed, requeueAfter, err := r.reconcilePod(t.Context(), liveSandbox, nameHash, nil)
	require.NoError(t, err)
	require.NotNil(t, observed)
	require.Equal(t, recreateBackoffResetAfter, requeueAfter, "brief Running must not reset; requeue until decay window")
	require.True(t, r.recreateBackoff.has(types.NamespacedName{Namespace: sandboxNs, Name: sandboxName}))

	now = now.Add(time.Second)
	failedAgain := observed.DeepCopy()
	failedAgain.Status.Phase = corev1.PodFailed
	require.NoError(t, r.Status().Update(t.Context(), failedAgain))

	pod, requeueAfter, err = r.reconcilePod(t.Context(), liveSandbox, nameHash, nil)
	require.NoError(t, err)
	require.Nil(t, pod)
	require.Equal(t, 2*recreateBackoffBase, requeueAfter, "crash after brief Running must double backoff")
}

func TestReconcileFailedPodPolicyRecreateResetsAfterStableRunning(t *testing.T) {
	sandboxName := "sandbox-name"
	sandboxNs := "sandbox-ns"
	nameHash := "name-hash"
	sandbox, failedPod := recreatePolicySandboxAndFailedPod()
	key := types.NamespacedName{Namespace: sandboxNs, Name: sandboxName}

	now := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	r := SandboxReconciler{
		Client:        newFakeClient(failedPod, sandbox),
		Scheme:        Scheme,
		Tracer:        asmetrics.NewNoOp(),
		ClusterDomain: "cluster.local",
	}
	r.recreateBackoff.now = func() time.Time { return now }

	_, _, err := r.reconcilePod(t.Context(), sandbox, nameHash, nil)
	require.NoError(t, err)
	liveSandbox := &sandboxv1beta1.Sandbox{}
	require.NoError(t, r.Get(t.Context(), types.NamespacedName{Name: sandboxName, Namespace: sandboxNs}, liveSandbox))
	now = now.Add(recreateBackoffBase)
	replacement, _, err := r.reconcilePod(t.Context(), liveSandbox, nameHash, nil)
	require.NoError(t, err)
	require.NotNil(t, replacement)

	running := replacement.DeepCopy()
	running.Status.Phase = corev1.PodRunning
	running.Status.StartTime = &metav1.Time{Time: now.Add(-time.Hour)}
	require.NoError(t, r.Status().Update(t.Context(), running))

	observed, requeueAfter, err := r.reconcilePod(t.Context(), liveSandbox, nameHash, nil)
	require.NoError(t, err)
	require.NotNil(t, observed)
	require.Equal(t, recreateBackoffResetAfter, requeueAfter,
		"the reset window starts when the controller first observes Running, not at Pod startTime")
	require.True(t, r.recreateBackoff.has(key))

	now = now.Add(recreateBackoffResetAfter)
	observed, requeueAfter, err = r.reconcilePod(t.Context(), liveSandbox, nameHash, nil)
	require.NoError(t, err)
	require.NotNil(t, observed)
	require.Zero(t, requeueAfter)
	require.False(t, r.recreateBackoff.has(key), "stable Running must clear backoff")
}

func TestReconcileFailedPodPolicyRecreateDecaysOnLongLivedFailedPod(t *testing.T) {
	sandboxName := "sandbox-name"
	sandboxNs := "sandbox-ns"
	nameHash := "name-hash"
	sandbox, failedPod := recreatePolicySandboxAndFailedPod()
	key := types.NamespacedName{Namespace: sandboxNs, Name: sandboxName}

	now := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	r := SandboxReconciler{
		Client:        newFakeClient(failedPod, sandbox),
		Scheme:        Scheme,
		Tracer:        asmetrics.NewNoOp(),
		ClusterDomain: "cluster.local",
	}
	r.recreateBackoff.now = func() time.Time { return now }
	r.recreateBackoff.recordFailure(key, "first-failed-pod")
	now = now.Add(recreateBackoffBase)
	r.recreateBackoff.recordFailure(key, "second-failed-pod")
	require.Equal(t, 2*recreateBackoffBase, r.recreateBackoff.delay(key))
	r.recreateBackoff.observeRunning(key, failedPod.UID)
	now = now.Add(recreateBackoffResetAfter)

	pod, requeueAfter, err := r.reconcilePod(t.Context(), sandbox, nameHash, nil)
	require.NoError(t, err)
	require.Nil(t, pod)
	require.Equal(t, recreateBackoffBase, requeueAfter, "a Pod observed Running for the decay window starts a new incident")
}

func TestReconcileFailedPodPolicyRecreateClearsBackoffOnSucceeded(t *testing.T) {
	sandbox, pod := recreatePolicySandboxAndFailedPod()
	pod.Status.Phase = corev1.PodSucceeded
	key := types.NamespacedName{Namespace: sandbox.Namespace, Name: sandbox.Name}
	r := SandboxReconciler{
		Client:        newFakeClient(pod, sandbox),
		Scheme:        Scheme,
		Tracer:        asmetrics.NewNoOp(),
		ClusterDomain: "cluster.local",
	}
	r.recreateBackoff.recordFailure(key, "previous-pod")

	observed, requeueAfter, err := r.reconcilePod(t.Context(), sandbox, NameHash(sandbox.Name), nil)
	require.NoError(t, err)
	require.NotNil(t, observed)
	require.Zero(t, requeueAfter)
	require.False(t, r.recreateBackoff.has(key))
}

func TestReconcileClearsRecreateBackoffWhenInactive(t *testing.T) {
	newSandbox := func(name string) *sandboxv1beta1.Sandbox {
		return &sandboxv1beta1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:       name,
				Namespace:  "default",
				UID:        types.UID(name),
				Generation: 1,
			},
			Spec: sandboxv1beta1.SandboxSpec{
				SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
					PodTemplate: sandboxv1beta1.PodTemplate{
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
					},
					FailedPodPolicy: sandboxv1beta1.FailedPodPolicyRecreate,
				},
				OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
			},
		}
	}

	testCases := []struct {
		name    string
		sandbox *sandboxv1beta1.Sandbox
	}{
		{name: "not found"},
		{
			name: "deleting",
			sandbox: func() *sandboxv1beta1.Sandbox {
				sandbox := newSandbox("deleting")
				deletionTime := metav1.Now()
				sandbox.DeletionTimestamp = &deletionTime
				sandbox.Finalizers = []string{"agents.x-k8s.io/test-hold"}
				return sandbox
			}(),
		},
		{
			name: "policy disabled",
			sandbox: func() *sandboxv1beta1.Sandbox {
				sandbox := newSandbox("policy-disabled")
				sandbox.Spec.FailedPodPolicy = sandboxv1beta1.FailedPodPolicyRetain
				return sandbox
			}(),
		},
		{
			name: "suspended",
			sandbox: func() *sandboxv1beta1.Sandbox {
				sandbox := newSandbox("suspended")
				sandbox.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
				return sandbox
			}(),
		},
		{
			name: "expired and retained",
			sandbox: func() *sandboxv1beta1.Sandbox {
				sandbox := newSandbox("expired-retained")
				shutdownTime := metav1.NewTime(time.Now().Add(-time.Minute))
				sandbox.Spec.ShutdownTime = &shutdownTime
				sandbox.Spec.ShutdownPolicy = ptr.To(sandboxv1beta1.ShutdownPolicyRetain)
				return sandbox
			}(),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			key := types.NamespacedName{Namespace: "default", Name: strings.ReplaceAll(tc.name, " ", "-")}
			var objects []runtime.Object
			if tc.sandbox != nil {
				key = types.NamespacedName{Namespace: tc.sandbox.Namespace, Name: tc.sandbox.Name}
				objects = append(objects, tc.sandbox)
			}
			r := SandboxReconciler{
				Client:        newFakeClient(objects...),
				Scheme:        Scheme,
				Tracer:        asmetrics.NewNoOp(),
				ClusterDomain: "cluster.local",
			}
			r.recreateBackoff.recordFailure(key, "failed-pod")
			require.True(t, r.recreateBackoff.has(key))

			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			require.False(t, r.recreateBackoff.has(key))
		})
	}
}

func recreatePolicySandboxAndFailedPod() (*sandboxv1beta1.Sandbox, *corev1.Pod) {
	const sandboxName = "sandbox-name"
	const sandboxNs = "sandbox-ns"
	const nameHash = "name-hash"
	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sandboxName,
			Namespace: sandboxNs,
			UID:       sandboxUID,
			Annotations: map[string]string{
				sandboxv1beta1.SandboxPodNameAnnotation: sandboxName,
			},
		},
		Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
			FailedPodPolicy: sandboxv1beta1.FailedPodPolicyRecreate,
			PodTemplate: sandboxv1beta1.PodTemplate{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
				ObjectMeta: sandboxv1beta1.PodMetadata{
					Labels: map[string]string{"custom-label": "label-val"},
				},
			}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
		},
	}
	failedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            sandboxName,
			Namespace:       sandboxNs,
			UID:             "failed-pod-uid",
			ResourceVersion: "1",
			Labels:          map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash},
			OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
		Status: corev1.PodStatus{Phase: corev1.PodFailed},
	}
	return sandbox, failedPod
}

func TestReconcileFailedPodPolicyRecreatePatchBehavior(t *testing.T) {
	sandboxName := "sandbox-name"
	sandboxNs := "sandbox-ns"
	nameHash := "name-hash"

	testCases := []struct {
		name            string
		sandbox         *sandboxv1beta1.Sandbox
		failedPod       *corev1.Pod
		wantPodPatches  int
		wantOwnerRefs   []metav1.OwnerReference
		assertionReason string
	}{
		{
			name: "owned Failed pod skips metadata patch before delete",
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					Annotations: map[string]string{
						sandboxv1beta1.SandboxPodNameAnnotation: sandboxName,
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
					FailedPodPolicy: sandboxv1beta1.FailedPodPolicyRecreate,
					PodTemplate: sandboxv1beta1.PodTemplate{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "test-container"}},
						},
						ObjectMeta: sandboxv1beta1.PodMetadata{
							Labels: map[string]string{
								"custom-label": "label-val",
							},
							Annotations: map[string]string{
								"custom-annotation": "anno-val",
							},
						},
					}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			failedPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					Labels:          map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
				Status: corev1.PodStatus{Phase: corev1.PodFailed},
			},
			wantPodPatches:  0,
			assertionReason: "owned Failed pod scheduled for recreate should not be metadata-patched before delete",
		},
		{
			name: "adopted Failed pod is patched once to persist ownership before delete",
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
					Annotations: map[string]string{
						sandboxv1beta1.SandboxPodNameAnnotation: sandboxName,
					},
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
					FailedPodPolicy: sandboxv1beta1.FailedPodPolicyRecreate,
					PodTemplate: sandboxv1beta1.PodTemplate{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "test-container"}},
						},
					}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
				},
			},
			failedPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					Labels:          map[string]string{sandboxv1beta1.SandboxAdoptableLabel: "true"},
				},
				Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
				Status: corev1.PodStatus{Phase: corev1.PodFailed},
			},
			wantPodPatches:  1,
			wantOwnerRefs:   []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
			assertionReason: "adopted Failed pod should be patched once to persist ownership before delete",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			podPatches := 0
			var patchedOwnerRefs []metav1.OwnerReference
			fakeClient := newFakeClientWithInterceptor(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if pod, ok := obj.(*corev1.Pod); ok {
						podPatches++
						patchedOwnerRefs = append([]metav1.OwnerReference(nil), pod.OwnerReferences...)
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}, tc.failedPod, tc.sandbox)

			r := SandboxReconciler{
				Client:        fakeClient,
				Scheme:        Scheme,
				Tracer:        asmetrics.NewNoOp(),
				ClusterDomain: "cluster.local",
			}

			pod, _, err := r.reconcilePod(t.Context(), tc.sandbox, nameHash, nil)
			require.NoError(t, err)
			require.Nil(t, pod)
			require.Equal(t, tc.wantPodPatches, podPatches, tc.assertionReason)
			require.Equal(t, tc.wantOwnerRefs, patchedOwnerRefs)

			livePod := &corev1.Pod{}
			err = r.Get(t.Context(), types.NamespacedName{Name: sandboxName, Namespace: sandboxNs}, livePod)
			require.True(t, k8serrors.IsNotFound(err), "failed pod should be deleted after reconcile")
		})
	}
}

func TestServicePortsForSandboxReturnsNilWithoutContainerPorts(t *testing.T) {
	sandbox := &sandboxv1beta1.Sandbox{
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{
							Name: "main",
						}},
					},
				},
			},
		},
	}

	require.Nil(t, servicePortsForSandbox(sandbox))
}

func TestReconcileService(t *testing.T) {
	sandboxName := "sandbox-name"
	sandboxNs := "sandbox-ns"
	nameHash := "name-hash"
	sandboxObj := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sandboxName,
			Namespace: sandboxNs,
			UID:       sandboxUID,
		},
		Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{Service: new(true)}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning},
	}
	sandboxWithPodSpec := func(podSpec corev1.PodSpec) *sandboxv1beta1.Sandbox {
		return &sandboxv1beta1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      sandboxName,
				Namespace: sandboxNs,
				UID:       sandboxUID,
			},
			Spec: sandboxv1beta1.SandboxSpec{
				SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
					Service: new(true),
					PodTemplate: sandboxv1beta1.PodTemplate{
						Spec: podSpec,
					},
				},
				OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
			},
		}
	}
	sandboxWithContainers := func(containers ...corev1.Container) *sandboxv1beta1.Sandbox {
		return sandboxWithPodSpec(corev1.PodSpec{Containers: containers})
	}
	sandboxWithPorts := func(containerPorts ...corev1.ContainerPort) *sandboxv1beta1.Sandbox {
		return sandboxWithContainers(corev1.Container{
			Name:  "main",
			Ports: containerPorts,
		})
	}
	sandboxWithNilServiceAndPorts := func(containerPorts ...corev1.ContainerPort) *sandboxv1beta1.Sandbox {
		sandbox := sandboxWithPorts(containerPorts...)
		sandbox.Spec.Service = nil
		return sandbox
	}
	servicePortWithName := func(port int32, protocol corev1.Protocol, name string) corev1.ServicePort {
		return corev1.ServicePort{
			Name:       name,
			Protocol:   protocol,
			Port:       port,
			TargetPort: intstr.FromInt32(port),
		}
	}
	servicePort := func(port int32, protocol corev1.Protocol) corev1.ServicePort {
		return servicePortWithName(port, protocol, fmt.Sprintf("p-%d-%s", port, strings.ToLower(string(protocol))))
	}
	alwaysRestart := corev1.ContainerRestartPolicyAlways
	appProtocolHTTP := "http"

	testCases := []struct {
		name                  string
		initialObjs           []runtime.Object
		sandbox               *sandboxv1beta1.Sandbox
		wantService           *corev1.Service
		expectErr             bool
		errContains           string // substring that must appear in the error
		wantNilService        bool
		wantServiceDeleted    bool
		wantStatusService     string
		wantStatusServiceFQDN string
	}{
		{
			name:    "creates a new headless service when none exists and service is true",
			sandbox: sandboxObj,
			wantService: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					Labels: map[string]string{
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "None",
					Selector: map[string]string{
						sandboxv1beta1.SandboxUIDLabel: string(sandboxUID),
					},
				},
			},
			wantStatusService:     sandboxName,
			wantStatusServiceFQDN: sandboxName + "." + sandboxNs + ".svc.cluster.local",
		},
		{
			name: "creates a new headless service with container ports when service is true",
			sandbox: sandboxWithPorts(corev1.ContainerPort{
				ContainerPort: 8080,
			}),
			wantService: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					Labels: map[string]string{
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "None",
					Selector: map[string]string{
						sandboxv1beta1.SandboxUIDLabel: string(sandboxUID),
					},
					Ports: []corev1.ServicePort{
						servicePort(8080, corev1.ProtocolTCP),
					},
				},
			},
			wantStatusService:     sandboxName,
			wantStatusServiceFQDN: sandboxName + "." + sandboxNs + ".svc.cluster.local",
		},
		{
			name: "creates a new headless service with native sidecar container ports",
			sandbox: sandboxWithPodSpec(corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: "main",
				}},
				InitContainers: []corev1.Container{
					{
						Name: "setup",
						Ports: []corev1.ContainerPort{{
							Name:          "setup",
							ContainerPort: 7070,
						}},
					},
					{
						Name:          "proxy",
						RestartPolicy: &alwaysRestart,
						Ports: []corev1.ContainerPort{{
							Name:          "metrics",
							ContainerPort: 15020,
						}},
					},
				},
			}),
			wantService: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					Labels: map[string]string{
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "None",
					Selector: map[string]string{
						sandboxv1beta1.SandboxUIDLabel: string(sandboxUID),
					},
					Ports: []corev1.ServicePort{
						servicePortWithName(15020, corev1.ProtocolTCP, "metrics"),
					},
				},
			},
			wantStatusService:     sandboxName,
			wantStatusServiceFQDN: sandboxName + "." + sandboxNs + ".svc.cluster.local",
		},
		{
			name: "creates a new headless service with sorted unique container ports",
			sandbox: sandboxWithPorts(
				corev1.ContainerPort{ContainerPort: 9090, Protocol: corev1.ProtocolUDP},
				corev1.ContainerPort{ContainerPort: 8080, Protocol: corev1.ProtocolTCP},
				corev1.ContainerPort{Name: "http", ContainerPort: 8080},
				corev1.ContainerPort{ContainerPort: 9090, Protocol: corev1.ProtocolTCP},
				corev1.ContainerPort{ContainerPort: 0, Protocol: corev1.ProtocolTCP},
			),
			wantService: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					Labels: map[string]string{
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "None",
					Selector: map[string]string{
						sandboxv1beta1.SandboxUIDLabel: string(sandboxUID),
					},
					Ports: []corev1.ServicePort{
						servicePortWithName(8080, corev1.ProtocolTCP, "http"),
						servicePort(9090, corev1.ProtocolTCP),
						servicePort(9090, corev1.ProtocolUDP),
					},
				},
			},
			wantStatusService:     sandboxName,
			wantStatusServiceFQDN: sandboxName + "." + sandboxNs + ".svc.cluster.local",
		},
		{
			name: "uses the first container port name when duplicate names are reused",
			sandbox: sandboxWithContainers(
				corev1.Container{
					Name: "main",
					Ports: []corev1.ContainerPort{{
						Name:          "http",
						ContainerPort: 9090,
					}},
				},
				corev1.Container{
					Name: "sidecar",
					Ports: []corev1.ContainerPort{{
						Name:          "http",
						ContainerPort: 8080,
					}},
				},
			),
			wantService: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					Labels: map[string]string{
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "None",
					Selector: map[string]string{
						sandboxv1beta1.SandboxUIDLabel: string(sandboxUID),
					},
					Ports: []corev1.ServicePort{
						servicePort(8080, corev1.ProtocolTCP),
						servicePortWithName(9090, corev1.ProtocolTCP, "http"),
					},
				},
			},
			wantStatusService:     sandboxName,
			wantStatusServiceFQDN: sandboxName + "." + sandboxNs + ".svc.cluster.local",
		},
		{
			name: "adjusts generated service port name when it conflicts with an explicit name",
			sandbox: sandboxWithPorts(
				corev1.ContainerPort{Name: "p-8080-tcp", ContainerPort: 9090},
				corev1.ContainerPort{ContainerPort: 8080},
			),
			wantService: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					Labels: map[string]string{
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "None",
					Selector: map[string]string{
						sandboxv1beta1.SandboxUIDLabel: string(sandboxUID),
					},
					Ports: []corev1.ServicePort{
						servicePortWithName(8080, corev1.ProtocolTCP, "p-8080-tcp-2"),
						servicePortWithName(9090, corev1.ProtocolTCP, "p-8080-tcp"),
					},
				},
			},
			wantStatusService:     sandboxName,
			wantStatusServiceFQDN: sandboxName + "." + sandboxNs + ".svc.cluster.local",
		},
		{
			name: "uses existing service owned by this sandbox when service is true",
			initialObjs: []runtime.Object{
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
				},
			},
			sandbox:               sandboxObj,
			wantStatusService:     sandboxName,
			wantStatusServiceFQDN: sandboxName + "." + sandboxNs + ".svc.cluster.local",
		},

		{
			name: "repairs selector and label drift on service owned by this sandbox when service is true",
			initialObjs: []runtime.Object{
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							"keep": "me",
						},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.ServiceSpec{
						Selector: map[string]string{
							"app": "something-else",
						},
						Ports: []corev1.ServicePort{
							servicePort(9090, corev1.ProtocolTCP),
						},
					},
				},
			},
			sandbox: sandboxObj,
			wantService: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						"keep":                              "me",
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.ServiceSpec{
					Selector: map[string]string{
						sandboxv1beta1.SandboxUIDLabel: string(sandboxUID),
					},
				},
			},
			wantStatusService:     sandboxName,
			wantStatusServiceFQDN: sandboxName + "." + sandboxNs + ".svc.cluster.local",
		},
		{
			name: "repairs port drift on service owned by this sandbox when service is true",
			initialObjs: []runtime.Object{
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							"keep":                              "me",
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
						},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.ServiceSpec{
						Selector: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
						},
						Ports: []corev1.ServicePort{
							servicePort(9090, corev1.ProtocolTCP),
						},
					},
				},
			},
			sandbox: sandboxWithPorts(corev1.ContainerPort{
				ContainerPort: 8080,
			}),
			wantService: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						"keep":                              "me",
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.ServiceSpec{
					Selector: map[string]string{
						sandboxv1beta1.SandboxUIDLabel: string(sandboxUID),
					},
					Ports: []corev1.ServicePort{
						servicePort(8080, corev1.ProtocolTCP),
					},
				},
			},
			wantStatusService:     sandboxName,
			wantStatusServiceFQDN: sandboxName + "." + sandboxNs + ".svc.cluster.local",
		},
		{
			name: "preserves unmanaged service port fields when controlled fields match",
			initialObjs: []runtime.Object{
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
						},
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.ServiceSpec{
						ClusterIP: "None",
						Selector: map[string]string{
							sandboxv1beta1.SandboxUIDLabel: string(sandboxUID),
						},
						Ports: []corev1.ServicePort{{
							Name:        "p-8080-tcp",
							Protocol:    corev1.ProtocolTCP,
							Port:        8080,
							TargetPort:  intstr.FromInt32(8080),
							AppProtocol: &appProtocolHTTP,
						}},
					},
				},
			},
			sandbox: sandboxWithPorts(corev1.ContainerPort{
				ContainerPort: 8080,
			}),
			wantService: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "1",
					Labels: map[string]string{
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "None",
					Selector: map[string]string{
						sandboxv1beta1.SandboxUIDLabel: string(sandboxUID),
					},
					Ports: []corev1.ServicePort{{
						Name:        "p-8080-tcp",
						Protocol:    corev1.ProtocolTCP,
						Port:        8080,
						TargetPort:  intstr.FromInt32(8080),
						AppProtocol: &appProtocolHTTP,
					}},
				},
			},
			wantStatusService:     sandboxName,
			wantStatusServiceFQDN: sandboxName + "." + sandboxNs + ".svc.cluster.local",
		},

		{
			name: "refuses to use service owned by a different controller when service is true",
			initialObjs: []runtime.Object{
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion:         "apps/v1",
								Kind:               "Deployment",
								Name:               "some-other-controller",
								UID:                "some-other-uid",
								Controller:         new(true),
								BlockOwnerDeletion: new(true),
							},
						},
					},
				},
			},
			sandbox:     sandboxObj,
			wantService: nil,
			expectErr:   true,
		},
		{
			name: "adopts unowned service and sets controller reference when service is true",
			initialObjs: []runtime.Object{
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxAdoptableLabel: "true",
						},
					},
				},
			},
			sandbox: sandboxWithPorts(corev1.ContainerPort{
				ContainerPort: 8080,
			}),
			wantService: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxNameHashLabel:  nameHash,
						sandboxv1beta1.SandboxAdoptableLabel: "true",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.ServiceSpec{
					Selector: map[string]string{
						sandboxv1beta1.SandboxUIDLabel: string(sandboxUID),
					},
					Ports: []corev1.ServicePort{
						servicePort(8080, corev1.ProtocolTCP),
					},
				},
			},
			wantStatusService:     sandboxName,
			wantStatusServiceFQDN: sandboxName + "." + sandboxNs + ".svc.cluster.local",
		},
		{
			name: "adopts unowned headless service and clears existing ports when sandbox has none",
			initialObjs: []runtime.Object{
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxAdoptableLabel: "true",
						},
					},
					Spec: corev1.ServiceSpec{
						ClusterIP: "None",
						Ports: []corev1.ServicePort{
							servicePort(9090, corev1.ProtocolTCP),
						},
					},
				},
			},
			sandbox: sandboxObj,
			wantService: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxNameHashLabel:  nameHash,
						sandboxv1beta1.SandboxAdoptableLabel: "true",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "None",
					Selector: map[string]string{
						sandboxv1beta1.SandboxUIDLabel: string(sandboxUID),
					},
				},
			},
			wantStatusService:     sandboxName,
			wantStatusServiceFQDN: sandboxName + "." + sandboxNs + ".svc.cluster.local",
		},
		{
			name: "refuses to adopt unowned service with non-headless ClusterIP when service is true",
			initialObjs: []runtime.Object{
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxAdoptableLabel: "true",
						},
					},
					Spec: corev1.ServiceSpec{
						ClusterIP: "10.96.0.100",
					},
				},
			},
			sandbox:     sandboxObj,
			wantService: nil,
			expectErr:   true,
			errContains: "immutable",
		},
		{
			name: "adopts unowned headless service and overwrites wrong selector when service is true",
			initialObjs: []runtime.Object{
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxAdoptableLabel: "true",
						},
					},
					Spec: corev1.ServiceSpec{
						ClusterIP: "None",
						Selector: map[string]string{
							"app": "something-else",
						},
					},
				},
			},
			sandbox: sandboxObj,
			wantService: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxNameHashLabel:  nameHash,
						sandboxv1beta1.SandboxAdoptableLabel: "true",
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "None",
					Selector: map[string]string{
						sandboxv1beta1.SandboxUIDLabel: string(sandboxUID),
					},
				},
			},
			wantStatusService:     sandboxName,
			wantStatusServiceFQDN: sandboxName + "." + sandboxNs + ".svc.cluster.local",
		},
		{
			name: "adopts unowned headless service carrying legacy tracking label when adoptable label is absent",
			initialObjs: []runtime.Object{
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
						},
					},
					Spec: corev1.ServiceSpec{
						ClusterIP: "None",
						Selector: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
						},
					},
				},
			},
			sandbox: sandboxObj,
			wantService: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "None",
					Selector: map[string]string{
						sandboxv1beta1.SandboxUIDLabel: string(sandboxUID),
					},
				},
			},
			wantStatusService:     sandboxName,
			wantStatusServiceFQDN: sandboxName + "." + sandboxNs + ".svc.cluster.local",
		},
		{
			name: "does not create service when service is nil",
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
				},
				Spec: sandboxv1beta1.SandboxSpec{},
			},
			wantNilService:        true,
			wantStatusService:     "",
			wantStatusServiceFQDN: "",
		},
		{
			name: "preserves and reconciles owned service when service is nil",
			initialObjs: []runtime.Object{
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
					Spec: corev1.ServiceSpec{
						ClusterIP: "None",
						Ports: []corev1.ServicePort{
							servicePort(9090, corev1.ProtocolTCP),
						},
					},
				},
			},
			sandbox: sandboxWithNilServiceAndPorts(corev1.ContainerPort{
				ContainerPort: 8080,
			}),
			wantService: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandboxName,
					Namespace:       sandboxNs,
					ResourceVersion: "2",
					Labels: map[string]string{
						sandboxv1beta1.SandboxNameHashLabel: nameHash,
					},
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
				},
				Spec: corev1.ServiceSpec{
					ClusterIP: "None",
					Selector: map[string]string{
						sandboxv1beta1.SandboxUIDLabel: string(sandboxUID),
					},
					Ports: []corev1.ServicePort{
						servicePort(9090, corev1.ProtocolTCP),
					},
				},
			},
			wantStatusService:     sandboxName,
			wantStatusServiceFQDN: sandboxName + "." + sandboxNs + ".svc.cluster.local",
		},
		{
			name: "ignores unowned service when service is nil",
			initialObjs: []runtime.Object{
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
					},
					Spec: corev1.ServiceSpec{
						ClusterIP: "None",
					},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
				},
				Spec: sandboxv1beta1.SandboxSpec{},
			},
			wantNilService:        true,
			wantStatusService:     "",
			wantStatusServiceFQDN: "",
		},
		{
			name: "deletes owned service when service is explicitly false",
			initialObjs: []runtime.Object{
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
					},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{Service: new(false)}},
			},
			wantNilService:        true,
			wantServiceDeleted:    true,
			wantStatusService:     "",
			wantStatusServiceFQDN: "",
		},
		{
			name: "ignores unowned service when service is explicitly false",
			initialObjs: []runtime.Object{
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
					},
				},
			},
			sandbox: &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sandboxName,
					Namespace: sandboxNs,
					UID:       sandboxUID,
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{Service: new(false)}},
			},
			wantNilService:        true,
			wantStatusService:     "",
			wantStatusServiceFQDN: "",
		},
		{
			name: "refuses to adopt unowned service that lacks pool authorization label",
			initialObjs: []runtime.Object{
				&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sandboxName,
						Namespace:       sandboxNs,
						ResourceVersion: "1",
					},
				},
			},
			sandbox:     sandboxObj,
			wantService: nil,
			expectErr:   true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			r := SandboxReconciler{
				Client:        newFakeClient(append(tc.initialObjs, tc.sandbox)...),
				Scheme:        Scheme,
				Tracer:        asmetrics.NewNoOp(),
				ClusterDomain: "cluster.local",
			}

			svc, err := r.reconcileService(t.Context(), tc.sandbox, nameHash, true)
			if tc.expectErr {
				require.Error(t, err)
				require.Nil(t, svc)
				if tc.errContains != "" {
					require.Contains(t, err.Error(), tc.errContains)
				}
				// Verify that any initially unowned Service remains unowned (never adopted)
				for _, obj := range tc.initialObjs {
					if initialSvc, ok := obj.(*corev1.Service); ok {
						if len(initialSvc.OwnerReferences) == 0 {
							liveSvc := &corev1.Service{}
							err = r.Get(t.Context(), types.NamespacedName{Name: initialSvc.Name, Namespace: initialSvc.Namespace}, liveSvc)
							require.NoError(t, err)
							assert.Empty(t, liveSvc.OwnerReferences, "expected Service %q to remain unowned after failed reconcile", liveSvc.Name)
						}
					}
				}
			} else {
				require.NoError(t, err)
				if tc.wantNilService {
					require.Nil(t, svc)
				} else {
					require.NotNil(t, svc)
				}
			}

			// Verify status was set correctly
			if !tc.expectErr {
				require.Equal(t, tc.wantStatusService, tc.sandbox.Status.Service)
				require.Equal(t, tc.wantStatusServiceFQDN, tc.sandbox.Status.ServiceFQDN)
			}

			// Verify the live service in the fake client matches expected state
			if tc.wantService != nil {
				liveSvc := &corev1.Service{}
				err = r.Get(t.Context(), types.NamespacedName{
					Name: sandboxName, Namespace: sandboxNs,
				}, liveSvc)
				require.NoError(t, err)
				if diff := cmp.Diff(tc.wantService, liveSvc, cmpopts.IgnoreFields(metav1.TypeMeta{}, "APIVersion", "Kind")); diff != "" {
					t.Errorf("live service mismatch (-want +got):\n%s", diff)
				}
			} else if tc.wantServiceDeleted {
				liveSvc := &corev1.Service{}
				err = r.Get(t.Context(), types.NamespacedName{
					Name: sandboxName, Namespace: sandboxNs,
				}, liveSvc)
				require.True(t, k8serrors.IsNotFound(err), "expected service to be deleted but it still exists")
			}
		})
	}
}

func TestCheckOwnership(t *testing.T) {
	sandboxName := "test-sandbox"
	sandboxUID := types.UID("sandbox-uid-123")

	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name: sandboxName,
			UID:  sandboxUID,
		},
	}

	otherOwnerRef := metav1.OwnerReference{
		APIVersion:         "apps/v1",
		Kind:               "Deployment",
		Name:               "other-controller",
		UID:                "other-uid",
		Controller:         new(true),
		BlockOwnerDeletion: new(true),
	}

	sandboxOwnerRef := metav1.OwnerReference{
		APIVersion:         sandboxv1beta1.GroupVersion.String(),
		Kind:               sandboxv1beta1.SandboxKind,
		Name:               sandboxName,
		UID:                sandboxUID,
		Controller:         new(true),
		BlockOwnerDeletion: new(true),
	}

	testCases := []struct {
		name              string
		obj               client.Object
		wantOwnership     resourceOwnership
		wantControllerRef *metav1.OwnerReference
	}{
		{
			name: "pod owned by sandbox",
			obj: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "test-pod",
					OwnerReferences: []metav1.OwnerReference{sandboxOwnerRef},
				},
			},
			wantOwnership:     resourceOwnedBySandbox,
			wantControllerRef: &sandboxOwnerRef,
		},
		{
			name: "pod with no owner",
			obj: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "unowned-pod",
				},
			},
			wantOwnership:     resourceUnowned,
			wantControllerRef: nil,
		},
		{
			name: "pod owned by different controller",
			obj: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "foreign-pod",
					OwnerReferences: []metav1.OwnerReference{otherOwnerRef},
				},
			},
			wantOwnership:     resourceOwnedByOther,
			wantControllerRef: &otherOwnerRef,
		},
		{
			name: "service owned by sandbox",
			obj: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "test-service",
					OwnerReferences: []metav1.OwnerReference{sandboxOwnerRef},
				},
			},
			wantOwnership:     resourceOwnedBySandbox,
			wantControllerRef: &sandboxOwnerRef,
		},
		{
			name: "service with no owner",
			obj: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name: "unowned-service",
				},
			},
			wantOwnership:     resourceUnowned,
			wantControllerRef: nil,
		},
		{
			name: "service owned by different controller",
			obj: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "foreign-service",
					OwnerReferences: []metav1.OwnerReference{otherOwnerRef},
				},
			},
			wantOwnership:     resourceOwnedByOther,
			wantControllerRef: &otherOwnerRef,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ownership, controllerRef := checkOwnership(tc.obj, sandbox)
			require.Equal(t, tc.wantOwnership, ownership)
			require.Equal(t, tc.wantControllerRef, controllerRef)
		})
	}
}

func TestReconcilePVCs(t *testing.T) {
	sandboxName := "test-sandbox"
	sandboxNs := "test-ns"
	sandboxUID := types.UID("sandbox-uid-123")
	otherUID := types.UID("other-uid-456")
	pvcTemplateName := "data"
	pvcName := pvcTemplateName + "-" + sandboxName // "data-test-sandbox"
	nameHash := NameHash(sandboxName)

	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sandboxName,
			Namespace: sandboxNs,
			UID:       sandboxUID,
		},
		Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{
			{
				EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{Name: pvcTemplateName},
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceStorage: resource.MustParse("1Gi"),
						},
					},
				},
			},
		}},
		},
	}

	testCases := []struct {
		name                         string
		sandboxMutator               func(*sandboxv1beta1.Sandbox)
		initialObjs                  []runtime.Object
		expectErr                    bool
		errContains                  string
		expectOwner                  bool
		expectNonControllerOwnerRefs []metav1.OwnerReference
		// expectRetained requires the retained annotation and no tracking label.
		expectRetained bool
		// expectTrackingLabel requires the tracking label and no retained annotation.
		expectTrackingLabel bool
	}{
		{
			name:                "creates new PVC when none exists",
			expectErr:           false,
			expectOwner:         true,
			expectTrackingLabel: true,
		},
		{
			name: "creates new PVC without owner when retention policy is Retain",
			sandboxMutator: func(sb *sandboxv1beta1.Sandbox) {
				sb.Spec.PersistentVolumeClaimRetentionPolicy = &sandboxv1beta1.PersistentVolumeClaimRetentionPolicy{
					WhenDeleted: sandboxv1beta1.PersistentVolumeClaimRetentionPolicyRetain,
				}
			},
			expectErr:      false,
			expectOwner:    false,
			expectRetained: true,
		},
		{
			name: "uses existing PVC owned by this sandbox",
			initialObjs: []runtime.Object{
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      pvcName,
						Namespace: sandboxNs,
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion:         sandboxv1beta1.GroupVersion.String(),
								Kind:               sandboxv1beta1.SandboxKind,
								Name:               sandboxName,
								UID:                sandboxUID,
								Controller:         new(true),
								BlockOwnerDeletion: new(true),
							},
						},
					},
				},
			},
			expectErr:   false,
			expectOwner: true,
		},
		{
			name: "removes current sandbox owner from existing PVC when retention policy is Retain",
			sandboxMutator: func(sb *sandboxv1beta1.Sandbox) {
				sb.Spec.PersistentVolumeClaimRetentionPolicy = &sandboxv1beta1.PersistentVolumeClaimRetentionPolicy{
					WhenDeleted: sandboxv1beta1.PersistentVolumeClaimRetentionPolicyRetain,
				}
			},
			initialObjs: []runtime.Object{
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      pvcName,
						Namespace: sandboxNs,
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion:         "agents.x-k8s.io/v1beta1",
								Kind:               "Sandbox",
								Name:               sandboxName,
								UID:                sandboxUID,
								Controller:         new(true),
								BlockOwnerDeletion: new(true),
							},
							{
								APIVersion: "v1",
								Kind:       "ConfigMap",
								Name:       "audit-marker",
								UID:        "audit-marker-uid",
							},
						},
					},
				},
			},
			expectErr:      false,
			expectOwner:    false,
			expectRetained: true,
			expectNonControllerOwnerRefs: []metav1.OwnerReference{{
				APIVersion: "v1",
				Kind:       "ConfigMap",
				Name:       "audit-marker",
				UID:        "audit-marker-uid",
			}},
		},
		{
			name: "drops a non-controller sandbox owner reference when retention policy is Retain",
			sandboxMutator: func(sb *sandboxv1beta1.Sandbox) {
				sb.Spec.PersistentVolumeClaimRetentionPolicy = &sandboxv1beta1.PersistentVolumeClaimRetentionPolicy{
					WhenDeleted: sandboxv1beta1.PersistentVolumeClaimRetentionPolicyRetain,
				}
			},
			initialObjs: []runtime.Object{
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      pvcName,
						Namespace: sandboxNs,
						Labels:    map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash},
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: sandboxv1beta1.GroupVersion.String(),
								Kind:       sandboxv1beta1.SandboxKind,
								Name:       sandboxName,
								UID:        sandboxUID,
							},
							{
								APIVersion: "v1",
								Kind:       "ConfigMap",
								Name:       "unrelated",
								UID:        "unrelated-uid",
							},
						},
					},
				},
			},
			expectErr:      false,
			expectOwner:    false,
			expectRetained: true,
			expectNonControllerOwnerRefs: []metav1.OwnerReference{{
				APIVersion: "v1",
				Kind:       "ConfigMap",
				Name:       "unrelated",
				UID:        "unrelated-uid",
			}},
		},
		{
			name: "refuses PVC owned by a different controller",
			initialObjs: []runtime.Object{
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      pvcName,
						Namespace: sandboxNs,
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion:         "apps/v1",
								Kind:               "Deployment",
								Name:               "other-controller",
								UID:                otherUID,
								Controller:         new(true),
								BlockOwnerDeletion: new(true),
							},
						},
					},
				},
			},
			expectErr:   true,
			errContains: "is owned by",
		},
		{
			name: "adopts unowned PVC",
			initialObjs: []runtime.Object{
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      pvcName,
						Namespace: sandboxNs,
						Labels: map[string]string{
							sandboxv1beta1.SandboxAdoptableLabel: "true",
						},
					},
				},
			},
			expectErr:   false,
			expectOwner: true,
		},
		{
			name: "uses unowned PVC without adopting when retention policy is Retain",
			sandboxMutator: func(sb *sandboxv1beta1.Sandbox) {
				sb.Spec.PersistentVolumeClaimRetentionPolicy = &sandboxv1beta1.PersistentVolumeClaimRetentionPolicy{
					WhenDeleted: sandboxv1beta1.PersistentVolumeClaimRetentionPolicyRetain,
				}
			},
			initialObjs: []runtime.Object{
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      pvcName,
						Namespace: sandboxNs,
						Labels: map[string]string{
							sandboxv1beta1.SandboxAdoptableLabel: "true",
						},
					},
				},
			},
			expectErr:      false,
			expectOwner:    false,
			expectRetained: true,
		},
		{
			name: "uses unowned PVC carrying the retained annotation when retention policy is Retain",
			sandboxMutator: func(sb *sandboxv1beta1.Sandbox) {
				sb.Spec.PersistentVolumeClaimRetentionPolicy = &sandboxv1beta1.PersistentVolumeClaimRetentionPolicy{
					WhenDeleted: sandboxv1beta1.PersistentVolumeClaimRetentionPolicyRetain,
				}
			},
			initialObjs: []runtime.Object{
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:        pvcName,
						Namespace:   sandboxNs,
						Annotations: map[string]string{sandboxv1beta1.SandboxRetainedNameHashAnnotation: nameHash},
					},
				},
			},
			expectErr:      false,
			expectOwner:    false,
			expectRetained: true,
		},
		{
			// Retained by an earlier version, so the PVC still has the tracking label.
			name: "moves the tracking label of a legacy retained PVC to the retained annotation",
			sandboxMutator: func(sb *sandboxv1beta1.Sandbox) {
				sb.Spec.PersistentVolumeClaimRetentionPolicy = &sandboxv1beta1.PersistentVolumeClaimRetentionPolicy{
					WhenDeleted: sandboxv1beta1.PersistentVolumeClaimRetentionPolicyRetain,
				}
			},
			initialObjs: []runtime.Object{
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      pvcName,
						Namespace: sandboxNs,
						Labels:    map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash},
					},
				},
			},
			expectErr:      false,
			expectOwner:    false,
			expectRetained: true,
		},
		{
			name: "mounts a retained PVC without adopting it when retention policy is unset",
			initialObjs: []runtime.Object{
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:        pvcName,
						Namespace:   sandboxNs,
						Annotations: map[string]string{sandboxv1beta1.SandboxRetainedNameHashAnnotation: nameHash},
					},
				},
			},
			expectErr:      false,
			expectOwner:    false,
			expectRetained: true,
		},
		{
			name: "adopts a retained PVC when whenDeleted is explicitly Delete, such as after a switch from Retain",
			sandboxMutator: func(sb *sandboxv1beta1.Sandbox) {
				sb.Spec.PersistentVolumeClaimRetentionPolicy = &sandboxv1beta1.PersistentVolumeClaimRetentionPolicy{
					WhenDeleted: sandboxv1beta1.PersistentVolumeClaimRetentionPolicyDelete,
				}
			},
			initialObjs: []runtime.Object{
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:        pvcName,
						Namespace:   sandboxNs,
						Annotations: map[string]string{sandboxv1beta1.SandboxRetainedNameHashAnnotation: nameHash},
					},
				},
			},
			expectErr:           false,
			expectOwner:         true,
			expectTrackingLabel: true,
		},
		{
			name: "adopts a retained PVC labeled adoptable when retention policy is unset",
			initialObjs: []runtime.Object{
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:        pvcName,
						Namespace:   sandboxNs,
						Labels:      map[string]string{sandboxv1beta1.SandboxAdoptableLabel: "true"},
						Annotations: map[string]string{sandboxv1beta1.SandboxRetainedNameHashAnnotation: nameHash},
					},
				},
			},
			expectErr:           false,
			expectOwner:         true,
			expectTrackingLabel: true,
		},
		{
			name: "refuses unowned PVC retained for a different sandbox name",
			sandboxMutator: func(sb *sandboxv1beta1.Sandbox) {
				sb.Spec.PersistentVolumeClaimRetentionPolicy = &sandboxv1beta1.PersistentVolumeClaimRetentionPolicy{
					WhenDeleted: sandboxv1beta1.PersistentVolumeClaimRetentionPolicyRetain,
				}
			},
			initialObjs: []runtime.Object{
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:        pvcName,
						Namespace:   sandboxNs,
						Annotations: map[string]string{sandboxv1beta1.SandboxRetainedNameHashAnnotation: NameHash("another-sandbox")},
					},
				},
			},
			expectErr:   true,
			errContains: "retained annotation",
		},
		{
			// PVC names can collide across Sandboxes: template "data" with Sandbox
			// "a-b" and template "data-a" with Sandbox "b" both use data-a-b.
			name: "refuses an adoptable PVC retained for a different sandbox when retention policy is Delete",
			initialObjs: []runtime.Object{
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:        pvcName,
						Namespace:   sandboxNs,
						Labels:      map[string]string{sandboxv1beta1.SandboxAdoptableLabel: "true"},
						Annotations: map[string]string{sandboxv1beta1.SandboxRetainedNameHashAnnotation: NameHash("another-sandbox")},
					},
				},
			},
			expectErr:   true,
			errContains: "retained annotation",
		},
		{
			name: "refuses an adoptable PVC retained for a different sandbox when retention policy is Retain",
			sandboxMutator: func(sb *sandboxv1beta1.Sandbox) {
				sb.Spec.PersistentVolumeClaimRetentionPolicy = &sandboxv1beta1.PersistentVolumeClaimRetentionPolicy{
					WhenDeleted: sandboxv1beta1.PersistentVolumeClaimRetentionPolicyRetain,
				}
			},
			initialObjs: []runtime.Object{
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:        pvcName,
						Namespace:   sandboxNs,
						Labels:      map[string]string{sandboxv1beta1.SandboxAdoptableLabel: "true"},
						Annotations: map[string]string{sandboxv1beta1.SandboxRetainedNameHashAnnotation: NameHash("another-sandbox")},
					},
				},
			},
			expectErr:   true,
			errContains: "retained annotation",
		},
		{
			name: "adopts unowned PVC carrying legacy tracking label when adoptable label is absent",
			initialObjs: []runtime.Object{
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      pvcName,
						Namespace: sandboxNs,
						Labels: map[string]string{
							sandboxv1beta1.SandboxNameHashLabel: nameHash,
						},
					},
				},
			},
			expectErr:   false,
			expectOwner: true,
		},
		{
			name: "refuses to adopt unowned PVC that lacks pool authorization label",
			initialObjs: []runtime.Object{
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      pvcName,
						Namespace: sandboxNs,
					},
				},
			},
			expectErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			sandbox := sandbox.DeepCopy()
			if tc.sandboxMutator != nil {
				tc.sandboxMutator(sandbox)
			}
			r := SandboxReconciler{
				Client: newFakeClient(append(tc.initialObjs, sandbox)...),
				Scheme: Scheme,
				Tracer: asmetrics.NewNoOp(),
			}

			err := r.reconcilePVCs(t.Context(), sandbox, nameHash)
			if tc.expectErr {
				require.Error(t, err)
				if tc.errContains != "" {
					require.Contains(t, err.Error(), tc.errContains)
				}
				// Verify that any initially unowned PVC remains unowned (never adopted)
				for _, obj := range tc.initialObjs {
					if initialPVC, ok := obj.(*corev1.PersistentVolumeClaim); ok {
						if len(initialPVC.OwnerReferences) == 0 {
							livePVC := &corev1.PersistentVolumeClaim{}
							err = r.Get(t.Context(), types.NamespacedName{Name: initialPVC.Name, Namespace: initialPVC.Namespace}, livePVC)
							require.NoError(t, err)
							assert.Empty(t, livePVC.OwnerReferences, "expected PVC %q to remain unowned after failed reconcile", livePVC.Name)
							assert.Equal(t, initialPVC.Annotations[sandboxv1beta1.SandboxRetainedNameHashAnnotation], livePVC.Annotations[sandboxv1beta1.SandboxRetainedNameHashAnnotation],
								"expected PVC %q to keep its retained annotation after failed reconcile", livePVC.Name)
						}
					}
				}
				return
			}

			require.NoError(t, err)

			// Verify PVC exists and is owned by the sandbox.
			livePVC := &corev1.PersistentVolumeClaim{}
			err = r.Get(t.Context(), types.NamespacedName{Name: pvcName, Namespace: sandboxNs}, livePVC)
			require.NoError(t, err)
			ownerRef := metav1.GetControllerOf(livePVC)
			if tc.expectOwner {
				require.NotNil(t, ownerRef, "PVC should have a controller owner reference")
				require.Equal(t, sandboxUID, ownerRef.UID, "PVC controller reference UID should match sandbox UID")
			} else {
				require.Nil(t, ownerRef, "PVC should not have a controller owner reference")
			}
			if tc.expectNonControllerOwnerRefs != nil {
				nonControllerOwnerRefs := make([]metav1.OwnerReference, 0, len(livePVC.OwnerReferences))
				for _, ownerRef := range livePVC.OwnerReferences {
					if ownerRef.Controller == nil || !*ownerRef.Controller {
						nonControllerOwnerRefs = append(nonControllerOwnerRefs, ownerRef)
					}
				}
				require.ElementsMatch(t, tc.expectNonControllerOwnerRefs, nonControllerOwnerRefs)
			}
			if tc.expectRetained {
				assert.NotContains(t, livePVC.Labels, sandboxv1beta1.SandboxNameHashLabel, "a retained PVC must not carry the tracking label")
				assert.Equal(t, nameHash, livePVC.Annotations[sandboxv1beta1.SandboxRetainedNameHashAnnotation], "a retained PVC should carry the retained annotation")
			}
			if tc.expectTrackingLabel {
				assert.Equal(t, nameHash, livePVC.Labels[sandboxv1beta1.SandboxNameHashLabel], "an owned PVC should carry the tracking label")
				assert.NotContains(t, livePVC.Annotations, sandboxv1beta1.SandboxRetainedNameHashAnnotation)
			}
		})
	}
}

// TestReconcileAdoptsOnlyForLiveSandbox runs Reconcile with a cached Sandbox
// that looks live, while the API server's copy is being deleted, gone, or
// recreated with a new UID. The unowned children carrying its tracking label
// must stay unowned unless the API server's copy is live.
func TestReconcileAdoptsOnlyForLiveSandbox(t *testing.T) {
	sandboxName := "test-sandbox"
	sandboxNs := "test-ns"
	nameHash := NameHash(sandboxName)
	pvcName := "data-" + sandboxName

	cachedSandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sandboxName,
			Namespace: sandboxNs,
			UID:       sandboxUID,
		},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}},
				},
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{{
					EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{Name: "data"},
				}},
				Service: new(true),
			},
			OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
		},
	}
	releasedChildren := func() []runtime.Object {
		labels := map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash}
		return []runtime.Object{
			&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: pvcName, Namespace: sandboxNs, Labels: labels}},
			&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: sandboxName, Namespace: sandboxNs, Labels: labels}},
			&corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: sandboxName, Namespace: sandboxNs, Labels: labels},
				Spec:       corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone},
			},
		}
	}

	deletingSandbox := cachedSandbox.DeepCopy()
	deletingSandbox.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	deletingSandbox.Finalizers = []string{metav1.FinalizerOrphanDependents}
	recreatedSandbox := cachedSandbox.DeepCopy()
	recreatedSandbox.UID = "recreated-sandbox-uid"

	testCases := []struct {
		name        string
		apiSandbox  *sandboxv1beta1.Sandbox
		wantAdopted bool
	}{
		{name: "sandbox is being deleted", apiSandbox: deletingSandbox},
		{name: "sandbox is gone"},
		{name: "sandbox was recreated with a new UID", apiSandbox: recreatedSandbox},
		{name: "sandbox is live", apiSandbox: cachedSandbox, wantAdopted: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var apiObjs []runtime.Object
			if tc.apiSandbox != nil {
				apiObjs = append(apiObjs, tc.apiSandbox.DeepCopy())
			}
			r := SandboxReconciler{
				Client:    newFakeClient(append(releasedChildren(), cachedSandbox.DeepCopy())...),
				APIReader: newFakeClient(apiObjs...),
				Scheme:    Scheme,
				Tracer:    asmetrics.NewNoOp(),
			}

			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: sandboxName, Namespace: sandboxNs}})
			require.NoError(t, err)

			for _, child := range []client.Object{&corev1.PersistentVolumeClaim{}, &corev1.Pod{}, &corev1.Service{}} {
				name := sandboxName
				if _, isPVC := child.(*corev1.PersistentVolumeClaim); isPVC {
					name = pvcName
				}
				require.NoError(t, r.Get(t.Context(), types.NamespacedName{Name: name, Namespace: sandboxNs}, child))
				if !tc.wantAdopted {
					assert.Empty(t, child.GetOwnerReferences(), "expected %T %q to stay unowned", child, name)
					continue
				}
				ownerRef := metav1.GetControllerOf(child)
				require.NotNil(t, ownerRef, "expected %T %q to be adopted", child, name)
				assert.Equal(t, sandboxUID, ownerRef.UID, "expected %T %q to be adopted by the live sandbox", child, name)
			}
		})
	}
}

func TestReconcilePVCsReturnsErrorWhenSandboxReadFails(t *testing.T) {
	sandboxName := "test-sandbox"
	sandboxNs := "test-ns"
	nameHash := NameHash(sandboxName)
	pvcName := "data-" + sandboxName
	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: sandboxName, Namespace: sandboxNs, UID: sandboxUID},
		Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
			VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{{
				EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{Name: "data"},
			}},
		}},
	}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name: pvcName, Namespace: sandboxNs,
		Labels: map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash},
	}}
	r := SandboxReconciler{
		Client: newFakeClient(pvc, sandbox),
		APIReader: newFakeClientWithInterceptor(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return errors.New("apiserver unavailable")
			},
		}),
		Scheme: Scheme,
		Tracer: asmetrics.NewNoOp(),
	}

	err := r.reconcilePVCs(t.Context(), sandbox, nameHash)
	require.ErrorContains(t, err, "apiserver unavailable")

	livePVC := &corev1.PersistentVolumeClaim{}
	require.NoError(t, r.Get(t.Context(), types.NamespacedName{Name: pvcName, Namespace: sandboxNs}, livePVC))
	assert.Empty(t, livePVC.OwnerReferences)
}

func TestReconcilePVCsRetentionConflictPreservesConcurrentOwnerReference(t *testing.T) {
	const (
		sandboxName = "retention-conflict-sandbox"
		sandboxNs   = "retention-conflict-ns"
		pvcName     = "data-retention-conflict-sandbox"
	)

	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: sandboxName, Namespace: sandboxNs, UID: sandboxUID},
		Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
			VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{{
				EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{Name: "data"},
				Spec: corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1Gi"),
					}},
				},
			}},
			PersistentVolumeClaimRetentionPolicy: &sandboxv1beta1.PersistentVolumeClaimRetentionPolicy{
				WhenDeleted: sandboxv1beta1.PersistentVolumeClaimRetentionPolicyRetain,
			},
		}},
	}
	otherRef := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "audit-marker", UID: types.UID("audit-marker-uid")}
	concurrentRef := metav1.OwnerReference{APIVersion: "v1", Kind: "Secret", Name: "concurrent-marker", UID: types.UID("concurrent-marker-uid")}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name: pvcName, Namespace: sandboxNs,
		OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName), otherRef},
	}}

	rawClient := newFakeClient(sandbox, pvc)
	injected := false
	fakeClient := interceptor.NewClient(rawClient, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*corev1.PersistentVolumeClaim); ok && !injected {
				injected = true
				livePVC := &corev1.PersistentVolumeClaim{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pvc), livePVC))
				livePVC.OwnerReferences = append(livePVC.OwnerReferences, concurrentRef)
				require.NoError(t, c.Update(ctx, livePVC))
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	r := SandboxReconciler{Client: fakeClient, Scheme: Scheme, Tracer: asmetrics.NewNoOp()}

	err := r.reconcilePVCs(t.Context(), sandbox, NameHash(sandboxName))
	require.Error(t, err)
	require.True(t, k8serrors.IsConflict(err), "expected owner-ref removal to use an optimistic-lock patch")

	livePVC := &corev1.PersistentVolumeClaim{}
	require.NoError(t, rawClient.Get(t.Context(), client.ObjectKeyFromObject(pvc), livePVC))
	require.ElementsMatch(t, []metav1.OwnerReference{sandboxControllerRef(sandboxName), otherRef, concurrentRef}, livePVC.OwnerReferences)
}

// TestReconcilePVCsAdoptionConflictPreservesConcurrentOwnerReference checks
// that adopting an unowned PVC does not overwrite an owner reference that
// another writer adds after the controller reads the PVC.
func TestReconcilePVCsAdoptionConflictPreservesConcurrentOwnerReference(t *testing.T) {
	const (
		sandboxName = "adoption-conflict-sandbox"
		sandboxNs   = "adoption-conflict-ns"
		pvcName     = "data-adoption-conflict-sandbox"
	)

	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: sandboxName, Namespace: sandboxNs, UID: sandboxUID},
		Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
			VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{{
				EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{Name: "data"},
			}},
		}},
	}
	concurrentRef := metav1.OwnerReference{APIVersion: "v1", Kind: "Secret", Name: "concurrent-marker", UID: types.UID("concurrent-marker-uid")}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name: pvcName, Namespace: sandboxNs,
		Labels: map[string]string{sandboxv1beta1.SandboxNameHashLabel: NameHash(sandboxName)},
	}}

	rawClient := newFakeClient(sandbox, pvc)
	injected := false
	fakeClient := interceptor.NewClient(rawClient, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*corev1.PersistentVolumeClaim); ok && !injected {
				injected = true
				livePVC := &corev1.PersistentVolumeClaim{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(pvc), livePVC))
				livePVC.OwnerReferences = append(livePVC.OwnerReferences, concurrentRef)
				require.NoError(t, c.Update(ctx, livePVC))
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	r := SandboxReconciler{Client: fakeClient, Scheme: Scheme, Tracer: asmetrics.NewNoOp()}

	err := r.reconcilePVCs(t.Context(), sandbox, NameHash(sandboxName))
	require.Error(t, err)
	require.True(t, k8serrors.IsConflict(err), "expected adoption to use an optimistic-lock patch")

	livePVC := &corev1.PersistentVolumeClaim{}
	require.NoError(t, rawClient.Get(t.Context(), client.ObjectKeyFromObject(pvc), livePVC))
	require.Equal(t, []metav1.OwnerReference{concurrentRef}, livePVC.OwnerReferences)
}

// TestRetainedPVCReusedBySameNameSandbox pins what happens to a PVC that a
// deleted Sandbox retained when a new Sandbox of the same name reconciles in
// the same namespace. The new Sandbox mounts the retained PVC. It takes
// ownership when it sets whenDeleted to Delete, or when it has no policy and
// the PVC is labeled adoptable.
func TestRetainedPVCReusedBySameNameSandbox(t *testing.T) {
	const (
		sandboxName = "reused-name"
		sandboxNs   = "reused-ns"
		pvcName     = "data-reused-name"
		markerKey   = "test/retained-data"
	)
	retain := sandboxv1beta1.PersistentVolumeClaimRetentionPolicyRetain
	del := sandboxv1beta1.PersistentVolumeClaimRetentionPolicyDelete
	nameHash := NameHash(sandboxName)

	newSandbox := func(uid types.UID, policy sandboxv1beta1.PersistentVolumeClaimRetentionPolicyType) *sandboxv1beta1.Sandbox {
		// An empty policy leaves persistentVolumeClaimRetentionPolicy unset, as a
		// downgrade to a controller without PVC retention support does.
		var retention *sandboxv1beta1.PersistentVolumeClaimRetentionPolicy
		if policy != "" {
			retention = &sandboxv1beta1.PersistentVolumeClaimRetentionPolicy{WhenDeleted: policy}
		}
		return &sandboxv1beta1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{Name: sandboxName, Namespace: sandboxNs, UID: uid},
			Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{{
					EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{Name: "data"},
					Spec: corev1.PersistentVolumeClaimSpec{
						AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
						Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
							corev1.ResourceStorage: resource.MustParse("1Gi"),
						}},
					},
				}},
				PersistentVolumeClaimRetentionPolicy: retention,
			}},
		}
	}

	for _, tc := range []struct {
		name           string
		policy         sandboxv1beta1.PersistentVolumeClaimRetentionPolicyType
		labelAdoptable bool
		wantOwned      bool
	}{
		{name: "a Retain Sandbox mounts the PVC and leaves it unowned", policy: retain},
		{name: "a Sandbox that sets Delete adopts the PVC, so it is deleted with that Sandbox", policy: del, wantOwned: true},
		{name: "a Sandbox without the policy mounts the PVC without adopting it"},
		{name: "a Sandbox without the policy adopts the PVC once it is labeled adoptable", labelAdoptable: true, wantOwned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := newSandbox("first-uid", retain)
			c := newFakeClient(first)
			r := SandboxReconciler{Client: c, Scheme: Scheme, Tracer: asmetrics.NewNoOp()}
			pvcKey := types.NamespacedName{Name: pvcName, Namespace: sandboxNs}

			require.NoError(t, r.reconcilePVCs(t.Context(), first, nameHash))
			retained := &corev1.PersistentVolumeClaim{}
			require.NoError(t, c.Get(t.Context(), pvcKey, retained))
			require.Empty(t, retained.OwnerReferences, "a Retain Sandbox should create its PVC without an owner")
			require.NotContains(t, retained.Labels, sandboxv1beta1.SandboxNameHashLabel, "a retained PVC must not carry the tracking label")
			require.Equal(t, nameHash, retained.Annotations[sandboxv1beta1.SandboxRetainedNameHashAnnotation])

			// Mark the PVC so the test can tell reuse from a delete and re-create.
			retained.Annotations[markerKey] = "true"
			if tc.labelAdoptable {
				if retained.Labels == nil {
					retained.Labels = map[string]string{}
				}
				retained.Labels[sandboxv1beta1.SandboxAdoptableLabel] = "true"
			}
			require.NoError(t, c.Update(t.Context(), retained))
			require.NoError(t, c.Delete(t.Context(), first))

			second := newSandbox("second-uid", tc.policy)
			require.NoError(t, c.Create(t.Context(), second))
			require.NoError(t, r.reconcilePVCs(t.Context(), second, nameHash))

			reused := &corev1.PersistentVolumeClaim{}
			require.NoError(t, c.Get(t.Context(), pvcKey, reused))
			require.Equal(t, "true", reused.Annotations[markerKey], "the new Sandbox should reuse the retained PVC")
			owner := metav1.GetControllerOf(reused)
			if tc.wantOwned {
				require.NotNil(t, owner, "the new Sandbox should adopt the retained PVC")
				require.Equal(t, second.UID, owner.UID)
				require.NotContains(t, reused.Annotations, sandboxv1beta1.SandboxRetainedNameHashAnnotation, "an adopted PVC is no longer retained")
				require.Equal(t, nameHash, reused.Labels[sandboxv1beta1.SandboxNameHashLabel], "an adopted PVC gets its tracking label back")
			} else {
				require.Empty(t, reused.OwnerReferences, "the new Sandbox should not adopt the retained PVC")
				require.Equal(t, nameHash, reused.Annotations[sandboxv1beta1.SandboxRetainedNameHashAnnotation])
			}
		})
	}
}

func TestSandboxExpiry(t *testing.T) {
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)

	testCases := []struct {
		name           string
		shutdownTime   *metav1.Time
		deletionPolicy sandboxv1beta1.ShutdownPolicy
		wantExpired    bool
		wantRequeue    time.Duration
	}{
		{
			name:         "nil shutdown time",
			shutdownTime: nil,
			wantExpired:  false,
			wantRequeue:  0,
		},
		{
			name:         "shutdown time in future",
			shutdownTime: new(metav1.NewTime(now.Add(2 * time.Hour))),
			wantExpired:  false,
			wantRequeue:  2 * time.Hour,
		},
		{
			name:         "shutdown time at current time expires immediately",
			shutdownTime: new(metav1.NewTime(now)),
			wantExpired:  true,
			wantRequeue:  0,
		},
		{
			name:         "shutdown time shortly in future uses minimum requeue",
			shutdownTime: new(metav1.NewTime(now.Add(500 * time.Millisecond))),
			wantExpired:  false,
			wantRequeue:  2 * time.Second,
		},
		{
			name:           "shutdown time in past - retain",
			shutdownTime:   new(metav1.NewTime(now.Add(-10 * time.Second))),
			deletionPolicy: sandboxv1beta1.ShutdownPolicyRetain,
			wantExpired:    true,
			wantRequeue:    0,
		},
		{
			name:           "shutdown time in past - delete",
			shutdownTime:   new(metav1.NewTime(now.Add(-1 * time.Minute))),
			deletionPolicy: sandboxv1beta1.ShutdownPolicyDelete,
			wantExpired:    true,
			wantRequeue:    0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			sandbox := &sandboxv1beta1.Sandbox{}
			sandbox.Spec.ShutdownTime = tc.shutdownTime
			if tc.deletionPolicy != "" {
				sandbox.Spec.ShutdownPolicy = new(tc.deletionPolicy)
			}
			expired, requeueAfter := checkSandboxExpiry(sandbox, now)
			require.Equal(t, tc.wantExpired, expired)
			require.Equal(t, tc.wantRequeue, requeueAfter)
		})
	}
}

// TestReconcileChildResourcesSuspendedForeignPodDoesNotLeakIPOrNodeName verifies
// that when a Sandbox is suspended and a Pod with its name exists but is owned by a
// different controller, reconcilePod surfaces that Pod (so the Suspended condition
// can report PodNotOwned) but its runtime status (PodIPs, NodeName) must NOT leak
// into the Sandbox's status.
func TestReconcileChildResourcesSuspendedForeignPodDoesNotLeakIPOrNodeName(t *testing.T) {
	sandboxName := "sandbox-unowned"
	sandboxNs := "default"
	nameHash := NameHash(sandboxName)

	sandboxObj := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: sandboxName, Namespace: sandboxNs, UID: "sandbox-uid-123"},
		Spec: sandboxv1beta1.SandboxSpec{
			// Suspended so reconcilePod surfaces the foreign pod (non-nil). In Running
			// mode a foreign pod returns nil+err and never reaches the ownership guard.
			OperatingMode: sandboxv1beta1.SandboxOperatingModeSuspended,
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test"}}},
				},
			},
		},
	}

	sandboxObj.Status.PodIPs = []string{"10.244.0.5"}
	sandboxObj.Status.NodeName = "old-node"

	foreignPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sandboxName,
			Namespace: sandboxNs,
			Labels:    map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash},
			OwnerReferences: []metav1.OwnerReference{
				{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "other-rs", UID: "other-uid-999", Controller: new(true)},
			},
		},
		Spec:   corev1.PodSpec{NodeName: "node-foreign", Containers: []corev1.Container{{Name: "test"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIPs: []corev1.PodIP{{IP: "192.168.1.100"}}},
	}

	r := &SandboxReconciler{
		Client:        newFakeClient(sandboxObj, foreignPod),
		Scheme:        Scheme,
		Tracer:        asmetrics.NewNoOp(),
		ClusterDomain: "cluster.local",
	}

	// Refusing to delete a foreign pod is a steady state, not an error.
	_, err := r.reconcileChildResources(t.Context(), sandboxObj, nil)
	require.NoError(t, err)

	assert.Nil(t, sandboxObj.Status.PodIPs, "foreign pod IPs must NOT leak into sandbox status")
	assert.Empty(t, sandboxObj.Status.NodeName, "foreign pod NodeName must NOT leak into sandbox status")
	assert.Equal(t, sandboxv1beta1.SandboxNameHashLabel+"="+NameHash(sandboxObj.Name)+","+sandboxv1beta1.SandboxUIDLabel+"="+string(sandboxObj.UID), sandboxObj.Status.LabelSelector, "LabelSelector must be set for any non-nil pod (including foreign pods)")

	// Confirm we actually hit the foreign-pod path (guards against silently
	// regressing to the pod==nil clearing, which would pass the asserts above for
	// the wrong reason).
	cond := meta.FindStatusCondition(sandboxObj.Status.Conditions, string(sandboxv1beta1.SandboxConditionSuspended))
	require.NotNil(t, cond)
	assert.Equal(t, sandboxv1beta1.SandboxReasonSuspendedPodNotOwned, cond.Reason)
}

// TestPodScheduledConditionReportsPodAbsent verifies the PodScheduled condition
// mirrors the backing pod's scheduling state while the pod exists and reports
// False with reason PodAbsent once the pod is gone (here via suspension),
// rather than being removed or keeping the pod's last scheduling state.
func TestPodScheduledConditionReportsPodAbsent(t *testing.T) {
	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "podscheduled-sandbox",
			Namespace:  "default",
			UID:        sandboxUID,
			Generation: 1,
		},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
				},
			},
			OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
		},
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            sandbox.Name,
			Namespace:       sandbox.Namespace,
			OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandbox.Name)},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "test-container"}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			Conditions: []corev1.PodCondition{
				{
					Type:    corev1.PodScheduled,
					Status:  corev1.ConditionFalse,
					Reason:  corev1.PodReasonUnschedulable,
					Message: "0/3 nodes are available: 3 Insufficient cpu.",
				},
			},
		},
	}

	r := &SandboxReconciler{
		Client: newFakeClient(sandbox, pod),
		Scheme: Scheme,
		Tracer: asmetrics.NewNoOp(),
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: sandbox.Name, Namespace: sandbox.Namespace}}

	_, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)

	updatedSandbox := &sandboxv1beta1.Sandbox{}
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, updatedSandbox))
	scheduledCondition := meta.FindStatusCondition(updatedSandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionPodScheduled))
	require.NotNil(t, scheduledCondition)
	require.Equal(t, metav1.ConditionFalse, scheduledCondition.Status)
	require.Equal(t, string(corev1.PodReasonUnschedulable), scheduledCondition.Reason)
	require.Equal(t, pod.Status.Conditions[0].Message, scheduledCondition.Message)

	// Suspend the sandbox; the pod is deleted and the condition must stop
	// mirroring it.
	updatedSandbox.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
	require.NoError(t, r.Update(t.Context(), updatedSandbox))

	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	// Second pass observes the deleted pod.
	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)

	require.NoError(t, r.Get(t.Context(), req.NamespacedName, updatedSandbox))
	scheduledCondition = meta.FindStatusCondition(updatedSandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionPodScheduled))
	require.NotNil(t, scheduledCondition)
	require.Equal(t, metav1.ConditionFalse, scheduledCondition.Status)
	require.Equal(t, sandboxv1beta1.SandboxReasonPodAbsent, scheduledCondition.Reason)
	require.NotNil(t, meta.FindStatusCondition(updatedSandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionSuspended)))
}

// TestPodScheduledConditionUnknownWhenPodLookupFails verifies that a failed Pod
// lookup is not mistaken for a confirmed absent Pod: PodScheduled must report
// Unknown rather than PodAbsent, which would imply the Sandbox has no backing
// Pod.
func TestPodScheduledConditionUnknownWhenPodLookupFails(t *testing.T) {
	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "podscheduled-lookup-fail",
			Namespace:  "default",
			UID:        sandboxUID,
			Generation: 1,
		},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
				},
			},
			OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
		},
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            sandbox.Name,
			Namespace:       sandbox.Namespace,
			OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandbox.Name)},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodScheduled, Status: corev1.ConditionTrue},
			},
		},
	}

	// failPodGet toggles Pod Get failures on so the first reconcile can establish
	// the condition and the second can observe the lookup failure.
	failPodGet := false
	inner := newFakeClient(sandbox, pod)
	fc := interceptor.NewClient(inner, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, isPod := obj.(*corev1.Pod); isPod && failPodGet {
				return k8serrors.NewInternalError(errors.New("pod get failed"))
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	r := &SandboxReconciler{
		Client: fc,
		Scheme: Scheme,
		Tracer: asmetrics.NewNoOp(),
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: sandbox.Name, Namespace: sandbox.Namespace}}

	_, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)

	updatedSandbox := &sandboxv1beta1.Sandbox{}
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, updatedSandbox))
	scheduled := meta.FindStatusCondition(updatedSandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionPodScheduled))
	require.NotNil(t, scheduled)
	require.Equal(t, metav1.ConditionTrue, scheduled.Status)

	// Now make the Pod lookup fail. The condition must report Unknown, not the
	// PodAbsent state of a genuinely absent pod.
	failPodGet = true
	_, err = r.Reconcile(t.Context(), req)
	require.Error(t, err, "reconcile must surface the pod lookup failure")

	require.NoError(t, r.Get(t.Context(), req.NamespacedName, updatedSandbox))
	scheduled = meta.FindStatusCondition(updatedSandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionPodScheduled))
	require.NotNil(t, scheduled, "PodScheduled must be retained when the pod lookup fails")
	require.Equal(t, metav1.ConditionUnknown, scheduled.Status)
	require.Equal(t, sandboxv1beta1.SandboxReasonPodSchedulingUnknown, scheduled.Reason)
}

// TestSuspendedConditionUnknownWhenPodLookupFails pins the pod error reaching
// the Pod-derived conditions. reconcileChildResources reuses err for both the
// Pod and the Service (the Service's := only introduces svc), so passing it
// straight through hands computeSuspendedCondition the Service error and makes
// its pod-state-unknown branch unreachable: a suspended Sandbox whose Pod could
// not be read then reports Suspended=True/PodTerminated, claiming the Pod is
// gone when its state is simply unknown.
func TestSuspendedConditionUnknownWhenPodLookupFails(t *testing.T) {
	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "suspended-lookup-fail",
			Namespace:  "default",
			UID:        sandboxUID,
			Generation: 1,
		},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
				},
			},
			OperatingMode: sandboxv1beta1.SandboxOperatingModeSuspended,
		},
	}

	fc := interceptor.NewClient(newFakeClient(sandbox), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, isPod := obj.(*corev1.Pod); isPod {
				return k8serrors.NewInternalError(errors.New("pod get failed"))
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	r := &SandboxReconciler{
		Client: fc,
		Scheme: Scheme,
		Tracer: asmetrics.NewNoOp(),
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: sandbox.Name, Namespace: sandbox.Namespace}}

	_, err := r.Reconcile(t.Context(), req)
	require.Error(t, err, "reconcile must surface the pod lookup failure")

	updatedSandbox := &sandboxv1beta1.Sandbox{}
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, updatedSandbox))
	suspended := meta.FindStatusCondition(updatedSandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionSuspended))
	require.NotNil(t, suspended)
	require.Equal(t, metav1.ConditionUnknown, suspended.Status,
		"the pod lookup failed, so suspension cannot be confirmed")
	require.Equal(t, sandboxv1beta1.SandboxReasonSuspendedPodStateUnknown, suspended.Reason)
	ready := meta.FindStatusCondition(updatedSandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
	require.NotNil(t, ready)
	require.Equal(t, "Error seen: pod get failed: Internal error occurred: pod get failed", ready.Message,
		"the wrapped Pod error must be routed to conditions exactly once")
}

func TestSandboxShutdownExpiryUsesTwoPassAndPreservesFinishedCondition(t *testing.T) {
	testCases := []struct {
		name           string
		phase          corev1.PodPhase
		finishedReason string
	}{
		{
			name:           "succeeded pod",
			phase:          corev1.PodSucceeded,
			finishedReason: sandboxv1beta1.SandboxReasonPodSucceeded,
		},
		{
			name:           "failed pod",
			phase:          corev1.PodFailed,
			finishedReason: sandboxv1beta1.SandboxReasonPodFailed,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			shutdownTime := metav1.NewTime(time.Now().Add(time.Hour))
			sandbox := &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "ttl-finished-sandbox",
					Namespace:  "default",
					UID:        sandboxUID,
					Generation: 1,
				},
				Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{Service: new(true),
					PodTemplate: sandboxv1beta1.PodTemplate{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "test-container"}},
						},
					}}, Lifecycle: sandboxv1beta1.Lifecycle{
					ShutdownTime:   &shutdownTime,
					ShutdownPolicy: ptr.To(sandboxv1beta1.ShutdownPolicyRetain),
				},
				},
			}

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandbox.Name,
					Namespace:       sandbox.Namespace,
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandbox.Name)},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test-container"}},
				},
				Status: corev1.PodStatus{Phase: tc.phase},
			}

			service := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandbox.Name,
					Namespace:       sandbox.Namespace,
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandbox.Name)},
				},
				Spec: corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone},
			}

			r := &SandboxReconciler{
				Client: newFakeClient(sandbox, pod, service),
				Scheme: Scheme,
				Tracer: asmetrics.NewNoOp(),
			}

			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: sandbox.Name, Namespace: sandbox.Namespace}}

			result, err := r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			require.Greater(t, result.RequeueAfter, time.Duration(0))

			updatedSandbox := &sandboxv1beta1.Sandbox{}
			require.NoError(t, r.Get(t.Context(), req.NamespacedName, updatedSandbox))
			finishedCondition := meta.FindStatusCondition(updatedSandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionFinished))
			require.NotNil(t, finishedCondition)
			require.Equal(t, tc.finishedReason, finishedCondition.Reason)
			require.NotNil(t, meta.FindStatusCondition(updatedSandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionPodScheduled)))
			require.NoError(t, r.Get(t.Context(), types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}, &corev1.Pod{}))
			require.NoError(t, r.Get(t.Context(), types.NamespacedName{Name: service.Name, Namespace: service.Namespace}, &corev1.Service{}))

			expiredShutdownTime := metav1.NewTime(time.Now().Add(-1 * time.Minute))
			updatedSandbox.Spec.ShutdownTime = &expiredShutdownTime
			require.NoError(t, r.Update(t.Context(), updatedSandbox))

			result, err = r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			require.Greater(t, result.RequeueAfter, time.Duration(0))

			require.NoError(t, r.Get(t.Context(), req.NamespacedName, updatedSandbox))
			readyCondition := meta.FindStatusCondition(updatedSandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
			require.NotNil(t, readyCondition)
			require.Equal(t, sandboxv1beta1.SandboxReasonExpired, readyCondition.Reason)
			finishedCondition = meta.FindStatusCondition(updatedSandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionFinished))
			require.NotNil(t, finishedCondition)
			require.Equal(t, tc.finishedReason, finishedCondition.Reason)
			// Expiry reports PodScheduled as False/SandboxExpired while
			// Finished is preserved.
			podScheduled := meta.FindStatusCondition(updatedSandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionPodScheduled))
			require.NotNil(t, podScheduled)
			require.Equal(t, metav1.ConditionFalse, podScheduled.Status)
			require.Equal(t, sandboxv1beta1.SandboxReasonExpired, podScheduled.Reason)
			require.NoError(t, r.Get(t.Context(), types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}, &corev1.Pod{}))
			require.NoError(t, r.Get(t.Context(), types.NamespacedName{Name: service.Name, Namespace: service.Namespace}, &corev1.Service{}))

			result, err = r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			require.Zero(t, result.RequeueAfter)

			err = r.Get(t.Context(), types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}, &corev1.Pod{})
			require.True(t, k8serrors.IsNotFound(err))
			err = r.Get(t.Context(), types.NamespacedName{Name: service.Name, Namespace: service.Namespace}, &corev1.Service{})
			require.True(t, k8serrors.IsNotFound(err))

			require.NoError(t, r.Get(t.Context(), req.NamespacedName, updatedSandbox))
			readyCondition = meta.FindStatusCondition(updatedSandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
			require.NotNil(t, readyCondition)
			require.Equal(t, sandboxv1beta1.SandboxReasonExpired, readyCondition.Reason)
			finishedCondition = meta.FindStatusCondition(updatedSandbox.Status.Conditions, string(sandboxv1beta1.SandboxConditionFinished))
			require.NotNil(t, finishedCondition)
			require.Equal(t, tc.finishedReason, finishedCondition.Reason)
		})
	}
}

// Suspend deletes the Pod, and the kubelet moves a deleted Pod to a terminal
// phase before removing it. That must not surface as Finished on the Sandbox.
func TestReconcileSuspendTerminatingPodInTerminalPhaseDoesNotSetFinished(t *testing.T) {
	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sandbox-name", Namespace: "default", UID: sandboxUID},
		Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
			PodTemplate: sandboxv1beta1.PodTemplate{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
			},
		}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            sandbox.Name,
			Namespace:       sandbox.Namespace,
			OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandbox.Name)},
			// The fake client removes a deleted object at once; the finalizer
			// keeps it terminating, as a real Pod stays until the kubelet has
			// reported its terminal phase.
			Finalizers: []string{"test.agents.x-k8s.io/hold"},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			PodIPs:     []corev1.PodIP{{IP: "10.244.0.1"}},
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	r := &SandboxReconciler{
		Client: newFakeClient(sandbox, pod),
		Scheme: Scheme,
		Tracer: asmetrics.NewNoOp(),
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: sandbox.Name, Namespace: sandbox.Namespace}}

	_, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)

	live := &sandboxv1beta1.Sandbox{}
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, live))
	live.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
	require.NoError(t, r.Update(t.Context(), live))

	// Deletes the Pod; the finalizer keeps it terminating.
	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)

	terminating := &corev1.Pod{}
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, terminating))
	require.False(t, terminating.DeletionTimestamp.IsZero())
	terminating.Status.Phase = corev1.PodFailed
	require.NoError(t, r.Status().Update(t.Context(), terminating))

	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)

	require.NoError(t, r.Get(t.Context(), req.NamespacedName, live))
	require.False(t, meta.IsStatusConditionTrue(live.Status.Conditions, string(sandboxv1beta1.SandboxConditionFinished)))
	suspended := meta.FindStatusCondition(live.Status.Conditions, string(sandboxv1beta1.SandboxConditionSuspended))
	require.NotNil(t, suspended)
	require.Equal(t, sandboxv1beta1.SandboxReasonSuspendedPodTerminating, suspended.Reason)
}

// A Sandbox that expired under a controller that removed PodScheduled still
// gains it, because every pass over a retained expired Sandbox rewrites its
// expired status.
func TestReconcileRetainedExpiredSandboxGainsPodScheduled(t *testing.T) {
	shutdownTime := metav1.NewTime(time.Now().Add(-time.Hour))
	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sandbox-name", Namespace: "default", UID: sandboxUID, Generation: 1},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
				},
			},
			Lifecycle: sandboxv1beta1.Lifecycle{
				ShutdownTime:   &shutdownTime,
				ShutdownPolicy: ptr.To(sandboxv1beta1.ShutdownPolicyRetain),
			},
		},
		Status: sandboxv1beta1.SandboxStatus{Conditions: []metav1.Condition{{
			Type:               string(sandboxv1beta1.SandboxConditionReady),
			Status:             metav1.ConditionFalse,
			ObservedGeneration: 1,
			Reason:             sandboxv1beta1.SandboxReasonExpired,
			Message:            "Sandbox has expired",
			LastTransitionTime: metav1.Now(),
		}}},
	}
	r := &SandboxReconciler{
		Client: newFakeClient(sandbox),
		Scheme: Scheme,
		Tracer: asmetrics.NewNoOp(),
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: sandbox.Name, Namespace: sandbox.Namespace}}

	_, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)

	live := &sandboxv1beta1.Sandbox{}
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, live))
	podScheduled := meta.FindStatusCondition(live.Status.Conditions, string(sandboxv1beta1.SandboxConditionPodScheduled))
	require.NotNil(t, podScheduled)
	require.Equal(t, metav1.ConditionFalse, podScheduled.Status)
	require.Equal(t, sandboxv1beta1.SandboxReasonExpired, podScheduled.Reason)
}

func TestSetServiceStatusCustomDomain(t *testing.T) {
	testCases := []struct {
		name          string
		clusterDomain string
		wantFQDN      string
	}{
		{
			name:          "default cluster.local domain",
			clusterDomain: "cluster.local",
			wantFQDN:      "my-svc.my-ns.svc.cluster.local",
		},
		{
			name:          "custom cluster domain",
			clusterDomain: "custom.domain",
			wantFQDN:      "my-svc.my-ns.svc.custom.domain",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			r := &SandboxReconciler{
				ClusterDomain: tc.clusterDomain,
			}
			sandbox := &sandboxv1beta1.Sandbox{}
			service := &corev1.Service{}
			service.Name = "my-svc"
			service.Namespace = "my-ns"

			r.setServiceStatus(sandbox, service)

			require.Equal(t, "my-svc", sandbox.Status.Service)
			require.Equal(t, tc.wantFQDN, sandbox.Status.ServiceFQDN)
		})
	}
}

func TestMergeVolumeClaimVolumes(t *testing.T) {
	pvcVol := corev1.Volume{
		Name: "data",
		VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: "data-my-pod",
			},
		},
	}

	t.Run("replaces conflicting volume", func(t *testing.T) {
		existing := []corev1.Volume{
			{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{}}},
		}

		result := MergeVolumeClaimVolumes(existing, []corev1.Volume{pvcVol})

		require.Len(t, result, 2)
		// config preserved
		require.Equal(t, "config", result[0].Name)
		require.NotNil(t, result[0].ConfigMap)
		// data replaced by PVC
		require.Equal(t, "data", result[1].Name)
		require.NotNil(t, result[1].PersistentVolumeClaim)
	})

	t.Run("appends when no conflict", func(t *testing.T) {
		existing := []corev1.Volume{
			{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{}}},
		}

		result := MergeVolumeClaimVolumes(existing, []corev1.Volume{pvcVol})

		require.Len(t, result, 2)
		require.Equal(t, "config", result[0].Name)
		require.Equal(t, "data", result[1].Name)
	})

	t.Run("no-op when pvcVolumes is empty", func(t *testing.T) {
		existing := []corev1.Volume{
			{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		}

		result := MergeVolumeClaimVolumes(existing, nil)

		require.Len(t, result, 1)
		require.Equal(t, "data", result[0].Name)
		require.NotNil(t, result[0].EmptyDir)
	})
}

// TestSandboxReconcile_ConditionsDoNotAccumulate verifies that reconciling a
// ready sandbox many times does not grow the conditions slice. A bug
// that appends instead of upserts the Ready condition will cause unbounded
// status growth.
func TestSandboxReconcile_ConditionsDoNotAccumulate(t *testing.T) {
	sbName := "no-grow-sandbox"
	sbNs := "default"
	nameHash := NameHash(sbName)

	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name: sbName, Namespace: sbNs,
			UID:        sandboxUID,
			Generation: 1,
		},
		Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{PodTemplate: sandboxv1beta1.PodTemplate{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "c", Image: "img"}},
			},
		}}, OperatingMode: sandboxv1beta1.SandboxOperatingModeRunning,
		},
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: sbName, Namespace: sbNs,
			Labels:          map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash},
			OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sbName)},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "c", Image: "img"}},
		},
		Status: corev1.PodStatus{
			Phase:  corev1.PodRunning,
			PodIPs: []corev1.PodIP{{IP: "10.0.0.1"}},
			Conditions: []corev1.PodCondition{
				{
					Type:   corev1.PodScheduled,
					Status: corev1.ConditionTrue,
				},
				{
					Type:   corev1.PodReady,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: sbName, Namespace: sbNs,
			Labels:          map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash},
			OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sbName)},
		},
		Spec: corev1.ServiceSpec{
			ClusterIP: "None",
			Selector:  map[string]string{sandboxv1beta1.SandboxNameHashLabel: nameHash},
		},
	}

	fc := newFakeClient(sandbox, pod, svc)
	r := &SandboxReconciler{
		Client: fc,
		Scheme: Scheme,
		Tracer: asmetrics.NewNoOp(),
	}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: sbName, Namespace: sbNs}}

	const iters = 20
	for i := range iters {
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err, "reconcile iteration %d", i)
	}

	var got sandboxv1beta1.Sandbox
	require.NoError(t, fc.Get(ctx, types.NamespacedName{Name: sbName, Namespace: sbNs}, &got))
	// Steady state for a running, ready sandbox: Suspended, PodScheduled, Ready.
	require.Len(t, got.Status.Conditions, 3,
		"conditions slice must not grow across %d reconcile iterations — controller must upsert not append", iters)
}

func TestRecordSandboxCreationMetrics(t *testing.T) {
	for _, tc := range []struct {
		name       string
		launchType string
		template   string
	}{
		{name: "direct", launchType: "cold", template: "__unknown__"},
		{name: "claim", launchType: "cold", template: "test-template"},
		{name: "warm pool", launchType: "warm", template: "test-template"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asmetrics.SandboxCreationLatency.Reset()
			createdAt := metav1.NewTime(time.Now().UTC().Add(-10 * time.Second).Truncate(time.Second))
			readyAt := metav1.NewTime(createdAt.Add(5 * time.Second))
			sandbox := &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name: "sandbox-metrics", Namespace: "default", UID: "metrics-uid",
					CreationTimestamp: createdAt,
					Labels:            map[string]string{sandboxv1beta1.SandboxLaunchTypeLabel: tc.launchType},
				},
			}
			if tc.template != "__unknown__" {
				sandbox.Annotations = map[string]string{sandboxv1beta1.SandboxTemplateRefAnnotation: tc.template}
			}
			r := &SandboxReconciler{Client: newFakeClient(sandbox)}
			watch := r.sandboxCreationMetricsPredicate()
			require.True(t, watch.Create(event.CreateEvent{Object: sandbox}))
			oldStatus := sandbox.Status.DeepCopy()
			r.recordSandboxCreationMetrics(t.Context(), sandbox, oldStatus)
			require.Contains(t, r.pendingCreationMetrics, sandbox.UID, "NotReady must retain eligibility")
			sandbox.Status.Conditions = []metav1.Condition{{
				Type: string(sandboxv1beta1.SandboxConditionReady), Status: metav1.ConditionTrue,
				LastTransitionTime: readyAt,
			}}
			require.NoError(t, r.updateStatus(t.Context(), oldStatus, sandbox.ResourceVersion, sandbox))
			require.Empty(t, r.pendingCreationMetrics)

			// Both ordinary updates and a later readiness flap leave the UID excluded.
			notReady := sandbox.DeepCopy()
			notReady.Status.Conditions[0].Status = metav1.ConditionFalse
			require.True(t, watch.Update(event.UpdateEvent{ObjectOld: sandbox, ObjectNew: notReady}))
			r.recordSandboxCreationMetrics(t.Context(), notReady, &sandbox.Status)
			flappedReady := sandbox.DeepCopy()
			flappedReady.Status.Conditions[0].LastTransitionTime = metav1.NewTime(readyAt.Add(20 * time.Second))
			require.True(t, watch.Update(event.UpdateEvent{ObjectOld: notReady, ObjectNew: flappedReady}))
			r.recordSandboxCreationMetrics(t.Context(), flappedReady, &notReady.Status)
			require.Empty(t, r.pendingCreationMetrics)

			metrics := make(chan prometheus.Metric, 1)
			asmetrics.SandboxCreationLatency.Collect(metrics)
			metric := <-metrics
			collected := &dto.Metric{}
			require.NoError(t, metric.Write(collected))
			assert.Equal(t, uint64(1), collected.GetHistogram().GetSampleCount())
			assert.InDelta(t, float64(5000), collected.GetHistogram().GetSampleSum(), 0.001)
			labelValues := make(map[string]string)
			for _, label := range collected.GetLabel() {
				labelValues[label.GetName()] = label.GetValue()
			}
			assert.Equal(t, "default", labelValues["namespace"])
			assert.Equal(t, tc.launchType, labelValues["launch_type"])
			assert.Equal(t, tc.template, labelValues["sandbox_template"])
		})
	}
}

func TestSandboxCreationMetricsInitialInventory(t *testing.T) {
	for _, initialState := range []metav1.ConditionStatus{metav1.ConditionTrue, metav1.ConditionFalse, metav1.ConditionUnknown} {
		t.Run(string(initialState), func(t *testing.T) {
			asmetrics.SandboxCreationLatency.Reset()
			sandbox := &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name: "existing", Namespace: "default", UID: "existing-uid",
					CreationTimestamp: metav1.NewTime(time.Now().Add(-time.Hour)),
				},
				Status: sandboxv1beta1.SandboxStatus{Conditions: []metav1.Condition{{
					Type: string(sandboxv1beta1.SandboxConditionReady), Status: initialState,
					LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Minute)),
				}}},
			}
			// A fresh reconciler represents a restart or upgrade. The initial
			// inventory can contain a Ready, still-starting, or suspended Sandbox.
			r := &SandboxReconciler{}
			watch := r.sandboxCreationMetricsPredicate()
			require.True(t, watch.Create(event.CreateEvent{Object: sandbox, IsInInitialList: true}))
			require.Empty(t, r.pendingCreationMetrics)
			notReady := sandbox.DeepCopy()
			notReady.Status.Conditions[0].Status = metav1.ConditionFalse
			notReady.Status.Conditions[0].Reason = sandboxv1beta1.SandboxReasonSuspended
			require.True(t, watch.Update(event.UpdateEvent{ObjectOld: sandbox, ObjectNew: notReady}))
			ready := notReady.DeepCopy()
			ready.Status.Conditions[0].Status = metav1.ConditionTrue
			ready.Status.Conditions[0].LastTransitionTime = metav1.Now()
			require.True(t, watch.Update(event.UpdateEvent{ObjectOld: notReady, ObjectNew: ready}))
			r.recordSandboxCreationMetrics(t.Context(), ready, &notReady.Status)
			assert.Zero(t, testutil.CollectAndCount(asmetrics.SandboxCreationLatency))
			assert.Empty(t, r.pendingCreationMetrics)
		})
	}
}

func TestSandboxCreationMetricsWatchLifecycle(t *testing.T) {
	asmetrics.SandboxCreationLatency.Reset()
	r := &SandboxReconciler{}
	watch := r.sandboxCreationMetricsPredicate()
	original := &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "same-name", Namespace: "default", UID: "old-uid"}}
	require.True(t, watch.Create(event.CreateEvent{Object: original}))
	require.Contains(t, r.pendingCreationMetrics, original.UID)

	replacement := original.DeepCopy()
	replacement.UID = "new-uid"
	require.True(t, watch.Update(event.UpdateEvent{ObjectOld: original, ObjectNew: replacement}))
	require.NotContains(t, r.pendingCreationMetrics, original.UID)
	require.Contains(t, r.pendingCreationMetrics, replacement.UID)
	// A late deletion of the old UID cannot drop the replacement's eligibility.
	require.True(t, watch.Delete(event.DeleteEvent{Object: original, DeleteStateUnknown: true}))
	require.Contains(t, r.pendingCreationMetrics, replacement.UID)
	require.True(t, watch.Delete(event.DeleteEvent{Object: replacement}))
	require.Empty(t, r.pendingCreationMetrics)

	// Objects first observed already Ready have no recoverable initial transition.
	alreadyReady := replacement.DeepCopy()
	alreadyReady.Status.Conditions = []metav1.Condition{{Type: string(sandboxv1beta1.SandboxConditionReady), Status: metav1.ConditionTrue}}
	require.True(t, watch.Create(event.CreateEvent{Object: alreadyReady}))
	require.Empty(t, r.pendingCreationMetrics)
}

func TestSandboxCreationMetricsInvalidTimestamps(t *testing.T) {
	createdAt := metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
	for _, tc := range []struct {
		name      string
		createdAt metav1.Time
		readyAt   metav1.Time
	}{
		{name: "missing creation time", readyAt: metav1.Now()},
		{name: "missing Ready time", createdAt: createdAt},
		{name: "negative latency", createdAt: createdAt, readyAt: metav1.NewTime(createdAt.Add(-time.Second))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asmetrics.SandboxCreationLatency.Reset()
			r := &SandboxReconciler{}
			sandbox := &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{
				Name: "invalid", Namespace: "default", UID: "invalid-uid", CreationTimestamp: tc.createdAt,
			}}
			require.True(t, r.sandboxCreationMetricsPredicate().Create(event.CreateEvent{Object: sandbox}))
			oldStatus := sandbox.Status.DeepCopy()
			sandbox.Status.Conditions = []metav1.Condition{{
				Type: string(sandboxv1beta1.SandboxConditionReady), Status: metav1.ConditionTrue, LastTransitionTime: tc.readyAt,
			}}
			r.recordSandboxCreationMetrics(t.Context(), sandbox, oldStatus)
			require.Empty(t, r.pendingCreationMetrics)
			// A later valid timestamp cannot turn recovery into a creation sample.
			sandbox.Status.Conditions[0].LastTransitionTime = metav1.Now()
			r.recordSandboxCreationMetrics(t.Context(), sandbox, oldStatus)
			assert.Zero(t, testutil.CollectAndCount(asmetrics.SandboxCreationLatency))
		})
	}
}

func TestSandboxCreationMetricsConcurrentEvents(t *testing.T) {
	r := &SandboxReconciler{}
	watch := r.sandboxCreationMetricsPredicate()
	var workers sync.WaitGroup
	for i := range 50 {
		workers.Go(func() {
			sandbox := &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{UID: types.UID(fmt.Sprintf("metrics-%d", i))}}
			watch.Create(event.CreateEvent{Object: sandbox})
			ready := sandbox.DeepCopy()
			ready.Status.Conditions = []metav1.Condition{{Type: string(sandboxv1beta1.SandboxConditionReady), Status: metav1.ConditionTrue}}
			watch.Update(event.UpdateEvent{ObjectOld: sandbox, ObjectNew: ready})
			r.recordSandboxCreationMetrics(t.Context(), ready, &sandbox.Status)
			watch.Delete(event.DeleteEvent{Object: ready})
		})
	}
	workers.Wait()
	require.Empty(t, r.pendingCreationMetrics)
}

func TestSandboxCreationMetricsStatusRetry(t *testing.T) {
	asmetrics.SandboxCreationLatency.Reset()
	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name: "metrics-retry", Namespace: "default", UID: sandboxUID,
			CreationTimestamp: metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second)),
		},
		Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
			PodTemplate: sandboxv1beta1.PodTemplate{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "test-container", Image: "test-image"}},
			}},
		}},
	}
	r := &SandboxReconciler{Client: newFakeClient(sandbox), Scheme: Scheme, Tracer: asmetrics.NewNoOp()}
	watch := r.sandboxCreationMetricsPredicate()
	require.True(t, watch.Create(event.CreateEvent{Object: sandbox}))
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sandbox)}
	_, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Contains(t, r.pendingCreationMetrics, sandbox.UID)

	pod := &corev1.Pod{}
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, pod))
	pod.Status.Phase = corev1.PodRunning
	pod.Status.PodIPs = []corev1.PodIP{{IP: "10.0.0.8"}}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	require.NoError(t, r.Status().Update(t.Context(), pod))
	inner := r.Client.(client.WithWatch)
	patchErr := errors.New("status unavailable")
	r.Client = interceptor.NewClient(inner, interceptor.Funcs{
		SubResourcePatch: func(_ context.Context, _ client.Client, _ string, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
			return patchErr
		},
	})
	_, err = r.Reconcile(t.Context(), req)
	require.ErrorIs(t, err, patchErr)
	require.Contains(t, r.pendingCreationMetrics, sandbox.UID, "a failed status write must retain eligibility")
	assert.Zero(t, testutil.CollectAndCount(asmetrics.SandboxCreationLatency))

	r.Client = inner
	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Empty(t, r.pendingCreationMetrics)
	assert.Equal(t, 1, testutil.CollectAndCount(asmetrics.SandboxCreationLatency))
	// The ordinary steady-state pass must not restore eligibility.
	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Empty(t, r.pendingCreationMetrics)
	collected := &dto.Metric{}
	metric := asmetrics.SandboxCreationLatency.WithLabelValues("default", "cold", "__unknown__").(prometheus.Metric)
	require.NoError(t, metric.Write(collected))
	assert.Equal(t, uint64(1), collected.GetHistogram().GetSampleCount())

	t.Run("deleted before Ready status persisted", func(t *testing.T) {
		asmetrics.SandboxCreationLatency.Reset()
		r := &SandboxReconciler{
			Client: interceptor.NewClient(newFakeClient(sandbox, pod), interceptor.Funcs{
				SubResourcePatch: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
					return k8serrors.NewNotFound(sandboxv1beta1.GroupVersion.WithResource("sandboxes").GroupResource(), obj.GetName())
				},
			}),
			Scheme: Scheme, Tracer: asmetrics.NewNoOp(),
		}
		r.sandboxCreationMetricsPredicate().Create(event.CreateEvent{Object: sandbox})
		_, err := r.Reconcile(t.Context(), req)
		require.NoError(t, err)
		require.Empty(t, r.pendingCreationMetrics)
		assert.Zero(t, testutil.CollectAndCount(asmetrics.SandboxCreationLatency))
	})
}

type mockTracer struct {
	asmetrics.Instrumenter
	capturedAttrs map[string]string
	events        []mockTracerEvent
}

type mockTracerEvent struct {
	name  string
	attrs map[string]string
}

func (m *mockTracer) StartSpan(ctx context.Context, _ metav1.Object, _ string, attrs map[string]string) (context.Context, func()) {
	if len(attrs) > 0 {
		m.capturedAttrs = attrs
	}
	return ctx, func() {}
}

func (m *mockTracer) GetTraceContext(_ context.Context) string {
	return ""
}

func (m *mockTracer) IsRecording(_ context.Context) bool {
	return true
}

func (m *mockTracer) AddEvent(_ context.Context, name string, attrs map[string]string) {
	m.events = append(m.events, mockTracerEvent{name: name, attrs: attrs})
}

func TestReconcile_TracingNormalization(t *testing.T) {
	sbName := "tracing-test-sandbox"
	sbNs := "default"
	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sbName,
			Namespace: sbNs,
			UID:       "uid-1",
			Labels: map[string]string{
				sandboxv1beta1.CreatedByLabel: "invalid-value",
			},
		},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container", Image: "nginx"}},
					},
				},
			},
		},
	}

	fc := newFakeClient(sandbox)
	mt := &mockTracer{}
	r := &SandboxReconciler{
		Client:        fc,
		Scheme:        Scheme,
		Tracer:        mt,
		ClusterDomain: "cluster.local",
	}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: sbName, Namespace: sbNs}}

	var sb sandboxv1beta1.Sandbox
	require.NoError(t, fc.Get(ctx, req.NamespacedName, &sb))

	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)

	require.NotNil(t, mt.capturedAttrs)
	require.Equal(t, "unknown", mt.capturedAttrs[sandboxv1beta1.CreatedByLabel], "created-by label must be normalized in span attributes")
}

func TestNameHash_Correctness(t *testing.T) {
	// Verify the fast hex encoding produces the same output as the
	// reference implementation (fmt.Sprintf("%08x", ...)).
	cases := []string{
		"",
		"a",
		"my-sandbox",
		"test-template-custom",
		"pool",
		"sandbox-name-with-a-very-long-label-value",
	}

	// Supplement with 100 randomized DNS-label-shaped strings so bit
	// manipulation is exercised across a broader input distribution.
	// Seeded for reproducibility.
	rng := rand.New(rand.NewPCG(42, 0))
	const dnsLabelChars = "abcdefghijklmnopqrstuvwxyz0123456789-"
	for range 100 {
		n := rng.IntN(63) + 1 // length in [1, 63]
		var buf [63]byte
		for i := range n {
			buf[i] = dnsLabelChars[rng.IntN(len(dnsLabelChars))]
		}
		cases = append(cases, string(buf[:n]))
	}

	for _, name := range cases {
		got := NameHash(name)
		if len(got) != 8 {
			t.Errorf("NameHash(%q) length = %d, want 8", name, len(got))
		}
		// Verify all chars are lowercase hex digits.
		for i, c := range got {
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				t.Errorf("NameHash(%q)[%d] = %c, want hex digit", name, i, c)
			}
		}
		// Cross-check against GetNumericHash.
		want := fmt.Sprintf("%08x", GetNumericHash(name))
		if got != want {
			t.Errorf("NameHash(%q) = %q, want %q", name, got, want)
		}
	}
}

func BenchmarkNameHashNew(b *testing.B) {
	b.ReportAllocs()
	for range b.N {
		_ = NameHash("my-sandbox-name")
	}
}

func BenchmarkNameHashOld(b *testing.B) {
	b.ReportAllocs()
	for range b.N {
		_ = fmt.Sprintf("%08x", GetNumericHash("my-sandbox-name"))
	}
}

// TestReconcileCoalescesNodeNameStatusWrite verifies that a status change
// consisting only of the scheduled pod's node name is not written in its own
// API request: the node name rides along with the next status write instead,
// normally the Ready transition.
func TestReconcileCoalescesNodeNameStatusWrite(t *testing.T) {
	sandboxName := "sandbox-name"
	sandboxNs := "sandbox-ns"
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: sandboxName, Namespace: sandboxNs}}

	sb := &sandboxv1beta1.Sandbox{}
	sb.Name = sandboxName
	sb.Namespace = sandboxNs
	sb.UID = sandboxUID
	sb.Generation = 1
	sb.Spec = sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
		PodTemplate: sandboxv1beta1.PodTemplate{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
		},
	}}
	r := &SandboxReconciler{
		Client:        newFakeClient(sb),
		Scheme:        Scheme,
		Tracer:        asmetrics.NewNoOp(),
		ClusterDomain: "cluster.local",
	}

	// Initial reconcile: creates the pod and writes the initial status.
	_, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	beforeBind := &sandboxv1beta1.Sandbox{}
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, beforeBind))
	require.Empty(t, beforeBind.Status.NodeName)

	// The pod reports Pending (its state from creation until it runs) and
	// the sandbox status reflects that.
	pod := &corev1.Pod{}
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, pod))
	pod.Status.Phase = corev1.PodPending
	require.NoError(t, r.Status().Update(t.Context(), pod))
	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	beforeBind = &sandboxv1beta1.Sandbox{}
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, beforeBind))

	// Scheduler binds the pod; nothing else about the sandbox changes, so no
	// status write should happen.
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, pod))
	pod.Spec.NodeName = "node-1"
	require.NoError(t, r.Update(t.Context(), pod))

	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	live := &sandboxv1beta1.Sandbox{}
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, live))
	assert.Empty(t, live.Status.NodeName, "node-name-only change should not be written on its own")
	assert.Equal(t, beforeBind.ResourceVersion, live.ResourceVersion, "no status write expected for a node-name-only change")

	// Pod becomes Ready: a single status write carries the node name, the
	// pod IPs and the Ready condition together.
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, pod))
	pod.Status.Phase = corev1.PodRunning
	pod.Status.PodIPs = []corev1.PodIP{{IP: "10.0.0.8"}}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	require.NoError(t, r.Status().Update(t.Context(), pod))

	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, live))
	assert.Equal(t, "node-1", live.Status.NodeName)
	assert.Equal(t, []string{"10.0.0.8"}, live.Status.PodIPs)
	readyCondition := meta.FindStatusCondition(live.Status.Conditions, string(sandboxv1beta1.SandboxConditionReady))
	require.NotNil(t, readyCondition)
	assert.Equal(t, metav1.ConditionTrue, readyCondition.Status)

	// Once the sandbox is Ready the deferral no longer applies: a node
	// change with no condition change (impossible in practice, but cheap to
	// guard) is written through rather than leaving a Ready sandbox with a
	// stale node name.
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, pod))
	pod.Spec.NodeName = "node-2"
	require.NoError(t, r.Update(t.Context(), pod))

	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, live))
	assert.Equal(t, "node-2", live.Status.NodeName, "node changes on a Ready sandbox must be written immediately")
}

func TestReconcileNamespaceTerminatingRequeue(t *testing.T) {
	testCases := []struct {
		name      string
		mutate    func(*sandboxv1beta1.Sandbox)
		setupObjs func(*sandboxv1beta1.Sandbox) []runtime.Object
		failObj   func(client.Object) bool
	}{
		{
			name: "pod creation in terminating namespace requeues without error",
			failObj: func(obj client.Object) bool {
				_, isPod := obj.(*corev1.Pod)
				return isPod
			},
		},
		{
			name: "pvc creation in terminating namespace requeues without error",
			mutate: func(sb *sandboxv1beta1.Sandbox) {
				sb.Spec.VolumeClaimTemplates = []sandboxv1beta1.PersistentVolumeClaimTemplate{
					{
						EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{Name: "data"},
						Spec: corev1.PersistentVolumeClaimSpec{
							AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
						},
					},
				}
			},
			failObj: func(obj client.Object) bool {
				_, isPVC := obj.(*corev1.PersistentVolumeClaim)
				return isPVC
			},
		},
		{
			name: "service creation in terminating namespace requeues without error",
			mutate: func(sb *sandboxv1beta1.Sandbox) {
				sb.Spec.Service = new(true)
			},
			setupObjs: func(sb *sandboxv1beta1.Sandbox) []runtime.Object {
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:            sb.Name,
						Namespace:       sb.Namespace,
						OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sb.Name)},
						Labels:          map[string]string{sandboxv1beta1.SandboxNameHashLabel: NameHash(sb.Name)},
					},
				}
				return []runtime.Object{pod}
			},
			failObj: func(obj client.Object) bool {
				_, isSvc := obj.(*corev1.Service)
				return isSvc
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			sb := &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "ns-term-sb",
					Namespace:  "terminating-ns",
					UID:        sandboxUID,
					Generation: 1,
				},
				Spec: sandboxv1beta1.SandboxSpec{
					SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
						PodTemplate: sandboxv1beta1.PodTemplate{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test-container"}},
							},
						},
					},
				},
			}
			if tc.mutate != nil {
				tc.mutate(sb)
			}

			var initialObjs []runtime.Object
			initialObjs = append(initialObjs, sb)
			if tc.setupObjs != nil {
				initialObjs = append(initialObjs, tc.setupObjs(sb)...)
			}

			fc := interceptor.NewClient(newFakeClient(initialObjs...), interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if tc.failObj(obj) {
						return newNamespaceTerminatingError(obj.GetNamespace())
					}
					return c.Create(ctx, obj, opts...)
				},
			})

			r := &SandboxReconciler{
				Client: fc,
				Scheme: Scheme,
				Tracer: asmetrics.NewNoOp(),
			}

			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: sb.Name, Namespace: sb.Namespace}}
			result, err := r.Reconcile(t.Context(), req)
			require.NoError(t, err, "reconcile must not return an error when namespace is terminating")
			assert.Equal(t, ctrl.Result{RequeueAfter: namespaceTerminatingRequeue}, result)
		})
	}
}

func TestReconcileNonTerminatingErrorPropagates(t *testing.T) {
	sb := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "err-sb",
			Namespace:  "default",
			UID:        sandboxUID,
			Generation: 1,
		},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
				},
			},
		},
	}
	fc := interceptor.NewClient(newFakeClient(sb), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, isPod := obj.(*corev1.Pod); isPod {
				return k8serrors.NewInternalError(errors.New("internal server error"))
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	r := &SandboxReconciler{
		Client: fc,
		Scheme: Scheme,
		Tracer: asmetrics.NewNoOp(),
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: sb.Name, Namespace: sb.Namespace}}
	_, err := r.Reconcile(t.Context(), req)
	require.Error(t, err, "non-terminating error must be returned to trigger retry")
	assert.False(t, isNamespaceTerminatingError(err))
}

func drainEvent(t *testing.T, recorder *events.FakeRecorder) string {
	t.Helper()
	select {
	case event := <-recorder.Events:
		return event
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for event")
		return ""
	}
}

// assertNoEvent fails the test if an event was recorded.
func assertNoEvent(t *testing.T, recorder *events.FakeRecorder) {
	t.Helper()
	select {
	case event := <-recorder.Events:
		t.Fatalf("expected no event, got %q", event)
	default:
	}
}

func TestReconcileEvents_PodCreated(t *testing.T) {
	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sandbox-name", Namespace: "default", UID: sandboxUID},
		Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
			PodTemplate: sandboxv1beta1.PodTemplate{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
			},
		}},
	}
	recorder := events.NewFakeRecorder(10)
	r := &SandboxReconciler{
		Client:   newFakeClient(sandbox),
		Scheme:   Scheme,
		Recorder: recorder,
		Tracer:   asmetrics.NewNoOp(),
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: sandbox.Name, Namespace: sandbox.Namespace}}

	_, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)

	require.Equal(t, "Normal SandboxPodCreated Created Pod \"sandbox-name\"", drainEvent(t, recorder))
}

func TestReconcileEvents_PodCreationFailed(t *testing.T) {
	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sandbox-name", Namespace: "default", UID: sandboxUID},
		Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
			PodTemplate: sandboxv1beta1.PodTemplate{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
			},
		}},
	}
	createErr := errors.New("injected create failure")
	fc := interceptor.NewClient(newFakeClient(sandbox), interceptor.Funcs{
		Create: func(ctx context.Context, client client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*corev1.Pod); ok {
				return createErr
			}
			return client.Create(ctx, obj, opts...)
		},
	})
	recorder := events.NewFakeRecorder(10)
	r := &SandboxReconciler{
		Client:   fc,
		Scheme:   Scheme,
		Recorder: recorder,
		Tracer:   asmetrics.NewNoOp(),
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: sandbox.Name, Namespace: sandbox.Namespace}}

	_, err := r.Reconcile(t.Context(), req)
	require.Error(t, err)

	require.Equal(t, "Warning SandboxPodCreateFailed Failed to create Pod \"sandbox-name\": injected create failure", drainEvent(t, recorder))
}

// TestReconcileEvents_ReadyTransitions tests every recordReadyTransitionEvent case aside from Suspended: each builds a
// Sandbox already in the target state, reconciles once to expect the event, then reconciles again to confirm a no-op on no change.
func TestReconcileEvents_ReadyTransitions(t *testing.T) {
	podTemplateSpec := sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
		PodTemplate: sandboxv1beta1.PodTemplate{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
		},
	}}
	shutdownTime := metav1.NewTime(time.Now().Add(-1 * time.Minute))

	testCases := []struct {
		name        string
		sandboxSpec sandboxv1beta1.SandboxSpec
		pod         *corev1.Pod
		wantEvent   string
	}{
		{
			name:        "pod ready",
			sandboxSpec: podTemplateSpec,
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "sandbox-name",
					Namespace:       "default",
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef("sandbox-name")},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					PodIPs:     []corev1.PodIP{{IP: "10.244.0.1"}},
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			},
			wantEvent: "Normal SandboxReady Sandbox is ready",
		},
		{
			name:        "pod succeeded",
			sandboxSpec: podTemplateSpec,
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "sandbox-name",
					Namespace:       "default",
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef("sandbox-name")},
				},
				Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
				Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
			},
			wantEvent: "Normal PodSucceeded Pod completed successfully",
		},
		{
			name:        "pod failed",
			sandboxSpec: podTemplateSpec,
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "sandbox-name",
					Namespace:       "default",
					OwnerReferences: []metav1.OwnerReference{sandboxControllerRef("sandbox-name")},
				},
				Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
				Status: corev1.PodStatus{Phase: corev1.PodFailed},
			},
			wantEvent: "Warning PodFailed Pod failed",
		},
		// The expired cases are treated separately because delete is silent on both reconciles, while retain emits an event
		// once on the first reconcile and no-ops on the second (due to unchanged state).
		{
			name: "expired, retain policy",
			sandboxSpec: sandboxv1beta1.SandboxSpec{
				SandboxBlueprint: podTemplateSpec.SandboxBlueprint,
				Lifecycle: sandboxv1beta1.Lifecycle{
					ShutdownTime:   &shutdownTime,
					ShutdownPolicy: ptr.To(sandboxv1beta1.ShutdownPolicyRetain),
				},
			},
			wantEvent: "Normal SandboxExpired Sandbox has expired",
		},
		{
			name: "expired, delete policy",
			sandboxSpec: sandboxv1beta1.SandboxSpec{
				SandboxBlueprint: podTemplateSpec.SandboxBlueprint,
				Lifecycle: sandboxv1beta1.Lifecycle{
					ShutdownTime:   &shutdownTime,
					ShutdownPolicy: ptr.To(sandboxv1beta1.ShutdownPolicyDelete),
				},
			},
			wantEvent: "",
		},
	}

	for _, tc := range testCases {
		newReconciler := func() (*SandboxReconciler, ctrl.Request) {
			sandbox := &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "sandbox-name", Namespace: "default", UID: sandboxUID},
				Spec:       tc.sandboxSpec,
			}
			objs := []runtime.Object{sandbox}
			if tc.pod != nil {
				objs = append(objs, tc.pod.DeepCopy())
			}
			r := &SandboxReconciler{
				Client: newFakeClient(objs...),
				Scheme: Scheme,
				Tracer: asmetrics.NewNoOp(),
			}
			return r, ctrl.Request{NamespacedName: types.NamespacedName{Name: sandbox.Name, Namespace: sandbox.Namespace}}
		}

		t.Run(tc.name, func(t *testing.T) {
			r, req := newReconciler()
			recorder := events.NewFakeRecorder(10)
			r.Recorder = recorder

			_, err := r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			if tc.wantEvent == "" {
				assertNoEvent(t, recorder)
			} else {
				require.Equal(t, tc.wantEvent, drainEvent(t, recorder))
			}

			_, err = r.Reconcile(t.Context(), req)
			require.NoError(t, err)
			assertNoEvent(t, recorder)
		})

		// Verify that --disable-sandbox-events (sets recorder nil) executes all reconcile paths safely without panic
		t.Run(tc.name+", events disabled", func(t *testing.T) {
			r, req := newReconciler()
			require.NotPanics(t, func() {
				_, err := r.Reconcile(t.Context(), req)
				require.NoError(t, err)
			})
		})
	}
}

func TestReconcileEvents_SandboxSuspended(t *testing.T) {
	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sandbox-name", Namespace: "default", UID: sandboxUID},
		Spec: sandboxv1beta1.SandboxSpec{SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
			PodTemplate: sandboxv1beta1.PodTemplate{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
			},
		}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            sandbox.Name,
			Namespace:       sandbox.Namespace,
			OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandbox.Name)},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			PodIPs:     []corev1.PodIP{{IP: "10.244.0.1"}},
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	recorder := events.NewFakeRecorder(10)
	r := &SandboxReconciler{
		Client:   newFakeClient(sandbox, pod),
		Scheme:   Scheme,
		Recorder: recorder,
		Tracer:   asmetrics.NewNoOp(),
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: sandbox.Name, Namespace: sandbox.Namespace}}

	_, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "Normal SandboxReady Sandbox is ready", drainEvent(t, recorder))

	live := &sandboxv1beta1.Sandbox{}
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, live))
	live.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
	require.NoError(t, r.Update(t.Context(), live))

	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "Normal SandboxSuspended Sandbox is suspended", drainEvent(t, recorder))

	require.NoError(t, r.Get(t.Context(), req.NamespacedName, live))
	live.Spec.OperatingMode = ""
	require.NoError(t, r.Update(t.Context(), live))
	// The suspension deleted the Pod so recreate it already Ready so this reconcile emits SandboxReady,
	// not SandboxPodCreated for a blank new Pod.
	pod.ResourceVersion = ""
	require.NoError(t, r.Create(t.Context(), pod))

	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, "Normal SandboxReady Sandbox is ready", drainEvent(t, recorder))
}

func TestRecordLifecycleMetrics_SuspendAndResume(t *testing.T) {
	const name, ns, tmpl = "sb-lifecycle", "sb-ns", "my-tmpl"
	key := types.NamespacedName{Name: name, Namespace: ns}

	newSandbox := func(mode sandboxv1beta1.SandboxOperatingMode, suspendedStatus metav1.ConditionStatus, suspendedReason string, readyStatus metav1.ConditionStatus, readyReason string) *sandboxv1beta1.Sandbox {
		s := &sandboxv1beta1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: ns,
				UID:       sandboxUID,
				Annotations: map[string]string{
					sandboxv1beta1.SandboxTemplateRefAnnotation: tmpl,
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: extensionsv1beta1.GroupVersion.String(),
					Kind:       extensionsv1beta1.SandboxClaimKind,
					Name:       "test-claim",
					Controller: new(true),
				}},
			},
			Spec: sandboxv1beta1.SandboxSpec{OperatingMode: mode},
		}
		meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{
			Type:   string(sandboxv1beta1.SandboxConditionSuspended),
			Status: suspendedStatus,
			Reason: suspendedReason,
		})
		meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{
			Type:   string(sandboxv1beta1.SandboxConditionReady),
			Status: readyStatus,
			Reason: readyReason,
		})
		return s
	}

	statusWithConditions := func(conds ...metav1.Condition) *sandboxv1beta1.SandboxStatus {
		st := &sandboxv1beta1.SandboxStatus{}
		for _, c := range conds {
			meta.SetStatusCondition(&st.Conditions, c)
		}
		return st
	}

	condSuspended := func(status metav1.ConditionStatus, reason string) metav1.Condition {
		return metav1.Condition{
			Type:   string(sandboxv1beta1.SandboxConditionSuspended),
			Status: status,
			Reason: reason,
		}
	}

	condReady := func(status metav1.ConditionStatus, reason string) metav1.Condition {
		return metav1.Condition{
			Type:   string(sandboxv1beta1.SandboxConditionReady),
			Status: status,
			Reason: reason,
		}
	}

	tests := []struct {
		name                  string
		seedSuspend           *lifecycleTimeEntry
		seedResume            *lifecycleTimeEntry
		sandbox               *sandboxv1beta1.Sandbox
		oldStatus             *sandboxv1beta1.SandboxStatus
		wantSuspendRequested  float64
		wantSuspendTerminated float64
		wantSuspendError      float64
		wantSuspendLatencyObs int
		wantSuspendEntryUID   types.UID
		wantResumeRequested   float64
		wantResumeReady       float64
		wantResumeError       float64
		wantResumeLatencyObs  int
		wantResumeEntryUID    types.UID
	}{
		{
			name:                 "suspend requested anchors timer and increments requested counter",
			sandbox:              newSandbox(sandboxv1beta1.SandboxOperatingModeSuspended, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonSuspendedPodTerminating, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonSuspended),
			oldStatus:            statusWithConditions(condSuspended(metav1.ConditionFalse, sandboxv1beta1.SandboxReasonNotSuspended), condReady(metav1.ConditionTrue, sandboxv1beta1.SandboxReasonDependenciesReady)),
			wantSuspendRequested: 1,
			wantSuspendEntryUID:  sandboxUID,
		},
		{
			name:                  "suspend completion records pod_terminated and suspend latency after anchor",
			seedSuspend:           &lifecycleTimeEntry{timestamp: time.Now().Add(-500 * time.Millisecond), uid: sandboxUID},
			sandbox:               newSandbox(sandboxv1beta1.SandboxOperatingModeSuspended, metav1.ConditionTrue, sandboxv1beta1.SandboxReasonSuspendedPodTerminated, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonSuspended),
			oldStatus:             statusWithConditions(condSuspended(metav1.ConditionFalse, sandboxv1beta1.SandboxReasonSuspendedPodTerminating), condReady(metav1.ConditionFalse, sandboxv1beta1.SandboxReasonSuspended)),
			wantSuspendTerminated: 1,
			wantSuspendLatencyObs: 1,
		},
		{
			name:                  "same-reconcile suspend request and pod_terminated skips ~0ms latency sample and clears timer",
			sandbox:               newSandbox(sandboxv1beta1.SandboxOperatingModeSuspended, metav1.ConditionTrue, sandboxv1beta1.SandboxReasonSuspendedPodTerminated, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonSuspended),
			oldStatus:             statusWithConditions(condSuspended(metav1.ConditionFalse, sandboxv1beta1.SandboxReasonNotSuspended)),
			wantSuspendRequested:  1,
			wantSuspendTerminated: 1,
		},
		{
			name:      "does not record suspend on fresh create with operatingMode=Suspended",
			sandbox:   newSandbox(sandboxv1beta1.SandboxOperatingModeSuspended, metav1.ConditionTrue, sandboxv1beta1.SandboxReasonSuspendedPodTerminated, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonSuspended),
			oldStatus: statusWithConditions(),
		},
		{
			name:                 "suspend error increments error counter",
			sandbox:              newSandbox(sandboxv1beta1.SandboxOperatingModeSuspended, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonSuspendedPodNotOwned, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonSuspended),
			oldStatus:            statusWithConditions(condSuspended(metav1.ConditionFalse, sandboxv1beta1.SandboxReasonNotSuspended)),
			wantSuspendRequested: 1,
			wantSuspendError:     1,
			wantSuspendEntryUID:  sandboxUID,
		},
		{
			name:                "counts suspend error at most once per anchored suspend across error reasons",
			seedSuspend:         &lifecycleTimeEntry{timestamp: time.Now().Add(-time.Second), uid: sandboxUID, errorRecorded: true},
			sandbox:             newSandbox(sandboxv1beta1.SandboxOperatingModeSuspended, metav1.ConditionUnknown, sandboxv1beta1.SandboxReasonSuspendedPodStateUnknown, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonSuspended),
			oldStatus:           statusWithConditions(condSuspended(metav1.ConditionFalse, sandboxv1beta1.SandboxReasonSuspendedPodNotOwned)),
			wantSuspendEntryUID: sandboxUID,
		},
		{
			name:                "anchors resume start when leaving Suspended=True, not yet Ready",
			sandbox:             newSandbox(sandboxv1beta1.SandboxOperatingModeRunning, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonNotSuspended, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonDependenciesNotReady),
			oldStatus:           statusWithConditions(condSuspended(metav1.ConditionTrue, sandboxv1beta1.SandboxReasonSuspendedPodTerminated)),
			wantResumeRequested: 1,
			wantResumeEntryUID:  sandboxUID,
		},
		{
			name:                 "records resume ready and latency once Ready after an anchor",
			seedResume:           &lifecycleTimeEntry{timestamp: time.Now().Add(-2 * time.Second), uid: sandboxUID},
			sandbox:              newSandbox(sandboxv1beta1.SandboxOperatingModeRunning, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonNotSuspended, metav1.ConditionTrue, sandboxv1beta1.SandboxReasonDependenciesReady),
			oldStatus:            statusWithConditions(condSuspended(metav1.ConditionFalse, sandboxv1beta1.SandboxReasonNotSuspended), condReady(metav1.ConditionFalse, sandboxv1beta1.SandboxReasonDependenciesNotReady)),
			wantResumeReady:      1,
			wantResumeLatencyObs: 1,
		},
		{
			name:                "same-reconcile resume request and Ready=True skips ~0ms latency sample and clears timer",
			sandbox:             newSandbox(sandboxv1beta1.SandboxOperatingModeRunning, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonNotSuspended, metav1.ConditionTrue, sandboxv1beta1.SandboxReasonDependenciesReady),
			oldStatus:           statusWithConditions(condSuspended(metav1.ConditionTrue, sandboxv1beta1.SandboxReasonSuspendedPodTerminated)),
			wantResumeRequested: 1,
			wantResumeReady:     1,
		},
		{
			name:      "does not anchor if prior Suspended condition was False (canceled suspend)",
			sandbox:   newSandbox(sandboxv1beta1.SandboxOperatingModeRunning, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonNotSuspended, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonDependenciesNotReady),
			oldStatus: statusWithConditions(condSuspended(metav1.ConditionFalse, sandboxv1beta1.SandboxReasonSuspendedPodTerminating)),
		},
		{
			name:       "suspend clears an in-flight resume timer",
			seedResume: &lifecycleTimeEntry{timestamp: time.Now(), uid: sandboxUID},
			sandbox:    newSandbox(sandboxv1beta1.SandboxOperatingModeSuspended, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonSuspendedPodTerminating, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonSuspended),
			oldStatus:  statusWithConditions(condSuspended(metav1.ConditionFalse, sandboxv1beta1.SandboxReasonSuspendedPodTerminating)),
		},
		{
			name:               "does not consume or delete a resume entry belonging to a different UID",
			seedResume:         &lifecycleTimeEntry{timestamp: time.Now().Add(-2 * time.Second), uid: types.UID("other-uid")},
			sandbox:            newSandbox(sandboxv1beta1.SandboxOperatingModeRunning, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonNotSuspended, metav1.ConditionTrue, sandboxv1beta1.SandboxReasonDependenciesReady),
			oldStatus:          statusWithConditions(),
			wantResumeEntryUID: types.UID("other-uid"),
		},
		{
			name:               "records resume error when an in-flight resume hits ReconcilerError",
			seedResume:         &lifecycleTimeEntry{timestamp: time.Now().Add(-time.Second), uid: sandboxUID},
			sandbox:            newSandbox(sandboxv1beta1.SandboxOperatingModeRunning, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonNotSuspended, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonReconcilerError),
			oldStatus:          statusWithConditions(condSuspended(metav1.ConditionFalse, sandboxv1beta1.SandboxReasonNotSuspended), condReady(metav1.ConditionFalse, sandboxv1beta1.SandboxReasonDependenciesNotReady)),
			wantResumeError:    1,
			wantResumeEntryUID: sandboxUID,
		},
		{
			name:               "counts resume error at most once per anchored resume across error flaps",
			seedResume:         &lifecycleTimeEntry{timestamp: time.Now().Add(-time.Second), uid: sandboxUID, errorRecorded: true},
			sandbox:            newSandbox(sandboxv1beta1.SandboxOperatingModeRunning, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonNotSuspended, metav1.ConditionFalse, sandboxv1beta1.SandboxReasonReconcilerError),
			oldStatus:          statusWithConditions(condSuspended(metav1.ConditionFalse, sandboxv1beta1.SandboxReasonNotSuspended), condReady(metav1.ConditionFalse, sandboxv1beta1.SandboxReasonDependenciesNotReady)),
			wantResumeEntryUID: sandboxUID,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			asmetrics.SandboxSuspendTotal.Reset()
			asmetrics.SandboxSuspendLatency.Reset()
			asmetrics.SandboxResumeTotal.Reset()
			asmetrics.SandboxResumeLatency.Reset()

			r := &SandboxReconciler{}
			if tc.seedSuspend != nil {
				r.suspendStartTimes.Store(key, *tc.seedSuspend)
			}
			if tc.seedResume != nil {
				r.resumeStartTimes.Store(key, *tc.seedResume)
			}

			r.recordLifecycleMetrics(context.Background(), tc.oldStatus, tc.sandbox)

			assert.InDelta(t, tc.wantSuspendRequested, testutil.ToFloat64(asmetrics.SandboxSuspendTotal.WithLabelValues(ns, tmpl, "SandboxClaim", "requested")), 0.001)
			assert.InDelta(t, tc.wantSuspendTerminated, testutil.ToFloat64(asmetrics.SandboxSuspendTotal.WithLabelValues(ns, tmpl, "SandboxClaim", "pod_terminated")), 0.001)
			assert.InDelta(t, tc.wantSuspendError, testutil.ToFloat64(asmetrics.SandboxSuspendTotal.WithLabelValues(ns, tmpl, "SandboxClaim", "error")), 0.001)
			assert.Equal(t, tc.wantSuspendLatencyObs, testutil.CollectAndCount(asmetrics.SandboxSuspendLatency))

			suspendEntry, _ := r.suspendStartTimes.Load(key)
			assert.Equal(t, tc.wantSuspendEntryUID, suspendEntry.uid)

			assert.InDelta(t, tc.wantResumeRequested, testutil.ToFloat64(asmetrics.SandboxResumeTotal.WithLabelValues(ns, tmpl, "SandboxClaim", "requested")), 0.001)
			assert.InDelta(t, tc.wantResumeReady, testutil.ToFloat64(asmetrics.SandboxResumeTotal.WithLabelValues(ns, tmpl, "SandboxClaim", "ready")), 0.001)
			assert.InDelta(t, tc.wantResumeError, testutil.ToFloat64(asmetrics.SandboxResumeTotal.WithLabelValues(ns, tmpl, "SandboxClaim", "error")), 0.001)
			assert.Equal(t, tc.wantResumeLatencyObs, testutil.CollectAndCount(asmetrics.SandboxResumeLatency))

			resumeEntry, _ := r.resumeStartTimes.Load(key)
			assert.Equal(t, tc.wantResumeEntryUID, resumeEntry.uid)
		})
	}
}

func TestRecordLifecycleMetrics_FinishedAndExpired(t *testing.T) {
	const name, ns, tmpl = "sb-terminal", "sb-ns", "my-tmpl"
	key := types.NamespacedName{Name: name, Namespace: ns}

	claimOwnerRef := []metav1.OwnerReference{{
		APIVersion: extensionsv1beta1.GroupVersion.String(),
		Kind:       extensionsv1beta1.SandboxClaimKind,
		Name:       "test-claim",
		Controller: new(true),
	}}

	t.Run("Finished transitions", func(t *testing.T) {
		asmetrics.SandboxFinishedTotal.Reset()
		r := &SandboxReconciler{}

		sb := &sandboxv1beta1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: ns,
				UID:       sandboxUID,
				Annotations: map[string]string{
					sandboxv1beta1.SandboxTemplateRefAnnotation: tmpl,
				},
				OwnerReferences: claimOwnerRef,
			},
		}
		meta.SetStatusCondition(&sb.Status.Conditions, metav1.Condition{
			Type:   string(sandboxv1beta1.SandboxConditionFinished),
			Status: metav1.ConditionTrue,
			Reason: sandboxv1beta1.SandboxReasonPodSucceeded,
		})

		oldStatus := &sandboxv1beta1.SandboxStatus{}
		r.recordLifecycleMetrics(context.Background(), oldStatus, sb)
		require.InDelta(t, 1.0, testutil.ToFloat64(asmetrics.SandboxFinishedTotal.WithLabelValues(ns, tmpl, "SandboxClaim", "PodSucceeded")), 0.001)

		// Repeating with identical Finished status must not double-count.
		r.recordLifecycleMetrics(context.Background(), sb.Status.DeepCopy(), sb)
		require.InDelta(t, 1.0, testutil.ToFloat64(asmetrics.SandboxFinishedTotal.WithLabelValues(ns, tmpl, "SandboxClaim", "PodSucceeded")), 0.001)

		// After a resume resets Finished to False, a later finish arrives as False to True.
		notFinished := sb.Status.DeepCopy()
		meta.SetStatusCondition(&notFinished.Conditions, metav1.Condition{
			Type:   string(sandboxv1beta1.SandboxConditionFinished),
			Status: metav1.ConditionFalse,
			Reason: sandboxv1beta1.SandboxReasonNotFinished,
		})
		r.recordLifecycleMetrics(context.Background(), notFinished, sb)
		require.InDelta(t, 2.0, testutil.ToFloat64(asmetrics.SandboxFinishedTotal.WithLabelValues(ns, tmpl, "SandboxClaim", "PodSucceeded")), 0.001)

		// Direct Sandbox (owned_by=None) ignores user-supplied template annotation.
		directSB := sb.DeepCopy()
		directSB.OwnerReferences = nil
		r.recordLifecycleMetrics(context.Background(), oldStatus, directSB)
		require.InDelta(t, 1.0, testutil.ToFloat64(asmetrics.SandboxFinishedTotal.WithLabelValues(ns, "unknown", "None", "PodSucceeded")), 0.001)
	})

	t.Run("Expired transitions clear timers and record policy", func(t *testing.T) {
		asmetrics.SandboxExpiredTotal.Reset()
		r := &SandboxReconciler{}
		r.suspendStartTimes.Store(key, lifecycleTimeEntry{timestamp: time.Now(), uid: sandboxUID})
		r.resumeStartTimes.Store(key, lifecycleTimeEntry{timestamp: time.Now(), uid: sandboxUID})

		delPolicy := sandboxv1beta1.ShutdownPolicyDelete
		sb := &sandboxv1beta1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: ns,
				UID:       sandboxUID,
				Annotations: map[string]string{
					sandboxv1beta1.SandboxTemplateRefAnnotation: tmpl,
				},
				OwnerReferences: claimOwnerRef,
			},
			Spec: sandboxv1beta1.SandboxSpec{
				Lifecycle: sandboxv1beta1.Lifecycle{
					ShutdownPolicy: &delPolicy,
				},
			},
		}
		meta.SetStatusCondition(&sb.Status.Conditions, metav1.Condition{
			Type:   string(sandboxv1beta1.SandboxConditionReady),
			Status: metav1.ConditionFalse,
			Reason: sandboxv1beta1.SandboxReasonExpired,
		})

		oldStatus := &sandboxv1beta1.SandboxStatus{}
		r.recordLifecycleMetrics(context.Background(), oldStatus, sb)
		require.InDelta(t, 1.0, testutil.ToFloat64(asmetrics.SandboxExpiredTotal.WithLabelValues(ns, tmpl, "SandboxClaim", "Delete")), 0.001)

		_, hasSuspend := r.suspendStartTimes.Load(key)
		_, hasResume := r.resumeStartTimes.Load(key)
		assert.False(t, hasSuspend)
		assert.False(t, hasResume)

		// Repeating with Reason=SandboxExpired already in oldStatus must not double-count.
		r.recordLifecycleMetrics(context.Background(), sb.Status.DeepCopy(), sb)
		require.InDelta(t, 1.0, testutil.ToFloat64(asmetrics.SandboxExpiredTotal.WithLabelValues(ns, tmpl, "SandboxClaim", "Delete")), 0.001)
	})
}

func TestReconcile_CleanUpLifecycleTimersOnNotFoundAndDeletion(t *testing.T) {
	key := types.NamespacedName{Name: "stale-sb", Namespace: "default"}

	t.Run("NotFound", func(t *testing.T) {
		fc := fake.NewClientBuilder().WithScheme(Scheme).Build()
		r := &SandboxReconciler{
			Client: fc,
			Scheme: Scheme,
			Tracer: asmetrics.NewNoOp(),
		}
		r.suspendStartTimes.Store(key, lifecycleTimeEntry{timestamp: time.Now(), uid: "stale-uid"})
		r.resumeStartTimes.Store(key, lifecycleTimeEntry{timestamp: time.Now(), uid: "stale-uid"})

		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
		require.NoError(t, err)

		_, hasSuspend := r.suspendStartTimes.Load(key)
		_, hasResume := r.resumeStartTimes.Load(key)
		assert.False(t, hasSuspend, "expected suspendStartTimes entry to be deleted on NotFound")
		assert.False(t, hasResume, "expected resumeStartTimes entry to be deleted on NotFound")
	})

	t.Run("DeletionTimestamp", func(t *testing.T) {
		now := metav1.Now()
		sb := &sandboxv1beta1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:              key.Name,
				Namespace:         key.Namespace,
				UID:               "deleting-uid",
				DeletionTimestamp: &now,
				Finalizers:        []string{"test.agents.x-k8s.io/keep"},
			},
		}
		fc := fake.NewClientBuilder().WithScheme(Scheme).WithObjects(sb).Build()
		r := &SandboxReconciler{
			Client: fc,
			Scheme: Scheme,
			Tracer: asmetrics.NewNoOp(),
		}
		r.suspendStartTimes.Store(key, lifecycleTimeEntry{timestamp: time.Now(), uid: sb.UID})
		r.resumeStartTimes.Store(key, lifecycleTimeEntry{timestamp: time.Now(), uid: sb.UID})

		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
		require.NoError(t, err)

		_, hasSuspend := r.suspendStartTimes.Load(key)
		_, hasResume := r.resumeStartTimes.Load(key)
		assert.False(t, hasSuspend, "expected suspendStartTimes entry to be deleted on DeletionTimestamp")
		assert.False(t, hasResume, "expected resumeStartTimes entry to be deleted on DeletionTimestamp")
	})
}

func TestReconcile_LifecycleMetricsEndToEnd(t *testing.T) {
	asmetrics.SandboxSuspendTotal.Reset()
	asmetrics.SandboxSuspendLatency.Reset()
	asmetrics.SandboxResumeTotal.Reset()
	asmetrics.SandboxResumeLatency.Reset()
	asmetrics.SandboxExpiredTotal.Reset()

	const ns, tmpl = "default", "e2e-tmpl"
	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sandbox-e2e-metrics",
			Namespace: ns,
			UID:       sandboxUID,
			Annotations: map[string]string{
				sandboxv1beta1.SandboxTemplateRefAnnotation: tmpl,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: extensionsv1beta1.GroupVersion.String(),
				Kind:       extensionsv1beta1.SandboxClaimKind,
				Name:       "e2e-claim",
				Controller: new(true),
			}},
		},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
				},
			},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            sandbox.Name,
			Namespace:       sandbox.Namespace,
			OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandbox.Name)},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			PodIPs:     []corev1.PodIP{{IP: "10.244.0.1"}},
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}

	r := &SandboxReconciler{
		Client: newFakeClient(sandbox, pod),
		Scheme: Scheme,
		Tracer: asmetrics.NewNoOp(),
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: sandbox.Name, Namespace: sandbox.Namespace}}

	// 1. Initial Ready reconcile (cold create): no suspend/resume/expired metrics.
	_, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, 0, testutil.CollectAndCount(asmetrics.SandboxResumeLatency))

	// 2. Suspend requested: pass 1 deletes Pod and marks PodTerminating; pass 2 observes Pod gone -> PodTerminated.
	live := &sandboxv1beta1.Sandbox{}
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, live))
	live.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeSuspended
	require.NoError(t, r.Update(t.Context(), live))

	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.InDelta(t, 1.0, testutil.ToFloat64(asmetrics.SandboxSuspendTotal.WithLabelValues(ns, tmpl, "SandboxClaim", "requested")), 0.001)
	require.Equal(t, 0, testutil.CollectAndCount(asmetrics.SandboxSuspendLatency))

	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.InDelta(t, 1.0, testutil.ToFloat64(asmetrics.SandboxSuspendTotal.WithLabelValues(ns, tmpl, "SandboxClaim", "pod_terminated")), 0.001)
	require.Equal(t, 1, testutil.CollectAndCount(asmetrics.SandboxSuspendLatency))

	// 3. Resume requested: pass 1 creates Pod (not Ready yet); pass 2 sees Pod Ready.
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, live))
	live.Spec.OperatingMode = sandboxv1beta1.SandboxOperatingModeRunning
	require.NoError(t, r.Update(t.Context(), live))

	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.InDelta(t, 1.0, testutil.ToFloat64(asmetrics.SandboxResumeTotal.WithLabelValues(ns, tmpl, "SandboxClaim", "requested")), 0.001)
	require.Equal(t, 0, testutil.CollectAndCount(asmetrics.SandboxResumeLatency))

	createdPod := &corev1.Pod{}
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, createdPod))
	createdPod.Status = corev1.PodStatus{
		Phase:      corev1.PodRunning,
		PodIPs:     []corev1.PodIP{{IP: "10.244.0.2"}},
		Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
	}
	require.NoError(t, r.Status().Update(t.Context(), createdPod))

	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.InDelta(t, 1.0, testutil.ToFloat64(asmetrics.SandboxResumeTotal.WithLabelValues(ns, tmpl, "SandboxClaim", "ready")), 0.001)
	require.Equal(t, 1, testutil.CollectAndCount(asmetrics.SandboxResumeLatency))

	// 4. Sandbox expires -> SandboxExpired.
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, live))
	past := metav1.NewTime(time.Now().Add(-time.Minute))
	live.Spec.ShutdownTime = &past
	require.NoError(t, r.Update(t.Context(), live))

	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.InDelta(t, 1.0, testutil.ToFloat64(asmetrics.SandboxExpiredTotal.WithLabelValues(ns, tmpl, "SandboxClaim", "Retain")), 0.001)
}

func TestSandboxStaleStatusPatchConflictDroppedWithoutMetrics(t *testing.T) {
	asmetrics.SandboxSuspendTotal.Reset()

	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sb-stale-status",
			Namespace: "default",
			UID:       sandboxUID,
			Annotations: map[string]string{
				sandboxv1beta1.SandboxPodNameAnnotation: "missing-legacy-pod",
			},
		},
		Spec: sandboxv1beta1.SandboxSpec{
			OperatingMode: sandboxv1beta1.SandboxOperatingModeSuspended,
		},
		Status: sandboxv1beta1.SandboxStatus{
			Conditions: []metav1.Condition{{
				Type:   string(sandboxv1beta1.SandboxConditionSuspended),
				Status: metav1.ConditionFalse,
				Reason: sandboxv1beta1.SandboxReasonNotSuspended,
			}},
		},
	}

	staleView := false
	var staleSandbox *sandboxv1beta1.Sandbox
	statusPatchAttempts := 0

	fc := fake.NewClientBuilder().
		WithScheme(Scheme).
		WithRuntimeObjects(sandbox).
		WithStatusSubresource(&sandboxv1beta1.Sandbox{}).
		WithIndex(&corev1.Pod{}, podSandboxNameHashIndex, podSandboxNameHashIndexer).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if sb, ok := obj.(*sandboxv1beta1.Sandbox); ok && key.Name == sandbox.Name && staleView {
					staleSandbox.DeepCopyInto(sb)
					return nil
				}
				return c.Get(ctx, key, obj, opts...)
			},
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if _, ok := obj.(*sandboxv1beta1.Sandbox); ok && subResourceName == "status" {
					statusPatchAttempts++
				}
				return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	r := &SandboxReconciler{
		Client: fc,
		Scheme: Scheme,
		Tracer: asmetrics.NewNoOp(),
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: sandbox.Name, Namespace: sandbox.Namespace}}

	// Freeze the initial stale cache view (with SandboxPodNameAnnotation and old RV)
	// before any reconcile writes land.
	staleSandbox = &sandboxv1beta1.Sandbox{}
	require.NoError(t, fc.Get(t.Context(), req.NamespacedName, staleSandbox))

	// Pass 1 clears SandboxPodNameAnnotation (bumping RV), so its own status patch
	// conflicts against the metadata write and is dropped without recording metrics.
	_, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, 1, statusPatchAttempts)
	require.InDelta(t, 0.0, testutil.ToFloat64(asmetrics.SandboxSuspendTotal.WithLabelValues("default", "unknown", "None", "requested")), 0.001)

	// Pass 2 runs on the converged view (annotation cleared) and commits Suspended=True once.
	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, 2, statusPatchAttempts)
	require.InDelta(t, 1.0, testutil.ToFloat64(asmetrics.SandboxSuspendTotal.WithLabelValues("default", "unknown", "None", "requested")), 0.001)
	require.InDelta(t, 1.0, testutil.ToFloat64(asmetrics.SandboxSuspendTotal.WithLabelValues("default", "unknown", "None", "pod_terminated")), 0.001)

	// Pass 3 reads the frozen stale view (still carrying SandboxPodNameAnnotation).
	// clearPodNameAnnotation patches metadata and refreshes sandbox.ResourceVersion
	// mid-pass, but updateStatus pins its optimistic lock to oldResourceVersion, so
	// the fake client rejects the status patch (409) without double-counting.
	staleView = true
	_, err = r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, 3, statusPatchAttempts)
	require.InDelta(t, 1.0, testutil.ToFloat64(asmetrics.SandboxSuspendTotal.WithLabelValues("default", "unknown", "None", "requested")), 0.001)
	require.InDelta(t, 1.0, testutil.ToFloat64(asmetrics.SandboxSuspendTotal.WithLabelValues("default", "unknown", "None", "pod_terminated")), 0.001)
}

func TestExpiredSandboxAppliesPVCRetention(t *testing.T) {
	testCases := []struct {
		name           string
		shutdownPolicy sandboxv1beta1.ShutdownPolicy
		whenDeleted    sandboxv1beta1.PersistentVolumeClaimRetentionPolicyType
		wantOwned      bool
		wantSandbox    bool
	}{
		{
			name:           "retained sandbox releases its PVC under Retain",
			shutdownPolicy: sandboxv1beta1.ShutdownPolicyRetain,
			whenDeleted:    sandboxv1beta1.PersistentVolumeClaimRetentionPolicyRetain,
			wantOwned:      false,
			wantSandbox:    true,
		},
		{
			name:           "deleted sandbox releases its PVC before it goes under Retain",
			shutdownPolicy: sandboxv1beta1.ShutdownPolicyDelete,
			whenDeleted:    sandboxv1beta1.PersistentVolumeClaimRetentionPolicyRetain,
			wantOwned:      false,
			wantSandbox:    false,
		},
		{
			name:           "retained sandbox keeps owning its PVC under Delete",
			shutdownPolicy: sandboxv1beta1.ShutdownPolicyRetain,
			whenDeleted:    sandboxv1beta1.PersistentVolumeClaimRetentionPolicyDelete,
			wantOwned:      true,
			wantSandbox:    true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			const sandboxName = "expired-retention"
			shutdownTime := metav1.NewTime(time.Now().Add(-time.Hour))
			sandbox := &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: sandboxName, Namespace: "default", UID: sandboxUID, Generation: 1},
				Spec: sandboxv1beta1.SandboxSpec{
					SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
						PodTemplate: sandboxv1beta1.PodTemplate{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}}},
						VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{{
							EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{Name: "data"},
							Spec: corev1.PersistentVolumeClaimSpec{
								AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
								Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
									corev1.ResourceStorage: resource.MustParse("1Gi"),
								}},
							},
						}},
						PersistentVolumeClaimRetentionPolicy: &sandboxv1beta1.PersistentVolumeClaimRetentionPolicy{WhenDeleted: tc.whenDeleted},
					},
					Lifecycle: sandboxv1beta1.Lifecycle{ShutdownTime: &shutdownTime, ShutdownPolicy: new(tc.shutdownPolicy)},
				},
			}
			pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
				Name: "data-" + sandboxName, Namespace: "default",
				Labels:          map[string]string{sandboxv1beta1.SandboxNameHashLabel: NameHash(sandboxName)},
				OwnerReferences: []metav1.OwnerReference{sandboxControllerRef(sandboxName)},
			}}
			r := &SandboxReconciler{Client: newFakeClient(sandbox, pvc), Scheme: Scheme, Tracer: asmetrics.NewNoOp()}
			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: sandboxName, Namespace: "default"}}

			for range 3 {
				_, err := r.Reconcile(t.Context(), req)
				require.NoError(t, err)
			}

			livePVC := &corev1.PersistentVolumeClaim{}
			require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(pvc), livePVC))
			owned := false
			for _, ref := range livePVC.OwnerReferences {
				if ref.UID == sandboxUID {
					owned = true
				}
			}
			require.Equal(t, tc.wantOwned, owned, "PVC owner references: %+v", livePVC.OwnerReferences)
			if tc.wantOwned {
				require.Equal(t, NameHash(sandboxName), livePVC.Labels[sandboxv1beta1.SandboxNameHashLabel], "an owned PVC keeps the tracking label")
				require.NotContains(t, livePVC.Annotations, sandboxv1beta1.SandboxRetainedNameHashAnnotation)
			} else {
				require.NotContains(t, livePVC.Labels, sandboxv1beta1.SandboxNameHashLabel, "a retained PVC must not carry the tracking label")
				require.Equal(t, NameHash(sandboxName), livePVC.Annotations[sandboxv1beta1.SandboxRetainedNameHashAnnotation])
			}

			pvcs := &corev1.PersistentVolumeClaimList{}
			require.NoError(t, r.List(t.Context(), pvcs, client.InNamespace("default")))
			require.Len(t, pvcs.Items, 1, "expiry must not create PVCs")

			err := r.Get(t.Context(), req.NamespacedName, &sandboxv1beta1.Sandbox{})
			if tc.wantSandbox {
				require.NoError(t, err)
			} else {
				require.True(t, k8serrors.IsNotFound(err), "expected the sandbox to be deleted, got %v", err)
			}
		})
	}
}

// TestExpiredSandboxLeavesAnotherSandboxPVC checks that the expiry path leaves
// alone a PVC that belongs to another Sandbox. PVC names can collide. For
// example, the volumeClaimTemplates entry "a" of Sandbox "b-c" and the entry
// "a-b" of Sandbox "c" both map to the PVC "a-b-c".
func TestExpiredSandboxLeavesAnotherSandboxPVC(t *testing.T) {
	shutdownTime := metav1.NewTime(time.Now().Add(-time.Hour))
	shutdownPolicy := sandboxv1beta1.ShutdownPolicyRetain
	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "b-c", Namespace: "default", UID: sandboxUID, Generation: 1},
		Spec: sandboxv1beta1.SandboxSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container"}}}},
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{{
					EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{Name: "a"},
					Spec: corev1.PersistentVolumeClaimSpec{
						AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
						Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{
							corev1.ResourceStorage: resource.MustParse("1Gi"),
						}},
					},
				}},
				PersistentVolumeClaimRetentionPolicy: &sandboxv1beta1.PersistentVolumeClaimRetentionPolicy{
					WhenDeleted: sandboxv1beta1.PersistentVolumeClaimRetentionPolicyRetain,
				},
			},
			Lifecycle: sandboxv1beta1.Lifecycle{ShutdownTime: &shutdownTime, ShutdownPolicy: &shutdownPolicy},
		},
	}
	cRef := sandboxControllerRef("c")
	cRef.UID = types.UID("sandbox-c-uid")
	for _, tc := range []struct {
		name string
		meta metav1.ObjectMeta
	}{
		{
			name: "retained by Sandbox c",
			meta: metav1.ObjectMeta{
				Name: "a-b-c", Namespace: "default",
				Annotations: map[string]string{sandboxv1beta1.SandboxRetainedNameHashAnnotation: NameHash("c")},
			},
		},
		{
			// Adopting the PVC through the adoptable label kept the tracking
			// label of Sandbox b-c.
			name: "controlled by Sandbox c with the tracking label of Sandbox b-c",
			meta: metav1.ObjectMeta{
				Name: "a-b-c", Namespace: "default",
				Labels: map[string]string{
					sandboxv1beta1.SandboxAdoptableLabel: "true",
					sandboxv1beta1.SandboxNameHashLabel:  NameHash("b-c"),
				},
				OwnerReferences: []metav1.OwnerReference{cRef},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pvc := &corev1.PersistentVolumeClaim{ObjectMeta: tc.meta}
			r := &SandboxReconciler{Client: newFakeClient(sandbox.DeepCopy(), pvc.DeepCopy()), Scheme: Scheme, Tracer: asmetrics.NewNoOp()}
			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "b-c", Namespace: "default"}}

			for range 3 {
				_, err := r.Reconcile(t.Context(), req)
				require.NoError(t, err)
			}

			livePVC := &corev1.PersistentVolumeClaim{}
			require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(pvc), livePVC))
			require.Equal(t, tc.meta.Labels, livePVC.Labels, "the expiry path must not change the labels of another Sandbox's PVC")
			require.Equal(t, tc.meta.Annotations, livePVC.Annotations, "the expiry path must not change the annotations of another Sandbox's PVC")
			require.Equal(t, tc.meta.OwnerReferences, livePVC.OwnerReferences)
		})
	}
}
