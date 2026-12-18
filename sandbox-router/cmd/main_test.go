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

package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"

	"sigs.k8s.io/agent-sandbox/sandbox-router/config"
)

// TestLoadOptionalConfig pins the optional-ConfigMap contract: a missing file
// is tolerated so the router runs on its defaults, while a present but broken
// file still fails startup.
func TestLoadOptionalConfig(t *testing.T) {
	cfg := config.Defaults()
	flagSet := flag.NewFlagSet("test", flag.ContinueOnError)
	flagSet.SetOutput(&strings.Builder{})
	config.RegisterFlags(flagSet, &cfg, func(string) (string, bool) { return "", false })

	// Missing file: reported as missing, not an error.
	_, missing, err := loadOptionalConfig("/no/such/file.yaml", flagSet, nil)
	if err != nil {
		t.Fatalf("missing file should not error, got: %v", err)
	}
	if !missing {
		t.Fatal("missing file should report missing=true")
	}

	path := filepath.Join(t.TempDir(), "config.yaml")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
	}

	// Present file: applied and not reported missing.
	write("cluster-domain: prod.local\n")
	changes, missing, err := loadOptionalConfig(path, flagSet, nil)
	if err != nil || missing {
		t.Fatalf("present file: missing=%v err=%v", missing, err)
	}
	if len(changes) != 1 || changes[0].Key != "cluster-domain" {
		t.Fatalf("changes = %v, want one cluster-domain entry", changes)
	}

	// Present but invalid file: an error, never silently ignored.
	write("bogus-key: x\n")
	if _, _, err := loadOptionalConfig(path, flagSet, nil); err == nil {
		t.Fatal("invalid file should error")
	}
}

// TestSplitChanges pins how the startup line separates the settings the file
// applied from the ones a command-line flag overrides.
func TestSplitChanges(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.StringVar(new(string), "x", "", "")
	fs.StringVar(new(string), "y", "", "")
	if err := fs.Set("x", "1"); err != nil {
		t.Fatalf("set x: %v", err)
	}

	changes := []config.Change{
		{Key: "x", Old: "0", New: "2"},
		{Key: "y", Old: "1", New: "3"},
	}
	applied, overridden := splitChanges(changes, map[string]bool{"x": true}, fs)
	if len(applied) != 1 || applied[0] != "y: 1 -> 3" {
		t.Fatalf("applied = %v", applied)
	}
	if len(overridden) != 1 || overridden[0] != "x: 2 overridden by CLI (1)" {
		t.Fatalf("overridden = %v", overridden)
	}
}

// freeAddr returns a loopback address with a port nothing is listening on.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// TestRun_HealthzAnswersDuringSlowCacheSync pins the fix: while the initial
// pod LIST is still pending, /healthz must return 200 (so the kubelet does not
// restart the pod) and /readyz must return 503.
func TestRun_HealthzAnswersDuringSlowCacheSync(t *testing.T) {
	release := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		http.Error(w, "slow", http.StatusInternalServerError)
	}))
	defer api.Close()
	// Registered after api.Close, so it runs first: unblocks the pending LIST
	// so run() returns before the test server shuts down.
	defer close(release)

	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	kc := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: %s
contexts:
- name: test
  context:
    cluster: test
    user: test
current-context: test
users:
- name: test
  user:
    token: test
`, api.URL)
	if err := os.WriteFile(kubeconfig, []byte(kc), 0o600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}

	probeAddr := freeAddr(t)
	cfg := config.Defaults()
	cfg.HTTPAddr = freeAddr(t)
	cfg.MetricsAddr = freeAddr(t)
	cfg.HTTPSAddr = ""
	cfg.ProbeAddr = probeAddr
	cfg.CacheEnabled = true
	cfg.CacheNamespace = "default"
	cfg.Kubeconfig = kubeconfig

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := run(ctx, &cfg, logr.Discard()); err != nil {
			t.Logf("run returned: %v", err)
		}
	}()
	// Cancel run and wait for it to exit, even when an assertion fails, so
	// the informer and probe listener do not outlive the test.
	t.Cleanup(func() {
		cancel()
		<-done
	})

	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	get := func(path string) (int, error) {
		resp, err := client.Get("http://" + probeAddr + path)
		if err != nil {
			return 0, err
		}
		resp.Body.Close()
		return resp.StatusCode, nil
	}

	// Wait for the probe listener to come up, then check both probes while
	// the sync is still blocked.
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case <-done:
			t.Fatalf("run() returned before the probes were checked")
		default:
		}
		code, err := get("/healthz")
		if err == nil {
			if code != http.StatusOK {
				t.Fatalf("healthz during sync: got %d want 200", code)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("probe listener never came up: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	code, err := get("/readyz")
	if err != nil {
		t.Fatalf("readyz get: %v", err)
	}
	if code != http.StatusServiceUnavailable {
		t.Fatalf("readyz during sync: got %d want 503", code)
	}
}
