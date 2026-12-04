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

package cache

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	expiringcache "k8s.io/apimachinery/pkg/util/cache"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/clock"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandboxclient "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned"
	sandboxinformers "sigs.k8s.io/agent-sandbox/clients/k8s/informers/externalversions"
	sandboxinformer "sigs.k8s.io/agent-sandbox/clients/k8s/informers/externalversions/api/v1beta1"
)

const (
	// PreviewNamespaceLabel marks namespaces covered by preview ownership admission.
	PreviewNamespaceLabel = "agents.x-k8s.io/preview-isolation"
	previewUIDIndex       = "previewUID"
	previewMaxBindingAge  = 45 * time.Second
	previewVerifyTimeout  = 5 * time.Second
	previewRetryDelay     = 3 * time.Second
	previewVerifyLimit    = 16
)

var (
	ErrPreviewBindingChanged = errors.New("preview binding is unavailable")
	ErrPreviewCheckFailed    = errors.New("preview binding cannot be confirmed")
)

type previewCache struct {
	log        logr.Logger
	factory    sandboxinformers.SharedInformerFactory
	sandboxes  sandboxinformer.SandboxInformer
	podClient  kubernetes.Interface
	client     sandboxclient.Interface
	clock      clock.Clock
	bindings   *expiringcache.Expiring
	checks     singleflight.Group
	checkSlots *semaphore.Weighted
}

type previewRoute struct {
	Entry
	podName string
}

type previewCheck struct {
	expires time.Time
	err     error
}

func newPreviewCache(o Options, pods cache.SharedIndexInformer) (*previewCache, error) {
	indexers := cache.Indexers{previewUIDIndex: func(obj any) ([]string, error) {
		return []string{string(obj.(metav1.Object).GetUID())}, nil
	}}
	factory := sandboxinformers.NewSharedInformerFactoryWithOptions(
		o.PreviewClient, o.Resync, sandboxinformers.WithNamespace(o.Namespace),
	)
	sandboxes := factory.Agents().V1beta1().Sandboxes()
	informer := sandboxes.Informer()
	if err := informer.AddIndexers(indexers); err != nil {
		return nil, err
	}
	if err := informer.SetWatchErrorHandlerWithContext(func(ctx context.Context, reflector *cache.Reflector, err error) {
		if !informer.HasSynced() || apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
			o.Log.Error(err, "preview Sandbox informer could not list or watch Sandboxes", "namespace", o.Namespace)
			return
		}
		cache.DefaultWatchErrorHandler(ctx, reflector, err)
	}); err != nil {
		return nil, err
	}
	if err := pods.AddIndexers(indexers); err != nil {
		return nil, err
	}
	return &previewCache{
		log: o.Log, factory: factory, sandboxes: sandboxes, podClient: o.Client, client: o.PreviewClient,
		clock: clock.RealClock{}, bindings: expiringcache.NewExpiring(),
		checkSlots: semaphore.NewWeighted(previewVerifyLimit),
	}, nil
}

func previewPodRoute(pod *corev1.Pod) (previewRoute, bool) {
	owner, owned := sandboxOwnerOf(pod)
	_, unclaimed := pod.Labels[sandboxv1beta1.SandboxWarmPoolLabel]
	if !owned || unclaimed || !pod.DeletionTimestamp.IsZero() ||
		pod.UID == "" || pod.Status.PodIP == "" || !podReady(pod) {
		return previewRoute{}, false
	}
	return previewRoute{
		Entry: Entry{
			SandboxUID: owner.UID, SandboxName: owner.Name, Namespace: pod.Namespace,
			PodUID: pod.UID, PodIP: pod.Status.PodIP,
		},
		podName: pod.Name,
	}, true
}

func sandboxConfirmsRoute(sb *sandboxv1beta1.Sandbox, route previewRoute) bool {
	return sb.UID == route.SandboxUID && sb.Namespace == route.Namespace &&
		sb.Name == route.SandboxName && sb.DeletionTimestamp.IsZero() &&
		sb.Status.PodUID == route.PodUID && slices.Contains(sb.Status.PodIPs, route.PodIP)
}

func (c *Cache) previewCandidate(uid types.UID) (previewRoute, bool) {
	if c.preview == nil {
		return previewRoute{}, false
	}
	sandboxes, err := c.preview.sandboxes.Informer().GetIndexer().ByIndex(previewUIDIndex, string(uid))
	if err != nil || len(sandboxes) != 1 {
		return previewRoute{}, false
	}
	sb := sandboxes[0].(*sandboxv1beta1.Sandbox)
	if sb.Status.PodUID == "" || !sb.DeletionTimestamp.IsZero() {
		return previewRoute{}, false
	}
	pods, err := c.informer.GetIndexer().ByIndex(previewUIDIndex, string(sb.Status.PodUID))
	if err != nil || len(pods) != 1 {
		return previewRoute{}, false
	}
	route, ok := previewPodRoute(pods[0].(*corev1.Pod))
	return route, ok && sandboxConfirmsRoute(sb, route)
}

// PreviewEntry identifies the authorization target using the informer stores.
// It does not grant permission to connect.
func (c *Cache) PreviewEntry(uid types.UID) (Entry, bool) {
	route, ok := c.previewCandidate(uid)
	return route.Entry, ok
}

// ConfirmPreview grants a bounded lease for a single authorized binding.
// Only traffic to that binding can refresh it, and concurrent callers share
// one check. A canceled leader releases the check for remaining callers.
func (c *Cache) ConfirmPreview(ctx context.Context, entry Entry) (time.Time, error) {
	route, ok := c.previewCandidate(entry.SandboxUID)
	if !ok || route.Entry != entry {
		return time.Time{}, ErrPreviewBindingChanged
	}
	p := c.preview
	if checked, ok := p.bindings.Get(route); ok {
		lease := checked.(previewCheck)
		return lease.expires, lease.err
	}
	key := string(entry.SandboxUID) + "/" + string(entry.PodUID) + "/" + entry.PodIP
	for ctx.Err() == nil {
		result := p.checks.DoChan(key, func() (any, error) {
			if checked, ok := p.bindings.Get(route); ok {
				return checked, nil
			}
			return p.checkBinding(ctx, route)
		})
		select {
		case <-ctx.Done():
			return time.Time{}, ctx.Err()
		case res := <-result:
			if errors.Is(res.Err, context.Canceled) || errors.Is(res.Err, context.DeadlineExceeded) {
				continue
			}
			if res.Err != nil {
				return time.Time{}, res.Err
			}
			lease := res.Val.(previewCheck)
			return lease.expires, lease.err
		}
	}
	return time.Time{}, ctx.Err()
}

func (p *previewCache) checkBinding(ctx context.Context, route previewRoute) (previewCheck, error) {
	deadlineCtx, cancel := context.WithTimeout(ctx, previewVerifyTimeout)
	defer cancel()
	if err := p.checkSlots.Acquire(deadlineCtx, 1); err != nil {
		if ctx.Err() != nil {
			return previewCheck{}, ctx.Err()
		}
		return previewCheck{}, ErrPreviewCheckFailed
	}
	defer p.checkSlots.Release(1)

	start := p.clock.Now()
	err := p.readBinding(deadlineCtx, route)
	if ctx.Err() != nil {
		return previewCheck{}, ctx.Err()
	}
	lease := previewCheck{err: err}
	if err != nil {
		if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
			p.log.Error(err, "preview binding check lacks Kubernetes access", "namespace", route.Namespace, "sandbox", route.SandboxName)
		}
		p.bindings.Set(route, lease, previewRetryDelay)
		return lease, nil
	}
	lease.expires = start.Add(previewMaxBindingAge)
	p.bindings.Set(route, lease, lease.expires.Sub(p.clock.Now()))
	return lease, nil
}

func (p *previewCache) readBinding(ctx context.Context, route previewRoute) error {
	namespace, err := p.podClient.CoreV1().Namespaces().Get(ctx, route.Namespace, metav1.GetOptions{})
	if err != nil {
		return previewReadError(err)
	}
	if !namespace.DeletionTimestamp.IsZero() || namespace.Labels[PreviewNamespaceLabel] != "enforced" {
		return ErrPreviewBindingChanged
	}
	sb, err := p.client.AgentsV1beta1().Sandboxes(route.Namespace).Get(ctx, route.SandboxName, metav1.GetOptions{})
	if err != nil {
		return previewReadError(err)
	}
	if !sandboxConfirmsRoute(sb, route) {
		return ErrPreviewBindingChanged
	}
	pod, err := p.podClient.CoreV1().Pods(route.Namespace).Get(ctx, route.podName, metav1.GetOptions{})
	if err != nil {
		return previewReadError(err)
	}
	if current, ok := previewPodRoute(pod); !ok || current != route {
		return ErrPreviewBindingChanged
	}
	return nil
}

func previewReadError(err error) error {
	if apierrors.IsNotFound(err) {
		return ErrPreviewBindingChanged
	}
	return fmt.Errorf("%w: %w", ErrPreviewCheckFailed, err)
}
