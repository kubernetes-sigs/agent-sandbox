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

package snapshots

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/client-go/rest"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"
)

func discoveryServer(t *testing.T, status int, body string) *rest.Config {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apis/podsnapshot.gke.io/v1" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return &rest.Config{Host: srv.URL}
}

const podSnapshotResources = `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"podsnapshot.gke.io/v1","resources":[{"name":"podsnapshots","kind":"PodSnapshot"},{"name":"podsnapshotmanualtriggers","kind":"PodSnapshotManualTrigger"}]}`

func TestCheckCRD(t *testing.T) {
	ctx := context.Background()
	if err := checkCRD(ctx, discoveryServer(t, 200, podSnapshotResources)); err != nil {
		t.Fatalf("installed CRD: %v", err)
	}
	err := checkCRD(ctx, discoveryServer(t, 404, `{"kind":"Status","status":"Failure","code":404}`))
	if !errors.Is(err, ErrCRDNotInstalled) {
		t.Fatalf("404: err = %v, want ErrCRDNotInstalled", err)
	}
	err = checkCRD(ctx, discoveryServer(t, 403, `{"kind":"Status","status":"Failure","code":403}`))
	if !errors.Is(err, ErrCRDNotInstalled) {
		t.Fatalf("403: err = %v, want ErrCRDNotInstalled", err)
	}
	err = checkCRD(ctx, discoveryServer(t, 200, `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"podsnapshot.gke.io/v1","resources":[]}`))
	if !errors.Is(err, ErrCRDNotInstalled) {
		t.Fatalf("empty group: err = %v, want ErrCRDNotInstalled", err)
	}
}

func TestNewClient_MissingCRD(t *testing.T) {
	h := &sandbox.K8sHelper{RestConfig: discoveryServer(t, 404, `{"kind":"Status","status":"Failure","code":404}`), Log: logr.Discard()}
	_, err := NewClient(context.Background(), sandbox.Options{Namespace: "default", K8sHelper: h, Quiet: true})
	if !errors.Is(err, ErrCRDNotInstalled) {
		t.Fatalf("err = %v, want ErrCRDNotInstalled", err)
	}
}

func TestClient_CreateSandbox(t *testing.T) {
	// Reuse the opened-sandbox fakes by constructing the Client over the
	// same helper the harness builds.
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	_, _, _, _, h := newOpenedSandbox(t, cr)
	h.RestConfig = discoveryServer(t, 200, podSnapshotResources)
	c, err := NewClient(context.Background(), sandbox.Options{
		Namespace: "default", WarmPoolName: "pool-test",
		APIURL: "http://localhost:9999", SandboxReadyTimeout: 5 * time.Second,
		Quiet: true, K8sHelper: h,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	w, err := c.CreateSandbox(context.Background(), "pool-test", "default")
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if w.Snapshots() == nil || w.SandboxName() != "sb-1" {
		t.Fatalf("wrapper not wired: name=%q snapshots=%v", w.SandboxName(), w.Snapshots())
	}
	if err := w.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestNewClient_NilRestConfig(t *testing.T) {
	h := &sandbox.K8sHelper{Log: logr.Discard()}
	_, err := NewClient(context.Background(), sandbox.Options{Namespace: "default", K8sHelper: h, Quiet: true})
	if err == nil {
		t.Fatal("expected error for nil RestConfig")
	}
}

func TestClient_GetSandbox_ReusesWrapper(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	_, _, _, _, h := newOpenedSandbox(t, cr)
	h.RestConfig = discoveryServer(t, 200, podSnapshotResources)
	c, err := NewClient(context.Background(), sandbox.Options{
		Namespace: "default", WarmPoolName: "pool-test",
		APIURL: "http://localhost:9999", SandboxReadyTimeout: 5 * time.Second,
		Quiet: true, K8sHelper: h,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	w, err := c.CreateSandbox(context.Background(), "pool-test", "default")
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	defer func() { _ = w.Close(context.Background()) }()

	again, err := c.GetSandbox(context.Background(), w.ClaimName(), "default")
	if err != nil {
		t.Fatalf("GetSandbox: %v", err)
	}
	if again.Snapshots() != w.Snapshots() {
		t.Fatal("reattachment to the same claim/sandbox UIDs must share the Engine (trigger tracking)")
	}
	if again.lifecycleMu != w.lifecycleMu {
		t.Fatal("wrappers sharing an engine must share the lifecycle lock")
	}
}

func TestClient_CloseEvictsWrapper(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	_, _, _, _, h := newOpenedSandbox(t, cr)
	h.RestConfig = discoveryServer(t, 200, podSnapshotResources)
	c, err := NewClient(context.Background(), sandbox.Options{
		Namespace: "default", WarmPoolName: "pool-test",
		APIURL: "http://localhost:9999", SandboxReadyTimeout: 5 * time.Second,
		Quiet: true, K8sHelper: h,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	w, err := c.CreateSandbox(context.Background(), "pool-test", "default")
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if err := w.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	c.mu.Lock()
	n := len(c.wrappers)
	c.mu.Unlock()
	if n != 0 {
		t.Fatalf("closed wrapper must be evicted, %d entries remain", n)
	}
}

func TestClient_DeleteSandboxEvictsWrapper(t *testing.T) {
	cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning, readyCond())
	cr.Status.LabelSelector = "agents.x-k8s.io/sandbox-name-hash=hash-1"
	_, _, _, _, h := newOpenedSandbox(t, cr)
	h.RestConfig = discoveryServer(t, 200, podSnapshotResources)
	c, err := NewClient(context.Background(), sandbox.Options{
		Namespace: "default", WarmPoolName: "pool-test",
		APIURL: "http://localhost:9999", SandboxReadyTimeout: 5 * time.Second,
		Quiet: true, K8sHelper: h,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	w, err := c.CreateSandbox(context.Background(), "pool-test", "default")
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if err := c.DeleteSandbox(context.Background(), w.ClaimName(), "default"); err != nil {
		t.Fatalf("DeleteSandbox: %v", err)
	}
	c.mu.Lock()
	n := len(c.wrappers)
	c.mu.Unlock()
	if n != 0 {
		t.Fatalf("deleted claim's wrapper must be evicted, %d entries remain", n)
	}
}
