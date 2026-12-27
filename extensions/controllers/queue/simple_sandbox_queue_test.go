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
	"fmt"
	"sync"
	"testing"
)

func TestSimpleSandboxQueue_BasicOperations(t *testing.T) {
	q := NewSimpleSandboxQueue()
	hash := "template-hash-1"

	key1 := SandboxKey{Namespace: "default", Name: "sb-1"}
	key2 := SandboxKey{Namespace: "default", Name: "sb-2"}

	// Test Add
	q.Add(hash, key1)
	q.Add(hash, key2)

	// Test Get (Should be FIFO)
	got1, ok1 := q.Get(hash)
	if !ok1 || got1 != key1 {
		t.Errorf("Expected %v, got %v (ok: %v)", key1, got1, ok1)
	}

	got2, ok2 := q.Get(hash)
	if !ok2 || got2 != key2 {
		t.Errorf("Expected %v, got %v (ok: %v)", key2, got2, ok2)
	}

	// Queue should now be empty
	_, ok3 := q.Get(hash)
	if ok3 {
		t.Errorf("Expected queue to be empty, but got an item")
	}
}

func TestSimpleSandboxQueue_RemoveItem_GhostPodFix(t *testing.T) {
	q := NewSimpleSandboxQueue()
	hash := "template-hash-1"

	key1 := SandboxKey{Namespace: "default", Name: "sb-1"}
	key2 := SandboxKey{Namespace: "default", Name: "sb-2"}
	key3 := SandboxKey{Namespace: "default", Name: "sb-3"}

	q.Add(hash, key1)
	q.Add(hash, key2)
	q.Add(hash, key3)

	// Simulate the Kubelet deleting the middle pod (Ghost Pod scenario)
	q.RemoveItem(hash, key2)

	// Ensure RemoveItem does not retain stale references in backing array tail.
	rawQueue, ok := q.queues.Load(hash)
	if !ok {
		t.Fatalf("Expected queue for %q to exist", hash)
	}
	sq := rawQueue.(*synchronizedQueue)
	if cap(sq.items) > len(sq.items) {
		backing := sq.items[:cap(sq.items)]
		for i := len(sq.items); i < len(backing); i++ {
			if backing[i] != (SandboxKey{}) {
				t.Errorf("Expected backing array slot %d to be cleared, found %+v", i, backing[i])
			}
		}
	}

	// First pop should still be key1
	got1, _ := q.Get(hash)
	if got1 != key1 {
		t.Errorf("Expected %v, got %v", key1, got1)
	}

	// Second pop should be key3! (key2 was successfully removed)
	got3, _ := q.Get(hash)
	if got3 != key3 {
		t.Errorf("Expected %v to skip deleted item and return %v, but got %v", hash, key3, got3)
	}

	// Queue should now be empty
	_, hasItem := q.Get(hash)
	if hasItem {
		t.Errorf("Expected queue to be empty after Ghost Pod removal")
	}
}

func TestSynchronizedQueue_Deduplication(t *testing.T) {
	q := newSynchronizedQueue()
	key := SandboxKey{Namespace: "default", Name: "duplicate-sb"}

	// Push the exact same pod 3 times
	q.Push(key)
	q.Push(key)
	q.Push(key)

	// Verify it only stored it once
	if len(q.items) != 1 {
		t.Errorf("Expected length 1 due to O(1) deduplication, got %d", len(q.items))
	}

	// Verify the set also only has 1 item
	if len(q.set) != 1 {
		t.Errorf("Expected set length 1, got %d", len(q.set))
	}
}

func TestSimpleSandboxQueue_RemoveQueue_MemoryLeakFix(t *testing.T) {
	q := NewSimpleSandboxQueue()
	hash := "template-hash-to-delete"
	key1 := SandboxKey{Namespace: "default", Name: "sb-1"}

	q.Add(hash, key1)

	// Simulate SandboxTemplate deletion
	q.RemoveQueue(hash)

	// Verify the entire queue was wiped from the sync.Map
	_, ok := q.Get(hash)
	if ok {
		t.Errorf("Expected queue to be completely removed, but it still existed")
	}
}

func TestSimpleSandboxQueue_GetWithStrategy(t *testing.T) {
	q := NewSimpleSandboxQueue()
	hash := "template-hash-1"

	key1 := SandboxKey{Namespace: "default", Name: "sb-1"}
	key2 := SandboxKey{Namespace: "default", Name: "sb-2"}
	key3 := SandboxKey{Namespace: "default", Name: "sb-3"}

	q.Add(hash, key1)
	q.Add(hash, key2)
	q.Add(hash, key3)

	// Custom strategy to pick key2 specifically
	pickKey2 := func(items []SandboxKey) (SandboxKey, bool) {
		for _, item := range items {
			if item.Name == "sb-2" {
				return item, true
			}
		}
		return SandboxKey{}, false
	}

	// Pop with strategy
	got, ok := q.GetWithStrategy(hash, pickKey2)
	if !ok || got != key2 {
		t.Errorf("Expected to pick %v, got %v (ok: %v)", key2, got, ok)
	}

	// First standard pop should be key1 (since key2 was removed)
	got1, _ := q.Get(hash)
	if got1 != key1 {
		t.Errorf("Expected first remaining item to be %v, got %v", key1, got1)
	}

	// Second standard pop should be key3
	got3, _ := q.Get(hash)
	if got3 != key3 {
		t.Errorf("Expected second remaining item to be %v, got %v", key3, got3)
	}

	// Queue should now be empty
	_, ok3 := q.Get(hash)
	if ok3 {
		t.Errorf("Expected queue to be empty, but got an item")
	}
}

func TestGetNamespacedWarmPoolName(t *testing.T) {
	namespace := "my-ns"
	wp := "my-wp"
	expected := "my-ns/my-wp"
	got := GetNamespacedWarmPoolName(namespace, wp)
	if got != expected {
		t.Errorf("Expected %q, got %q", expected, got)
	}
}

func TestSimpleSandboxQueue_NoLegacyFallback(t *testing.T) {
	q := NewSimpleSandboxQueue()
	namespace := "my-ns"
	wpName := "my-wp"
	namespacedName := GetNamespacedWarmPoolName(namespace, wpName)

	key1 := SandboxKey{Namespace: namespace, Name: "sb-1"}

	// Store queue with namespace-aware warm pool name
	q.Add(namespacedName, key1)

	// Verify that namespace-agnostic warm pool name does NOT work to Get
	_, ok := q.Get(wpName)
	if ok {
		t.Errorf("Expected Get with namespace-agnostic name to fail")
	}

	// Verify that namespace-agnostic warm pool name does NOT work to GetWithStrategy
	_, ok = q.GetWithStrategy(wpName, func(items []SandboxKey) (SandboxKey, bool) {
		return items[0], true
	})
	if ok {
		t.Errorf("Expected GetWithStrategy with namespace-agnostic name to fail")
	}

	// Verify that namespace-agnostic warm pool name does NOT work to RemoveItem
	q.RemoveItem(wpName, key1)
	// We use GetWithStrategy without popping, or check queue length by standard Get.
	// Since Get pops, let's check that Get(namespacedName) still succeeds and returns key1.
	got, ok := q.Get(namespacedName)
	if !ok || got != key1 {
		t.Errorf("Expected item to still be in queue after RemoveItem with namespace-agnostic name")
	}

	// Re-add item since Get popped it
	q.Add(namespacedName, key1)

	// Verify that namespace-agnostic warm pool name does NOT work to RemoveQueue
	q.RemoveQueue(wpName)
	_, ok = q.Get(namespacedName)
	if !ok {
		t.Errorf("Expected queue to still exist after RemoveQueue with namespace-agnostic name")
	}
}

func TestSimpleSandboxQueue_GetWithStrategy_EdgeCases(t *testing.T) {
	pool := "default/pool"
	key1 := SandboxKey{Namespace: "default", Name: "sb-1", NodeName: "node-1"}
	key2 := SandboxKey{Namespace: "default", Name: "sb-2", NodeName: "node-2"}
	key3 := SandboxKey{Namespace: "default", Name: "sb-3", NodeName: "node-3"}

	t.Run("nil strategy returns false without modifying queue", func(t *testing.T) {
		q := NewSimpleSandboxQueue()
		q.Add(pool, key1)
		if _, ok := q.GetWithStrategy(pool, nil); ok {
			t.Fatalf("expected nil strategy to return false")
		}
		got, ok := q.Get(pool)
		if !ok || got != key1 {
			t.Fatalf("expected %v to remain in queue, got %v (ok=%v)", key1, got, ok)
		}
	})

	t.Run("strategy returning false leaves queue intact", func(t *testing.T) {
		q := NewSimpleSandboxQueue()
		q.Add(pool, key1)
		if _, ok := q.GetWithStrategy(pool, func([]SandboxKey) (SandboxKey, bool) {
			return SandboxKey{}, false
		}); ok {
			t.Fatalf("expected false when strategy declines")
		}
		got, ok := q.Get(pool)
		if !ok || got != key1 {
			t.Fatalf("expected %v to remain in queue, got %v (ok=%v)", key1, got, ok)
		}
	})

	t.Run("strategy returning nonexistent key terminates without looping", func(t *testing.T) {
		q := NewSimpleSandboxQueue()
		q.Add(pool, key1)
		calls := 0
		got, ok := q.GetWithStrategy(pool, func([]SandboxKey) (SandboxKey, bool) {
			calls++
			return SandboxKey{Namespace: "default", Name: "does-not-exist"}, true
		})
		if ok || got != (SandboxKey{}) {
			t.Fatalf("expected (zero, false), got (%v, %v)", got, ok)
		}
		if calls != 1 {
			t.Fatalf("expected strategy to be called once, got %d", calls)
		}
		rem, remOK := q.Get(pool)
		if !remOK || rem != key1 {
			t.Fatalf("expected %v to remain in queue, got %v (ok=%v)", key1, rem, remOK)
		}
	})

	t.Run("returns canonical queued key even when strategy omits NodeName", func(t *testing.T) {
		q := NewSimpleSandboxQueue()
		q.Add(pool, key1)
		q.Add(pool, key2)
		got, ok := q.GetWithStrategy(pool, func([]SandboxKey) (SandboxKey, bool) {
			return SandboxKey{Namespace: key2.Namespace, Name: key2.Name}, true
		})
		if !ok || got != key2 {
			t.Fatalf("expected canonical key %v, got %v (ok=%v)", key2, got, ok)
		}
	})

	t.Run("existing empty queue does not invoke strategy", func(t *testing.T) {
		q := NewSimpleSandboxQueue()
		q.Add(pool, key1)
		if got, ok := q.Get(pool); !ok || got != key1 {
			t.Fatalf("expected %v, got %v (ok=%v)", key1, got, ok)
		}
		called := false
		if got, ok := q.GetWithStrategy(pool, func([]SandboxKey) (SandboxKey, bool) {
			called = true
			return SandboxKey{}, false
		}); ok || got != (SandboxKey{}) {
			t.Fatalf("expected (zero, false), got (%v, %v)", got, ok)
		}
		if called {
			t.Fatalf("expected strategy not to be invoked on empty queue")
		}
	})

	t.Run("append inside strategy does not corrupt queue backing array", func(t *testing.T) {
		q := NewSimpleSandboxQueue()
		q.Add(pool, key1)
		q.Add(pool, key2)
		q.Add(pool, key3)
		// Remove one element so len < cap on the underlying slice.
		q.RemoveItem(pool, key3)

		raw, ok := q.queues.Load(pool)
		if !ok {
			t.Fatalf("expected queue to exist")
		}
		sq := raw.(*synchronizedQueue)

		got, ok := q.GetWithStrategy(pool, func(items []SandboxKey) (SandboxKey, bool) {
			if cap(items) != len(items) {
				t.Errorf("expected capacity-capped slice (len=%d cap=%d)", len(items), cap(items))
			}
			_ = append(items, SandboxKey{Namespace: "evil", Name: "clobber"})
			return items[0], true
		})
		if !ok || got != key1 {
			t.Fatalf("expected %v, got %v (ok=%v)", key1, got, ok)
		}
		// Ensure cleared tail slots remain zeroed.
		backing := sq.items[:cap(sq.items)]
		for i := len(sq.items); i < len(backing); i++ {
			if backing[i] != (SandboxKey{}) {
				t.Errorf("expected backing slot %d to remain zeroed, got %+v", i, backing[i])
			}
		}
		// Verify remaining element is untouched.
		rem, remOK := q.Get(pool)
		if !remOK || rem != key2 {
			t.Fatalf("expected remaining item %v, got %v (ok=%v)", key2, rem, remOK)
		}
	})
}

func TestSimpleSandboxQueue_ReleaseBackingArrayOnEmpty(t *testing.T) {
	pool := "default/pool"
	key1 := SandboxKey{Namespace: "default", Name: "sb-1", NodeName: "node-1"}
	key2 := SandboxKey{Namespace: "default", Name: "sb-2", NodeName: "node-2"}

	checkReleased := func(t *testing.T, drain func(q *SimpleSandboxQueue)) {
		t.Helper()
		q := NewSimpleSandboxQueue()
		q.Add(pool, key1)
		q.Add(pool, key2)
		drain(q)

		raw, ok := q.queues.Load(pool)
		if !ok {
			t.Fatalf("expected queue entry to exist")
		}
		sq := raw.(*synchronizedQueue)
		if sq.items != nil {
			t.Fatalf("expected nil backing slice when drained, got len=%d cap=%d", len(sq.items), cap(sq.items))
		}
		// Ensure queue remains reusable after draining.
		q.Add(pool, key1)
		got, ok := q.Get(pool)
		if !ok || got != key1 {
			t.Fatalf("expected %v after re-add, got %v (ok=%v)", key1, got, ok)
		}
	}

	t.Run("via Get", func(t *testing.T) {
		checkReleased(t, func(q *SimpleSandboxQueue) {
			if got, ok := q.Get(pool); !ok || got != key1 {
				t.Fatalf("expected %v, got %v (ok=%v)", key1, got, ok)
			}
			if got, ok := q.Get(pool); !ok || got != key2 {
				t.Fatalf("expected %v, got %v (ok=%v)", key2, got, ok)
			}
		})
	})
	t.Run("via RemoveItem", func(t *testing.T) {
		checkReleased(t, func(q *SimpleSandboxQueue) {
			q.RemoveItem(pool, key1)
			q.RemoveItem(pool, key2)
		})
	})
	t.Run("via GetWithStrategy", func(t *testing.T) {
		checkReleased(t, func(q *SimpleSandboxQueue) {
			pickFirst := func(items []SandboxKey) (SandboxKey, bool) { return items[0], true }
			if got, ok := q.GetWithStrategy(pool, pickFirst); !ok || got != key1 {
				t.Fatalf("expected %v, got %v (ok=%v)", key1, got, ok)
			}
			if got, ok := q.GetWithStrategy(pool, pickFirst); !ok || got != key2 {
				t.Fatalf("expected %v, got %v (ok=%v)", key2, got, ok)
			}
		})
	})
}

func TestSimpleSandboxQueue_ConcurrentGetWithStrategy(t *testing.T) {
	const (
		totalItems = 500
		workers    = 32
	)
	q := NewSimpleSandboxQueue()
	pool := "default/concurrent-pool"
	for i := range totalItems {
		q.Add(pool, SandboxKey{
			Namespace: "default",
			Name:      fmt.Sprintf("sb-%04d", i),
			NodeName:  fmt.Sprintf("node-%02d", i%10),
		})
	}

	var (
		mu      sync.Mutex
		popped  = make(map[string]int, totalItems)
		wg      sync.WaitGroup
		startCh = make(chan struct{})
	)
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			<-startCh
			for {
				key, ok := q.GetWithStrategy(pool, func(items []SandboxKey) (SandboxKey, bool) {
					return items[0], true
				})
				if !ok {
					return
				}
				mu.Lock()
				popped[key.Name]++
				mu.Unlock()
			}
		}()
	}
	close(startCh)
	wg.Wait()

	if len(popped) != totalItems {
		t.Fatalf("expected %d unique popped items, got %d", totalItems, len(popped))
	}
	for name, count := range popped {
		if count != 1 {
			t.Errorf("item %s popped %d times, want 1", name, count)
		}
	}
}
