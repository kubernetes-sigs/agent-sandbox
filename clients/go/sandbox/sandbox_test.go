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

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	fakedynamic "k8s.io/client-go/dynamic/fake"
	fakekube "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	fakeagents "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned/fake"
	fakeextensions "sigs.k8s.io/agent-sandbox/clients/k8s/extensions/clientset/versioned/fake"
	extv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
)

// ---------------------------------------------------------------------------
// Shared test helpers
// ---------------------------------------------------------------------------

func defaultTestOpts() Options {
	opts := Options{
		WarmPoolName:        "test-warmpool",
		Namespace:           "default",
		APIURL:              "http://localhost:9999",
		ServerPort:          8888,
		SandboxReadyTimeout: 5 * time.Second,
		Quiet:               true,
	}
	opts.setDefaults()
	return opts
}

// validateAllOptions aggregates validateCommon and validateWarmPoolName for table tests.
func validateAllOptions(o *Options) error {
	if err := o.validateCommon(); err != nil {
		return err
	}
	return validateWarmPoolName(o.WarmPoolName)
}

// testClaimUID is the UID the fakes give the claim named name.
func testClaimUID(name string) types.UID { return types.UID("uid-" + name) }

func newTestSandbox(opts Options) (*Sandbox, *fakeagents.Clientset, *fakeextensions.Clientset) {
	agentsCS := fakeagents.NewClientset()
	extensionsCS := fakeextensions.NewClientset()
	opts.K8sHelper = &K8sHelper{
		AgentsClient:     agentsCS.AgentsV1beta1(),
		ExtensionsClient: extensionsCS.ExtensionsV1beta1(),
		Log:              opts.Logger,
	}

	// Simulate GenerateName: assign a name if only GenerateName is set.
	extensionsCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		ca := action.(ktesting.CreateAction)
		claim := ca.GetObject().(*extv1beta1.SandboxClaim)
		if claim.Name == "" && claim.GenerateName != "" {
			claim.Name = claim.GenerateName + "test12345"
		}
		claim.UID = testClaimUID(claim.Name)
		return false, nil, nil // fall through to default handler
	})

	// Default: claim status returns claim name as sandbox name.
	extensionsCS.PrependReactor("get", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		ga := action.(ktesting.GetAction)
		return true, &extv1beta1.SandboxClaim{
			ObjectMeta: metav1.ObjectMeta{Name: ga.GetName(), Namespace: ga.GetNamespace(), UID: testClaimUID(ga.GetName())},
			Status: extv1beta1.SandboxClaimStatus{
				SandboxStatus: extv1beta1.SandboxStatus{Name: ga.GetName()},
			},
		}, nil
	})

	s, err := New(context.Background(), opts)
	if err != nil {
		panic("newTestSandbox: " + err.Error())
	}
	return s, agentsCS, extensionsCS
}

func newTestSandboxWithDynamic(opts Options, dynCS *fakedynamic.FakeDynamicClient) (*Sandbox, *fakeagents.Clientset, *fakeextensions.Clientset) {
	agentsCS := fakeagents.NewClientset()
	extensionsCS := fakeextensions.NewClientset()
	opts.K8sHelper = &K8sHelper{
		AgentsClient:     agentsCS.AgentsV1beta1(),
		ExtensionsClient: extensionsCS.ExtensionsV1beta1(),
		DynamicClient:    dynCS,
		Log:              opts.Logger,
	}

	// Simulate GenerateName.
	extensionsCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		ca := action.(ktesting.CreateAction)
		claim := ca.GetObject().(*extv1beta1.SandboxClaim)
		if claim.Name == "" && claim.GenerateName != "" {
			claim.Name = claim.GenerateName + "test12345"
		}
		return false, nil, nil
	})

	// Default: claim status returns claim name as sandbox name.
	extensionsCS.PrependReactor("get", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		ga := action.(ktesting.GetAction)
		return true, &extv1beta1.SandboxClaim{
			ObjectMeta: metav1.ObjectMeta{Name: ga.GetName(), Namespace: ga.GetNamespace()},
			Status: extv1beta1.SandboxClaimStatus{
				SandboxStatus: extv1beta1.SandboxStatus{Name: ga.GetName()},
			},
		}, nil
	})

	s, err := New(context.Background(), opts)
	if err != nil {
		panic("newTestSandboxWithDynamic: " + err.Error())
	}
	return s, agentsCS, extensionsCS
}

func readySandbox(name string) *sandboxv1beta1.Sandbox {
	return &sandboxv1beta1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Annotations: map[string]string{
				"test-annotation": "test-value",
			},
		},
		Status: sandboxv1beta1.SandboxStatus{
			PodIPs: []string{"10.244.0.42"},
			Conditions: []metav1.Condition{
				{
					Type:   string(sandboxv1beta1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
				},
			},
		},
	}
}

// setupWatchWithReactor wires a fake watcher that sends the sandbox once
// the claim is created, eliminating time.Sleep-based coordination.
// It also seeds the claim status with the sandbox name so that
// resolveSandboxName succeeds.
func setupWatchWithReactor(agentsCS *fakeagents.Clientset, extensionsCS *fakeextensions.Clientset, sb *sandboxv1beta1.Sandbox) {
	// Track the last created claim name so the list reactor can return a
	// matching ready sandbox.
	var lastClaimName string
	var lastClaimMu sync.Mutex

	extensionsCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		if ca, ok := action.(ktesting.CreateAction); ok {
			if claim, ok := ca.GetObject().(*extv1beta1.SandboxClaim); ok {
				// Simulate GenerateName.
				if claim.Name == "" && claim.GenerateName != "" {
					claim.Name = claim.GenerateName + "test12345"
				}
				lastClaimMu.Lock()
				lastClaimName = claim.Name
				lastClaimMu.Unlock()
			}
		}
		return false, nil, nil
	})

	// Return a ready sandbox on list. waitForSandboxReady calls list first.
	agentsCS.PrependReactor("list", "sandboxes", func(_ ktesting.Action) (bool, runtime.Object, error) {
		lastClaimMu.Lock()
		name := lastClaimName
		lastClaimMu.Unlock()
		if name == "" {
			return true, &sandboxv1beta1.SandboxList{}, nil
		}
		matched := sb.DeepCopy()
		matched.Name = name
		return true, &sandboxv1beta1.SandboxList{Items: []sandboxv1beta1.Sandbox{*matched}}, nil
	})
}

// ---------------------------------------------------------------------------
// Validation tests
// ---------------------------------------------------------------------------

func TestOpen_MissingWarmPoolName(t *testing.T) {
	opts := Options{Namespace: "default", APIURL: "http://localhost:9999", Quiet: true}
	opts.setDefaults()

	s, _, _ := newTestSandbox(opts)
	err := s.Open(context.Background())
	if err == nil {
		s.Close(context.Background())
		t.Fatal("expected error from Open() for missing WarmPoolName")
	}
	if !strings.Contains(err.Error(), "WarmPoolName is required") {
		t.Errorf("expected WarmPoolName required error, got: %v", err)
	}
}

func TestValidation_InvalidServerPort(t *testing.T) {
	opts := Options{WarmPoolName: "pool", ServerPort: -1}
	opts.setDefaults()
	if err := validateAllOptions(&opts); err == nil {
		t.Fatal("expected error for negative ServerPort")
	}
}

func TestNew_DefaultsApplied(t *testing.T) {
	opts := Options{WarmPoolName: "pool"}
	opts.setDefaults()
	if opts.Namespace != "default" {
		t.Errorf("expected Namespace=default, got %s", opts.Namespace)
	}
	if opts.ServerPort != 8888 {
		t.Errorf("expected ServerPort=8888, got %d", opts.ServerPort)
	}
	if opts.SandboxReadyTimeout != 180*time.Second {
		t.Errorf("expected SandboxReadyTimeout=180s, got %s", opts.SandboxReadyTimeout)
	}
}

func TestExtractState_PodNameAnnotationFallback(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		want        string
	}{
		{
			name:        "empty annotation falls back to sandbox name",
			annotations: map[string]string{PodNameAnnotation: ""},
			want:        "test-sandbox",
		},
		{
			name:        "absent annotation falls back to sandbox name",
			annotations: nil,
			want:        "test-sandbox",
		},
		{
			name:        "set annotation is honored",
			annotations: map[string]string{PodNameAnnotation: "custom-pod"},
			want:        "custom-pod",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sb := &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-sandbox",
					Annotations: tt.annotations,
				},
			}

			state := extractState(sb)

			if state.PodName != tt.want {
				t.Errorf("expected PodName=%q, got %q", tt.want, state.PodName)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Lifecycle tests
// ---------------------------------------------------------------------------

func TestOpen_CreatesClaimAndBecomesReady(t *testing.T) {
	opts := defaultTestOpts()
	c, agentsCS, extensionsCS := newTestSandbox(opts)
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("test-sandbox"))

	ctx := context.Background()
	if err := c.Open(ctx); err != nil {
		t.Fatalf("Open() returned error: %v", err)
	}
	defer c.Close(context.Background())

	if c.ClaimName() == "" {
		t.Error("expected non-empty claim name after Open")
	}
	if !c.IsReady() {
		t.Error("expected IsReady()=true after Open")
	}
	expectedPod := c.SandboxName()
	if c.PodName() != expectedPod {
		t.Errorf("expected PodName=%s, got %s", expectedPod, c.PodName())
	}
	if c.SandboxName() != c.ClaimName() {
		t.Errorf("expected SandboxName to match ClaimName %s, got %s", c.ClaimName(), c.SandboxName())
	}
	if c.PodIP() != "10.244.0.42" {
		t.Errorf("expected PodIP=10.244.0.42, got %s", c.PodIP())
	}
	if c.connector.BaseURL() != opts.APIURL {
		t.Errorf("expected baseURL=%s, got %s", opts.APIURL, c.connector.BaseURL())
	}
}

func TestOpen_ListBeforeWatch_AlreadyReady(t *testing.T) {
	opts := defaultTestOpts()
	c, agentsCS, _ := newTestSandbox(opts)

	// The list reactor returns a sandbox whose name matches the claim name
	// extracted from the field selector. This validates the M1 name check.
	agentsCS.PrependReactor("list", "sandboxes", func(action ktesting.Action) (bool, runtime.Object, error) {
		la := action.(ktesting.ListAction)
		selector := la.GetListRestrictions().Fields.String()
		if selector == "" || !strings.Contains(selector, "metadata.name=") {
			t.Errorf("expected field selector with metadata.name, got %q", selector)
		}
		// Extract claim name from field selector "metadata.name=<claimName>".
		claimName := strings.TrimPrefix(selector, "metadata.name=")
		sb := readySandbox(claimName)
		return true, &sandboxv1beta1.SandboxList{Items: []sandboxv1beta1.Sandbox{*sb}}, nil
	})

	fakeWatcher := watch.NewFake()
	agentsCS.PrependWatchReactor("sandboxes", ktesting.DefaultWatchReactor(fakeWatcher, nil))

	ctx := context.Background()
	if err := c.Open(ctx); err != nil {
		t.Fatalf("Open() returned error: %v", err)
	}
	defer c.Close(context.Background())

	if c.SandboxName() == "" {
		t.Error("expected non-empty SandboxName from List path")
	}
	if c.SandboxName() != c.ClaimName() {
		t.Errorf("expected SandboxName=%s to match ClaimName=%s", c.SandboxName(), c.ClaimName())
	}
}

func TestOpen_TimeoutWhenNotReady(t *testing.T) {
	opts := defaultTestOpts()
	opts.SandboxReadyTimeout = 200 * time.Millisecond
	c, agentsCS, _ := newTestSandbox(opts)

	fakeWatcher := watch.NewFake()
	agentsCS.PrependWatchReactor("sandboxes", ktesting.DefaultWatchReactor(fakeWatcher, nil))

	go func() {
		fakeWatcher.Add(&sandboxv1beta1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{Name: "sb", Namespace: "default"},
			Status: sandboxv1beta1.SandboxStatus{
				Conditions: []metav1.Condition{
					{Type: string(sandboxv1beta1.SandboxConditionReady), Status: metav1.ConditionFalse},
				},
			},
		})
	}()

	err := c.Open(context.Background())
	if err == nil {
		c.Close(context.Background())
		t.Fatal("expected timeout error from Open")
	}
	if !errors.Is(err, ErrTimeout) {
		t.Errorf("expected ErrTimeout, got: %v", err)
	}

	c.mu.Lock()
	span := c.lifecycleSpan
	lifecycleCtx := c.lifecycleCtx
	c.mu.Unlock()
	// Without clearing lifecycle state on failure, spans leak across sessions.
	if span != nil || lifecycleCtx != nil {
		t.Error("expected lifecycle span/context to be cleared after timeout")
	}
}

func TestClose_DeletesClaim(t *testing.T) {
	opts := defaultTestOpts()
	c, agentsCS, extensionsCS := newTestSandbox(opts)
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("sb"))

	ctx := context.Background()
	if err := c.Open(ctx); err != nil {
		t.Fatalf("Open() returned error: %v", err)
	}

	claimName := c.ClaimName()
	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("Close() returned error: %v", err)
	}

	if c.IsReady() {
		t.Error("expected IsReady()=false after Close")
	}

	found := false
	for _, action := range extensionsCS.Actions() {
		if action.GetVerb() == "delete" && action.GetResource().Resource == "sandboxclaims" {
			da, ok := action.(ktesting.DeleteAction)
			if ok && da.GetName() == claimName {
				found = true
			}
		}
	}
	if !found {
		t.Error("expected a delete action for the SandboxClaim")
	}
}

func TestClose_ToleratesAlreadyClosed(t *testing.T) {
	opts := defaultTestOpts()
	c, _, _ := newTestSandbox(opts)

	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("Close() on unopened client returned error: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Mode selection tests
// ---------------------------------------------------------------------------

func TestModeSelection_DirectURL(t *testing.T) {
	opts := defaultTestOpts()
	opts.APIURL = "http://direct.example.com"
	opts.GatewayName = ""
	c, agentsCS, extensionsCS := newTestSandbox(opts)
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("sb"))

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	defer c.Close(context.Background())

	if c.connector.BaseURL() != "http://direct.example.com" {
		t.Errorf("expected direct URL mode, got baseURL=%s", c.connector.BaseURL())
	}
}

func TestModeSelection_APIURLTakesPrecedence(t *testing.T) {
	opts := defaultTestOpts()
	opts.APIURL = "http://direct.example.com"
	opts.GatewayName = "should-be-ignored"
	c, agentsCS, extensionsCS := newTestSandbox(opts)
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("sb"))

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	defer c.Close(context.Background())

	if c.connector.BaseURL() != "http://direct.example.com" {
		t.Errorf("expected APIURL to take precedence, got baseURL=%s", c.connector.BaseURL())
	}
}

// ---------------------------------------------------------------------------
// IsReady does not block during Open
// ---------------------------------------------------------------------------

func TestIsReady_DoesNotBlockDuringOpen(t *testing.T) {
	opts := defaultTestOpts()
	opts.SandboxReadyTimeout = 500 * time.Millisecond
	c, agentsCS, _ := newTestSandbox(opts)

	fakeWatcher := watch.NewFake()
	agentsCS.PrependWatchReactor("sandboxes", ktesting.DefaultWatchReactor(fakeWatcher, nil))

	done := make(chan struct{})
	go func() {
		_ = c.Open(context.Background())
		close(done)
	}()

	ready := make(chan bool, 1)
	go func() {
		time.Sleep(50 * time.Millisecond)
		ready <- c.IsReady()
	}()

	select {
	case r := <-ready:
		if r {
			t.Error("expected IsReady()=false during Open")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("IsReady() blocked — c.mu is still held across blocking I/O")
	}

	<-done
}

// ---------------------------------------------------------------------------
// resolveRouterPod tests (TunnelStrategy)
// ---------------------------------------------------------------------------

func TestResolveRouterPod_Success(t *testing.T) {
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sandbox-router-svc-abc",
			Namespace: "default",
			Labels:    map[string]string{"kubernetes.io/service-name": "sandbox-router-svc"},
		},
		Endpoints: []discoveryv1.Endpoint{{
			TargetRef: &corev1.ObjectReference{Name: "router-pod-abc"},
		}},
	}

	kubeCS := fakekube.NewClientset(slice)
	ts := &tunnelStrategy{
		discoveryClient: kubeCS.DiscoveryV1(),
		namespace:       "default",
	}

	pod, err := ts.resolveRouterPod(context.Background())
	if err != nil {
		t.Fatalf("resolveRouterPod() error: %v", err)
	}
	if pod != "router-pod-abc" {
		t.Errorf("expected router-pod-abc, got %s", pod)
	}
}

func TestResolveRouterPod_NoEndpoints(t *testing.T) {
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sandbox-router-svc-abc",
			Namespace: "default",
			Labels:    map[string]string{"kubernetes.io/service-name": "sandbox-router-svc"},
		},
	}

	kubeCS := fakekube.NewClientset(slice)
	ts := &tunnelStrategy{
		discoveryClient: kubeCS.DiscoveryV1(),
		namespace:       "default",
	}

	_, err := ts.resolveRouterPod(context.Background())
	if err == nil {
		t.Fatal("expected error for empty endpoints")
	}
}

// ---------------------------------------------------------------------------
// Gateway discovery tests
// ---------------------------------------------------------------------------

func TestModeSelection_Gateway(t *testing.T) {
	opts := Options{
		WarmPoolName:        "test-warmpool",
		Namespace:           "default",
		GatewayName:         "test-gateway",
		GatewayNamespace:    "default",
		ServerPort:          8888,
		SandboxReadyTimeout: 5 * time.Second,
		GatewayReadyTimeout: 5 * time.Second,
		Quiet:               true,
	}
	opts.setDefaults()

	dynCS := fakedynamic.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		gatewayGVR: "GatewayList",
	})
	c, agentsCS, extensionsCS := newTestSandboxWithDynamic(opts, dynCS)

	sandboxWatcher := watch.NewFake()
	agentsCS.PrependWatchReactor("sandboxes", ktesting.DefaultWatchReactor(sandboxWatcher, nil))
	extensionsCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		if ca, ok := action.(ktesting.CreateAction); ok {
			if claim, ok := ca.GetObject().(*extv1beta1.SandboxClaim); ok {
				if claim.Name == "" && claim.GenerateName != "" {
					claim.Name = claim.GenerateName + "test12345"
				}
				go sandboxWatcher.Add(readySandbox(claim.Name))
				return false, nil, nil
			}
		}
		return false, nil, nil
	})

	dynCS.PrependWatchReactor("gateways", func(_ ktesting.Action) (bool, watch.Interface, error) {
		fw := watch.NewFake()
		go fw.Add(&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "gateway.networking.k8s.io/v1",
				"kind":       "Gateway",
				"metadata":   map[string]any{"name": "test-gateway", "namespace": "default"},
				"status": map[string]any{
					"addresses": []any{
						map[string]any{"type": "IPAddress", "value": "203.0.113.10"},
					},
				},
			},
		})
		return true, fw, nil
	})

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() with gateway mode error: %v", err)
	}
	defer c.Close(context.Background())

	if c.connector.BaseURL() != "http://203.0.113.10" {
		t.Errorf("expected gateway IP in baseURL, got %s", c.connector.BaseURL())
	}
}

func TestGatewayDiscovery_Timeout(t *testing.T) {
	opts := Options{
		WarmPoolName:        "test-warmpool",
		Namespace:           "default",
		GatewayName:         "missing-gateway",
		GatewayNamespace:    "default",
		ServerPort:          8888,
		SandboxReadyTimeout: 5 * time.Second,
		GatewayReadyTimeout: 200 * time.Millisecond,
		Quiet:               true,
	}
	opts.setDefaults()

	dynCS := fakedynamic.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		gatewayGVR: "GatewayList",
	})
	c, agentsCS, extensionsCS := newTestSandboxWithDynamic(opts, dynCS)

	sandboxWatcher := watch.NewFake()
	agentsCS.PrependWatchReactor("sandboxes", ktesting.DefaultWatchReactor(sandboxWatcher, nil))
	extensionsCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		if ca, ok := action.(ktesting.CreateAction); ok {
			if claim, ok := ca.GetObject().(*extv1beta1.SandboxClaim); ok {
				if claim.Name == "" && claim.GenerateName != "" {
					claim.Name = claim.GenerateName + "test12345"
				}
				go sandboxWatcher.Add(readySandbox(claim.Name))
				return false, nil, nil
			}
		}
		return false, nil, nil
	})

	gwWatcher := watch.NewFake()
	dynCS.PrependWatchReactor("gateways", ktesting.DefaultWatchReactor(gwWatcher, nil))

	err := c.Open(context.Background())
	if err == nil {
		c.Close(context.Background())
		t.Fatal("expected timeout error for gateway discovery")
	}
	if !errors.Is(err, ErrTimeout) {
		t.Errorf("expected ErrTimeout, got: %v", err)
	}
}

func TestExtractGatewayAddress(t *testing.T) {
	cases := []struct {
		name     string
		obj      map[string]any
		expected string
	}{
		{"ip address", map[string]any{
			"status": map[string]any{
				"addresses": []any{map[string]any{"value": "10.0.0.1"}},
			},
		}, "10.0.0.1"},
		{"hostname", map[string]any{
			"status": map[string]any{
				"addresses": []any{map[string]any{"value": "gateway.example.com"}},
			},
		}, "gateway.example.com"},
		{"empty value", map[string]any{
			"status": map[string]any{
				"addresses": []any{map[string]any{"value": ""}},
			},
		}, ""},
		{"no status", map[string]any{}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gw := &unstructured.Unstructured{Object: tc.obj}
			if got, _ := extractGatewayAddress(gw); got != tc.expected {
				t.Errorf("expected %q, got %q", tc.expected, got)
			}
		})
	}
}

func TestGatewayDiscovery_WatchUsesCorrectFieldSelector(t *testing.T) {
	opts := Options{
		WarmPoolName:        "test-warmpool",
		Namespace:           "default",
		GatewayName:         "test-gateway",
		GatewayNamespace:    "default",
		ServerPort:          8888,
		SandboxReadyTimeout: 5 * time.Second,
		GatewayReadyTimeout: 5 * time.Second,
		Quiet:               true,
	}
	opts.setDefaults()

	dynCS := fakedynamic.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		gatewayGVR: "GatewayList",
	})
	c, agentsCS, extensionsCS := newTestSandboxWithDynamic(opts, dynCS)

	sandboxWatcher := watch.NewFake()
	agentsCS.PrependWatchReactor("sandboxes", ktesting.DefaultWatchReactor(sandboxWatcher, nil))
	extensionsCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		if ca, ok := action.(ktesting.CreateAction); ok {
			if claim, ok := ca.GetObject().(*extv1beta1.SandboxClaim); ok {
				if claim.Name == "" && claim.GenerateName != "" {
					claim.Name = claim.GenerateName + "test12345"
				}
				go sandboxWatcher.Add(readySandbox(claim.Name))
				return false, nil, nil
			}
		}
		return false, nil, nil
	})

	var capturedSelector string
	dynCS.PrependWatchReactor("gateways", func(action ktesting.Action) (bool, watch.Interface, error) {
		wa := action.(ktesting.WatchAction)
		capturedSelector = wa.GetWatchRestrictions().Fields.String()
		fw := watch.NewFake()
		go fw.Add(&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "gateway.networking.k8s.io/v1",
				"kind":       "Gateway",
				"metadata":   map[string]any{"name": "test-gateway", "namespace": "default"},
				"status": map[string]any{
					"addresses": []any{map[string]any{"value": "203.0.113.10"}},
				},
			},
		})
		return true, fw, nil
	})

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	defer c.Close(context.Background())

	if capturedSelector == "" {
		t.Fatal("expected gateway watch to have a field selector")
	}
	if !strings.Contains(capturedSelector, "metadata.name=test-gateway") {
		t.Errorf("expected field selector 'metadata.name=test-gateway', got %q", capturedSelector)
	}
}

func TestGatewayDiscovery_ListUsesCorrectFieldSelector(t *testing.T) {
	opts := Options{
		WarmPoolName:        "test-warmpool",
		Namespace:           "default",
		GatewayName:         "test-gateway",
		GatewayNamespace:    "default",
		ServerPort:          8888,
		SandboxReadyTimeout: 5 * time.Second,
		GatewayReadyTimeout: 5 * time.Second,
		Quiet:               true,
	}
	opts.setDefaults()

	dynCS := fakedynamic.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		gatewayGVR: "GatewayList",
	})
	c, agentsCS, extensionsCS := newTestSandboxWithDynamic(opts, dynCS)

	sandboxWatcher := watch.NewFake()
	agentsCS.PrependWatchReactor("sandboxes", ktesting.DefaultWatchReactor(sandboxWatcher, nil))
	extensionsCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		if ca, ok := action.(ktesting.CreateAction); ok {
			if claim, ok := ca.GetObject().(*extv1beta1.SandboxClaim); ok {
				if claim.Name == "" && claim.GenerateName != "" {
					claim.Name = claim.GenerateName + "test12345"
				}
				go sandboxWatcher.Add(readySandbox(claim.Name))
				return false, nil, nil
			}
		}
		return false, nil, nil
	})

	var capturedSelector string
	dynCS.PrependReactor("list", "gateways", func(action ktesting.Action) (bool, runtime.Object, error) {
		la := action.(ktesting.ListAction)
		capturedSelector = la.GetListRestrictions().Fields.String()
		return true, &unstructured.UnstructuredList{
			Object: map[string]any{"apiVersion": "gateway.networking.k8s.io/v1", "kind": "GatewayList"},
			Items: []unstructured.Unstructured{{
				Object: map[string]any{
					"apiVersion": "gateway.networking.k8s.io/v1",
					"kind":       "Gateway",
					"metadata":   map[string]any{"name": "test-gateway", "namespace": "default"},
					"status":     map[string]any{"addresses": []any{map[string]any{"value": "198.51.100.1"}}},
				},
			}},
		}, nil
	})

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	defer c.Close(context.Background())

	if capturedSelector == "" {
		t.Fatal("expected gateway list to have a field selector")
	}
	if !strings.Contains(capturedSelector, "metadata.name=test-gateway") {
		t.Errorf("expected field selector 'metadata.name=test-gateway', got %q", capturedSelector)
	}
}

func TestGatewayGVR(t *testing.T) {
	expected := schema.GroupVersionResource{
		Group:    "gateway.networking.k8s.io",
		Version:  "v1",
		Resource: "gateways",
	}
	if gatewayGVR != expected {
		t.Errorf("gatewayGVR mismatch: got %v, want %v", gatewayGVR, expected)
	}
}

func TestExtractGatewayAddress_SSRFRejection(t *testing.T) {
	cases := []struct {
		name  string
		value string
	}{
		{"path separator", "evil.com/admin"},
		{"query string", "evil.com?redirect=1"},
		{"fragment", "evil.com#frag"},
		{"userinfo", "user@evil.com"},
		{"combined ssrf", "user@evil.com/admin?x=1#f"},
		{"invalid hostname: leading hyphen", "-bad.example.com"},
		{"invalid hostname: trailing dot", "host.example."},
		{"invalid hostname: double dot", "host..example.com"},
		{"invalid hostname: underscore", "host_name.com"},
		{"invalid hostname: space", "host name.com"},
		{"invalid hostname: colon", "host:8080"},
		{"invalid hostname: trailing hyphen", "host-.example.com"},
		{"invalid hostname: label starts with hyphen", "host.-bad.com"},
		{"invalid hostname: empty", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gw := &unstructured.Unstructured{Object: map[string]any{
				"status": map[string]any{
					"addresses": []any{map[string]any{"value": tc.value}},
				},
			}}
			if got, _ := extractGatewayAddress(gw); got != "" {
				t.Errorf("expected empty (rejected), got %q", got)
			}
		})
	}
}

func TestIsValidGatewayHostname(t *testing.T) {
	valid := []string{
		"example.com",
		"a.b.c.example.com",
		"gateway-1.example.com",
		"a",
		"A.B.C",
		"123.example.com",
	}
	for _, h := range valid {
		if !isValidGatewayHostname(h) {
			t.Errorf("expected valid: %q", h)
		}
	}

	invalid := []string{
		"",
		"-leading.com",
		"trailing-.com",
		"double..dot.com",
		".leading.dot",
		"trailing.dot.",
		"under_score.com",
		"spa ce.com",
		"col:on.com",
		"slash/path.com",
		"quer?y.com",
		"hash#.com",
		"at@sign.com",
	}
	for _, h := range invalid {
		if isValidGatewayHostname(h) {
			t.Errorf("expected invalid: %q", h)
		}
	}

	// 253-char hostname should be valid; 254-char should not.
	long253 := strings.Repeat("a", 253)
	if !isValidGatewayHostname(long253) {
		t.Error("expected 253-char hostname to be valid")
	}
	long254 := strings.Repeat("a", 254)
	if isValidGatewayHostname(long254) {
		t.Error("expected 254-char hostname to be invalid")
	}
}

// ---------------------------------------------------------------------------
// Rollback and edge-case tests
// ---------------------------------------------------------------------------

func TestOpen_RollbackDeletesClaim(t *testing.T) {
	opts := defaultTestOpts()
	opts.SandboxReadyTimeout = 200 * time.Millisecond
	c, agentsCS, extensionsCS := newTestSandbox(opts)

	fakeWatcher := watch.NewFake()
	agentsCS.PrependWatchReactor("sandboxes", ktesting.DefaultWatchReactor(fakeWatcher, nil))

	err := c.Open(context.Background())
	if err == nil {
		c.Close(context.Background())
		t.Fatal("expected timeout error from Open")
	}

	if c.ClaimName() != "" {
		t.Errorf("expected empty ClaimName after rollback, got %q", c.ClaimName())
	}

	found := false
	for _, action := range extensionsCS.Actions() {
		if action.GetVerb() == "delete" && action.GetResource().Resource == "sandboxclaims" {
			found = true
		}
	}
	if !found {
		t.Error("expected a delete action for the SandboxClaim during rollback")
	}
}

func TestOpen_TerminalClaimFailsFastAndRollsBack(t *testing.T) {
	opts := defaultTestOpts()
	c, _, extensionsCS := newTestSandbox(opts)
	extensionsCS.PrependReactor("get", "sandboxclaims", func(a ktesting.Action) (bool, runtime.Object, error) {
		return true, claimNotReady(a.(ktesting.GetAction).GetName(), "WarmPoolNotFound"), nil
	})

	err := c.Open(context.Background())
	if !errors.Is(err, ErrWarmPoolNotFound) {
		t.Fatalf("expected ErrWarmPoolNotFound, got: %v", err)
	}
	if c.ClaimName() != "" {
		t.Errorf("expected empty ClaimName after rollback, got %q", c.ClaimName())
	}

	deleted := false
	for _, action := range extensionsCS.Actions() {
		if action.GetVerb() == "delete" && action.GetResource().Resource == "sandboxclaims" {
			deleted = true
		}
	}
	if !deleted {
		t.Error("expected the SandboxClaim to be deleted during rollback")
	}
}

func TestClose_DeleteClaim_NotFound(t *testing.T) {
	opts := defaultTestOpts()
	c, agentsCS, extensionsCS := newTestSandbox(opts)
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("sb"))

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}

	claimName := c.ClaimName()
	extensionsCS.PrependReactor("delete", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, k8serrors.NewNotFound(
			schema.GroupResource{Group: "extensions.agents.x-k8s.io", Resource: "sandboxclaims"},
			claimName,
		)
	})

	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("Close() should succeed on NotFound, got error: %v", err)
	}
	if c.ClaimName() != "" {
		t.Error("expected empty ClaimName after Close with NotFound")
	}
}

func TestFormatURL_IPv6(t *testing.T) {
	g := &gatewayStrategy{gatewayScheme: "http"}

	if got := g.formatURL("2001:db8::1"); got != "http://[2001:db8::1]" {
		t.Errorf("expected http://[2001:db8::1], got %s", got)
	}

	if got := g.formatURL("10.0.0.1"); got != "http://10.0.0.1" {
		t.Errorf("expected http://10.0.0.1, got %s", got)
	}
}

func TestOpen_CloseReopens(t *testing.T) {
	opts := defaultTestOpts()
	c, agentsCS, extensionsCS := newTestSandbox(opts)

	var mu sync.Mutex
	currentWatcher := watch.NewFake()

	agentsCS.PrependWatchReactor("sandboxes", func(_ ktesting.Action) (bool, watch.Interface, error) {
		mu.Lock()
		w := currentWatcher
		mu.Unlock()
		return true, w, nil
	})
	extensionsCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		name := "sb"
		if ca, ok := action.(ktesting.CreateAction); ok {
			if claim, ok := ca.GetObject().(*extv1beta1.SandboxClaim); ok {
				if claim.Name == "" && claim.GenerateName != "" {
					claim.Name = claim.GenerateName + "test12345"
				}
				name = claim.Name
			}
		}
		mu.Lock()
		w := currentWatcher
		mu.Unlock()
		go w.Add(readySandbox(name))
		return false, nil, nil
	})

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("first Open() error: %v", err)
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("Close() error: %v", err)
	}
	if c.IsReady() {
		t.Error("expected IsReady()=false after Close")
	}

	mu.Lock()
	currentWatcher = watch.NewFake()
	mu.Unlock()

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("second Open() error: %v", err)
	}
	defer c.Close(context.Background())

	if !c.IsReady() {
		t.Error("expected IsReady()=true after second Open")
	}
}

// ---------------------------------------------------------------------------
// ErrAlreadyOpen tests
// ---------------------------------------------------------------------------

func TestOpen_DoubleOpen_ReturnsErrAlreadyOpen(t *testing.T) {
	opts := defaultTestOpts()
	c, agentsCS, extensionsCS := newTestSandbox(opts)
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("sb"))

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("first Open() error: %v", err)
	}
	defer c.Close(context.Background())

	if err := c.Open(context.Background()); !errors.Is(err, ErrAlreadyOpen) {
		t.Fatalf("expected ErrAlreadyOpen on second Open(), got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// createClaim failure
// ---------------------------------------------------------------------------

func TestOpen_CreateClaimFailure(t *testing.T) {
	opts := defaultTestOpts()
	c, _, extensionsCS := newTestSandbox(opts)

	extensionsCS.PrependReactor("create", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("forbidden: insufficient permissions")
	})

	err := c.Open(context.Background())
	if err == nil {
		t.Fatal("expected error from createClaim failure")
	}
	if !errors.Is(err, ErrClaimFailed) {
		t.Errorf("expected ErrClaimFailed, got: %v", err)
	}
}

func TestCreateClaim_Labels(t *testing.T) {
	for _, tc := range []struct {
		name   string
		labels map[string]string
		want   map[string]string
	}{
		{
			name: "none",
			want: map[string]string{sandboxv1beta1.CreatedByLabel: "go-client"},
		},
		{
			name:   "user labels are kept",
			labels: map[string]string{"app": "agent", "example.com/tier": ""},
			want:   map[string]string{"app": "agent", "example.com/tier": "", sandboxv1beta1.CreatedByLabel: "go-client"},
		},
		{
			name:   "created-by label cannot be overridden",
			labels: map[string]string{sandboxv1beta1.CreatedByLabel: "someone-else"},
			want:   map[string]string{sandboxv1beta1.CreatedByLabel: "go-client"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extensionsCS := fakeextensions.NewClientset()
			var created *extv1beta1.SandboxClaim
			extensionsCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
				created = action.(ktesting.CreateAction).GetObject().(*extv1beta1.SandboxClaim)
				created.Name = created.GenerateName + "test12345"
				return true, created, nil
			})
			h := &K8sHelper{ExtensionsClient: extensionsCS.ExtensionsV1beta1(), Log: logr.Discard()}

			if _, err := h.createClaim(context.Background(), newClaim(&Options{Namespace: "default", WarmPoolName: "pool", Labels: tc.labels}, time.Now()), otel.GetTracerProvider().Tracer("test"), "test"); err != nil {
				t.Fatalf("createClaim() error: %v", err)
			}
			if !reflect.DeepEqual(created.Labels, tc.want) {
				t.Errorf("claim labels = %v, want %v", created.Labels, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// drainSandboxWatch tests (K8sHelper method)
// ---------------------------------------------------------------------------

func TestDrainSandboxWatch_ErrorTriggersRelist(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status metav1.Status
	}{
		{"410Gone", metav1.Status{Code: 410, Reason: metav1.StatusReasonGone}},
		{"500Internal", metav1.Status{Code: 500, Message: "internal error"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &K8sHelper{Log: logr.Discard()}
			fw := watch.NewFake()
			go func() { fw.Error(&tc.status) }()

			var lastCond string
			_, done, err := h.drainSandboxWatch(context.Background(), fw, "test-claim", &lastCond, "readiness", "", isSandboxReady)
			if done {
				t.Error("expected done=false")
			}
			if err != nil {
				t.Errorf("expected nil error (should trigger re-list), got: %v", err)
			}
		})
	}
}

func TestDrainSandboxWatch_Deleted(t *testing.T) {
	h := &K8sHelper{Log: logr.Discard()}

	fw := watch.NewFake()
	go func() {
		fw.Delete(readySandbox("sb"))
	}()

	var lastCond string
	_, done, err := h.drainSandboxWatch(context.Background(), fw, "test-claim", &lastCond, "readiness", "", isSandboxReady)
	if done {
		t.Error("expected done=false for Deleted event")
	}
	if !errors.Is(err, ErrSandboxDeleted) {
		t.Errorf("expected ErrSandboxDeleted, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Lifecycle semaphore context-cancelled
// ---------------------------------------------------------------------------

func TestOpen_ContextCancelledAtSemaphore(t *testing.T) {
	opts := defaultTestOpts()
	c, _, _ := newTestSandbox(opts)

	c.lifecycleSem <- struct{}{}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	err := c.Open(ctx)
	if err == nil {
		t.Fatal("expected error when semaphore is held and context expires")
	}

	<-c.lifecycleSem
}

func TestClose_ContextCancelledAtSemaphore(t *testing.T) {
	opts := defaultTestOpts()
	opts.CleanupTimeout = 100 * time.Millisecond
	c, _, _ := newTestSandbox(opts)

	c.lifecycleSem <- struct{}{}

	err := c.Close(context.Background())
	if err == nil {
		t.Fatal("expected error when semaphore is held and cleanup times out")
	}

	<-c.lifecycleSem
}

func TestClose_CallerCtxCancelledWhileSemaphoreHeld(t *testing.T) {
	opts := defaultTestOpts()
	opts.CleanupTimeout = 5 * time.Second
	c, _, _ := newTestSandbox(opts)

	c.lifecycleSem <- struct{}{}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	err := c.Close(ctx)
	if err == nil {
		t.Fatal("expected error when caller's context expires while semaphore is held")
	}
	if !strings.Contains(err.Error(), "close cancelled") {
		t.Errorf("expected 'close cancelled' error, got: %v", err)
	}

	<-c.lifecycleSem
}

// ---------------------------------------------------------------------------
// Close error propagation
// ---------------------------------------------------------------------------

func TestClose_DeleteFailure_ReturnsError(t *testing.T) {
	opts := defaultTestOpts()
	c, agentsCS, extensionsCS := newTestSandbox(opts)
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("sb"))

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}

	extensionsCS.PrependReactor("delete", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("server unavailable")
	})

	err := c.Close(context.Background())
	if err == nil {
		t.Fatal("expected error from Close when delete fails")
	}
}

func TestClose_CancelsBlockedOpen(t *testing.T) {
	opts := defaultTestOpts()
	opts.SandboxReadyTimeout = 30 * time.Second
	c, agentsCS, extensionsCS := newTestSandbox(opts)

	fakeWatcher := watch.NewFake()
	agentsCS.PrependWatchReactor("sandboxes", ktesting.DefaultWatchReactor(fakeWatcher, nil))

	claimCreated := make(chan struct{}, 1)
	extensionsCS.PrependReactor("create", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		select {
		case claimCreated <- struct{}{}:
		default:
		}
		return false, nil, nil
	})

	openDone := make(chan error, 1)
	go func() {
		openDone <- c.Open(context.Background())
	}()

	<-claimCreated

	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("Close() error: %v", err)
	}

	if err := <-openDone; err == nil {
		t.Fatal("expected Open() to return error after Close() cancelled it")
	}

	if c.ClaimName() != "" {
		t.Errorf("expected empty ClaimName after cleanup, got %q", c.ClaimName())
	}
}

// ---------------------------------------------------------------------------
// monitorPortForward tests (portForwardTunnel)
// ---------------------------------------------------------------------------

func TestMonitorPortForward_ClearsStateOnDeath(t *testing.T) {
	conn := newConnector(connectorConfig{
		Strategy:          &DirectStrategy{URL: "http://127.0.0.1:12345"},
		Namespace:         "default",
		ServerPort:        8888,
		RequestTimeout:    5 * time.Second,
		PerAttemptTimeout: 2 * time.Second,
		Log:               logr.Discard(),
	})
	conn.mu.Lock()
	conn.baseURL = "http://127.0.0.1:12345"
	conn.mu.Unlock()

	stopChan := make(chan struct{})
	errChan := make(chan error, 1)
	stderrBuf := &syncBuffer{}

	ts := &portForwardTunnel{
		onDied:              conn.SetLastError,
		log:                 logr.Discard(),
		portForwardStopChan: stopChan,
	}

	go ts.monitorPortForward(errChan, stderrBuf, "test-pod", stopChan)

	errChan <- fmt.Errorf("connection lost")

	deadline := time.After(2 * time.Second)
	for conn.BaseURL() != "" {
		select {
		case <-deadline:
			t.Fatal("timed out waiting for monitorPortForward to clear baseURL")
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}

	conn.mu.Lock()
	defer conn.mu.Unlock()
	if !errors.Is(conn.lastError, ErrPortForwardDied) {
		t.Errorf("expected ErrPortForwardDied in lastError, got %v", conn.lastError)
	}
}

func TestMonitorPortForward_StaleMonitorIgnored(t *testing.T) {
	conn := newConnector(connectorConfig{
		Strategy:          &DirectStrategy{URL: "http://127.0.0.1:12345"},
		Namespace:         "default",
		ServerPort:        8888,
		RequestTimeout:    5 * time.Second,
		PerAttemptTimeout: 2 * time.Second,
		Log:               logr.Discard(),
	})
	conn.mu.Lock()
	conn.baseURL = "http://127.0.0.1:12345"
	conn.mu.Unlock()

	oldStopChan := make(chan struct{})
	newStopChan := make(chan struct{})
	errChan := make(chan error, 1)
	stderrBuf := &syncBuffer{}

	ts := &portForwardTunnel{
		onDied:              conn.SetLastError,
		log:                 logr.Discard(),
		portForwardStopChan: newStopChan,
	}

	done := make(chan struct{})
	go func() {
		ts.monitorPortForward(errChan, stderrBuf, "test-pod", oldStopChan)
		close(done)
	}()

	errChan <- fmt.Errorf("old connection lost")
	<-done

	if conn.BaseURL() != "http://127.0.0.1:12345" {
		t.Error("stale monitor should not have cleared baseURL")
	}
}

// ---------------------------------------------------------------------------
// Field selector validation
// ---------------------------------------------------------------------------

func TestOpen_WatchUsesCorrectFieldSelector(t *testing.T) {
	opts := defaultTestOpts()
	c, agentsCS, _ := newTestSandbox(opts)

	var capturedSelector string
	agentsCS.PrependWatchReactor("sandboxes", func(action ktesting.Action) (bool, watch.Interface, error) {
		wa := action.(ktesting.WatchAction)
		capturedSelector = wa.GetWatchRestrictions().Fields.String()
		// Extract claim name from field selector to satisfy the watch name check.
		name := strings.TrimPrefix(capturedSelector, "metadata.name=")
		fw := watch.NewFake()
		go fw.Add(readySandbox(name))
		return true, fw, nil
	})

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	defer c.Close(context.Background())

	if capturedSelector == "" {
		t.Fatal("expected watch to have a field selector")
	}
	if !strings.Contains(capturedSelector, c.ClaimName()) {
		t.Errorf("expected field selector to contain claim name %q, got %q", c.ClaimName(), capturedSelector)
	}
}

func TestOpen_CreateClaimSendsCorrectTemplate(t *testing.T) {
	opts := defaultTestOpts()
	c, agentsCS, extensionsCS := newTestSandbox(opts)

	var capturedWarmPool string
	fakeWatcher := watch.NewFake()

	extensionsCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		ca := action.(ktesting.CreateAction)
		claim, ok := ca.GetObject().(*extv1beta1.SandboxClaim)
		if ok {
			if claim.Name == "" && claim.GenerateName != "" {
				claim.Name = claim.GenerateName + "test12345"
			}
			capturedWarmPool = claim.Spec.WarmPoolRef.Name
			go fakeWatcher.Add(readySandbox(claim.Name))
		}
		return false, nil, nil
	})

	agentsCS.PrependWatchReactor("sandboxes", ktesting.DefaultWatchReactor(fakeWatcher, nil))

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	defer c.Close(context.Background())

	if capturedWarmPool != opts.WarmPoolName {
		t.Errorf("expected warm pool name %q, got %q", opts.WarmPoolName, capturedWarmPool)
	}
}

// openAndCaptureClaim opens a sandbox with opts and returns the SandboxClaim
// it created.
func openAndCaptureClaim(t *testing.T, opts Options) *extv1beta1.SandboxClaim {
	t.Helper()
	c, agentsCS, extensionsCS := newTestSandbox(opts)

	var captured *extv1beta1.SandboxClaim
	fakeWatcher := watch.NewFake()

	extensionsCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		ca := action.(ktesting.CreateAction)
		claim, ok := ca.GetObject().(*extv1beta1.SandboxClaim)
		if ok {
			if claim.Name == "" && claim.GenerateName != "" {
				claim.Name = claim.GenerateName + "test12345"
			}
			captured = claim
			go fakeWatcher.Add(readySandbox(claim.Name))
		}
		return false, nil, nil
	})

	agentsCS.PrependWatchReactor("sandboxes", ktesting.DefaultWatchReactor(fakeWatcher, nil))

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return captured
}

func TestOpen_CreateClaimSendsEnv(t *testing.T) {
	opts := defaultTestOpts()
	opts.Env = []extv1beta1.EnvVar{
		{Name: "FOO", Value: "bar"},
		{Name: "DEBUG", Value: "true"},
	}

	claim := openAndCaptureClaim(t, opts)
	if !reflect.DeepEqual(claim.Spec.Env, opts.Env) {
		t.Errorf("expected env %+v, got %+v", opts.Env, claim.Spec.Env)
	}
}

func TestOpen_CreateClaimSendsShutdownAfter(t *testing.T) {
	opts := defaultTestOpts()
	opts.ShutdownAfter = time.Hour

	before := time.Now()
	claim := openAndCaptureClaim(t, opts)
	after := time.Now()

	lifecycle := claim.Spec.Lifecycle
	if lifecycle == nil || lifecycle.ShutdownTime == nil {
		t.Fatalf("expected spec.lifecycle.shutdownTime, got %+v", lifecycle)
	}
	// The deadline is rounded up to a whole second, so it may overshoot by under 1s.
	lo, hi := before.Add(opts.ShutdownAfter), after.Add(opts.ShutdownAfter+time.Second)
	if got := lifecycle.ShutdownTime.Time; got.Before(lo) || got.After(hi) {
		t.Errorf("shutdownTime = %v, want within [%v, %v]", got, lo, hi)
	}
	if lifecycle.ShutdownPolicy != extv1beta1.ShutdownPolicyDelete {
		t.Errorf("shutdownPolicy = %q, want %q", lifecycle.ShutdownPolicy, extv1beta1.ShutdownPolicyDelete)
	}
}

func TestClaimLifecycle_RoundsUpToWholeSecond(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 100, time.UTC)
	for _, tc := range []struct {
		ttl  time.Duration
		want time.Time
	}{
		{500 * time.Millisecond, now.Truncate(time.Second).Add(time.Second)},
		{time.Hour, now.Truncate(time.Second).Add(time.Hour + time.Second)},
		{time.Second - 100, now.Truncate(time.Second).Add(time.Second)},
	} {
		if got := claimLifecycle(now, &Options{ShutdownAfter: tc.ttl}).ShutdownTime.Time; !got.Equal(tc.want) {
			t.Errorf("ttl %s: shutdownTime = %v, want %v", tc.ttl, got, tc.want)
		}
	}
	whole := now.Truncate(time.Second)
	if got := claimLifecycle(whole, &Options{ShutdownAfter: time.Minute}).ShutdownTime.Time; !got.Equal(whole.Add(time.Minute)) {
		t.Errorf("whole-second deadline moved: %v", got)
	}
}

func TestClaimLifecycle_PolicyAndTTL(t *testing.T) {
	now := time.Now()
	ttl := int32(30)
	for _, tc := range []struct {
		name       string
		opts       Options
		wantPolicy extv1beta1.ShutdownPolicy
		wantTTL    *int32
		wantTime   bool
	}{
		{"policy only", Options{ShutdownPolicy: extv1beta1.ShutdownPolicyRetain}, extv1beta1.ShutdownPolicyRetain, nil, false},
		{"ttl only defaults to Delete", Options{TTLSecondsAfterFinished: &ttl}, extv1beta1.ShutdownPolicyDelete, &ttl, false},
		{"zero ttl is kept", Options{TTLSecondsAfterFinished: new(int32)}, extv1beta1.ShutdownPolicyDelete, new(int32), false},
		{"all set", Options{ShutdownAfter: time.Hour, ShutdownPolicy: extv1beta1.ShutdownPolicyDeleteForeground, TTLSecondsAfterFinished: &ttl}, extv1beta1.ShutdownPolicyDeleteForeground, &ttl, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := claimLifecycle(now, &tc.opts)
			if got == nil {
				t.Fatal("expected a lifecycle")
			}
			if got.ShutdownPolicy != tc.wantPolicy {
				t.Errorf("shutdownPolicy = %q, want %q", got.ShutdownPolicy, tc.wantPolicy)
			}
			if (got.TTLSecondsAfterFinished == nil) != (tc.wantTTL == nil) || (tc.wantTTL != nil && *got.TTLSecondsAfterFinished != *tc.wantTTL) {
				t.Errorf("ttlSecondsAfterFinished = %v, want %v", got.TTLSecondsAfterFinished, tc.wantTTL)
			}
			if (got.ShutdownTime != nil) != tc.wantTime {
				t.Errorf("shutdownTime = %v, want set: %v", got.ShutdownTime, tc.wantTime)
			}
		})
	}
}

func TestCreateOptions_ShutdownPolicyAndTTLOverrideClientLevel(t *testing.T) {
	clientTTL := int32(60)
	base := Options{ShutdownPolicy: extv1beta1.ShutdownPolicyRetain, TTLSecondsAfterFinished: &clientTTL}

	var kept createOptions
	o := base
	kept.apply(&o)
	if o.ShutdownPolicy != extv1beta1.ShutdownPolicyRetain || *o.TTLSecondsAfterFinished != 60 {
		t.Errorf("without per-call options the Client values should apply, got %q and %d", o.ShutdownPolicy, *o.TTLSecondsAfterFinished)
	}

	var co createOptions
	WithShutdownPolicy(extv1beta1.ShutdownPolicyDeleteForeground)(&co)
	WithTTLSecondsAfterFinished(0)(&co)
	o = base
	co.apply(&o)
	if o.ShutdownPolicy != extv1beta1.ShutdownPolicyDeleteForeground || *o.TTLSecondsAfterFinished != 0 {
		t.Errorf("per-call options should win, got %q and %d", o.ShutdownPolicy, *o.TTLSecondsAfterFinished)
	}
	if clientTTL != 60 {
		t.Errorf("the Client-level TTL was modified: %d", clientTTL)
	}

	// An explicit empty policy replaces the Client's, restoring the Delete default.
	var empty createOptions
	WithShutdownPolicy("")(&empty)
	o = Options{ShutdownAfter: time.Hour, ShutdownPolicy: extv1beta1.ShutdownPolicyRetain}
	empty.apply(&o)
	if got := claimLifecycle(time.Now(), &o).ShutdownPolicy; got != extv1beta1.ShutdownPolicyDelete {
		t.Errorf("empty per-call policy should restore Delete, got %q", got)
	}
}

func TestOpen_CreateClaimWithoutShutdownAfterHasNoLifecycle(t *testing.T) {
	if claim := openAndCaptureClaim(t, defaultTestOpts()); claim.Spec.Lifecycle != nil {
		t.Errorf("expected no spec.lifecycle, got %+v", claim.Spec.Lifecycle)
	}
}

// ---------------------------------------------------------------------------
// Rollback failure path
// ---------------------------------------------------------------------------

func TestOpen_RollbackFailure_PreservesClaimName(t *testing.T) {
	opts := defaultTestOpts()
	opts.SandboxReadyTimeout = 200 * time.Millisecond
	c, agentsCS, extensionsCS := newTestSandbox(opts)

	fakeWatcher := watch.NewFake()
	agentsCS.PrependWatchReactor("sandboxes", ktesting.DefaultWatchReactor(fakeWatcher, nil))

	extensionsCS.PrependReactor("delete", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("api server unavailable")
	})

	err := c.Open(context.Background())
	if err == nil {
		c.Close(context.Background())
		t.Fatal("expected error from Open")
	}

	if !errors.Is(err, ErrTimeout) {
		t.Errorf("expected ErrTimeout in error, got: %v", err)
	}

	if c.ClaimName() == "" {
		t.Error("expected ClaimName to be preserved after failed rollback")
	}
}

// ---------------------------------------------------------------------------
// Close retains claimName on delete failure
// ---------------------------------------------------------------------------

func TestClose_DeleteFailure_RetainsClaimName(t *testing.T) {
	opts := defaultTestOpts()
	c, agentsCS, extensionsCS := newTestSandbox(opts)
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("sb"))

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	claimName := c.ClaimName()

	extensionsCS.PrependReactor("delete", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("server unavailable")
	})

	err := c.Close(context.Background())
	if err == nil {
		t.Fatal("expected error from Close when delete fails")
	}

	if c.ClaimName() != claimName {
		t.Errorf("expected ClaimName %q to be retained after failed Close, got %q", claimName, c.ClaimName())
	}
	if c.SandboxName() != "" {
		t.Error("expected SandboxName to be cleared after failed Close")
	}
}

// ---------------------------------------------------------------------------
// Gateway watch drain error paths (GatewayStrategy)
// ---------------------------------------------------------------------------

func TestDrainGatewayWatch_ErrorTriggersRelist(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status metav1.Status
	}{
		{"410Gone", metav1.Status{Code: 410, Reason: metav1.StatusReasonGone}},
		{"500Internal", metav1.Status{Code: 500, Message: "internal error"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &gatewayStrategy{gatewayName: "test-gw", gatewayScheme: "http", log: logr.Discard()}
			fw := watch.NewFake()
			go func() { fw.Error(&tc.status) }()

			_, done, err := g.drainWatch(context.Background(), fw)
			if done {
				t.Error("expected done=false")
			}
			if err != nil {
				t.Errorf("expected nil error (should trigger re-list), got: %v", err)
			}
		})
	}
}

func TestDrainGatewayWatch_Deleted(t *testing.T) {
	g := &gatewayStrategy{gatewayName: "test-gw", gatewayScheme: "http", log: logr.Discard()}

	fw := watch.NewFake()
	go func() {
		fw.Delete(&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "gateway.networking.k8s.io/v1",
				"kind":       "Gateway",
				"metadata":   map[string]any{"name": "test-gw"},
			},
		})
	}()

	_, done, err := g.drainWatch(context.Background(), fw)
	if done {
		t.Error("expected done=false for Deleted event")
	}
	if !errors.Is(err, ErrGatewayDeleted) {
		t.Errorf("expected ErrGatewayDeleted, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Guard clause tests (strategy-level)
// ---------------------------------------------------------------------------

func TestWaitForGatewayIP_NilDynamicClient(t *testing.T) {
	g := &gatewayStrategy{
		gatewayName:      "test-gateway",
		gatewayNamespace: "default",
		gatewayScheme:    "http",
		timeout:          5 * time.Second,
		log:              logr.Discard(),
		tracer:           otel.GetTracerProvider().Tracer("test"),
	}
	_, err := g.Connect(context.Background())
	if err == nil {
		t.Fatal("expected error for nil dynamic client")
	}
	if !strings.Contains(err.Error(), "dynamic client required") {
		t.Errorf("expected dynamic client error, got: %v", err)
	}
}

func TestStartPortForward_NilCoreClient(t *testing.T) {
	ts := &tunnelStrategy{
		namespace: "default",
		log:       logr.Discard(),
		tracer:    otel.GetTracerProvider().Tracer("test"),
	}
	_, err := ts.Connect(context.Background())
	if err == nil {
		t.Fatal("expected error for nil core client")
	}
	if !strings.Contains(err.Error(), "core client and REST config required") {
		t.Errorf("expected core client error, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Options validation
// ---------------------------------------------------------------------------

func TestValidation_NegativeTimeouts(t *testing.T) {
	cases := []struct {
		name string
		opts Options
	}{
		{"negative SandboxReadyTimeout", Options{WarmPoolName: "pool", SandboxReadyTimeout: -1}},
		{"negative GatewayReadyTimeout", Options{WarmPoolName: "pool", GatewayReadyTimeout: -1}},
		{"negative PortForwardReadyTimeout", Options{WarmPoolName: "pool", PortForwardReadyTimeout: -1}},
		{"negative CleanupTimeout", Options{WarmPoolName: "pool", CleanupTimeout: -1}},
		{"negative RequestTimeout", Options{WarmPoolName: "pool", RequestTimeout: -1}},
		{"negative PerAttemptTimeout", Options{WarmPoolName: "pool", PerAttemptTimeout: -1}},
		{"negative MaxDownloadSize", Options{WarmPoolName: "pool", MaxDownloadSize: -1}},
		{"negative ShutdownAfter", Options{WarmPoolName: "pool", ShutdownAfter: -time.Second}},
		{"unknown ShutdownPolicy", Options{WarmPoolName: "pool", ShutdownPolicy: "Keep"}},
		{"negative TTLSecondsAfterFinished", Options{WarmPoolName: "pool", TTLSecondsAfterFinished: new(int32(-1))}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.opts.setDefaults()
			if err := validateAllOptions(&tc.opts); err == nil {
				t.Errorf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestValidation_InvalidNames(t *testing.T) {
	cases := []struct {
		name string
		opts Options
	}{
		{"uppercase GatewayName", Options{WarmPoolName: "pool", GatewayName: "MyGateway"}},
		{"uppercase Namespace", Options{WarmPoolName: "pool", Namespace: "MyNS"}},
		{"uppercase WarmPoolName", Options{WarmPoolName: "MyWarmPool"}},
		{"uppercase ClaimName", Options{WarmPoolName: "pool", ClaimName: "MyClaim"}},
		{"AdoptExisting without ClaimName", Options{WarmPoolName: "pool", AdoptExisting: true}},
		{"Labels key with a space", Options{WarmPoolName: "pool", Labels: map[string]string{"bad key": "v"}}},
		{"Labels value with a slash", Options{WarmPoolName: "pool", Labels: map[string]string{"k": "a/b"}}},
		{"PodLabels key with a space", Options{WarmPoolName: "pool", PodLabels: map[string]string{"bad key": "v"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.opts.setDefaults()
			if err := validateAllOptions(&tc.opts); err == nil {
				t.Errorf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestOpen_PopulatesClaimPodMetadataAndVolumeClaimTemplates(t *testing.T) {
	opts := defaultTestOpts()
	opts.Labels = map[string]string{"app": "agent"}
	opts.Env = []extv1beta1.EnvVar{{Name: "MODE", Value: "prod"}}
	opts.PodLabels = map[string]string{"sandbox.users.io/team": "agents"}
	opts.PodAnnotations = map[string]string{"example.com/trace": "enabled"}
	opts.VolumeClaimTemplates = []sandboxv1beta1.PersistentVolumeClaimTemplate{
		{
			EmbeddedObjectMetadata: sandboxv1beta1.EmbeddedObjectMetadata{
				Name:   "workspace",
				Labels: map[string]string{"sandbox.users.io/vol": "ssd"},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			},
		},
	}

	s, agentsCS, extensionsCS := newTestSandbox(opts)
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("test-sandbox"))

	var created *extv1beta1.SandboxClaim
	extensionsCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		created = action.(ktesting.CreateAction).GetObject().(*extv1beta1.SandboxClaim)
		return false, nil, nil
	})

	// Mutate caller maps/slices after New() before Open() to ensure Open uses
	// isolated copies when building the claim.
	opts.Labels["app"] = "mutated"
	opts.Env[0].Value = "mutated"
	opts.PodLabels["sandbox.users.io/team"] = "mutated"
	opts.PodAnnotations["example.com/trace"] = "mutated"
	opts.VolumeClaimTemplates[0].EmbeddedObjectMetadata.Labels["sandbox.users.io/vol"] = "mutated"

	if err := s.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	defer s.Close(context.Background())

	if created == nil {
		t.Fatal("expected SandboxClaim to be created")
	}
	wantLabels := map[string]string{"app": "agent", sandboxv1beta1.CreatedByLabel: "go-client"}
	if !reflect.DeepEqual(created.Labels, wantLabels) {
		t.Errorf("Labels = %v, want %v", created.Labels, wantLabels)
	}
	wantEnv := []extv1beta1.EnvVar{{Name: "MODE", Value: "prod"}}
	if !reflect.DeepEqual(created.Spec.Env, wantEnv) {
		t.Errorf("Env = %v, want %v", created.Spec.Env, wantEnv)
	}
	wantPodLabels := map[string]string{"sandbox.users.io/team": "agents"}
	if !reflect.DeepEqual(created.Spec.AdditionalPodMetadata.Labels, wantPodLabels) {
		t.Errorf("AdditionalPodMetadata.Labels = %v, want %v", created.Spec.AdditionalPodMetadata.Labels, wantPodLabels)
	}
	wantPodAnnotations := map[string]string{"example.com/trace": "enabled"}
	if !reflect.DeepEqual(created.Spec.AdditionalPodMetadata.Annotations, wantPodAnnotations) {
		t.Errorf("AdditionalPodMetadata.Annotations = %v, want %v", created.Spec.AdditionalPodMetadata.Annotations, wantPodAnnotations)
	}
	if len(created.Spec.VolumeClaimTemplates) != 1 || created.Spec.VolumeClaimTemplates[0].Name != "workspace" {
		t.Fatalf("VolumeClaimTemplates = %+v, want 1 workspace template", created.Spec.VolumeClaimTemplates)
	}
	if got := created.Spec.VolumeClaimTemplates[0].Labels["sandbox.users.io/vol"]; got != "ssd" {
		t.Errorf("VolumeClaimTemplates[0].Labels[vol] = %q, want %q", got, "ssd")
	}
}

func TestOpen_DeterministicClaimName_CreatesAndAdoptsOnConflict(t *testing.T) {
	t.Run("creates with explicit Name and empty GenerateName", func(t *testing.T) {
		opts := defaultTestOpts()
		opts.ClaimName = "my-deterministic-claim"

		s, agentsCS, extensionsCS := newTestSandbox(opts)
		setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("my-deterministic-claim"))

		var created *extv1beta1.SandboxClaim
		extensionsCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
			created = action.(ktesting.CreateAction).GetObject().(*extv1beta1.SandboxClaim)
			return false, nil, nil
		})

		if err := s.Open(context.Background()); err != nil {
			t.Fatalf("Open() error: %v", err)
		}
		defer s.Close(context.Background())

		if created == nil {
			t.Fatal("expected SandboxClaim to be created")
		}
		if created.Name != "my-deterministic-claim" {
			t.Errorf("created.Name = %q, want %q", created.Name, "my-deterministic-claim")
		}
		if created.GenerateName != "" {
			t.Errorf("created.GenerateName = %q, want empty", created.GenerateName)
		}
		if s.ClaimName() != "my-deterministic-claim" {
			t.Errorf("s.ClaimName() = %q, want %q", s.ClaimName(), "my-deterministic-claim")
		}
	})

	t.Run("keeps newly created named claim on rollback", func(t *testing.T) {
		opts := defaultTestOpts()
		opts.ClaimName = "newly-created-claim"

		s, _, extensionsCS := newTestSandbox(opts)

		// Create succeeds (not 409), then resolveSandboxName fails with terminal condition.
		extensionsCS.PrependReactor("get", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
			return true, claimNotReady("newly-created-claim", "WarmPoolNotFound"), nil
		})

		deleteCalled := false
		extensionsCS.PrependReactor("delete", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
			deleteCalled = true
			return true, nil, nil
		})

		err := s.Open(context.Background())
		if !errors.Is(err, ErrWarmPoolNotFound) {
			t.Fatalf("expected ErrWarmPoolNotFound, got: %v", err)
		}
		if deleteCalled {
			t.Error("rollbackOpen must not delete a caller-owned named claim")
		}
		if s.ClaimName() != "" {
			t.Errorf("expected s.ClaimName() to be cleared after failed Open, got %q", s.ClaimName())
		}
	})

	t.Run("fails when the adopted claim is replaced during resolution", func(t *testing.T) {
		opts := defaultTestOpts()
		opts.ClaimName = "replaced-claim"
		opts.AdoptExisting = true
		s, _, extensionsCS := newTestSandbox(opts)

		extensionsCS.PrependReactor("create", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, k8serrors.NewAlreadyExists(schema.GroupResource{Group: "extensions.agents.x-k8s.io", Resource: "sandboxclaims"}, "replaced-claim")
		})
		gets := 0
		extensionsCS.PrependReactor("get", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
			gets++
			uid := types.UID("uid-adopted")
			if gets > 1 {
				uid = "uid-replacement"
			}
			return true, &extv1beta1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "replaced-claim", Namespace: "default", UID: uid},
				Spec:       extv1beta1.SandboxClaimSpec{WarmPoolRef: extv1beta1.SandboxWarmPoolRef{Name: opts.WarmPoolName}},
				Status:     extv1beta1.SandboxClaimStatus{SandboxStatus: extv1beta1.SandboxStatus{Name: "replacement-sandbox"}},
			}, nil
		})

		err := s.Open(context.Background())
		if !errors.Is(err, ErrSandboxDeleted) || !strings.Contains(err.Error(), "replaced") {
			t.Fatalf("expected ErrSandboxDeleted for a replaced claim, got: %v", err)
		}
	})

	t.Run("does not adopt on 409 without AdoptExisting", func(t *testing.T) {
		opts := defaultTestOpts()
		opts.ClaimName = "someone-elses-claim"
		s, _, extensionsCS := newTestSandbox(opts)

		extensionsCS.PrependReactor("create", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, k8serrors.NewAlreadyExists(schema.GroupResource{Group: "extensions.agents.x-k8s.io", Resource: "sandboxclaims"}, "someone-elses-claim")
		})

		err := s.Open(context.Background())
		if !errors.Is(err, ErrClaimFailed) || !k8serrors.IsAlreadyExists(err) {
			t.Fatalf("expected ErrClaimFailed wrapping AlreadyExists, got: %v", err)
		}
		if s.ClaimName() != "" {
			t.Errorf("expected s.ClaimName() to stay empty, got %q", s.ClaimName())
		}
	})

	t.Run("rejects terminating existing claim on 409", func(t *testing.T) {
		opts := defaultTestOpts()
		opts.ClaimName = "terminating-claim"
		opts.AdoptExisting = true
		s, _, extensionsCS := newTestSandbox(opts)

		now := metav1.Now()
		extensionsCS.PrependReactor("create", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, k8serrors.NewAlreadyExists(schema.GroupResource{Group: "extensions.agents.x-k8s.io", Resource: "sandboxclaims"}, "terminating-claim")
		})
		extensionsCS.PrependReactor("get", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
			return true, &extv1beta1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "terminating-claim",
					Namespace:         "default",
					DeletionTimestamp: &now,
				},
			}, nil
		})

		err := s.Open(context.Background())
		if !errors.Is(err, ErrSandboxDeleted) || !strings.Contains(err.Error(), "is terminating") {
			t.Fatalf("expected terminating ErrSandboxDeleted, got: %v", err)
		}
	})

	t.Run("rejects existing claim with mismatched WarmPoolRef on 409", func(t *testing.T) {
		opts := defaultTestOpts()
		opts.ClaimName = "other-pool-claim"
		opts.AdoptExisting = true
		s, _, extensionsCS := newTestSandbox(opts)

		extensionsCS.PrependReactor("create", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, k8serrors.NewAlreadyExists(schema.GroupResource{Group: "extensions.agents.x-k8s.io", Resource: "sandboxclaims"}, "other-pool-claim")
		})
		extensionsCS.PrependReactor("get", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
			return true, &extv1beta1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "other-pool-claim", Namespace: "default"},
				Spec: extv1beta1.SandboxClaimSpec{
					WarmPoolRef: extv1beta1.SandboxWarmPoolRef{Name: "different-pool"},
				},
			}, nil
		})

		err := s.Open(context.Background())
		if !errors.Is(err, ErrClaimFailed) || !strings.Contains(err.Error(), `references warm pool "different-pool"`) {
			t.Fatalf("expected warm pool mismatch ErrClaimFailed, got: %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// Gateway timeout verifies claim cleanup
// ---------------------------------------------------------------------------

func TestGatewayDiscovery_Timeout_CleansUpClaim(t *testing.T) {
	opts := Options{
		WarmPoolName:        "test-warmpool",
		Namespace:           "default",
		GatewayName:         "missing-gateway",
		GatewayNamespace:    "default",
		ServerPort:          8888,
		SandboxReadyTimeout: 5 * time.Second,
		GatewayReadyTimeout: 200 * time.Millisecond,
	}
	opts.setDefaults()

	dynCS := fakedynamic.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		gatewayGVR: "GatewayList",
	})
	c, agentsCS, extensionsCS := newTestSandboxWithDynamic(opts, dynCS)

	sandboxWatcher := watch.NewFake()
	agentsCS.PrependWatchReactor("sandboxes", ktesting.DefaultWatchReactor(sandboxWatcher, nil))
	extensionsCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		if ca, ok := action.(ktesting.CreateAction); ok {
			if claim, ok := ca.GetObject().(*extv1beta1.SandboxClaim); ok {
				if claim.Name == "" && claim.GenerateName != "" {
					claim.Name = claim.GenerateName + "test12345"
				}
				go sandboxWatcher.Add(readySandbox(claim.Name))
				return false, nil, nil
			}
		}
		return false, nil, nil
	})

	gwWatcher := watch.NewFake()
	dynCS.PrependWatchReactor("gateways", ktesting.DefaultWatchReactor(gwWatcher, nil))

	err := c.Open(context.Background())
	if err == nil {
		c.Close(context.Background())
		t.Fatal("expected timeout error for gateway discovery")
	}

	found := false
	for _, action := range extensionsCS.Actions() {
		if action.GetVerb() == "delete" && action.GetResource().Resource == "sandboxclaims" {
			found = true
		}
	}
	if !found {
		t.Error("expected a delete action for the SandboxClaim during gateway timeout rollback")
	}
}

// ---------------------------------------------------------------------------
// Reconnect after port-forward death
// ---------------------------------------------------------------------------

func TestOpen_ReconnectsAfterTransportDeath(t *testing.T) {
	opts := defaultTestOpts()
	c, agentsCS, extensionsCS := newTestSandbox(opts)
	sb := readySandbox("sb")
	setupWatchWithReactor(agentsCS, extensionsCS, sb)

	agentsCS.PrependReactor("get", "sandboxes", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, sb, nil
	})

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}

	// Simulate port-forward death: clear baseURL but keep claim/sandbox set.
	c.connector.mu.Lock()
	c.connector.baseURL = ""
	c.connector.mu.Unlock()

	if c.IsReady() {
		t.Error("expected IsReady()=false after transport death")
	}

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() reconnect error: %v", err)
	}

	if !c.IsReady() {
		t.Error("expected IsReady()=true after reconnect")
	}
	if c.connector.BaseURL() != opts.APIURL {
		t.Errorf("expected baseURL=%s after reconnect, got %s", opts.APIURL, c.connector.BaseURL())
	}

	c.Close(context.Background())
}

// ---------------------------------------------------------------------------
// Annotations accessor
// ---------------------------------------------------------------------------

func TestAnnotations_ReturnsAnnotations(t *testing.T) {
	opts := defaultTestOpts()
	c, agentsCS, extensionsCS := newTestSandbox(opts)
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("sb"))

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	defer c.Close(context.Background())

	ann := c.Annotations()
	if ann == nil {
		t.Fatal("expected non-nil annotations")
	}
	if ann["test-annotation"] != "test-value" {
		t.Errorf("expected test-annotation test-value, got %s", ann["test-annotation"])
	}
}

func TestAnnotations_ReturnsCopy(t *testing.T) {
	opts := defaultTestOpts()
	c, agentsCS, extensionsCS := newTestSandbox(opts)
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("sb"))

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	defer c.Close(context.Background())

	ann := c.Annotations()
	ann["mutated"] = "yes"

	ann2 := c.Annotations()
	if _, ok := ann2["mutated"]; ok {
		t.Error("Annotations() should return a copy, not a reference to internal state")
	}
}

func TestAnnotations_NilBeforeOpen(t *testing.T) {
	opts := defaultTestOpts()
	c, _, _ := newTestSandbox(opts)
	if ann := c.Annotations(); ann != nil {
		t.Errorf("expected nil annotations before Open, got %v", ann)
	}
}

// ---------------------------------------------------------------------------
// Name validation boundary tests
// ---------------------------------------------------------------------------

func TestIsValidDNSSubdomain(t *testing.T) {
	cases := []struct {
		name  string
		valid bool
	}{
		{"", false},
		{"a", true},
		{"abc", true},
		{"abc-def", true},
		{"-abc", false},
		{"abc-", false},
		{"ABC", false},
		{"abc.def", true},
		{"a.b.c", true},
		{".abc", false},
		{"abc.", false},
		{"abc_def", false},
		{"123", true},
		{"a2b", true},
		{"python-3.11", true},
		{strings.Repeat("a", 253), true},
		{strings.Repeat("a", 254), false},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%q", tc.name), func(t *testing.T) {
			if got := isValidDNSSubdomain(tc.name); got != tc.valid {
				t.Errorf("isValidDNSSubdomain(%q) = %v, want %v", tc.name, got, tc.valid)
			}
		})
	}
}

func TestIsValidDNSLabel(t *testing.T) {
	cases := []struct {
		name  string
		valid bool
	}{
		{"", false},
		{"a", true},
		{"abc", true},
		{"abc-def", true},
		{"-abc", false},
		{"abc-", false},
		{"ABC", false},
		{"abc.def", false},
		{"abc_def", false},
		{"123", true},
		{"a2b", true},
		{strings.Repeat("a", 63), true},
		{strings.Repeat("a", 64), false},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%q", tc.name), func(t *testing.T) {
			if got := isValidDNSLabel(tc.name); got != tc.valid {
				t.Errorf("isValidDNSLabel(%q) = %v, want %v", tc.name, got, tc.valid)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Watch() call failure (non-context error)
// ---------------------------------------------------------------------------

func TestOpen_WatchError_NonContext(t *testing.T) {
	opts := defaultTestOpts()
	opts.SandboxReadyTimeout = 500 * time.Millisecond
	c, agentsCS, _ := newTestSandbox(opts)

	agentsCS.PrependWatchReactor("sandboxes", func(_ ktesting.Action) (bool, watch.Interface, error) {
		return true, nil, fmt.Errorf("RBAC: forbidden")
	})

	err := c.Open(context.Background())
	if err == nil {
		c.Close(context.Background())
		t.Fatal("expected error from persistent Watch failure")
	}
	if !errors.Is(err, ErrTimeout) {
		t.Errorf("expected ErrTimeout after persistent watch failures, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Non-sandbox object in watch
// ---------------------------------------------------------------------------

func TestDrainSandboxWatch_NonSandboxObject(t *testing.T) {
	h := &K8sHelper{Log: logr.Discard()}

	fw := watch.NewFake()
	go func() {
		fw.Add(&metav1.Status{Message: "not a sandbox"})
		fw.Stop()
	}()

	var lastCond string
	_, done, err := h.drainSandboxWatch(context.Background(), fw, "test-claim", &lastCond, "readiness", "", isSandboxReady)
	if done {
		t.Error("expected done=false for non-sandbox object")
	}
	if err != nil {
		t.Errorf("expected nil error when watch closes after non-sandbox object, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// syncBuffer truncation tests
// ---------------------------------------------------------------------------

func TestSyncBuffer_Truncation(t *testing.T) {
	b := &syncBuffer{}

	data := make([]byte, maxStderrSize)
	for i := range data {
		data[i] = 'A'
	}
	n, err := b.Write(data)
	if n != maxStderrSize || err != nil {
		t.Fatalf("Write(%d bytes) = (%d, %v), want (%d, nil)", maxStderrSize, n, err, maxStderrSize)
	}

	extra := []byte("overflow data")
	n, err = b.Write(extra)
	if n != len(extra) {
		t.Errorf("Write overflow returned n=%d, want %d", n, len(extra))
	}
	if err != nil {
		t.Errorf("Write overflow returned err=%v, want nil", err)
	}

	b.mu.Lock()
	bufLen := b.buf.Len()
	b.mu.Unlock()
	if bufLen != maxStderrSize {
		t.Errorf("buffer len = %d, want %d", bufLen, maxStderrSize)
	}

	s := b.String()
	if !strings.Contains(s, "[truncated at 64KB]") {
		t.Error("expected truncation marker in String() output")
	}
}

func TestSyncBuffer_PartialTruncation(t *testing.T) {
	b := &syncBuffer{}

	data := make([]byte, maxStderrSize-10)
	n, err := b.Write(data)
	if n != len(data) || err != nil {
		t.Fatalf("Write = (%d, %v)", n, err)
	}

	overflow := make([]byte, 20)
	n, err = b.Write(overflow)
	if n != 20 {
		t.Errorf("Write(overflow) returned n=%d, want 20", n)
	}
	if err != nil {
		t.Errorf("Write(overflow) returned err=%v, want nil", err)
	}

	b.mu.Lock()
	bufLen := b.buf.Len()
	b.mu.Unlock()
	if bufLen != maxStderrSize {
		t.Errorf("buffer len = %d, want %d", bufLen, maxStderrSize)
	}

	s := b.String()
	if !strings.Contains(s, "[truncated at 64KB]") {
		t.Error("expected truncation marker")
	}
}

// ---------------------------------------------------------------------------
// Gateway mode reconnect
// ---------------------------------------------------------------------------

func TestOpen_ReconnectsAfterTransportDeath_GatewayMode(t *testing.T) {
	opts := Options{
		WarmPoolName:        "test-warmpool",
		Namespace:           "default",
		GatewayName:         "test-gateway",
		GatewayNamespace:    "default",
		ServerPort:          8888,
		SandboxReadyTimeout: 5 * time.Second,
		GatewayReadyTimeout: 5 * time.Second,
	}
	opts.setDefaults()

	dynCS := fakedynamic.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		gatewayGVR: "GatewayList",
	})
	c, agentsCS, extensionsCS := newTestSandboxWithDynamic(opts, dynCS)

	sandboxWatcher := watch.NewFake()
	agentsCS.PrependWatchReactor("sandboxes", ktesting.DefaultWatchReactor(sandboxWatcher, nil))
	var lastSb *sandboxv1beta1.Sandbox
	extensionsCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		if ca, ok := action.(ktesting.CreateAction); ok {
			if claim, ok := ca.GetObject().(*extv1beta1.SandboxClaim); ok {
				if claim.Name == "" && claim.GenerateName != "" {
					claim.Name = claim.GenerateName + "test12345"
				}
				lastSb = readySandbox(claim.Name)
				go sandboxWatcher.Add(lastSb)
				return false, nil, nil
			}
		}
		return false, nil, nil
	})
	agentsCS.PrependReactor("get", "sandboxes", func(_ ktesting.Action) (bool, runtime.Object, error) {
		if lastSb != nil {
			return true, lastSb, nil
		}
		return true, readySandbox("sb"), nil
	})

	var gwMu sync.Mutex
	gwCallCount := 0
	dynCS.PrependWatchReactor("gateways", func(_ ktesting.Action) (bool, watch.Interface, error) {
		fw := watch.NewFake()
		gwMu.Lock()
		gwCallCount++
		ip := fmt.Sprintf("203.0.113.%d", gwCallCount)
		gwMu.Unlock()
		go fw.Add(&unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "gateway.networking.k8s.io/v1",
				"kind":       "Gateway",
				"metadata":   map[string]any{"name": "test-gateway", "namespace": "default"},
				"status":     map[string]any{"addresses": []any{map[string]any{"value": ip}}},
			},
		})
		return true, fw, nil
	})

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	if c.connector.BaseURL() != "http://203.0.113.1" {
		t.Errorf("expected first gateway IP, got %s", c.connector.BaseURL())
	}

	// Simulate transport death.
	c.connector.mu.Lock()
	c.connector.baseURL = ""
	c.connector.mu.Unlock()

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() reconnect error: %v", err)
	}
	if c.connector.BaseURL() != "http://203.0.113.2" {
		t.Errorf("expected second gateway IP after reconnect, got %s", c.connector.BaseURL())
	}
	c.Close(context.Background())
}

// ---------------------------------------------------------------------------
// Gateway list-path test (IP already available before watch)
// ---------------------------------------------------------------------------

func TestGatewayDiscovery_ListPath_AlreadyReady(t *testing.T) {
	opts := Options{
		WarmPoolName:        "test-warmpool",
		Namespace:           "default",
		GatewayName:         "test-gateway",
		GatewayNamespace:    "default",
		ServerPort:          8888,
		SandboxReadyTimeout: 5 * time.Second,
		GatewayReadyTimeout: 5 * time.Second,
	}
	opts.setDefaults()

	dynCS := fakedynamic.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		gatewayGVR: "GatewayList",
	})
	c, agentsCS, extensionsCS := newTestSandboxWithDynamic(opts, dynCS)

	sandboxWatcher := watch.NewFake()
	agentsCS.PrependWatchReactor("sandboxes", ktesting.DefaultWatchReactor(sandboxWatcher, nil))
	extensionsCS.PrependReactor("create", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		if ca, ok := action.(ktesting.CreateAction); ok {
			if claim, ok := ca.GetObject().(*extv1beta1.SandboxClaim); ok {
				if claim.Name == "" && claim.GenerateName != "" {
					claim.Name = claim.GenerateName + "test12345"
				}
				go sandboxWatcher.Add(readySandbox(claim.Name))
				return false, nil, nil
			}
		}
		return false, nil, nil
	})

	dynCS.PrependReactor("list", "gateways", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, &unstructured.UnstructuredList{
			Object: map[string]any{"apiVersion": "gateway.networking.k8s.io/v1", "kind": "GatewayList"},
			Items: []unstructured.Unstructured{{
				Object: map[string]any{
					"apiVersion": "gateway.networking.k8s.io/v1",
					"kind":       "Gateway",
					"metadata":   map[string]any{"name": "test-gateway", "namespace": "default"},
					"status":     map[string]any{"addresses": []any{map[string]any{"value": "198.51.100.1"}}},
				},
			}},
		}, nil
	})

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() with gateway list-path error: %v", err)
	}
	defer c.Close(context.Background())

	if c.connector.BaseURL() != "http://198.51.100.1" {
		t.Errorf("expected gateway IP from list path, got %s", c.connector.BaseURL())
	}
}

// ---------------------------------------------------------------------------
// HTTPError structured error
// ---------------------------------------------------------------------------

func TestHTTPError_CanBeExtracted(t *testing.T) {
	opts := defaultTestOpts()
	c, agentsCS, extensionsCS := newTestSandbox(opts)
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("sb"))

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	defer c.Close(context.Background())

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("file not found"))
	}))
	defer server.Close()

	c.connector.mu.Lock()
	c.connector.baseURL = server.URL
	c.connector.mu.Unlock()

	_, err := c.Read(context.Background(), "missing.txt")
	if err == nil {
		t.Fatal("expected error for 404")
	}

	var httpErr *HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("expected error to contain *HTTPError, got: %v", err)
	}
	if httpErr.StatusCode != 404 {
		t.Errorf("expected StatusCode=404, got %d", httpErr.StatusCode)
	}
	if httpErr.Operation != "read" {
		t.Errorf("expected Operation=read, got %s", httpErr.Operation)
	}

	// Error() truncates bodies longer than 256 chars.
	longE := &HTTPError{StatusCode: 500, Body: strings.Repeat("x", 300), Operation: "op"}
	msg := longE.Error()
	if !strings.Contains(msg, "... [truncated]") {
		t.Error("expected truncation marker for body > 256 chars")
	}
	if strings.Contains(msg, strings.Repeat("x", 257)) {
		t.Error("body was not truncated to 256 chars")
	}
	shortE := &HTTPError{StatusCode: 404, Body: "short", Operation: "op"}
	if strings.Contains(shortE.Error(), "truncated") {
		t.Error("short body should not be marked as truncated")
	}
}

// ---------------------------------------------------------------------------
// ErrOrphanedClaim test
// ---------------------------------------------------------------------------

func TestOpen_OrphanedClaimReturnsError(t *testing.T) {
	opts := defaultTestOpts()
	c, _, _ := newTestSandbox(opts)

	c.mu.Lock()
	c.claimName = "orphaned-claim"
	c.mu.Unlock()

	err := c.Open(context.Background())
	if !errors.Is(err, ErrOrphanedClaim) {
		t.Fatalf("expected ErrOrphanedClaim, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// verifySandboxAlive failure during reconnect
// ---------------------------------------------------------------------------

func TestOpen_ReconnectFailsWhenSandboxGone(t *testing.T) {
	opts := defaultTestOpts()
	c, agentsCS, extensionsCS := newTestSandbox(opts)
	sb := readySandbox("sb")
	setupWatchWithReactor(agentsCS, extensionsCS, sb)

	agentsCS.PrependReactor("get", "sandboxes", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, k8serrors.NewNotFound(
			schema.GroupResource{Group: "agents.x-k8s.io", Resource: "sandboxes"}, "sb")
	})

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	claimName := c.ClaimName()

	c.connector.mu.Lock()
	c.connector.baseURL = ""
	c.connector.mu.Unlock()

	err := c.Open(context.Background())
	if err == nil {
		t.Fatal("expected error from reconnect when sandbox is gone")
	}
	if !errors.Is(err, ErrOrphanedClaim) {
		t.Errorf("expected ErrOrphanedClaim, got: %v", err)
	}
	if !strings.Contains(err.Error(), "no longer available") {
		t.Errorf("expected 'no longer available' error, got: %v", err)
	}
	if c.ClaimName() != claimName {
		t.Errorf("expected claimName %q preserved, got %q", claimName, c.ClaimName())
	}
	if c.SandboxName() != "" {
		t.Errorf("expected sandboxName cleared, got %q", c.SandboxName())
	}

	c.Close(context.Background())
}

// ---------------------------------------------------------------------------
// Reconnect: sandbox not-ready
// ---------------------------------------------------------------------------

func TestOpen_ReconnectFailsWhenSandboxNotReady(t *testing.T) {
	opts := defaultTestOpts()
	c, agentsCS, extensionsCS := newTestSandbox(opts)
	sb := readySandbox("sb")
	setupWatchWithReactor(agentsCS, extensionsCS, sb)

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	claimName := c.ClaimName()

	c.connector.mu.Lock()
	c.connector.baseURL = ""
	c.connector.mu.Unlock()

	agentsCS.PrependReactor("get", "sandboxes", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, &sandboxv1beta1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{Name: "sb", Namespace: "default"},
			Status: sandboxv1beta1.SandboxStatus{
				Conditions: []metav1.Condition{
					{Type: string(sandboxv1beta1.SandboxConditionReady), Status: metav1.ConditionFalse},
				},
			},
		}, nil
	})

	err := c.Open(context.Background())
	if err == nil {
		t.Fatal("expected error for not-ready sandbox during reconnect")
	}
	if !errors.Is(err, ErrOrphanedClaim) {
		t.Errorf("expected ErrOrphanedClaim, got: %v", err)
	}
	if !strings.Contains(err.Error(), "no longer ready") {
		t.Errorf("expected 'no longer ready' error, got: %v", err)
	}
	if c.ClaimName() != claimName {
		t.Errorf("expected claimName %q preserved, got %q", claimName, c.ClaimName())
	}
	if c.SandboxName() == "" {
		t.Error("expected sandboxName preserved for non-NotFound error")
	}
	c.Close(context.Background())
}

// ---------------------------------------------------------------------------
// Reconnect: claim gone
// ---------------------------------------------------------------------------

func TestOpen_ReconnectFailsWhenClaimGone(t *testing.T) {
	opts := defaultTestOpts()
	c, _, extensionsCS := newTestSandbox(opts)

	c.mu.Lock()
	c.claimName = "test-claim-abc"
	c.sandboxName = "test-sandbox"
	c.mu.Unlock()

	extensionsCS.PrependReactor("get", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, k8serrors.NewNotFound(
			schema.GroupResource{Group: "extensions.agents.x-k8s.io", Resource: "sandboxclaims"},
			"test-claim-abc",
		)
	})

	err := c.Open(context.Background())
	if err == nil {
		t.Fatal("expected error when claim is gone during reconnect")
	}
	if errors.Is(err, ErrOrphanedClaim) {
		t.Errorf("expected non-orphan error for 404 claim, got: %v", err)
	}
	if !errors.Is(err, ErrSandboxDeleted) {
		t.Errorf("expected ErrSandboxDeleted, got: %v", err)
	}
	if c.ClaimName() != "" {
		t.Errorf("expected claimName cleared for 404, got %q", c.ClaimName())
	}
	if c.SandboxName() != "" {
		t.Errorf("expected sandboxName cleared, got %q", c.SandboxName())
	}
}

// ---------------------------------------------------------------------------
// Close with cancelled context uses detached cleanup
// ---------------------------------------------------------------------------

func TestClose_CancelledContextUsesDetachedCleanup(t *testing.T) {
	opts := defaultTestOpts()
	c, agentsCS, extensionsCS := newTestSandbox(opts)
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("sb"))

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	claimName := c.ClaimName()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := c.Close(ctx); err != nil {
		t.Fatalf("Close() with cancelled context should still delete claim, got: %v", err)
	}

	found := false
	for _, action := range extensionsCS.Actions() {
		if action.GetVerb() == "delete" && action.GetResource().Resource == "sandboxclaims" {
			da, ok := action.(ktesting.DeleteAction)
			if ok && da.GetName() == claimName {
				found = true
			}
		}
	}
	if !found {
		t.Error("expected claim to be deleted even with cancelled context")
	}
}

// ---------------------------------------------------------------------------
// APIURL validation
// ---------------------------------------------------------------------------

func TestValidation_InvalidAPIURL(t *testing.T) {
	cases := []struct {
		name   string
		apiURL string
	}{
		{"no scheme", "example.com:8080"},
		{"ftp scheme", "ftp://example.com"},
		{"no host", "http://"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := Options{WarmPoolName: "pool", APIURL: tc.apiURL}
			opts.setDefaults()
			if err := validateAllOptions(&opts); err == nil {
				t.Errorf("expected validation error for APIURL %q", tc.apiURL)
			}
		})
	}
}

func TestValidation_ValidAPIURL(t *testing.T) {
	cases := []string{
		"http://localhost:8080",
		"https://sandbox.example.com",
		"http://sandbox-router-svc.default.svc.cluster.local:8080",
	}
	for _, apiURL := range cases {
		t.Run(apiURL, func(t *testing.T) {
			opts := Options{WarmPoolName: "pool", APIURL: apiURL}
			opts.setDefaults()
			if err := validateAllOptions(&opts); err != nil {
				t.Errorf("unexpected validation error for APIURL %q: %v", apiURL, err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// formatConditions tests
// ---------------------------------------------------------------------------

func TestFormatConditions(t *testing.T) {
	tests := []struct {
		name       string
		conditions []metav1.Condition
		expected   string
	}{
		{"empty", nil, "none observed"},
		{"single", []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}, "Ready=True"},
		{"multiple", []metav1.Condition{
			{Type: "Ready", Status: metav1.ConditionTrue},
			{Type: "Scheduled", Status: metav1.ConditionFalse},
		}, "Ready=True, Scheduled=False"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := formatConditions(tc.conditions)
			if got != tc.expected {
				t.Errorf("formatConditions() = %q, want %q", got, tc.expected)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// setState clears stale annotations
// ---------------------------------------------------------------------------

func TestSetState_ClearsStaleAnnotations(t *testing.T) {
	opts := defaultTestOpts()
	c, _, _ := newTestSandbox(opts)

	c.setState(&sandboxState{
		SandboxName: "sb1",
		PodName:     "pod1",
		Annotations: map[string]string{
			"custom": "value",
		},
	})
	if c.Annotations() == nil {
		t.Fatal("expected non-nil annotations after first setState")
	}
	if c.Annotations()["custom"] != "value" {
		t.Errorf("expected custom annotation, got %v", c.Annotations())
	}

	c.setState(&sandboxState{
		SandboxName: "sb2",
		PodName:     "sb2",
	})
	if c.Annotations() != nil {
		t.Errorf("expected nil annotations after setState with nil, got %v", c.Annotations())
	}
	if c.PodName() != "sb2" {
		t.Errorf("expected PodName fallback to sb2, got %s", c.PodName())
	}
}

// ---------------------------------------------------------------------------
// Watch re-list loop after watch close
// ---------------------------------------------------------------------------

func TestOpen_WatchClosedReListFinds(t *testing.T) {
	opts := defaultTestOpts()
	opts.SandboxReadyTimeout = 5 * time.Second
	c, agentsCS, _ := newTestSandbox(opts)

	// Track the claim name once it's created so the watch/list reactors
	// can return a sandbox with a matching name.
	var claimMu sync.Mutex
	var claimName string

	var watchCount sync.Mutex
	watchN := 0
	agentsCS.PrependWatchReactor("sandboxes", func(action ktesting.Action) (bool, watch.Interface, error) {
		wa := action.(ktesting.WatchAction)
		name := strings.TrimPrefix(wa.GetWatchRestrictions().Fields.String(), "metadata.name=")
		claimMu.Lock()
		claimName = name
		claimMu.Unlock()
		fw := watch.NewFake()
		watchCount.Lock()
		watchN++
		n := watchN
		watchCount.Unlock()
		if n == 1 {
			go fw.Stop()
		} else {
			go fw.Add(readySandbox(name))
		}
		return true, fw, nil
	})

	var listMu sync.Mutex
	listN := 0
	agentsCS.PrependReactor("list", "sandboxes", func(_ ktesting.Action) (bool, runtime.Object, error) {
		listMu.Lock()
		listN++
		n := listN
		listMu.Unlock()
		claimMu.Lock()
		name := claimName
		claimMu.Unlock()
		if n == 1 {
			return true, &sandboxv1beta1.SandboxList{}, nil
		}
		sb := readySandbox(name)
		return true, &sandboxv1beta1.SandboxList{Items: []sandboxv1beta1.Sandbox{*sb}}, nil
	})

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	defer c.Close(context.Background())

	if c.SandboxName() != c.ClaimName() {
		t.Errorf("expected SandboxName=%s to match ClaimName=%s", c.SandboxName(), c.ClaimName())
	}
}

// ---------------------------------------------------------------------------
// monitorPortForward timeout test
// ---------------------------------------------------------------------------

func TestMonitorPortForward_Timeout(t *testing.T) {
	conn := newConnector(connectorConfig{
		Strategy:          &DirectStrategy{URL: "http://127.0.0.1:12345"},
		Namespace:         "default",
		ServerPort:        8888,
		RequestTimeout:    5 * time.Second,
		PerAttemptTimeout: 2 * time.Second,
		Log:               logr.Discard(),
	})
	conn.mu.Lock()
	conn.baseURL = "http://127.0.0.1:12345"
	conn.mu.Unlock()

	stopChan := make(chan struct{})
	errChan := make(chan error, 1)
	stderrBuf := &syncBuffer{}

	ts := &portForwardTunnel{
		onDied:              conn.SetLastError,
		log:                 logr.Discard(),
		portForwardStopChan: stopChan,
	}

	done := make(chan struct{})
	go func() {
		ts.monitorPortForward(errChan, stderrBuf, "test-pod", stopChan)
		close(done)
	}()

	close(stopChan)

	select {
	case <-done:
	case <-time.After(monitorExitTimeout + 5*time.Second):
		t.Fatal("monitorPortForward did not exit after stop signal timeout")
	}

	if conn.BaseURL() != "" {
		t.Errorf("expected baseURL cleared after monitor timeout, got %q", conn.BaseURL())
	}
	conn.mu.Lock()
	defer conn.mu.Unlock()
	if conn.lastError == nil {
		t.Error("expected lastError to be set after monitor timeout")
	}
}

// ---------------------------------------------------------------------------
// drainGatewayWatch non-Unstructured object
// ---------------------------------------------------------------------------

func TestDrainGatewayWatch_NonUnstructuredObject(t *testing.T) {
	g := &gatewayStrategy{gatewayName: "test-gw", gatewayScheme: "http", log: logr.Discard()}

	fw := watch.NewFake()
	go func() {
		fw.Add(&metav1.Status{Message: "not a gateway"})
		fw.Stop()
	}()

	_, done, err := g.drainWatch(context.Background(), fw)
	if done {
		t.Error("expected done=false for non-Unstructured object")
	}
	if err != nil {
		t.Errorf("expected nil error when watch closes after non-Unstructured object, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// monitorPortForward timeout sets lastError
// ---------------------------------------------------------------------------

func TestMonitorPortForward_Timeout_SetsLastError(t *testing.T) {
	conn := newConnector(connectorConfig{
		Strategy:          &DirectStrategy{URL: "http://127.0.0.1:12345"},
		Namespace:         "default",
		ServerPort:        8888,
		RequestTimeout:    5 * time.Second,
		PerAttemptTimeout: 2 * time.Second,
		Log:               logr.Discard(),
	})
	conn.mu.Lock()
	conn.baseURL = "http://127.0.0.1:12345"
	conn.mu.Unlock()

	stopChan := make(chan struct{})
	errChan := make(chan error, 1)
	stderrBuf := &syncBuffer{}

	ts := &portForwardTunnel{
		onDied:              conn.SetLastError,
		log:                 logr.Discard(),
		portForwardStopChan: stopChan,
	}

	done := make(chan struct{})
	go func() {
		ts.monitorPortForward(errChan, stderrBuf, "test-pod", stopChan)
		close(done)
	}()

	close(stopChan)

	select {
	case <-done:
	case <-time.After(monitorExitTimeout + 5*time.Second):
		t.Fatal("monitorPortForward did not exit after stop signal timeout")
	}

	conn.mu.Lock()
	defer conn.mu.Unlock()
	if conn.lastError == nil {
		t.Error("expected lastError to be set after monitor timeout")
	}
	if conn.lastError != nil && !errors.Is(conn.lastError, ErrPortForwardDied) {
		t.Errorf("expected ErrPortForwardDied in lastError, got: %v", conn.lastError)
	}
}

// An old ForwardPorts that outlives its stop signal must not report death
// once a reconnect has replaced its tunnel.
func TestMonitorPortForward_TimeoutAfterReplacementIgnored(t *testing.T) {
	conn := newConnector(connectorConfig{
		Strategy:          &DirectStrategy{URL: "http://127.0.0.1:12345"},
		Namespace:         "default",
		ServerPort:        8888,
		RequestTimeout:    5 * time.Second,
		PerAttemptTimeout: 2 * time.Second,
		Log:               logr.Discard(),
	})
	conn.mu.Lock()
	conn.baseURL = "http://127.0.0.1:12345"
	conn.mu.Unlock()
	conn.SetGRPCTarget("127.0.0.1:12346")

	oldStopChan := make(chan struct{})
	ts := &portForwardTunnel{
		onDied:              conn.SetLastError,
		log:                 logr.Discard(),
		portForwardStopChan: make(chan struct{}),
	}

	done := make(chan struct{})
	go func() {
		ts.monitorPortForward(make(chan error), &syncBuffer{}, "test-pod", oldStopChan)
		close(done)
	}()

	close(oldStopChan)

	select {
	case <-done:
	case <-time.After(monitorExitTimeout + 5*time.Second):
		t.Fatal("monitorPortForward did not exit after stop signal timeout")
	}

	if conn.BaseURL() != "http://127.0.0.1:12345" {
		t.Error("stale monitor should not have cleared baseURL")
	}
	if got := grpcTarget(conn); got != "127.0.0.1:12346" {
		t.Errorf("stale monitor should not have cleared grpcTarget, got %q", got)
	}
}

// ---------------------------------------------------------------------------
// Close delete failure preserves reconnect state
// ---------------------------------------------------------------------------

func TestClose_DeleteFailure_ClearsIdentityButKeepsClaim(t *testing.T) {
	opts := defaultTestOpts()
	c, agentsCS, extensionsCS := newTestSandbox(opts)
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("sb"))

	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}

	claimName := c.ClaimName()

	extensionsCS.PrependReactor("delete", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("server unavailable")
	})

	err := c.Close(context.Background())
	if err == nil {
		t.Fatal("expected error from Close when delete fails")
	}

	if c.ClaimName() != claimName {
		t.Errorf("expected ClaimName %q to be preserved, got %q", claimName, c.ClaimName())
	}
	if c.SandboxName() != "" {
		t.Error("expected SandboxName to be cleared after failed Close")
	}
	if c.PodName() != "" {
		t.Error("expected PodName to be cleared after failed Close")
	}
	// Span must be nil regardless of delete error. an unended span leaks tracer resources.
	c.mu.Lock()
	span := c.lifecycleSpan
	c.mu.Unlock()
	if span != nil {
		t.Error("lifecycleSpan must be nil after Close() even when claim deletion fails; span leak")
	}
	if err := c.Open(context.Background()); !errors.Is(err, ErrOrphanedClaim) {
		t.Fatalf("expected ErrOrphanedClaim after failed Close, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// GatewayScheme validation
// ---------------------------------------------------------------------------

func TestValidation_InvalidGatewayScheme(t *testing.T) {
	opts := Options{WarmPoolName: "pool", GatewayScheme: "ftp"}
	opts.setDefaults()
	if err := validateAllOptions(&opts); err == nil {
		t.Fatal("expected error for invalid GatewayScheme")
	}
}

// ---------------------------------------------------------------------------
// In-flight drain mechanism
// ---------------------------------------------------------------------------

func TestClose_DrainsInflightBeforeDelete(t *testing.T) {
	requestReceived := make(chan struct{})
	unblock := make(chan struct{})
	// responseSent is closed before the handler writes the response, so it is
	// ordered before the client finishes the request and before the deferred
	// trackOp release. It is the drain-safe signal for the delete reactor:
	// opDone closes in the test goroutine strictly after the tracked region
	// ends, so checking opDone there raced with Close's post-drain delete.
	responseSent := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(requestReceived)
		<-unblock
		close(responseSent)
		_, _ = w.Write([]byte(`{"exists":true}`))
	}))
	defer server.Close()

	opts := defaultTestOpts()
	opts.CleanupTimeout = 5 * time.Second
	c, _, extensionsCS := newTestSandbox(opts)

	c.connector.mu.Lock()
	c.connector.baseURL = server.URL
	c.connector.sandboxID = "drain-test-claim"
	c.connector.mu.Unlock()
	c.mu.Lock()
	c.claimName = "drain-test-claim"
	c.mu.Unlock()

	opDone := make(chan struct{})
	extensionsCS.PrependReactor("delete", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		select {
		case <-responseSent:
		default:
			t.Error("claim deleted while in-flight operation still running")
		}
		return false, nil, nil
	})

	go func() {
		_, _ = c.Exists(context.Background(), "test.txt")
		close(opDone)
	}()

	<-requestReceived
	time.AfterFunc(100*time.Millisecond, func() { close(unblock) })

	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("Close error: %v", err)
	}

	// Close returning means the drain completed, so Exists has finished its
	// HTTP call; the goroutine only needs to be scheduled to close opDone.
	// A bounded wait avoids racing that scheduling.
	select {
	case <-opDone:
	case <-time.After(5 * time.Second):
		t.Error("operation did not complete")
	}
}

// ---------------------------------------------------------------------------
// Reconnect transport failure
// ---------------------------------------------------------------------------

func TestOpen_ReconnectTransportFailure(t *testing.T) {
	opts := Options{
		WarmPoolName:        "test-warmpool",
		Namespace:           "default",
		GatewayName:         "test-gateway",
		GatewayNamespace:    "default",
		SandboxReadyTimeout: 2 * time.Second,
		GatewayReadyTimeout: 200 * time.Millisecond,
		Quiet:               true,
	}
	opts.setDefaults()

	dynCS := fakedynamic.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		gatewayGVR: "GatewayList",
	})
	c, agentsCS, extensionsCS := newTestSandboxWithDynamic(opts, dynCS)

	c.mu.Lock()
	c.claimName = "existing-claim"
	c.sandboxName = "existing-sandbox"
	c.mu.Unlock()

	extensionsCS.PrependReactor("get", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, &extv1beta1.SandboxClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "existing-claim", Namespace: "default"},
		}, nil
	})
	agentsCS.PrependReactor("get", "sandboxes", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, readySandbox("existing-sandbox"), nil
	})
	dynCS.PrependReactor("list", "gateways", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, &unstructured.UnstructuredList{
			Object: map[string]any{"apiVersion": "gateway.networking.k8s.io/v1", "kind": "GatewayList"},
		}, nil
	})
	dynCS.PrependWatchReactor("gateways", ktesting.DefaultWatchReactor(watch.NewFake(), nil))

	err := c.Open(context.Background())
	if err == nil {
		t.Fatal("expected error from reconnect transport failure")
	}
	if !strings.Contains(err.Error(), "reconnect transport failed") {
		t.Errorf("expected 'reconnect transport failed', got: %v", err)
	}
	if c.SandboxName() == "" {
		t.Error("expected sandboxName preserved for retry")
	}
	if c.ClaimName() == "" {
		t.Error("expected claimName preserved for retry")
	}
}

// ---------------------------------------------------------------------------
// Reconnect transient claim error
// ---------------------------------------------------------------------------

func TestOpen_ReconnectTransientClaimError(t *testing.T) {
	opts := defaultTestOpts()
	c, _, extensionsCS := newTestSandbox(opts)

	c.mu.Lock()
	c.claimName = "existing-claim"
	c.sandboxName = "existing-sandbox"
	c.mu.Unlock()

	extensionsCS.PrependReactor("get", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("connection refused")
	})

	err := c.Open(context.Background())
	if err == nil {
		t.Fatal("expected error from transient claim verification")
	}
	if !errors.Is(err, ErrOrphanedClaim) {
		t.Errorf("expected ErrOrphanedClaim, got: %v", err)
	}
	if errors.Is(err, ErrSandboxDeleted) {
		t.Errorf("a transient claim error must not report ErrSandboxDeleted, got: %v", err)
	}
	if c.ClaimName() == "" {
		t.Error("expected claimName preserved for Close retry")
	}
	if c.SandboxName() != "" {
		t.Error("expected sandboxName cleared on transient error")
	}
}

// ---------------------------------------------------------------------------
// Disconnect tests
// ---------------------------------------------------------------------------

func TestDisconnect_AlreadyDisconnected(t *testing.T) {
	opts := defaultTestOpts()
	c, _, _ := newTestSandbox(opts)

	// Disconnect on an unopened sandbox should be a safe no-op.
	if err := c.Disconnect(context.Background()); err != nil {
		t.Fatalf("Disconnect on unopened sandbox should succeed, got: %v", err)
	}
	if c.IsReady() {
		t.Error("expected IsReady()=false")
	}
}

func TestDisconnect_ThenReconnect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	opts := defaultTestOpts()
	opts.APIURL = srv.URL
	c, agentsCS, extensionsCS := newTestSandbox(opts)
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("sb"))

	ctx := context.Background()
	if err := c.Open(ctx); err != nil {
		t.Fatalf("Open() error: %v", err)
	}

	claimName := c.ClaimName()
	sandboxName := c.SandboxName()

	// Disconnect: transport closes, but claim/sandbox identity preserved.
	if err := c.Disconnect(context.Background()); err != nil {
		t.Fatalf("Disconnect() error: %v", err)
	}
	if c.IsReady() {
		t.Error("expected IsReady()=false after Disconnect")
	}
	if c.ClaimName() != claimName {
		t.Errorf("expected claimName preserved after Disconnect, got %q", c.ClaimName())
	}
	if c.SandboxName() != sandboxName {
		t.Errorf("expected sandboxName preserved after Disconnect, got %q", c.SandboxName())
	}

	// Wire reactors for reconnect: get claim, get sandbox, watch.
	extensionsCS.PrependReactor("get", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, &extv1beta1.SandboxClaim{
			ObjectMeta: metav1.ObjectMeta{Name: claimName, Namespace: "default", UID: testClaimUID(claimName)},
		}, nil
	})
	agentsCS.PrependReactor("get", "sandboxes", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, readySandbox(sandboxName), nil
	})

	// Reconnect via Open().
	if err := c.Open(ctx); err != nil {
		t.Fatalf("Open() after Disconnect error: %v", err)
	}
	defer c.Close(context.Background())

	if !c.IsReady() {
		t.Error("expected IsReady()=true after reconnect")
	}
	if c.ClaimName() != claimName {
		t.Error("expected same claimName after reconnect")
	}
}

func TestDisconnect_CancelsBlockedOpen(t *testing.T) {
	opts := defaultTestOpts()
	opts.SandboxReadyTimeout = 2 * time.Second
	c, agentsCS, _ := newTestSandbox(opts)

	// Watcher that never sends a ready sandbox — Open blocks.
	fakeWatcher := watch.NewFake()
	agentsCS.PrependWatchReactor("sandboxes", ktesting.DefaultWatchReactor(fakeWatcher, nil))

	openErr := make(chan error, 1)
	go func() {
		openErr <- c.Open(context.Background())
	}()

	// Give Open time to start blocking on watch.
	time.Sleep(100 * time.Millisecond)

	// Disconnect cancels the in-progress Open.
	if err := c.Disconnect(context.Background()); err != nil {
		t.Fatalf("Disconnect() error: %v", err)
	}

	err := <-openErr
	if err == nil {
		c.Close(context.Background())
		t.Fatal("expected Open to fail after Disconnect cancelled it")
	}
}

func TestDisconnect_Timeout(t *testing.T) {
	opts := defaultTestOpts()
	opts.CleanupTimeout = 100 * time.Millisecond
	c, _, _ := newTestSandbox(opts)

	// Hold the lifecycle semaphore so Disconnect times out waiting.
	c.lifecycleSem <- struct{}{}

	err := c.Disconnect(context.Background())
	if err == nil {
		t.Fatal("expected timeout error from Disconnect")
	}
	if !strings.Contains(err.Error(), "disconnect timed out") {
		t.Errorf("expected disconnect timeout error, got: %v", err)
	}

	// Release the sem for cleanup.
	<-c.lifecycleSem
}

func TestDeleteClaim_EmptyName(t *testing.T) {
	extensionsCS := fakeextensions.NewClientset()
	deleteCalled := false
	extensionsCS.PrependReactor("delete", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		deleteCalled = true
		return true, nil, nil
	})
	h := &K8sHelper{
		ExtensionsClient: extensionsCS.ExtensionsV1beta1(),
		Log:              logr.Discard(),
	}
	if err := h.deleteClaim(context.Background(), "", "default", "", false); err != nil {
		t.Fatalf("deleteClaim(\"\") should return nil, got: %v", err)
	}
	if deleteCalled {
		t.Error("deleteClaim(\"\") should not call the k8s API")
	}
}

func newClaimHelper(claim *extv1beta1.SandboxClaim) (*K8sHelper, *fakeextensions.Clientset) {
	var objs []runtime.Object
	if claim != nil {
		objs = append(objs, claim)
	}
	extensionsCS := fakeextensions.NewClientset(objs...)
	return &K8sHelper{ExtensionsClient: extensionsCS.ExtensionsV1beta1(), Log: logr.Discard()}, extensionsCS
}

func TestDeleteClaim_Conflict(t *testing.T) {
	meta := func(uid types.UID) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: "x", Namespace: "default", UID: uid}
	}
	for _, tc := range []struct {
		name    string
		claim   *extv1beta1.SandboxClaim
		wantErr bool
	}{
		{"Gone", nil, false},
		{"Replaced", &extv1beta1.SandboxClaim{ObjectMeta: meta("new")}, false},
		{"SameUIDIsAFailure", &extv1beta1.SandboxClaim{ObjectMeta: meta("old")}, true},
	} {
		for _, foreground := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/foreground=%v", tc.name, foreground), func(t *testing.T) {
				h, extensionsCS := newClaimHelper(tc.claim)
				extensionsCS.PrependReactor("delete", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, k8serrors.NewConflict(schema.GroupResource{Resource: "sandboxclaims"}, "x", errors.New("uid mismatch"))
				})
				err := h.deleteClaim(context.Background(), "x", "default", "old", foreground)
				if (err != nil) != tc.wantErr {
					t.Fatalf("deleteClaim() error = %v, wantErr %v", err, tc.wantErr)
				}
			})
		}
	}
}

func TestDeleteClaim_PinsUID(t *testing.T) {
	for _, foreground := range []bool{false, true} {
		h, extensionsCS := newClaimHelper(&extv1beta1.SandboxClaim{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "default", UID: "old"}})
		deletes := recordClaimDeletes(extensionsCS)
		if err := h.deleteClaim(context.Background(), "x", "default", "old", foreground); err != nil {
			t.Fatalf("deleteClaim(foreground=%v) error: %v", foreground, err)
		}
		got := deletes()
		if len(got) != 1 {
			t.Fatalf("foreground=%v: got %d deletes, want 1", foreground, len(got))
		}
		if pre := got[0].opts.Preconditions; pre == nil || pre.UID == nil || *pre.UID != "old" {
			t.Errorf("foreground=%v: preconditions = %v, want UID old", foreground, pre)
		}
		if p := got[0].opts.PropagationPolicy; (p != nil) != foreground {
			t.Errorf("foreground=%v: propagation = %v", foreground, p)
		}
	}
}

func TestWaitForClaimDeleted(t *testing.T) {
	meta := metav1.ObjectMeta{Name: "x", Namespace: "default", UID: "old"}
	forbidden := k8serrors.NewForbidden(schema.GroupResource{Resource: "sandboxclaims"}, "x", errors.New("denied"))
	for _, tc := range []struct {
		name    string
		claim   *extv1beta1.SandboxClaim
		uid     types.UID
		getErr  error
		timeout time.Duration
		check   func(error) bool
	}{
		{"AlreadyGone", nil, "old", nil, 5 * time.Second, func(err error) bool { return err == nil }},
		{"Replaced", &extv1beta1.SandboxClaim{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "default", UID: "new"}}, "old", nil, 5 * time.Second, func(err error) bool { return err == nil }},
		{"TimesOut", &extv1beta1.SandboxClaim{ObjectMeta: meta}, "old", nil, time.Second, func(err error) bool { return errors.Is(err, ErrTimeout) }},
		{"ForbiddenFailsFast", &extv1beta1.SandboxClaim{ObjectMeta: meta}, "old", forbidden, 5 * time.Second, k8serrors.IsForbidden},
		{"TransientKeptOnTimeout", &extv1beta1.SandboxClaim{ObjectMeta: meta}, "old", k8serrors.NewServiceUnavailable("busy"), time.Second, func(err error) bool {
			return errors.Is(err, ErrTimeout) && k8serrors.IsServiceUnavailable(err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, extensionsCS := newClaimHelper(tc.claim)
			if tc.getErr != nil {
				extensionsCS.PrependReactor("get", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, tc.getErr
				})
			}
			ctx, cancel := context.WithTimeout(context.Background(), tc.timeout)
			defer cancel()
			if err := h.waitForClaimDeleted(ctx, "x", "default", tc.uid); !tc.check(err) {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

// newWaitingSandbox returns a Sandbox with WaitForTermination set.
func newWaitingSandbox() (*Sandbox, *fakeagents.Clientset, *fakeextensions.Clientset) {
	opts := defaultTestOpts()
	opts.WaitForTermination = true
	opts.CleanupTimeout = time.Second
	return newTestSandbox(opts)
}

// claimGoneAfter makes claim GETs return NotFound once gone is set.
func claimGoneAfter(extensionsCS *fakeextensions.Clientset, gone *atomic.Bool) {
	extensionsCS.PrependReactor("get", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		if gone.Load() {
			return true, nil, k8serrors.NewNotFound(schema.GroupResource{Resource: "sandboxclaims"}, action.(ktesting.GetAction).GetName())
		}
		return false, nil, nil
	})
}

type claimDelete struct {
	name string
	opts metav1.DeleteOptions
	at   time.Time
}

// recordClaimDeletes records every SandboxClaim delete the fake receives and
// returns a func that reads them.
func recordClaimDeletes(extensionsCS *fakeextensions.Clientset) func() []claimDelete {
	var mu sync.Mutex
	var deletes []claimDelete
	extensionsCS.PrependReactor("delete", "sandboxclaims", func(action ktesting.Action) (bool, runtime.Object, error) {
		da := action.(ktesting.DeleteActionImpl)
		mu.Lock()
		deletes = append(deletes, claimDelete{da.GetName(), da.DeleteOptions, time.Now()})
		mu.Unlock()
		return false, nil, nil
	})
	return func() []claimDelete {
		mu.Lock()
		defer mu.Unlock()
		return append([]claimDelete(nil), deletes...)
	}
}

// requireForegroundDeletes fails unless there was a delete and every delete
// used foreground propagation pinned to the UID the fakes give that claim.
func requireForegroundDeletes(t *testing.T, deletes []claimDelete) {
	t.Helper()
	if len(deletes) == 0 {
		t.Fatal("expected the claim delete to be sent")
	}
	for _, d := range deletes {
		if p := d.opts.PropagationPolicy; p == nil || *p != metav1.DeletePropagationForeground {
			t.Errorf("delete of %s: propagation = %v, want Foreground", d.name, p)
		}
		if pre := d.opts.Preconditions; pre == nil || pre.UID == nil || *pre.UID != testClaimUID(d.name) {
			t.Errorf("delete of %s: preconditions = %v, want UID %s", d.name, pre, testClaimUID(d.name))
		}
	}
}

func TestClose_WaitForTermination_DeletesInForeground(t *testing.T) {
	c, agentsCS, extensionsCS := newWaitingSandbox()
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("sb"))
	deletes := recordClaimDeletes(extensionsCS)
	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	var gone atomic.Bool
	gone.Store(true)
	claimGoneAfter(extensionsCS, &gone)

	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("Close() error: %v", err)
	}
	requireForegroundDeletes(t, deletes())
}

func TestClose_WaitForTermination_CancelledContextStopsWait(t *testing.T) {
	c, agentsCS, extensionsCS := newWaitingSandbox()
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("sb"))
	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	c.opts.CleanupTimeout = 30 * time.Second
	deletes := recordClaimDeletes(extensionsCS)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	err := c.Close(ctx)
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrTimeout) {
		t.Fatalf("expected a cancellation error, got: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("Close kept waiting after the context was cancelled: %v", time.Since(start))
	}
	requireForegroundDeletes(t, deletes())
}

func TestClose_WaitForTermination_DeadlineReportsTimeout(t *testing.T) {
	c, agentsCS, extensionsCS := newWaitingSandbox()
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("sb"))
	if err := c.Open(context.Background()); err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	c.opts.CleanupTimeout = 30 * time.Second

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := c.Close(ctx)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("expected ErrTimeout, got: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("Close kept waiting after the context deadline: %v", time.Since(start))
	}
}

func TestClose_WaitForTermination_DuringOpen(t *testing.T) {
	c, agentsCS, extensionsCS := newWaitingSandbox()
	agentsCS.PrependWatchReactor("sandboxes", ktesting.DefaultWatchReactor(watch.NewFake(), nil))
	var gone atomic.Bool
	claimGoneAfter(extensionsCS, &gone)
	deletes := recordClaimDeletes(extensionsCS)
	openErr := make(chan error, 1)
	go func() { openErr <- c.Open(context.Background()) }()

	deadline := time.Now().Add(2 * time.Second)
	for c.ClaimName() == "" {
		if time.Now().After(deadline) {
			t.Fatal("Open did not create the claim")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.AfterFunc(300*time.Millisecond, func() { gone.Store(true) })

	start := time.Now()
	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("Close() error: %v", err)
	}
	if time.Since(start) < 250*time.Millisecond {
		t.Errorf("Close returned before the claim was gone: %v", time.Since(start))
	}
	if err := <-openErr; err == nil {
		t.Error("expected the interrupted Open to fail")
	}
	requireForegroundDeletes(t, deletes())
}

func TestTrackOp_WhenDraining(t *testing.T) {
	opts := defaultTestOpts()
	c, _, _ := newTestSandbox(opts)

	c.mu.Lock()
	c.draining = true
	c.mu.Unlock()

	done := c.trackOp()
	done() // must not panic; no Done() on a WaitGroup that had no Add

	// Verify WaitGroup was not incremented by confirming Wait returns immediately.
	c.mu.Lock()
	wg := c.inflightOps
	c.draining = false
	c.mu.Unlock()

	waitDone := make(chan struct{})
	go func() { wg.Wait(); close(waitDone) }()
	select {
	case <-waitDone:
	case <-time.After(100 * time.Millisecond):
		t.Error("WaitGroup was incremented by trackOp when draining=true")
	}
}

// TestOpen_FailureClearsLifecycleSpan verifies that a failed Open ends and
// clears the lifecycle span.
func TestOpen_FailureClearsLifecycleSpan(t *testing.T) {
	opts := defaultTestOpts()
	c, _, extensionsCS := newTestSandbox(opts)
	extensionsCS.PrependReactor("create", "sandboxclaims", func(_ ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("injected failure")
	})

	if err := c.Open(context.Background()); err == nil {
		c.Close(context.Background())
		t.Fatal("expected Open() to fail")
	}

	c.mu.Lock()
	span := c.lifecycleSpan
	ctx := c.lifecycleCtx
	c.mu.Unlock()

	if span != nil {
		t.Error("lifecycleSpan must be nil after failed Open(); unended span leaks tracer resources")
	}
	if ctx != nil {
		t.Error("lifecycleCtx must be nil after failed Open(); context leak")
	}
}

func TestDisconnect_DoubleDisconnect(t *testing.T) {
	opts := defaultTestOpts()
	c, agentsCS, extensionsCS := newTestSandbox(opts)
	setupWatchWithReactor(agentsCS, extensionsCS, readySandbox("sb"))

	ctx := context.Background()
	if err := c.Open(ctx); err != nil {
		t.Fatalf("Open() error: %v", err)
	}

	if err := c.Disconnect(context.Background()); err != nil {
		t.Fatalf("first Disconnect() error: %v", err)
	}
	if err := c.Disconnect(context.Background()); err != nil {
		t.Fatalf("second Disconnect() should be safe no-op, got: %v", err)
	}

	// Claim should still be preserved for reconnect or Close.
	if c.ClaimName() == "" {
		t.Error("expected claimName preserved after double Disconnect")
	}

	// Clean up.
	c.Close(context.Background())
}

func TestConnector_SetPodIP(t *testing.T) {
	cases := []struct {
		name     string
		inputIP  string
		expected string
	}{
		{
			name:     "valid IPv4",
			inputIP:  "192.168.1.1",
			expected: "192.168.1.1",
		},
		{
			name:     "valid IPv6",
			inputIP:  "2001:db8::1",
			expected: "2001:db8::1",
		},
		{
			name:     "valid IPv4 with whitespace",
			inputIP:  "  10.0.0.1  ",
			expected: "10.0.0.1",
		},
		{
			name:     "invalid IP",
			inputIP:  "invalid-ip",
			expected: "",
		},
		{
			name:     "empty IP",
			inputIP:  "",
			expected: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &connector{
				log: logr.Discard(),
			}
			c.SetPodIP(tc.inputIP)
			c.mu.Lock()
			gotPodIP := c.podIP
			c.mu.Unlock()
			if gotPodIP != tc.expected {
				t.Errorf("expected podIP %q, got %q", tc.expected, gotPodIP)
			}
		})
	}
}

// TestWaitForSandboxReady_Public covers the context-only API without tracing setup.
func TestWaitForSandboxReady_Public(t *testing.T) {
	for _, scenario := range []string{"ready", "becomes ready", "canceled", "deadline", "deleted"} {
		t.Run(scenario, func(t *testing.T) {
			opts := defaultTestOpts()
			s, agentsCS, _ := newTestSandbox(opts)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ready := &sandboxv1beta1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "target", Namespace: opts.Namespace},
				Status: sandboxv1beta1.SandboxStatus{Conditions: []metav1.Condition{
					{Type: string(sandboxv1beta1.SandboxConditionReady), Status: metav1.ConditionTrue},
				}},
			}
			agentsCS.PrependReactor("list", "sandboxes", func(_ ktesting.Action) (bool, runtime.Object, error) {
				list := &sandboxv1beta1.SandboxList{}
				if scenario == "ready" {
					list.Items = append(list.Items, *ready)
				}
				return true, list, nil
			})
			fw := watch.NewRaceFreeFake()
			defer fw.Stop()
			agentsCS.PrependWatchReactor("sandboxes", func(_ ktesting.Action) (bool, watch.Interface, error) {
				switch scenario {
				case "becomes ready":
					fw.Modify(ready)
				case "canceled":
					cancel()
				case "deleted":
					fw.Delete(ready)
				}
				return true, fw, nil
			})
			var want error
			switch scenario {
			case "canceled":
				want = context.Canceled
			case "deadline":
				var deadlineCancel context.CancelFunc
				ctx, deadlineCancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer deadlineCancel()
				want = context.DeadlineExceeded
			case "deleted":
				want = ErrSandboxDeleted
			}
			if err := s.k8s.WaitForSandboxReady(ctx, "target", opts.Namespace); !errors.Is(err, want) {
				t.Fatalf("got %v, want %v", err, want)
			}
		})
	}
}
