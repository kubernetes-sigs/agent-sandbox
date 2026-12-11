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

// Command snapshots demonstrates the GKE Pod Snapshots extension: create a
// sandbox, snapshot it, suspend, resume from the latest snapshot, and
// restore a specific snapshot. Requires a GKE cluster with the Pod Snapshot
// Controller; see clients/go/gkeextensions/snapshots/README.md.
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"sigs.k8s.io/agent-sandbox/clients/go/gkeextensions/snapshots"
	sandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

// run returns errors instead of calling log.Fatal so the deferred Close
// executes on failure too.
func run() error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	client, err := snapshots.NewClient(ctx, sandbox.Options{Namespace: "sandbox-test"})
	if err != nil {
		return fmt.Errorf("snapshots client: %w", err)
	}

	sb, err := client.CreateSandbox(ctx, "python-counter-pool", "sandbox-test")
	if err != nil {
		return fmt.Errorf("create sandbox: %w", err)
	}
	defer func() {
		if err := sb.Close(context.Background()); err != nil {
			log.Printf("close: %v", err)
		}
	}()

	snap, err := sb.Snapshots().Create(ctx, "my-first-snapshot")
	if err != nil {
		return fmt.Errorf("snapshot: %w", err)
	}
	fmt.Printf("snapshot created: %s\n", snap.UID)

	if err := sb.Suspend(ctx); err != nil {
		return fmt.Errorf("suspend: %w", err)
	}
	fmt.Println("sandbox suspended (snapshot taken first)")

	res, err := sb.Resume(ctx)
	if err != nil {
		return fmt.Errorf("resume: %w", err)
	}
	fmt.Printf("resumed: restored=%v snapshot=%s\n", res.RestoredFromSnapshot, res.SnapshotUID)

	if err := sb.Suspend(ctx, snapshots.WithoutSnapshot()); err != nil {
		return fmt.Errorf("suspend without snapshot: %w", err)
	}
	res, err = sb.Restore(ctx, snap.UID)
	if err != nil {
		return fmt.Errorf("restore: %w", err)
	}
	fmt.Printf("restored from %s\n", res.SnapshotUID)

	if _, err := sb.Snapshots().DeleteAll(ctx, nil); err != nil {
		log.Printf("delete snapshots: %v", err)
	}
	return nil
}
