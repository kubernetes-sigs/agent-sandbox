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
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	expiringcache "k8s.io/apimachinery/pkg/util/cache"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	clocktesting "k8s.io/utils/clock/testing"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandboxfake "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned/fake"
)

func newPreviewFixture(t *testing.T) (*Cache, *sandboxv1beta1.Sandbox, *corev1.Pod, *sandboxfake.Clientset, *kubefake.Clientset) {
	t.Helper()
	sandbox := &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "workspace", UID: "sandbox"},
		Status:     sandboxv1beta1.SandboxStatus{PodUID: "pod-1", PodIPs: []string{"10.0.0.1"}},
	}
	isController := true
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: sandbox.Namespace, Name: sandbox.Name, UID: sandbox.Status.PodUID,
			Labels: map[string]string{sandboxv1beta1.SandboxNameHashLabel: "workspace-hash"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: sandboxv1beta1.GroupVersion.String(), Kind: "Sandbox",
				Name: sandbox.Name, UID: sandbox.UID, Controller: &isController,
			}},
		},
		Status: corev1.PodStatus{
			PodIP:      sandbox.Status.PodIPs[0],
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	sandboxClient := sandboxfake.NewSimpleClientset()
	_, err := sandboxClient.AgentsV1beta1().Sandboxes(sandbox.Namespace).Create(t.Context(), sandbox, metav1.CreateOptions{})
	require.NoError(t, err)
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: sandbox.Namespace, Labels: map[string]string{PreviewNamespaceLabel: "enforced"},
	}}
	podClient := kubefake.NewSimpleClientset(pod, namespace)
	c, err := New(Options{Client: podClient, Log: logr.Discard(), PreviewClient: sandboxClient})
	require.NoError(t, err)
	require.NoError(t, c.informer.GetStore().Add(pod))
	require.NoError(t, c.preview.sandboxes.Informer().GetStore().Add(sandbox))
	c.onAddOrUpdate(pod)
	return c, sandbox, pod, sandboxClient, podClient
}

func TestPreviewEntryRequiresControllerBinding(t *testing.T) {
	c, sandbox, pod, sandboxClient, podClient := newPreviewFixture(t)
	entry, found := c.PreviewEntry(sandbox.UID)
	require.True(t, found)
	require.Equal(t, pod.UID, entry.PodUID)
	require.True(t, c.Invalidate(entry))
	_, found = c.Get(sandbox.UID)
	require.False(t, found)
	_, found = c.PreviewEntry(sandbox.UID)
	require.True(t, found, "evicting an ordinary route leaves the watched preview intact")

	sandboxes := sandboxClient.AgentsV1beta1().Sandboxes(sandbox.Namespace)
	for _, uid := range []types.UID{"", "next-pod"} {
		updated := sandbox.DeepCopy()
		updated.Status.PodUID = uid
		_, err := sandboxes.UpdateStatus(t.Context(), updated, metav1.UpdateOptions{})
		require.NoError(t, err)
		require.NoError(t, c.preview.sandboxes.Informer().GetStore().Update(updated))
		_, found = c.PreviewEntry(sandbox.UID)
		require.False(t, found, "a watch update can revoke the binding before the next snapshot")
	}

	_, err := sandboxes.UpdateStatus(t.Context(), sandbox, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.preview.sandboxes.Informer().GetStore().Update(sandbox))
	unclaimed := pod.DeepCopy()
	unclaimed.Labels[sandboxv1beta1.SandboxWarmPoolLabel] = "pool"
	require.NoError(t, c.informer.GetStore().Update(unclaimed))
	_, found = c.PreviewEntry(sandbox.UID)
	require.False(t, found, "unclaimed warm-pool Pods stay private")

	require.NoError(t, c.informer.GetStore().Update(pod))
	terminating := sandbox.DeepCopy()
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	require.NoError(t, c.preview.sandboxes.Informer().GetStore().Update(terminating))
	_, found = c.PreviewEntry(sandbox.UID)
	require.False(t, found, "deletion revokes the route before the next snapshot")
	for _, action := range sandboxClient.Actions() {
		require.NotEqual(t, "get", action.GetVerb())
	}
	for _, action := range podClient.Actions() {
		require.NotEqual(t, "get", action.GetVerb())
	}
}

func TestPreviewSameNamePodReplacement(t *testing.T) {
	c, sandbox, oldPod, sandboxClient, podClient := newPreviewFixture(t)
	_, found := c.PreviewEntry(sandbox.UID)
	require.True(t, found)

	next := oldPod.DeepCopy()
	next.UID = "next-pod"
	next.Status.PodIP = "10.0.0.2"
	next.Status.Conditions[0].Status = corev1.ConditionFalse
	require.NoError(t, c.informer.GetStore().Update(next))
	c.onUpdate(oldPod, next)
	_, found = c.PreviewEntry(sandbox.UID)
	require.False(t, found, "the old Pod must disappear even without a distinct delete event")
	_, found = c.Get(sandbox.UID)
	require.False(t, found, "the ordinary cache must evict the old UID too")

	ready := next.DeepCopy()
	ready.Status.Conditions[0].Status = corev1.ConditionTrue
	updated := sandbox.DeepCopy()
	updated.Status.PodUID = ready.UID
	updated.Status.PodIPs = []string{ready.Status.PodIP}
	pods := podClient.CoreV1().Pods(oldPod.Namespace)
	require.NoError(t, pods.Delete(t.Context(), oldPod.Name, metav1.DeleteOptions{}))
	_, err := pods.Create(t.Context(), ready, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = sandboxClient.AgentsV1beta1().Sandboxes(sandbox.Namespace).UpdateStatus(t.Context(), updated, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.preview.sandboxes.Informer().GetStore().Update(updated))
	require.NoError(t, c.informer.GetStore().Update(ready))
	c.onUpdate(next, ready)
	entry, found := c.PreviewEntry(sandbox.UID)
	require.True(t, found)
	require.Equal(t, ready.UID, entry.PodUID)
	require.Equal(t, ready.Status.PodIP, entry.PodIP)
}

func TestPreviewRequiresProtectedNamespace(t *testing.T) {
	c, sandbox, _, sandboxes, pods := newPreviewFixture(t)
	entry, found := c.PreviewEntry(sandbox.UID)
	require.True(t, found)
	_, err := pods.CoreV1().Namespaces().Update(t.Context(), &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: sandbox.Namespace},
	}, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = c.ConfirmPreview(t.Context(), entry)
	require.ErrorIs(t, err, ErrPreviewBindingChanged)
	for _, action := range sandboxes.Actions() {
		require.NotEqual(t, "get", action.GetVerb(), "an unprotected namespace must not activate a binding")
	}
}

func TestPreviewBindingExpiresAndRecovers(t *testing.T) {
	c, sandbox, _, _, pods := newPreviewFixture(t)
	clock := clocktesting.NewFakeClock(time.Now())
	c.preview.clock = clock
	c.preview.bindings = expiringcache.NewExpiringWithClock(clock)
	entry, found := c.PreviewEntry(sandbox.UID)
	require.True(t, found)
	expires, err := c.ConfirmPreview(t.Context(), entry)
	require.NoError(t, err)

	unavailable := true
	pods.PrependReactor("get", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		if unavailable {
			return true, nil, errors.New("Pod read unavailable")
		}
		return false, nil, nil
	})
	clock.Step(previewMaxBindingAge - time.Second)
	confirmed, err := c.ConfirmPreview(t.Context(), entry)
	require.NoError(t, err)
	require.Equal(t, expires, confirmed, "hot requests must not extend the verified lifetime")
	clock.Step(time.Second)
	_, err = c.ConfirmPreview(t.Context(), entry)
	require.ErrorIs(t, err, ErrPreviewCheckFailed)
	unavailable = false
	_, err = c.ConfirmPreview(t.Context(), entry)
	require.ErrorIs(t, err, ErrPreviewCheckFailed, "failures get a short retry delay")
	clock.Step(previewRetryDelay)
	confirmed, err = c.ConfirmPreview(t.Context(), entry)
	require.NoError(t, err)
	require.True(t, confirmed.After(expires))
}

func TestPreviewConfirmationIsShared(t *testing.T) {
	c, sandbox, _, sandboxes, pods := newPreviewFixture(t)
	entry, found := c.PreviewEntry(sandbox.UID)
	require.True(t, found)
	var requests sync.WaitGroup
	start := make(chan struct{})
	results := make(chan error, 24)
	for range cap(results) {
		requests.Go(func() {
			<-start
			_, err := c.ConfirmPreview(t.Context(), entry)
			results <- err
		})
	}
	close(start)
	requests.Wait()
	close(results)
	for err := range results {
		require.NoError(t, err)
	}
	reads := 0
	for _, action := range append(pods.Actions(), sandboxes.Actions()...) {
		if action.GetVerb() == "get" {
			reads++
		}
		require.NotEqual(t, "list", action.GetVerb())
	}
	require.Equal(t, 3, reads, "one check reads one Namespace, one Sandbox and one Pod")
}

func TestCanceledPreviewConfirmationDoesNotStartAPIReads(t *testing.T) {
	c, sandbox, _, sandboxes, pods := newPreviewFixture(t)
	entry, found := c.PreviewEntry(sandbox.UID)
	require.True(t, found)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := c.ConfirmPreview(ctx, entry)
	require.ErrorIs(t, err, context.Canceled)
	for _, action := range append(pods.Actions(), sandboxes.Actions()...) {
		require.NotEqual(t, "get", action.GetVerb())
	}
}
