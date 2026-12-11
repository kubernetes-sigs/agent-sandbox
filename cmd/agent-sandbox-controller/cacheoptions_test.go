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
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/cache"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
)

// assertStripsManagedFields runs the configured DefaultTransform against an
// object carrying managedFields and asserts they come out cleared — presence
// of SOME transform is not enough, it must be the managedFields strip.
func assertStripsManagedFields(t *testing.T, opts cache.Options) {
	t.Helper()
	if opts.DefaultTransform == nil {
		t.Fatal("DefaultTransform (managedFields strip) not set")
	}
	in := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: "cm",
		ManagedFields: []metav1.ManagedFieldsEntry{{
			Manager: "kubelet", Operation: metav1.ManagedFieldsOperationApply,
		}},
	}}
	out, err := opts.DefaultTransform(in)
	if err != nil {
		t.Fatalf("DefaultTransform: %v", err)
	}
	cm, ok := out.(*corev1.ConfigMap)
	if !ok {
		t.Fatalf("DefaultTransform returned %T, want *corev1.ConfigMap", out)
	}
	if len(cm.GetManagedFields()) != 0 {
		t.Errorf("DefaultTransform left %d managedFields entries, want 0", len(cm.GetManagedFields()))
	}
}

// entriesByType splits the ByObject map into the per-type entries, failing on
// duplicates: ByObject is keyed by pointer, so an accidental second
// &corev1.Pod{} key would silently produce two Pod configurations.
func entriesByType(t *testing.T, opts cache.Options) (pod, svc *cache.ByObject) {
	t.Helper()
	for obj, entry := range opts.ByObject {
		e := entry
		switch obj.(type) {
		case *corev1.Pod:
			if pod != nil {
				t.Fatal("duplicate *corev1.Pod entries in ByObject")
			}
			pod = &e
		case *corev1.Service:
			if svc != nil {
				t.Fatal("duplicate *corev1.Service entries in ByObject")
			}
			svc = &e
		default:
			t.Fatalf("unexpected ByObject key type %T", obj)
		}
	}
	return pod, svc
}

func TestBuildCacheOptionsUnscoped(t *testing.T) {
	opts, err := buildCacheOptions(false, nil)
	if err != nil {
		t.Fatalf("buildCacheOptions(false, nil): %v", err)
	}
	assertStripsManagedFields(t, opts)
	pod, svc := entriesByType(t, opts)
	if pod == nil {
		t.Fatal("no Pod entry in ByObject")
	}
	if pod.Transform == nil {
		t.Error("Pod entry lost PodCacheTransform")
	}
	if pod.Label != nil {
		t.Errorf("Pod cache unexpectedly label-scoped without the flag: %v", pod.Label)
	}
	if svc != nil {
		t.Errorf("Service entry present without the flag: %+v", svc)
	}
}

func TestBuildCacheOptionsWatchNamespaces(t *testing.T) {
	namespaces := []string{"team-a", "team-b"}
	opts, err := buildCacheOptions(false, namespaces)
	if err != nil {
		t.Fatalf("buildCacheOptions(false, %v): %v", namespaces, err)
	}
	assertStripsManagedFields(t, opts)
	if opts.DefaultNamespaces == nil {
		t.Fatal("DefaultNamespaces not set")
	}
	if len(opts.DefaultNamespaces) != 2 {
		t.Fatalf("DefaultNamespaces has %d entries, want 2", len(opts.DefaultNamespaces))
	}
	for _, ns := range namespaces {
		if _, ok := opts.DefaultNamespaces[ns]; !ok {
			t.Errorf("DefaultNamespaces missing entry for %q", ns)
		}
	}
}

func TestBuildCacheOptionsWatchNamespacesEmpty(t *testing.T) {
	opts, err := buildCacheOptions(false, nil)
	if err != nil {
		t.Fatalf("buildCacheOptions(false, nil): %v", err)
	}
	if opts.DefaultNamespaces != nil {
		t.Errorf("DefaultNamespaces should be nil when no namespaces specified, got %v", opts.DefaultNamespaces)
	}
}

func TestParseWatchNamespaces(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    []string
		wantErr bool
	}{
		{name: "empty string", raw: "", want: nil},
		{name: "single namespace", raw: "default", want: []string{"default"}},
		{name: "multiple namespaces", raw: "team-a,team-b", want: []string{"team-a", "team-b"}},
		{name: "whitespace trimmed", raw: " team-a , team-b ", want: []string{"team-a", "team-b"}},
		{name: "trailing comma", raw: "ns1,", want: []string{"ns1"}},
		{name: "comma only", raw: ",", wantErr: true},
		{name: "multiple commas", raw: ",,,", wantErr: true},
		{name: "whitespace only", raw: "   ", wantErr: true},
		{name: "commas and whitespace", raw: " , , ", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("WATCH_NAMESPACE", "")
			got, err := parseWatchNamespaces(tt.raw)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseWatchNamespaces(%q) = %v, nil; want error", tt.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseWatchNamespaces(%q): unexpected error: %v", tt.raw, err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("parseWatchNamespaces(%q) = %v, want %v", tt.raw, got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("parseWatchNamespaces(%q)[%d] = %q, want %q", tt.raw, i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestParseWatchNamespacesEnvFallback(t *testing.T) {
	t.Run("empty flag uses env var", func(t *testing.T) {
		t.Setenv("WATCH_NAMESPACE", "env-a,env-b")
		got, err := parseWatchNamespaces("")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []string{"env-a", "env-b"}
		if len(got) != len(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("[%d] = %q, want %q", i, got[i], want[i])
			}
		}
	})
	t.Run("flag takes precedence over env", func(t *testing.T) {
		t.Setenv("WATCH_NAMESPACE", "env-ns")
		got, err := parseWatchNamespaces("flag-ns")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != 1 || got[0] != "flag-ns" {
			t.Fatalf("got %v, want [flag-ns]", got)
		}
	})
	t.Run("env whitespace only is error", func(t *testing.T) {
		t.Setenv("WATCH_NAMESPACE", "  ")
		_, err := parseWatchNamespaces("")
		if err == nil {
			t.Fatal("expected error for whitespace-only env var")
		}
	})
	t.Run("neither flag nor env returns nil", func(t *testing.T) {
		t.Setenv("WATCH_NAMESPACE", "")
		got, err := parseWatchNamespaces("")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != nil {
			t.Fatalf("got %v, want nil", got)
		}
	})
}

func TestBuildCacheOptionsCombinedWatchNamespacesAndLabelSelector(t *testing.T) {
	namespaces := []string{"team-a", "team-b"}
	opts, err := buildCacheOptions(true, namespaces)
	if err != nil {
		t.Fatalf("buildCacheOptions(true, %v): %v", namespaces, err)
	}
	assertStripsManagedFields(t, opts)

	if opts.DefaultNamespaces == nil {
		t.Fatal("DefaultNamespaces not set")
	}
	if len(opts.DefaultNamespaces) != 2 {
		t.Fatalf("DefaultNamespaces has %d entries, want 2", len(opts.DefaultNamespaces))
	}
	for _, ns := range namespaces {
		if _, ok := opts.DefaultNamespaces[ns]; !ok {
			t.Errorf("DefaultNamespaces missing entry for %q", ns)
		}
	}

	pod, svc := entriesByType(t, opts)
	if pod == nil {
		t.Fatal("no Pod entry in ByObject")
	}
	if pod.Transform == nil {
		t.Error("Pod entry lost PodCacheTransform")
	}
	if svc == nil {
		t.Fatal("no Service entry in ByObject with the label-selector flag enabled")
	}
	want := sandboxv1beta1.SandboxNameHashLabel
	for name, entry := range map[string]*cache.ByObject{"Pod": pod, "Service": svc} {
		if entry.Label == nil {
			t.Errorf("%s cache not label-scoped", name)
			continue
		}
		if got := entry.Label.String(); got != want {
			t.Errorf("%s cache selector = %q, want %q", name, got, want)
		}
	}
}

func TestBuildCacheOptionsScopedToTrackingLabel(t *testing.T) {
	opts, err := buildCacheOptions(true, nil)
	if err != nil {
		t.Fatalf("buildCacheOptions(true, nil): %v", err)
	}
	assertStripsManagedFields(t, opts)
	pod, svc := entriesByType(t, opts)
	if pod == nil {
		t.Fatal("no Pod entry in ByObject")
	}
	if pod.Transform == nil {
		t.Error("scoping the Pod cache must retain PodCacheTransform")
	}
	if svc == nil {
		t.Fatal("no Service entry in ByObject with the flag enabled")
	}
	want := sandboxv1beta1.SandboxNameHashLabel // selector: label exists
	for name, entry := range map[string]*cache.ByObject{"Pod": pod, "Service": svc} {
		if entry.Label == nil {
			t.Errorf("%s cache not label-scoped", name)
			continue
		}
		if got := entry.Label.String(); got != want {
			t.Errorf("%s cache selector = %q, want %q", name, got, want)
		}
	}
}
