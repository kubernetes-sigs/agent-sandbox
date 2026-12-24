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
	"sync"
	"time"
)

// SandboxKey uniquely identifies a sandbox in the queue.
type SandboxKey struct {
	Namespace       string
	Name            string
	ResourceVersion uint64
	NodeName        string
	TemplateRefHash string
	TemplateHash    string
	Ready           bool
	ReadySince      time.Time
}

// SandboxQueue defines the interface for managing a thread-safe,
// highly concurrent queue of adoptable warm pool sandboxes.
type SandboxQueue interface {
	Add(namespacedWarmPoolName string, item SandboxKey)
	UpdateIfPresent(namespacedWarmPoolName string, item SandboxKey)
	Get(namespacedWarmPoolName string) (SandboxKey, bool)
	GetWithStrategy(namespacedWarmPoolName string, pick func([]SandboxKey) (SandboxKey, bool)) (SandboxKey, bool)
	RemoveQueue(namespacedWarmPoolName string)
	RemoveItem(namespacedWarmPoolName string, item SandboxKey)
}

// SimpleSandboxQueue implements SandboxQueue using simple synchronized slices.
type SimpleSandboxQueue struct {
	// queues is a thread-safe dictionary from warm pool name to a synchronizedQueue
	queues sync.Map
}

// NewSimpleSandboxQueue initializes a new SimpleSandboxQueue.
func NewSimpleSandboxQueue() *SimpleSandboxQueue {
	return &SimpleSandboxQueue{}
}

// Add pushes an item to the specific warm pool's queue.
func (s *SimpleSandboxQueue) Add(namespacedWarmPoolName string, item SandboxKey) {
	q, _ := s.queues.LoadOrStore(namespacedWarmPoolName, newSynchronizedQueue())
	q.(*synchronizedQueue).Push(item)
}

// UpdateIfPresent updates metadata on an already-queued item without re-inserting
// items that were popped for adoption.
func (s *SimpleSandboxQueue) UpdateIfPresent(namespacedWarmPoolName string, item SandboxKey) {
	if q, ok := s.queues.Load(namespacedWarmPoolName); ok {
		q.(*synchronizedQueue).UpdateIfPresent(item)
	}
}

// Get pops an item from the specific warm pool's queue.
func (s *SimpleSandboxQueue) Get(namespacedWarmPoolName string) (SandboxKey, bool) {
	q, ok := s.queues.Load(namespacedWarmPoolName)
	if !ok {
		return SandboxKey{}, false
	}
	return q.(*synchronizedQueue).Pop()
}

// GetWithStrategy pops an item from the specific warm pool's queue using a custom strategy.
func (s *SimpleSandboxQueue) GetWithStrategy(namespacedWarmPoolName string, pick func([]SandboxKey) (SandboxKey, bool)) (SandboxKey, bool) {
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

	uniqueID := key.Namespace + "/" + key.Name
	if _, exists := q.set[uniqueID]; !exists {
		return
	}

	delete(q.set, uniqueID)

	for i, k := range q.items {
		if k.Namespace == key.Namespace && k.Name == key.Name {
			// Shift left and clear the tail slot so removed keys don't linger.
			// Same pattern as Pop()
			last := len(q.items) - 1
			copy(q.items[i:], q.items[i+1:])
			q.items[last] = SandboxKey{}
			q.items = q.items[:last]
			break
		}
	}
}

// We should remove the queue from the sync.Map when the corresponding
// SandboxWarmPool is deleted to prevent memory leaks.
type synchronizedQueue struct {
	mu    sync.Mutex
	items []SandboxKey
	set   map[string]struct{} // Used for O(1) deduplication by namespace/name
}

func newSynchronizedQueue() *synchronizedQueue {
	return &synchronizedQueue{
		items: make([]SandboxKey, 0),
		set:   make(map[string]struct{}),
	}
}

// Push adds an item to the queue if it isn't already present.
func (q *synchronizedQueue) Push(key SandboxKey) {
	q.mu.Lock()
	defer q.mu.Unlock()
	uniqueID := key.Namespace + "/" + key.Name
	if _, exists := q.set[uniqueID]; !exists {
		q.set[uniqueID] = struct{}{}
		q.items = append(q.items, key)
	} else {
		// Key already exists. Update placement, readiness, and template hash
		// metadata unless the incoming snapshot has a strictly older
		// ResourceVersion than what is already queued.
		q.updateLocked(key)
	}
}

// UpdateIfPresent updates an existing queued item in place without inserting
// absent items.
func (q *synchronizedQueue) UpdateIfPresent(key SandboxKey) {
	q.mu.Lock()
	defer q.mu.Unlock()
	uniqueID := key.Namespace + "/" + key.Name
	if _, exists := q.set[uniqueID]; !exists {
		return
	}
	q.updateLocked(key)
}

func (q *synchronizedQueue) updateLocked(key SandboxKey) {
	for i := range q.items {
		if q.items[i].Namespace == key.Namespace && q.items[i].Name == key.Name {
			if key.ResourceVersion != 0 && q.items[i].ResourceVersion != 0 && key.ResourceVersion < q.items[i].ResourceVersion {
				break
			}
			if key.ResourceVersion != 0 {
				q.items[i].ResourceVersion = key.ResourceVersion
			}
			q.items[i].NodeName = key.NodeName
			q.items[i].TemplateRefHash = key.TemplateRefHash
			q.items[i].TemplateHash = key.TemplateHash
			q.items[i].Ready = key.Ready
			q.items[i].ReadySince = key.ReadySince
			break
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

	// Grab the first item
	item := q.items[0]

	// This removes the pointer references so the Garbage Collector
	// can free the strings in memory!
	q.items[0] = SandboxKey{}

	// Remove it from slice and set
	q.items = q.items[1:]
	delete(q.set, item.Namespace+"/"+item.Name)

	return item, true
}

// PopWithStrategy applies the strategy function to pick an item from the queue,
// removes it thread-safely, and returns it.
func (q *synchronizedQueue) PopWithStrategy(pick func([]SandboxKey) (SandboxKey, bool)) (SandboxKey, bool) {
	for {
		q.mu.Lock()
		if len(q.items) == 0 {
			q.mu.Unlock()
			return SandboxKey{}, false
		}

		// Snapshot the queue items
		snapshot := make([]SandboxKey, len(q.items))
		copy(snapshot, q.items)
		q.mu.Unlock()

		key, ok := pick(snapshot)
		if !ok {
			return SandboxKey{}, false
		}

		q.mu.Lock()
		uniqueID := key.Namespace + "/" + key.Name
		// Verify the key is still present in the queue
		if _, exists := q.set[uniqueID]; !exists {
			// The picked key was concurrently popped by another goroutine.
			// Unlock and retry snapshot and pick.
			q.mu.Unlock()
			continue
		}

		// Find the picked key in q.items and remove it
		for i, k := range q.items {
			if k.Namespace == key.Namespace && k.Name == key.Name {
				// Shift left and clear the tail slot
				last := len(q.items) - 1
				copy(q.items[i:], q.items[i+1:])
				q.items[last] = SandboxKey{}
				q.items = q.items[:last]
				break
			}
		}
		delete(q.set, uniqueID)
		q.mu.Unlock()

		return key, true
	}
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
