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

package framework

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandboxextensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	"sigs.k8s.io/agent-sandbox/test/e2e/framework/predicates"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// DefaultTimeout is the fallback timeout for WaitForObject and WaitForObjectNotFound
// when the context carries no deadline. Override via SANDBOX_DEFAULT_TIMEOUT (e.g. "5m")
// for runtimes with slower pod startup such as kata-remote.
var DefaultTimeout = func() time.Duration {
	if v := os.Getenv("SANDBOX_DEFAULT_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return 60 * time.Second
}()

// ClusterClient is an abstraction layer for test cases to interact with the cluster.
type ClusterClient struct {
	T
	client        client.Client
	dynamicClient dynamic.Interface
	restConfig    *rest.Config
	scheme        *runtime.Scheme
	watchSet      *WatchSet
}

// WatchSet is a shared set of watches for the ClusterClient to use.
func (cl *ClusterClient) WatchSet() *WatchSet {
	return cl.watchSet
}

// DynamicClient returns the dynamic client backing the test framework.
func (cl *ClusterClient) DynamicClient() dynamic.Interface {
	return cl.dynamicClient
}

// List retrieves a list of objects matching the provided options.
func (cl *ClusterClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	cl.Helper()
	if err := cl.client.List(ctx, list, opts...); err != nil {
		return fmt.Errorf("list %T: %w", list, err)
	}
	return nil
}

// Delete deletes the specified object from the cluster.
func (cl *ClusterClient) Delete(ctx context.Context, obj client.Object) error {
	cl.Helper()
	nn := types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}
	cl.Logf("Deleting object %T (%s)", obj, nn.String())
	if err := cl.client.Delete(ctx, obj); err != nil {
		return fmt.Errorf("delete %T (%s): %w", obj, nn.String(), err)
	}
	return nil
}

// Get retrieves an object from the cluster.
func (cl *ClusterClient) Get(ctx context.Context, key types.NamespacedName, obj client.Object) error {
	cl.Helper()
	if err := cl.client.Get(ctx, key, obj); err != nil {
		return fmt.Errorf("get %T (%s): %w", obj, key.String(), err)
	}
	return nil
}

// Update an object that already exists on the cluster.
func (cl *ClusterClient) Update(ctx context.Context, obj client.Object) error {
	cl.Helper()
	nn := types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}
	cl.Logf("Updating object %T (%s)", obj, nn.String())
	if err := cl.client.Update(ctx, obj); err != nil {
		return fmt.Errorf("update %T (%s): %w", obj, nn.String(), err)
	}
	return nil
}

// MustUpdateObject updates the specified object, using the provided updateFunc to modify
// the object. It fetches the latest version before each attempt and retries automatically
// on optimistic-concurrency conflicts.
func MustUpdateObject[T client.Object](cl *ClusterClient, obj T, updateFunc func(obj T)) {
	cl.Helper()

	ctx := cl.Context()
	id := types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}

	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := reflect.New(reflect.TypeOf(obj).Elem()).Interface().(T)
		if err := cl.Get(ctx, id, latest); err != nil {
			return err
		}
		updateFunc(latest)
		return cl.Update(ctx, latest)
	}); err != nil {
		cl.Fatalf("MustUpdateObject: failed to update %T (%s): %v", obj, id.String(), err)
	}
}

// CreateWithCleanup creates the specified object and cleans up the object after
// the test completes.
func (cl *ClusterClient) CreateWithCleanup(ctx context.Context, obj client.Object) error {
	cl.Helper()
	nn := types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}
	cl.Logf("Creating object %T (%s)", obj, nn.String())
	if err := cl.client.Create(ctx, obj); err != nil {
		return fmt.Errorf("CreateWithCleanup %T (%s): %w", obj, nn.String(), err)
	}
	cl.Cleanup(func() {
		cl.Helper()
		cl.Logf("Deleting object %T (%s)", obj, nn.String())
		// Use context.Background because test context is done during cleanup
		if err := cl.client.Delete(context.Background(), obj); err != nil && !k8serrors.IsNotFound(err) {
			cl.Errorf("CreateWithCleanup %T (%s): %s", obj, nn.String(), err)
		}
		if err := cl.WaitForObjectNotFound(context.Background(), obj); err != nil {
			cl.Errorf("CreateWithCleanup %T (%s): %s", obj, nn.String(), err)
		}
	})
	return nil
}

// MustCreateWithCleanup is a wrapper around CreateWithCleanup that fails the test on error.
func (cl *ClusterClient) MustCreateWithCleanup(obj client.Object) {
	cl.Helper()
	ctx := cl.Context()

	if err := cl.CreateWithCleanup(ctx, obj); err != nil {
		cl.Fatalf("MustCreateWithCleanup(%T) failed with: %v", obj, err)
	}
}

// MatchesPredicates verifies the specified object exists and satisfies the provided
// predicates.
func (cl *ClusterClient) MatchesPredicates(ctx context.Context, obj client.Object, p ...predicates.ObjectPredicate) (bool, error) {
	cl.Helper()
	nn := types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}
	cl.Logf("MatchesPredicates %T (%s)", obj, nn.String())
	if err := cl.client.Get(ctx, nn, obj); err != nil {
		return false, fmt.Errorf("MatchesPredicates %T (%s): %w", obj, nn.String(), err)
	}
	for _, predicate := range p {
		predicateMatches, err := predicate.Matches(obj)
		if err != nil {
			return false, fmt.Errorf("MatchesPredicates %T (%s): %w", obj, nn.String(), err)
		}
		if !predicateMatches {
			return false, nil
		}
	}
	return true, nil
}

// MustMatchPredicates is a wrapper around MatchesPredicates that fails the test if the object
// does not exist, if the predicates are not satisfied or if there is an error during evaluation.
func (cl *ClusterClient) MustMatchPredicates(obj client.Object, p ...predicates.ObjectPredicate) {
	cl.Helper()
	ctx := cl.Context()

	matchesPredicates, err := cl.MatchesPredicates(ctx, obj, p...)
	if err != nil {
		cl.Fatalf("MustMatchPredicates(%T) failed with: %v", obj, err)
	}
	if !matchesPredicates {
		cl.Fatalf("MustMatchPredicates(%T) predicates not satisfied", obj)
	}
}

// MustExist fails the test if the object does not exist.
func (cl *ClusterClient) MustExist(obj client.Object) {
	cl.Helper()
	ctx := cl.Context()

	// We call MatchesPredicates without any predicates to just check for existence
	matchesPredicates, err := cl.MatchesPredicates(ctx, obj)
	if err != nil {
		cl.Fatalf("MustExist(%T) failed with: %v", obj, err)
	}
	if !matchesPredicates {
		cl.Fatalf("MustExist(%T) object does not exist", obj)
	}
}

// ValidateObjectNotFound verifies the specified object does not exist.
func (cl *ClusterClient) ValidateObjectNotFound(ctx context.Context, obj client.Object) error {
	cl.Helper()
	nn := types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}
	cl.Logf("ValidateObjectNotFound %T (%s)", obj, nn.String())
	err := cl.client.Get(ctx, nn, obj)
	if err == nil { // object still exists - error
		return fmt.Errorf("ValidateObjectNotFound %T (%s): object still exists",
			obj, nn.String())
	} else if !k8serrors.IsNotFound(err) { // unexpected error
		return fmt.Errorf("ValidateObjectNotFound %T (%s): %w",
			obj, nn.String(), err)
	}
	return nil // happy path - object not found
}

// PollUntilObjectMatches polls for the specified object to exist and satisfy the provided
// predicates. Use WaitForObject for more precise timing via watches.
func (cl *ClusterClient) PollUntilObjectMatches(obj client.Object, p ...predicates.ObjectPredicate) error {
	cl.Helper()
	ctx := cl.Context()

	timeout := DefaultTimeout
	if deadline, ok := ctx.Deadline(); ok {
		timeout = time.Until(deadline)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	nn := types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}
	for {
		select {
		case <-ctx.Done():
			cl.Logf("Timed out waiting for object %s/%s", obj.GetNamespace(), obj.GetName())
			return fmt.Errorf("timed out waiting for object %s/%s", obj.GetNamespace(), obj.GetName())
		default:
			matchesPredicates, validationErr := cl.MatchesPredicates(ctx, obj, p...)
			if validationErr != nil {
				return validationErr
			}
			if matchesPredicates {
				cl.Logf("PollUntilObject %T (%s) took %s", obj, nn, time.Since(start))
				return nil
			}
			// Simple sleep for fixed duration (basic MVP)
			time.Sleep(time.Second)
		}
	}
}

// WaitForObject waits for the specified object to exist and satisfy
// the provided predicates.
// It will wait for the object to be created, but if the object is deleted,
// it will return an error.
// When the context carries a deadline, that deadline controls the timeout.
// Otherwise DefaultTimeout is applied.
// It uses a watch for more precise timing than polling.
// It uses a shared WatchSet to avoid per-call watch setup latency.
func (cl *ClusterClient) WaitForObject(ctx context.Context, obj client.Object, p ...predicates.ObjectPredicate) error {
	cl.Helper()

	timeout := DefaultTimeout
	if deadline, ok := ctx.Deadline(); ok {
		timeout = time.Until(deadline)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	nn := types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}

	// First check if the object already satisfies the predicates
	if valid, validationErr := cl.MatchesPredicates(ctx, obj, p...); validationErr == nil && valid {
		return nil
	}

	gvk, err := gvkForObject(obj)
	if err != nil {
		cl.Fatalf("failed to get GVK: %v", err)
	}

	gvr, err := gvrForGVK(gvk)
	if err != nil {
		cl.Fatalf("failed to get GVR for GVK %v: %v", gvk, err)
	}

	watchFilter := WatchFilter{Namespace: obj.GetNamespace(), Name: obj.GetName()}

	var lastNotMatching []predicates.ObjectPredicate
	var lastObject *unstructured.Unstructured
	done, err := Watch(ctx, cl, gvr, watchFilter, func(event watch.Event, obj *unstructured.Unstructured) (bool, error) {
		if event.Type == watch.Deleted {
			return false, fmt.Errorf("object was deleted while waiting for predicates to be satisfied")
		}

		// Check if predicates are satisfied
		var notMatching []predicates.ObjectPredicate
		for _, predicate := range p {
			if match, err := predicate.Matches(obj); err != nil {
				return false, err
			} else if !match {
				notMatching = append(notMatching, predicate)
			}
		}

		lastNotMatching = notMatching
		lastObject = obj.DeepCopy()

		return len(notMatching) == 0, nil
	})

	if lastObject == nil {
		cl.Logf("no matching object observed")
	} else {
		y, err := yaml.Marshal(lastObject)
		if err != nil {
			cl.Errorf("failed to marshal last object state: %v", err)
		} else {
			cl.Logf("last object state: %v", string(y))
		}
	}

	if err != nil {
		return err
	}
	if !done {
		// Predicates not satisfied within timeout
		return fmt.Errorf("object did not satisfy predicates: %v", lastNotMatching)
	}
	cl.Logf("WaitForObject %T (%s) took %s", obj, nn, time.Since(start))
	return nil
}

// Watch calls a callback whenever the specified object changes,
// using a shared WatchSet to avoid per-call watch setup latency.
// Callback is called for each event, and if the callback returns true or an error, the watch will stop and the value will be returned.
func (cl *ClusterClient) Watch(ctx context.Context, gvr schema.GroupVersionResource, filter WatchFilter, callback func(event watch.Event) (bool, error)) (bool, error) {
	// Subscribe using the watchSet, ideally reusing an existing watch
	sub := cl.watchSet.Subscribe(gvr, filter)
	defer sub.Close()

	for {
		select {
		case <-ctx.Done():
			return false, fmt.Errorf("timed out watching object: %w", ctx.Err())

		case event, ok := <-sub.Events:
			if !ok {
				return false, fmt.Errorf("subscription closed during watch of %v", gvr)
			}

			if event.Type == watch.Error {
				return false, fmt.Errorf("received error event during watch of %v", gvr)
			}

			if done, err := callback(event); done || err != nil {
				return done, err
			}
		}
	}
}

// Watch calls a callback whenever the specified object changes,
// using a shared WatchSet to avoid per-call watch setup latency.
// It is a wrapper around ClusterClient Watch that converts to a strongly-typed object in the callback.
func Watch[T client.Object](ctx context.Context, cl *ClusterClient, gvr schema.GroupVersionResource, watchFilter WatchFilter, callback func(event watch.Event, obj T) (bool, error)) (bool, error) {
	return cl.Watch(ctx, gvr, watchFilter, func(event watch.Event) (bool, error) {
		switch event.Type {
		case watch.Added, watch.Modified, watch.Deleted:
		// ok
		case watch.Bookmark:
			// Ignore
			return false, nil
		default:
			return false, fmt.Errorf("unexpected watch event type: %v", event.Type)
		}

		u, ok := event.Object.(*unstructured.Unstructured)
		if !ok {
			return false, fmt.Errorf("unexpected type for event object: %T", event.Object)
		}

		var t T

		switch any(t).(type) {
		case *unstructured.Unstructured:
			return callback(event, any(u).(T))
		default:
			// Copy the unstructured data to the provided object
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &t); err != nil {
				return false, fmt.Errorf("failed to convert unstructured to object: %w", err)
			}

			return callback(event, t)
		}
	})
}

// MustWatch is a wrapper around WatchObject that fails the test on error.
func MustWatch[T client.Object](ctx context.Context, cl *ClusterClient, gvr schema.GroupVersionResource, watchFilter WatchFilter, callback func(event watch.Event, obj T) (bool, error)) bool {
	cl.Helper()

	done, err := Watch(ctx, cl, gvr, watchFilter, callback)
	if err != nil {
		// Only fail the test if this isn't the normal "context cancelled" shutdown error.
		if !errors.Is(err, context.Canceled) {
			// Note we probably aren't on the main test goroutine, so can't call t.Fatalf.
			cl.Errorf("Watch(%v, %+v) failed with: %v", gvr, watchFilter, err)
		}
	}
	return done
}

// gvkForObject returns the GroupVersionKind for the given object.
func gvkForObject(obj runtime.Object) (schema.GroupVersionKind, error) {
	gvk := obj.GetObjectKind().GroupVersionKind()
	if gvk.Kind != "" {
		return gvk, nil
	}

	switch o := obj.(type) {
	case *corev1.Pod:
		return schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"}, nil
	case *appsv1.Deployment:
		return schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, nil
	case *sandboxv1beta1.Sandbox:
		return sandboxGVK, nil
	case *sandboxextensionsv1beta1.SandboxWarmPool:
		return sandboxWarmpoolGVK, nil
	case *sandboxextensionsv1beta1.SandboxClaim:
		return sandboxClaimGVK, nil
	default:
		return schema.GroupVersionKind{}, fmt.Errorf("no GVK found for object type %T", o)
	}
}

// gvrForGVK returns the GroupVersionResource for the given GroupVersionKind.
func gvrForGVK(gvk schema.GroupVersionKind) (schema.GroupVersionResource, error) {
	// We use a hard-coded list rather than going through discovery for simplicity and speed.
	gv := gvk.GroupVersion()
	switch gvk.GroupKind() {
	case sandboxGVK.GroupKind():
		return gv.WithResource("sandboxes"), nil
	case sandboxWarmpoolGVK.GroupKind():
		return gv.WithResource("sandboxwarmpools"), nil
	case schema.GroupKind{Kind: "Pod"}:
		return gv.WithResource("pods"), nil
	case schema.GroupKind{Kind: "Deployment", Group: "apps"}:
		return gv.WithResource("deployments"), nil
	case schema.GroupKind{Kind: "Namespace"}:
		return gv.WithResource("namespaces"), nil
	case schema.GroupKind{Kind: "SandboxClaim", Group: "extensions.agents.x-k8s.io"}:
		return gv.WithResource("sandboxclaims"), nil
	default:
		return schema.GroupVersionResource{}, fmt.Errorf("unknown GVK %v in gvrForGVK", gvk)
	}
}

// MustWaitForObject is a wrapper around WaitForObject that fails the test on error.
func (cl *ClusterClient) MustWaitForObject(obj client.Object, p ...predicates.ObjectPredicate) {
	cl.Helper()
	ctx := cl.Context()

	if err := cl.WaitForObject(ctx, obj, p...); err != nil {
		cl.Fatalf("MustWaitForObject(%T, %v) failed with: %v", obj, p, err)
	}
}

// WaitForObjectNotFound waits for the specified object to not exist.
func (cl *ClusterClient) WaitForObjectNotFound(ctx context.Context, obj client.Object) error {
	cl.Helper()
	timeout := DefaultTimeout
	// Namespaces can take a while to clean up due to cascading deletion of resources.
	// Keep at least 3 minutes, but let a larger SANDBOX_DEFAULT_TIMEOUT win for
	// runtimes such as kata-remote, where each pod deletion tears down a cloud VM.
	if _, isNamespace := obj.(*corev1.Namespace); isNamespace {
		timeout = max(3*time.Minute, DefaultTimeout)
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, timeout)

	defer cancel()
	start := time.Now()
	nn := types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}
	defer func() {
		cl.Helper()
		cl.Logf("WaitForObjectNotFound %T (%s) took %s", obj, nn, time.Since(start))
	}()
	var validationErr error
	for {
		select {
		case <-timeoutCtx.Done():
			return fmt.Errorf("timed out waiting for object: %w", validationErr)
		default:
			if validationErr = cl.ValidateObjectNotFound(timeoutCtx, obj); validationErr == nil {
				return nil
			}
			// Simple sleep for fixed duration (basic MVP)
			time.Sleep(time.Second)
		}
	}
}

// validateAgentSandboxInstallation verifies agent-sandbox system components are
// installed.
func (cl *ClusterClient) validateAgentSandboxInstallation() error {
	cl.Helper()
	// verify CRDs exist
	crds := []string{
		"sandboxes.agents.x-k8s.io",
		"sandboxclaims.extensions.agents.x-k8s.io",
		"sandboxtemplates.extensions.agents.x-k8s.io",
		"sandboxwarmpools.extensions.agents.x-k8s.io",
	}
	for _, name := range crds {
		crd := &apiextensionsv1.CustomResourceDefinition{}
		crd.Name = name
		cl.MustExist(crd)
	}
	// verify agent-sandbox-system namespace exists
	ns := &corev1.Namespace{}
	ns.Name = "agent-sandbox-system"
	cl.MustExist(ns)
	// verify agent-sandbox-controller exists
	ctrlNN := types.NamespacedName{
		Name:      "agent-sandbox-controller",
		Namespace: ns.Name,
	}
	ctrl := &appsv1.Deployment{}
	ctrl.Name = ctrlNN.Name
	ctrl.Namespace = ctrlNN.Namespace
	cl.MustExist(ctrl)
	return nil
}

const (
	// portForwardReadyMarker is kubectl's bind banner. It is what tells us this
	// child owns the listener, not an orphan from an earlier attempt.
	portForwardReadyMarker = "Forwarding from"

	portForwardReadyTimeout = 60 * time.Second
	portForwardPollInterval = 5 * time.Millisecond
)

// syncBuffer is a goroutine-safe bytes.Buffer for concurrent write/read of cmd output.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// PortForward starts a background `kubectl port-forward` and returns once kubectl
// reports it has bound localPort, erroring if kubectl exits first or stays silent
// past portForwardReadyTimeout. Cancelling ctx kills kubectl, so cancellation
// surfaces as an exit. The forward is torn down when the owning test completes.
func (cl *ClusterClient) PortForward(ctx context.Context, pod types.NamespacedName, localPort, remotePort int) error {
	cl.Helper()
	portForward := exec.CommandContext(ctx, "kubectl", "-n", pod.Namespace,
		"port-forward", "pod/"+pod.Name, fmt.Sprintf("%d:%d", localPort, remotePort))
	cl.Logf("starting port-forward: %s", portForward.String())
	return cl.startPortForward(portForward, portForwardReadyTimeout)
}

// startPortForward supervises cmd until its stdout reports portForwardReadyMarker.
// Split from PortForward so tests can supply their own command.
func (cl *ClusterClient) startPortForward(cmd *exec.Cmd, timeout time.Duration) error {
	cl.Helper()

	var stdout, stderr syncBuffer
	cmd.Stdout = io.MultiWriter(os.Stdout, &stdout)
	cmd.Stderr = io.MultiWriter(os.Stderr, &stderr)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start port-forward: %w", err)
	}

	// ProcessState is racy with Wait, and Exited() is false for signalled
	// children; a channel closed by Wait covers every exit reason.
	var waitErr error
	exited := make(chan struct{})
	go func() {
		waitErr = cmd.Wait()
		close(exited)
	}()

	cl.Cleanup(func() {
		select {
		case <-exited:
			cl.Logf("port-forward already exited: %v", waitErr)
			return
		default:
		}
		cl.Log("killing port-forward")
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			cl.Errorf("failed to kill port-forward: %s", err)
			return
		}
		// Callers reuse fixed local ports, which stay bound until kubectl exits.
		<-exited
	})

	readyTimer := time.NewTimer(timeout)
	defer readyTimer.Stop()
	pollTick := time.NewTicker(portForwardPollInterval)
	defer pollTick.Stop()

	for {
		if strings.Contains(stdout.String(), portForwardReadyMarker) {
			cl.Logf("port-forward is ready\nstdout: %s\nstderr: %s", stdout.String(), stderr.String())
			return nil
		}

		select {
		case <-exited:
			// Wait drains the output copiers, so the buffers are complete here.
			reason := "before readiness was observed"
			if strings.Contains(stdout.String(), portForwardReadyMarker) {
				reason = "after binding the port"
			}
			if waitErr != nil {
				return fmt.Errorf("port-forward exited %s: %w (stdout=%q stderr=%q)",
					reason, waitErr, stdout.String(), stderr.String())
			}
			return fmt.Errorf("port-forward exited %s (stdout=%q stderr=%q)",
				reason, stdout.String(), stderr.String())
		case <-readyTimer.C:
			return fmt.Errorf("port-forward did not report %q within %s (stdout=%q stderr=%q)",
				portForwardReadyMarker, timeout, stdout.String(), stderr.String())
		case <-pollTick.C:
		}
	}
}

var sandboxGVK = schema.GroupVersionKind{
	Group:   "agents.x-k8s.io",
	Version: "v1beta1",
	Kind:    "Sandbox",
}

var sandboxWarmpoolGVK = schema.GroupVersionKind{
	Group:   "extensions.agents.x-k8s.io",
	Version: "v1beta1",
	Kind:    "SandboxWarmPool",
}

var sandboxClaimGVK = schema.GroupVersionKind{
	Group:   "extensions.agents.x-k8s.io",
	Version: "v1beta1",
	Kind:    "SandboxClaim",
}

func (cl *ClusterClient) WaitForSandboxReady(ctx context.Context, sandboxID types.NamespacedName) error {
	sandbox := &unstructured.Unstructured{}
	sandbox.SetGroupVersionKind(sandboxGVK)
	sandbox.SetName(sandboxID.Name)
	sandbox.SetNamespace(sandboxID.Namespace)
	timeoutCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := cl.WaitForObject(timeoutCtx, sandbox, predicates.ReadyConditionIsTrue); err != nil {
		cl.Logf("waiting for sandbox to be ready: %v", err)
		return err
	}
	return nil
}

func (cl *ClusterClient) WaitForWarmPoolReady(ctx context.Context, sandboxWarmpoolID types.NamespacedName) error {
	cl.Helper()
	cl.Logf("Waiting for SandboxWarmPool Pods to be ready: warmpoolID - %s", sandboxWarmpoolID)

	warmpool := &unstructured.Unstructured{}
	warmpool.SetGroupVersionKind(sandboxWarmpoolGVK)
	if err := cl.client.Get(ctx, sandboxWarmpoolID, warmpool); err != nil {
		cl.Fatalf("Failed to get SandboxWarmPool %s: %v", sandboxWarmpoolID, err)
		return err
	}

	if err := cl.WaitForObject(ctx, warmpool, predicates.ReadyReplicasConditionIsTrue); err != nil {
		cl.Fatalf("waiting for warmpool to be ready: %v", err)
		return err
	}
	return nil

}

// WaitForWarmPoolMinReady watches until at least minReady replicas are ready.
// Returns an error if minReady exceeds spec.replicas — the caller must pass a valid count.
func (cl *ClusterClient) WaitForWarmPoolMinReady(ctx context.Context, sandboxWarmpoolID types.NamespacedName, minReady int32) error {
	cl.Helper()
	cl.Logf("Waiting for SandboxWarmPool %s to have at least %d ready replicas", sandboxWarmpoolID, minReady)

	warmpool := &unstructured.Unstructured{}
	warmpool.SetGroupVersionKind(sandboxWarmpoolGVK)
	if err := cl.client.Get(ctx, sandboxWarmpoolID, warmpool); err != nil {
		return fmt.Errorf("getting warmpool %s: %w", sandboxWarmpoolID, err)
	}

	return cl.WaitForObject(ctx, warmpool, &predicates.MinReadyReplicasPredicate{MinReady: int(minReady)})
}

// GetSandbox returns the Sandbox object from the cluster.
func (cl *ClusterClient) GetSandbox(ctx context.Context, sandboxID types.NamespacedName) (*unstructured.Unstructured, error) {
	sandbox := &unstructured.Unstructured{}
	sandbox.SetGroupVersionKind(sandboxGVK)
	sandbox.SetName(sandboxID.Name)
	sandbox.SetNamespace(sandboxID.Namespace)

	if err := cl.client.Get(ctx, sandboxID, sandbox); err != nil {
		cl.Logf("failed to get Sandbox %s: %v", sandboxID, err)
		return nil, err
	}
	return sandbox, nil
}

// ExecuteOnNode executes a command on a node.
// nodeName should be the Kubernetes node name (e.g., "agent-sandbox-control-plane").
// This function assumes we're running on kind, we'll need to adjust this (for example to use SSH) if we want to run on other platforms.
// For kind, it uses "docker exec" to run the command in the kind node container.
func (cl *ClusterClient) ExecuteOnNode(ctx context.Context, nodeName string, command []string) (string, string, error) {
	cl.Helper()

	args := append([]string{"exec", nodeName}, command...)
	cmd := exec.CommandContext(ctx, "docker", args...)
	cl.Logf("executing on kind node: docker %s", strings.Join(args, " "))

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		return stdout.String(), stderr.String(), fmt.Errorf("docker exec failed: %w (stderr: %s)", err, stderr.String())
	}

	return stdout.String(), stderr.String(), nil
}

// IsKindCluster returns true if the test is running on a kind cluster.
func (cl *ClusterClient) IsKindCluster() bool {
	cl.Helper()

	ctx := cl.Context()

	var nodes corev1.NodeList
	if err := cl.List(ctx, &nodes); err != nil {
		cl.Fatalf("failed to list nodes: %v", err)
	}

	for i := range nodes.Items {
		node := &nodes.Items[i]
		if strings.HasPrefix(node.Spec.ProviderID, "kind://") {
			return true
		}
		// Any other provider id (gce://, aws://, azure://, ...) is a real cluster.
		if node.Spec.ProviderID != "" {
			return false
		}
		cl.Logf("Node %q has no provider id", node.Name)
	}

	cl.Fatalf("cannot determine if cluster is kind (no node with a providerID)")
	return false
}
