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
	"testing"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	sandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"
	fakeagents "sigs.k8s.io/agent-sandbox/clients/k8s/clientset/versioned/fake"
)

func TestResolvePodName(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		want        string
	}{
		{"falls back to sandbox name", nil, "sb-1"},
		{"uses pod-name annotation", map[string]string{sandbox.PodNameAnnotation: "custom-pod"}, "custom-pod"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := fakeagents.NewSimpleClientset()
			cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning)
			cr.Annotations = tt.annotations
			seedSandbox(t, cs, cr)
			got, err := resolvePodName(context.Background(), cs.AgentsV1beta1(), "default", "sb-1")
			if err != nil {
				t.Fatalf("resolvePodName: %v", err)
			}
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestResolveNameHash(t *testing.T) {
	tests := []struct {
		name     string
		selector string
		want     string
		wantErr  bool
	}{
		{"single requirement", "agents.x-k8s.io/sandbox-name-hash=abc123", "abc123", false},
		{"among requirements", "app=x,agents.x-k8s.io/sandbox-name-hash=abc123", "abc123", false},
		{"absent", "app=x", "", true},
		{"empty selector", "", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := fakeagents.NewSimpleClientset()
			cr := newCR(sandboxv1beta1.SandboxOperatingModeRunning)
			cr.Status.LabelSelector = tt.selector
			seedSandbox(t, cs, cr)
			got, err := resolveNameHash(context.Background(), cs.AgentsV1beta1(), "default", "sb-1")
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error for missing name hash")
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("got %q err=%v, want %q", got, err, tt.want)
			}
		})
	}
}

func TestResolvePodName_MissingSandbox(t *testing.T) {
	cs := fakeagents.NewSimpleClientset()
	_, err := resolvePodName(context.Background(), cs.AgentsV1beta1(), "default", "gone")
	if err == nil {
		t.Fatal("expected error for missing sandbox")
	}
}
