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
	"os"
	"testing"
	"time"

	sandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"
)

// TestIntegrationSnapshotLifecycle exercises the extension against a real
// GKE cluster with the Pod Snapshot Controller. It is skipped unless
// INTEGRATION_TEST=1; see README.md for cluster prerequisites.
func TestIntegrationSnapshotLifecycle(t *testing.T) {
	if os.Getenv("INTEGRATION_TEST") != "1" {
		t.Skip("set INTEGRATION_TEST=1 to run against a GKE cluster")
	}
	warmPool := os.Getenv("SNAPSHOT_WARMPOOL")
	namespace := os.Getenv("SNAPSHOT_NAMESPACE")
	if warmPool == "" || namespace == "" {
		t.Fatal("set SNAPSHOT_WARMPOOL and SNAPSHOT_NAMESPACE")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	client, err := NewClient(ctx, sandbox.Options{Namespace: namespace})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// Phase 1: manual snapshots, suspend/resume, list, delete.
	sb, err := client.CreateSandbox(ctx, warmPool, namespace)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	// Best-effort cleanup even when a later step fails. Close tolerates a
	// second call, so the explicit Close below stays safe.
	defer func() {
		if _, err := sb.Snapshots().DeleteAll(context.Background(), nil); err != nil {
			t.Logf("cleanup phase 1 snapshots: %v", err)
		}
		if err := sb.Close(context.Background()); err != nil {
			t.Logf("close phase 1: %v", err)
		}
	}()
	snap1, err := sb.Snapshots().Create(ctx, "test-snapshot-10")
	if err != nil {
		t.Fatalf("Create snap1: %v", err)
	}
	snap2, err := sb.Snapshots().Create(ctx, "test-snapshot-20")
	if err != nil {
		t.Fatalf("Create snap2: %v", err)
	}
	if err := sb.Suspend(ctx); err != nil {
		t.Fatalf("Suspend: %v", err)
	}
	res, err := sb.Resume(ctx)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if !res.RestoredFromSnapshot {
		t.Fatal("resume did not restore from a snapshot")
	}
	snaps, err := sb.Snapshots().List(ctx, nil)
	if err != nil || len(snaps) < 2 {
		t.Fatalf("List: %d snapshots err=%v, want >= 2", len(snaps), err)
	}
	found := make(map[string]bool, len(snaps))
	for _, s := range snaps {
		found[s.UID] = true
	}
	if !found[snap1.UID] || !found[snap2.UID] {
		t.Fatalf("List missing created snapshots: want %s and %s, got %v", snap1.UID, snap2.UID, snaps)
	}
	if err := sb.Snapshots().Delete(ctx, snap1.UID); err != nil {
		t.Fatalf("Delete snap1: %v", err)
	}
	if _, err := sb.Snapshots().DeleteAll(ctx, nil); err != nil {
		t.Fatalf("DeleteAll: %v", err)
	}
	if err := sb.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Phase 2: a fresh sandbox suspends with a snapshot and resumes from it.
	sb2, err := client.CreateSandbox(ctx, warmPool, namespace)
	if err != nil {
		t.Fatalf("CreateSandbox phase 2: %v", err)
	}
	defer func() {
		if _, err := sb2.Snapshots().DeleteAll(context.Background(), nil); err != nil {
			t.Logf("cleanup snapshots: %v", err)
		}
		if err := sb2.Close(context.Background()); err != nil {
			t.Logf("close phase 2: %v", err)
		}
	}()
	if err := sb2.Suspend(ctx); err != nil {
		t.Fatalf("Suspend phase 2: %v", err)
	}
	res2, err := sb2.Resume(ctx)
	if err != nil {
		t.Fatalf("Resume phase 2: %v", err)
	}
	if !res2.RestoredFromSnapshot {
		t.Fatal("phase 2 resume did not restore from its own snapshot")
	}
}
