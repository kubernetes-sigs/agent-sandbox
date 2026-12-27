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

package queue

import (
	"slices"
	"sync"
)

// SandboxKey uniquely identifies a sandbox in the queue.
type SandboxKey struct {
	Namespace string
	Name      string
	NodeName  string
}

// sandboxID uniquely identifies a sandbox within a queue without string
// concatenation allocations on map lookups.
type sandboxID struct {
	namespace string
	name      string
}

// SandboxQueue defines the interface for managing a thread-safe,
// highly concurrent queue of adoptable warm pool sandboxes.
type SandboxQueue interface {
	Add(namespacedWarmPoolName string, item SandboxKey)
	Get(namespacedWarmPoolName string) (SandboxKey, bool)
	// GetWithStrategy pops an item from the pool's queue selected by pick.
	// Implementations may invoke pick while holding the queue lock with a
	// read-only view of the queued items. The callback must be fast and purely
	// in-memory, and must not mutate elements, retain the slice, perform
	// blocking I/O, or re-enter the queue.
	GetWithStrategy(namespacedWarmPoolName string, pick func([]SandboxKey) (SandboxKey, bool)) (SandboxKey, bool)
	RemoveQueue(namespacedWarmPoolName string)
	RemoveItem(namespacedWarmPoolName string, item SandboxKey)
}

// SimpleSandboxQueue implements SandboxQueue using simple synchronized slices.
type SimpleSandboxQueue struct {
	// queues is a thread-safe dictionary from warm pool name to a synchronizedQueue.
	queues sync.Map
}

// NewSimpleSandboxQueue initializes a new SimpleSandboxQueue.
func NewSimpleSandboxQueue() *SimpleSandboxQueue {
	return &SimpleSandboxQueue{}
}

// Add pushes an item to the specific warm pool's queue.
func (s *SimpleSandboxQueue) Add(namespacedWarmPoolName string, item SandboxKey) {
	q, ok := s.queues.Load(namespacedWarmPoolName)
	if !ok {
		q, _ = s.queues.LoadOrStore(namespacedWarmPoolName, newSynchronizedQueue())
	}
	q.(*synchronizedQueue).Push(item)
}

// Get pops an item from the specific warm pool's queue.
func (s *SimpleSandboxQueue) Get(namespacedWarmPoolName string) (SandboxKey, bool) {
	q, ok := s.queues.Load(namespacedWarmPoolName)
	if !ok {
		return SandboxKey{}, false
	}
	return q.(*synchronizedQueue).Pop()
}

// GetWithStrategy pops an item from the specific warm pool's queue using a
// custom strategy. The callback runs while holding the pool's mutex with a
// read-only view of the queued items. It must be fast and purely in-memory,
// and must not mutate elements, retain the slice, perform blocking I/O, or
// re-enter the queue.
func (s *SimpleSandboxQueue) GetWithStrategy(namespacedWarmPoolName string, pick func([]SandboxKey) (SandboxKey, bool)) (SandboxKey, bool) {
	if pick == nil {
		return SandboxKey{}, false
	}
	q, ok := s.queues.Load(namespacedWarmPoolName)
	if !ok {
		return SandboxKey{}, false
	}
	return q.(*synchronizedQueue).PopWithStrategy(pick)
}

// RemoveItem deletes a specific sandbox from a warm pool's queue.
func (s *SimpleSandboxQueue) RemoveItem(namespacedWarmPoolName string, item SandboxKey) {
	if q, ok := s.queues.Load(namespacedWarmPoolName); ok {
		sq := q.(*synchronizedQueue)
		sq.Remove(item)
	}
}

// Remove scans the slice and deletes the item to prevent Ghost Pods.
func (q *synchronizedQueue) Remove(key SandboxKey) {
	q.mu.Lock()
	defer q.mu.Unlock()

	id := sandboxID{namespace: key.Namespace, name: key.Name}
	if _, exists := q.set[id]; !exists {
		return
	}

	delete(q.set, id)

	for i, k := range q.items {
		if k.Namespace == key.Namespace && k.Name == key.Name {
			// Shift left and clear the tail slot so removed keys don't linger.
			// Same pattern as Pop().
			last := len(q.items) - 1
			copy(q.items[i:], q.items[i+1:])
			q.items[last] = SandboxKey{}
			q.items = q.items[:last]
			if len(q.items) == 0 {
				q.items = nil
			}
			break
		}
	}
}

// We should remove the queue from the sync.Map when the corresponding
// SandboxWarmPool is deleted to prevent memory leaks.
type synchronizedQueue struct {
	mu    sync.Mutex
	items []SandboxKey
	set   map[sandboxID]struct{} // Used for O(1) deduplication by namespace/name.
}

func newSynchronizedQueue() *synchronizedQueue {
	return &synchronizedQueue{
		set: make(map[sandboxID]struct{}),
	}
}

// Push adds an item to the queue if it isn't already present.
func (q *synchronizedQueue) Push(key SandboxKey) {
	q.mu.Lock()
	defer q.mu.Unlock()
	id := sandboxID{namespace: key.Namespace, name: key.Name}
	if _, exists := q.set[id]; !exists {
		q.set[id] = struct{}{}
		q.items = append(q.items, key)
	} else {
		// Key already exists. Always update the NodeName to reflect latest placement state.
		for i := range q.items {
			if q.items[i].Namespace == key.Namespace && q.items[i].Name == key.Name {
				q.items[i].NodeName = key.NodeName
				break
			}
		}
	}
}

// Pop removes and returns the first item from the queue.
func (q *synchronizedQueue) Pop() (SandboxKey, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if len(q.items) == 0 {
		return SandboxKey{}, false
	}

	// Grab the first item.
	item := q.items[0]

	// Clear pointer references so the Garbage Collector can free the strings.
	q.items[0] = SandboxKey{}

	// Remove it from slice and set.
	q.items = q.items[1:]
	if len(q.items) == 0 {
		q.items = nil
	}
	delete(q.set, sandboxID{namespace: item.Namespace, name: item.Name})

	return item, true
}

// PopWithStrategy applies the strategy function to pick an item from the queue,
// removes it thread-safely, and returns it. The callback executes while holding
// the queue mutex with a capacity-capped read-only view of q.items. It must be
// fast and purely in-memory, and must not mutate elements, retain the slice,
// perform blocking I/O, or re-enter the queue.
func (q *synchronizedQueue) PopWithStrategy(pick func([]SandboxKey) (SandboxKey, bool)) (SandboxKey, bool) {
	if pick == nil {
		return SandboxKey{}, false
	}

	q.mu.Lock()
	defer q.mu.Unlock()

	if len(q.items) == 0 {
		return SandboxKey{}, false
	}

	// Pass a capacity-capped view so append inside pick cannot overwrite
	// backing storage, while avoiding a full-slice snapshot copy and
	// deterministic concurrent retry storms across workers.
	key, ok := pick(slices.Clip(q.items))
	if !ok {
		return SandboxKey{}, false
	}

	id := sandboxID{namespace: key.Namespace, name: key.Name}
	if _, exists := q.set[id]; !exists {
		return SandboxKey{}, false
	}

	delete(q.set, id)

	for i, k := range q.items {
		if k.Namespace == key.Namespace && k.Name == key.Name {
			removed := k
			last := len(q.items) - 1
			copy(q.items[i:], q.items[i+1:])
			q.items[last] = SandboxKey{}
			q.items = q.items[:last]
			if len(q.items) == 0 {
				q.items = nil
			}
			return removed, true
		}
	}

	return SandboxKey{}, false
}

// RemoveQueue completely deletes a warm pool's queue from the sync.Map
// to prevent memory leaks when SandboxTemplates or WarmPools are deleted.
func (s *SimpleSandboxQueue) RemoveQueue(namespacedWarmPoolName string) {
	s.queues.Delete(namespacedWarmPoolName)
}

// GetNamespacedWarmPoolName forms the namespace-aware index value to use as a key to a SimpleSandboxQueue type.
func GetNamespacedWarmPoolName(namespace, warmPoolName string) string {
	return namespace + "/" + warmPoolName
}
