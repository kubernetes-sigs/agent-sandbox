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

package controllers

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
)

// eventAfterListClient models an informer that delivers the add event of the
// controller's own create in the window between a reconcile's cached List and
// its expectations check: the List does not yet show the new Sandbox, and the
// watch handler (warmPoolSandboxEventHandler.Create) runs right after the List
// returns, lowering the creation expectation.
type eventAfterListClient struct {
	client.WithWatch

	mu      sync.Mutex
	creates int
	// pending are creates whose add event has not been delivered yet.
	pending []*sandboxv1beta1.Sandbox
	onAdd   func(*sandboxv1beta1.Sandbox)
}

func (c *eventAfterListClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if err := c.WithWatch.Create(ctx, obj, opts...); err != nil {
		return err
	}
	if sb, ok := obj.(*sandboxv1beta1.Sandbox); ok {
		c.mu.Lock()
		c.creates++
		c.pending = append(c.pending, sb.DeepCopy())
		c.mu.Unlock()
	}
	return nil
}

func (c *eventAfterListClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.WithWatch.List(ctx, list, opts...); err != nil {
		return err
	}
	sl, ok := list.(*sandboxv1beta1.SandboxList)
	if !ok {
		return nil
	}
	c.mu.Lock()
	delivered := c.pending
	c.pending = nil
	c.mu.Unlock()
	// The List snapshot predates the add events...
	hidden := map[string]bool{}
	for _, sb := range delivered {
		hidden[sb.Name] = true
	}
	kept := sl.Items[:0]
	for _, item := range sl.Items {
		if !hidden[item.Name] {
			kept = append(kept, item)
		}
	}
	sl.Items = kept
	// ...which the informer delivers just after it, before the gate.
	for _, sb := range delivered {
		c.onAdd(sb)
	}
	return nil
}

func (c *eventAfterListClient) createCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.creates
}

// A replacement member created by one reconcile is created again by the next
// when its add event lands between that reconcile's List and its
// TryExpectCreations: the List is stale but the gate already reads satisfied.
// The pool then deletes the excess member it just made. Seen on a live
// cluster, after a template edit under the Recreate strategy, as "Created new
// pool sandbox" twice 46 ms apart at desired=1, current=0, followed by
// "Deleting excess sandboxes".
func TestReconcilePool_AddEventBetweenListAndGateDoesNotDuplicateCreate(t *testing.T) {
	const replicas = int32(1)
	warmPool, template := newOverCreationFixture(replicas)
	scheme := newTestScheme()
	c := &eventAfterListClient{WithWatch: newFakeClient(scheme, template, warmPool)}
	r := SandboxWarmPoolReconciler{Client: c, Scheme: scheme, MaxBatchSize: sandboxCreateDeleteMaxBatchSize}
	h := &warmPoolSandboxEventHandler{EventHandler: handler.Funcs{}, expectations: r.exp()}
	c.onAdd = func(sb *sandboxv1beta1.Sandbox) {
		h.Create(context.Background(), event.CreateEvent{Object: sb}, nil)
	}
	ctx := context.Background()

	// Pass 1: empty pool, one create.
	_, err := r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.Equal(t, 1, c.createCount())

	// Pass 2: re-enqueued (e.g. by the template or status write) before the
	// add event; its List misses the new member, the event lands, the gate opens.
	_, err = r.reconcilePool(ctx, warmPool)
	require.NoError(t, err)
	require.Equal(t, int(replicas), c.createCount(),
		"a pass whose List predates the add event must not create again")
}
