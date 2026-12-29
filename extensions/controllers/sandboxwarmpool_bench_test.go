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
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandboxcontrollers "sigs.k8s.io/agent-sandbox/controllers"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
)

// cachedReadClient routes Get and List through a real controller-runtime
// informer cache while delegating any write calls to the embedded client.
type cachedReadClient struct {
	client.Client
	reader client.Reader
}

func (c *cachedReadClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.reader.Get(ctx, key, obj, opts...)
}

func (c *cachedReadClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return c.reader.List(ctx, list, opts...)
}

// staticListerWatcher serves an in-memory initial list and keeps the watch open
// until the informer shuts down, letting controller-runtime build and populate
// a real SharedIndexInformer and CacheReader without a live API server.
type staticListerWatcher struct {
	listFn func(metav1.ListOptions) (runtime.Object, error)
}

func (s *staticListerWatcher) List(opts metav1.ListOptions) (runtime.Object, error) {
	return s.listFn(opts)
}

func (s *staticListerWatcher) Watch(metav1.ListOptions) (watch.Interface, error) {
	return watch.NewFake(), nil
}

// IsWatchListSemanticsUnSupported tells client-go's Reflector to populate the
// informer via List+Watch instead of waiting for WatchList bookmark events.
func (s *staticListerWatcher) IsWatchListSemanticsUnSupported() bool {
	return true
}

// realisticBenchTemplate returns a SandboxTemplate with a PodTemplate on the
// order of 10-15 KiB serialized JSON (multiple containers, environment
// variables, probes, security contexts, volumes, scheduling rules, and a
// volume claim template) to reflect production cache DeepCopy cost.
func realisticBenchTemplate(namespace, name string) *extensionsv1beta1.SandboxTemplate {
	env := make([]corev1.EnvVar, 0, 36)
	for i := range 32 {
		env = append(env, corev1.EnvVar{
			Name:  fmt.Sprintf("SANDBOX_CONFIG_OPTION_%02d", i),
			Value: fmt.Sprintf("https://service-%02d.internal.example.com/v1/runtime/configuration?profile=default&index=%d", i, i),
		})
	}
	env = append(env,
		corev1.EnvVar{
			Name: "POD_NAME",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.name"},
			},
		},
		corev1.EnvVar{
			Name: "POD_NAMESPACE",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.namespace"},
			},
		},
		corev1.EnvVar{
			Name: "NODE_NAME",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "spec.nodeName"},
			},
		},
		corev1.EnvVar{
			Name: "POD_IP",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "status.podIP"},
			},
		},
	)

	volumeMounts := make([]corev1.VolumeMount, 0, 12)
	volumes := make([]corev1.Volume, 0, 12)
	for i := range 10 {
		volName := fmt.Sprintf("runtime-volume-%02d", i)
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      volName,
			MountPath: fmt.Sprintf("/var/lib/sandbox/mounts/volume-%02d", i),
			ReadOnly:  i%2 == 0,
		})
		volumes = append(volumes, corev1.Volume{
			Name: volName,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{
					SizeLimit: new(resource.MustParse("1Gi")),
				},
			},
		})
	}
	volumeMounts = append(volumeMounts,
		corev1.VolumeMount{Name: "workspace", MountPath: "/workspace"},
		corev1.VolumeMount{Name: "runtime-config", MountPath: "/etc/sandbox/config", ReadOnly: true},
	)
	volumes = append(volumes,
		corev1.Volume{
			Name: "runtime-config",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: "sandbox-runtime-config"},
					DefaultMode:          new(int32(0o444)),
				},
			},
		},
		corev1.Volume{
			Name: "dshm",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{
					Medium:    corev1.StorageMediumMemory,
					SizeLimit: new(resource.MustParse("512Mi")),
				},
			},
		},
	)

	probe := &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{
				Path:   "/healthz",
				Port:   intstr.FromInt32(8080),
				Scheme: corev1.URISchemeHTTP,
				HTTPHeaders: []corev1.HTTPHeader{
					{Name: "X-Probe-Source", Value: "kubelet"},
				},
			},
		},
		InitialDelaySeconds: 2,
		TimeoutSeconds:      3,
		PeriodSeconds:       5,
		SuccessThreshold:    1,
		FailureThreshold:    3,
	}

	resources := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:              resource.MustParse("2"),
			corev1.ResourceMemory:           resource.MustParse("4Gi"),
			corev1.ResourceEphemeralStorage: resource.MustParse("10Gi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:              resource.MustParse("4"),
			corev1.ResourceMemory:           resource.MustParse("8Gi"),
			corev1.ResourceEphemeralStorage: resource.MustParse("20Gi"),
		},
	}

	podLabels := make(map[string]string, 10)
	podAnnotations := make(map[string]string, 10)
	for i := range 10 {
		podLabels[fmt.Sprintf("platform.example.com/label-%02d", i)] = fmt.Sprintf("value-%02d", i)
		podAnnotations[fmt.Sprintf("platform.example.com/annotation-%02d", i)] = fmt.Sprintf("metadata-payload-entry-%02d-for-runtime-telemetry", i)
	}

	storageClass := "standard-rwo"
	return &extensionsv1beta1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       namespace,
			UID:             "bench-template-uid",
			ResourceVersion: "1",
		},
		Spec: extensionsv1beta1.SandboxTemplateSpec{
			SandboxBlueprint: sandboxv1beta1.SandboxBlueprint{
				PodTemplate: sandboxv1beta1.PodTemplate{
					ObjectMeta: sandboxv1beta1.PodMetadata{
						Labels:      podLabels,
						Annotations: podAnnotations,
					},
					Spec: corev1.PodSpec{
						ServiceAccountName:            "sandbox-runner",
						AutomountServiceAccountToken:  new(false),
						RuntimeClassName:              new("gvisor"),
						RestartPolicy:                 corev1.RestartPolicyAlways,
						TerminationGracePeriodSeconds: new(int64(30)),
						NodeSelector: map[string]string{
							"workload.example.com/pool": "sandbox",
							"kubernetes.io/os":          "linux",
							"kubernetes.io/arch":        "amd64",
						},
						ImagePullSecrets: []corev1.LocalObjectReference{
							{Name: "registry-credentials-primary"},
							{Name: "registry-credentials-fallback"},
						},
						Tolerations: []corev1.Toleration{
							{Key: "workload.example.com/sandbox", Operator: corev1.TolerationOpEqual, Value: "true", Effect: corev1.TaintEffectNoSchedule},
							{Key: "node.kubernetes.io/disk-pressure", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: new(int64(60))},
						},
						Affinity: &corev1.Affinity{
							NodeAffinity: &corev1.NodeAffinity{
								RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{Key: "topology.kubernetes.io/zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"us-central1-a", "us-central1-b", "us-central1-c"}},
											},
										},
									},
								},
							},
						},
						SecurityContext: &corev1.PodSecurityContext{
							RunAsNonRoot: new(true),
							RunAsUser:    new(int64(1000)),
							RunAsGroup:   new(int64(1000)),
							FSGroup:      new(int64(1000)),
							SeccompProfile: &corev1.SeccompProfile{
								Type: corev1.SeccompProfileTypeRuntimeDefault,
							},
						},
						InitContainers: []corev1.Container{
							{
								Name:            "bootstrap-runtime",
								Image:           "registry.example.com/sandbox/bootstrap:v1.12.0",
								ImagePullPolicy: corev1.PullIfNotPresent,
								Command:         []string{"/usr/local/bin/bootstrap"},
								Args:            []string{"--workspace=/workspace", "--config=/etc/sandbox/config/runtime.yaml", "--verify-mounts"},
								Env:             env[:12],
								VolumeMounts:    volumeMounts[:6],
								Resources:       resources,
							},
						},
						Containers: []corev1.Container{
							{
								Name:            "sandbox",
								Image:           "registry.example.com/sandbox/runtime:v1.12.0",
								ImagePullPolicy: corev1.PullIfNotPresent,
								Command:         []string{"/usr/local/bin/sandboxd"},
								Args:            []string{"--listen-addr=0.0.0.0:8080", "--grpc-addr=0.0.0.0:9090", "--workspace=/workspace", "--log-level=info"},
								WorkingDir:      "/workspace",
								Ports: []corev1.ContainerPort{
									{Name: "http", ContainerPort: 8080, Protocol: corev1.ProtocolTCP},
									{Name: "grpc", ContainerPort: 9090, Protocol: corev1.ProtocolTCP},
								},
								Env:            env,
								Resources:      resources,
								VolumeMounts:   volumeMounts,
								LivenessProbe:  probe.DeepCopy(),
								ReadinessProbe: probe.DeepCopy(),
								StartupProbe:   probe.DeepCopy(),
								SecurityContext: &corev1.SecurityContext{
									AllowPrivilegeEscalation: new(false),
									ReadOnlyRootFilesystem:   new(false),
									Capabilities: &corev1.Capabilities{
										Drop: []corev1.Capability{"ALL"},
									},
								},
							},
							{
								Name:            "proxy-sidecar",
								Image:           "registry.example.com/sandbox/egress-proxy:v1.4.2",
								ImagePullPolicy: corev1.PullIfNotPresent,
								Args:            []string{"--listen=:15001", "--metrics=:15090", "--config=/etc/sandbox/config/proxy.yaml"},
								Ports: []corev1.ContainerPort{
									{Name: "proxy", ContainerPort: 15001, Protocol: corev1.ProtocolTCP},
									{Name: "metrics", ContainerPort: 15090, Protocol: corev1.ProtocolTCP},
								},
								Env:            env[:16],
								Resources:      resources,
								VolumeMounts:   volumeMounts[:4],
								ReadinessProbe: probe.DeepCopy(),
							},
						},
						Volumes: volumes,
					},
				},
				VolumeClaimTemplates: []sandboxv1beta1.PersistentVolumeClaimTemplate{
					{
						EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{
							Name:        "workspace",
							Labels:      map[string]string{"app": "sandbox-workspace"},
							Annotations: map[string]string{"storage.example.com/tier": "ssd"},
						},
						Spec: corev1.PersistentVolumeClaimSpec{
							AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
							StorageClassName: &storageClass,
							Resources: corev1.VolumeResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceStorage: resource.MustParse("20Gi"),
								},
							},
						},
					},
				},
			},
		},
	}
}

func newBenchRESTMapper() meta.RESTMapper {
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(sandboxv1beta1.GroupVersion.WithKind("Sandbox"), meta.RESTScopeNamespace)
	mapper.Add(extensionsv1beta1.GroupVersion.WithKind("SandboxTemplate"), meta.RESTScopeNamespace)
	mapper.Add(extensionsv1beta1.GroupVersion.WithKind("SandboxWarmPool"), meta.RESTScopeNamespace)
	mapper.Add(extensionsv1beta1.GroupVersion.WithKind("SandboxClaim"), meta.RESTScopeNamespace)
	return mapper
}

func newBenchInformerCache(
	b *testing.B,
	scheme *runtime.Scheme,
	sandboxes []sandboxv1beta1.Sandbox,
	template *extensionsv1beta1.SandboxTemplate,
) cache.Cache {
	b.Helper()

	sandboxList := &sandboxv1beta1.SandboxList{
		ListMeta: metav1.ListMeta{ResourceVersion: "1"},
		Items:    sandboxes,
	}
	templateList := &extensionsv1beta1.SandboxTemplateList{
		ListMeta: metav1.ListMeta{ResourceVersion: "1"},
		Items:    []extensionsv1beta1.SandboxTemplate{*template},
	}

	informerCache, err := cache.New(&rest.Config{Host: "http://127.0.0.1"}, cache.Options{
		Scheme:     scheme,
		Mapper:     newBenchRESTMapper(),
		HTTPClient: &http.Client{},
		NewInformer: func(_ toolscache.ListerWatcher, example runtime.Object, resync time.Duration, indexers toolscache.Indexers) toolscache.SharedIndexInformer {
			lw := &staticListerWatcher{
				listFn: func(metav1.ListOptions) (runtime.Object, error) {
					switch example.(type) {
					case *sandboxv1beta1.Sandbox:
						return sandboxList, nil
					case *extensionsv1beta1.SandboxTemplate:
						return templateList, nil
					default:
						return nil, fmt.Errorf("unexpected informer example type %T", example)
					}
				},
			}
			return toolscache.NewSharedIndexInformer(lw, example, resync, indexers)
		},
	})
	if err != nil {
		b.Fatalf("failed to create informer cache: %v", err)
	}

	setupCtx := context.Background()
	if err := informerCache.IndexField(setupCtx, &sandboxv1beta1.Sandbox{}, sandboxWarmPoolLabelIndex, sandboxWarmPoolLabelIndexer); err != nil {
		b.Fatalf("failed to register sandbox warm pool index: %v", err)
	}
	if _, err := informerCache.GetInformer(setupCtx, &extensionsv1beta1.SandboxTemplate{}, cache.BlockUntilSynced(false)); err != nil {
		b.Fatalf("failed to register template informer: %v", err)
	}

	cacheCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- informerCache.Start(cacheCtx)
	}()
	b.Cleanup(func() {
		cancel()
		if startErr := <-done; startErr != nil {
			b.Errorf("informer cache stopped with error: %v", startErr)
		}
	})

	syncCtx, syncCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer syncCancel()
	if !informerCache.WaitForCacheSync(syncCtx) {
		b.Fatal("timed out waiting for informer cache sync")
	}

	return informerCache
}

// BenchmarkReconcilePool measures steady-state reconcilePool execution against
// a real controller-runtime informer cache across representative pool sizes.
func BenchmarkReconcilePool(b *testing.B) {
	ctrllog.SetLogger(logr.Discard())

	const (
		namespace    = "default"
		poolName     = "bench-pool"
		templateName = "bench-template"
	)

	scheme := newTestScheme()
	template := realisticBenchTemplate(namespace, templateName)
	podTemplateJSON, err := json.Marshal(template.Spec.PodTemplate)
	if err != nil {
		b.Fatalf("failed to marshal benchmark PodTemplate: %v", err)
	}
	if len(podTemplateJSON) < 10*1024 {
		b.Fatalf("benchmark PodTemplate JSON is smaller than expected: %d bytes", len(podTemplateJSON))
	}

	podTemplateHash, err := computePodTemplateHash(template)
	if err != nil {
		b.Fatalf("failed to compute pod template hash: %v", err)
	}
	blueprintHash, err := computeSandboxBlueprintHash(template)
	if err != nil {
		b.Fatalf("failed to compute blueprint hash: %v", err)
	}
	poolNameHash := sandboxcontrollers.NameHash(poolName)
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	created := metav1.NewTime(now.Add(-10 * time.Minute))

	for _, poolSize := range []int{100, 1000, 5000} {
		b.Run(fmt.Sprintf("pool_size=%d", poolSize), func(b *testing.B) {
			replicas := int32(poolSize)
			warmPool := &extensionsv1beta1.SandboxWarmPool{
				ObjectMeta: metav1.ObjectMeta{
					Name:       poolName,
					Namespace:  namespace,
					UID:        "bench-pool-uid",
					Generation: 1,
				},
				Spec: extensionsv1beta1.SandboxWarmPoolSpec{
					Replicas: &replicas,
					TemplateRef: extensionsv1beta1.SandboxTemplateRef{
						Name: templateName,
					},
				},
			}

			r := &SandboxWarmPoolReconciler{
				Scheme:       scheme,
				MaxBatchSize: sandboxCreateDeleteMaxBatchSize,
				now:          func() time.Time { return now },
			}
			baseSandbox, err := r.buildSandboxCR(warmPool, poolNameHash, template, podTemplateHash, blueprintHash)
			if err != nil {
				b.Fatalf("failed to build base sandbox CR: %v", err)
			}
			baseSandbox.GenerateName = ""
			baseSandbox.ResourceVersion = "1"
			baseSandbox.CreationTimestamp = created
			baseSandbox.Status.Conditions = []metav1.Condition{
				{
					Type:               string(sandboxv1beta1.SandboxConditionReady),
					Status:             metav1.ConditionTrue,
					Reason:             "SandboxReady",
					LastTransitionTime: created,
				},
			}

			sandboxes := make([]sandboxv1beta1.Sandbox, poolSize)
			for i := range poolSize {
				sb := baseSandbox.DeepCopy()
				sb.Name = fmt.Sprintf("%s-%05d", poolName, i)
				sb.UID = types.UID(fmt.Sprintf("bench-sb-uid-%05d", i))
				sandboxes[i] = *sb
			}

			informerCache := newBenchInformerCache(b, scheme, sandboxes, template)
			r.Client = &cachedReadClient{
				Client: newFakeClient(scheme),
				reader: informerCache,
			}

			ctx := logr.NewContext(context.Background(), logr.Discard())

			// Sanity-check that the index matches every cached Sandbox and the
			// pool runs in pure steady state before starting the timer.
			wpCheck := warmPool.DeepCopy()
			requeueAfter, err := r.reconcilePool(ctx, wpCheck)
			if err != nil {
				b.Fatalf("reconcilePool returned error: %v", err)
			}
			if requeueAfter != 0 {
				b.Fatalf("expected zero requeue delay in steady state, got %s", requeueAfter)
			}
			if wpCheck.Status.Replicas != replicas || wpCheck.Status.ReadyReplicas != replicas {
				b.Fatalf("expected %d ready replicas, got replicas=%d ready=%d", replicas, wpCheck.Status.Replicas, wpCheck.Status.ReadyReplicas)
			}

			b.ReportAllocs()
			for b.Loop() {
				wp := *warmPool
				if _, err := r.reconcilePool(ctx, &wp); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
