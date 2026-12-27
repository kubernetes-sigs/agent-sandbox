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
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"sigs.k8s.io/agent-sandbox/extensions/controllers/queue"
)

func TestPickByNodeSpread(t *testing.T) {
	t.Run("empty slice", func(t *testing.T) {
		got, ok := pickByNodeSpread(nil)
		if ok || got != (queue.SandboxKey{}) {
			t.Fatalf("expected (zero, false), got (%v, %v)", got, ok)
		}
	})

	t.Run("single scheduled item", func(t *testing.T) {
		want := queue.SandboxKey{Namespace: "default", Name: "sb-1", NodeName: "node-1"}
		got, ok := pickByNodeSpread([]queue.SandboxKey{want})
		if !ok || got != want {
			t.Fatalf("expected (%v, true), got (%v, %v)", want, got, ok)
		}
	})

	t.Run("single unscheduled item", func(t *testing.T) {
		want := queue.SandboxKey{Namespace: "default", Name: "sb-1"}
		got, ok := pickByNodeSpread([]queue.SandboxKey{want})
		if !ok || got != want {
			t.Fatalf("expected (%v, true), got (%v, %v)", want, got, ok)
		}
	})

	t.Run("all unscheduled falls back to FIFO", func(t *testing.T) {
		keys := []queue.SandboxKey{
			{Namespace: "default", Name: "sb-oldest"},
			{Namespace: "default", Name: "sb-middle"},
			{Namespace: "default", Name: "sb-newest"},
		}
		got, ok := pickByNodeSpread(keys)
		if !ok || got != keys[0] {
			t.Fatalf("expected %v, got %v (ok=%v)", keys[0], got, ok)
		}
	})

	t.Run("scheduled preferred over older unscheduled", func(t *testing.T) {
		keys := []queue.SandboxKey{
			{Namespace: "default", Name: "sb-unsched-1"},
			{Namespace: "default", Name: "sb-node-a", NodeName: "node-a"},
			{Namespace: "default", Name: "sb-unsched-2"},
		}
		got, ok := pickByNodeSpread(keys)
		if !ok || got != keys[1] {
			t.Fatalf("expected %v, got %v (ok=%v)", keys[1], got, ok)
		}
	})

	t.Run("highest count node wins with oldest FIFO tie-breaking", func(t *testing.T) {
		keys := []queue.SandboxKey{
			{Namespace: "default", Name: "sb-a1", NodeName: "node-a"},
			{Namespace: "default", Name: "sb-b1", NodeName: "node-b"},
			{Namespace: "default", Name: "sb-c1", NodeName: "node-c"},
			{Namespace: "default", Name: "sb-b2", NodeName: "node-b"},
			{Namespace: "default", Name: "sb-a2", NodeName: "node-a"},
			{Namespace: "default", Name: "sb-c2", NodeName: "node-c"},
		}
		// Run repeatedly to verify deterministic tie-breaking despite randomized
		// Go map iteration order across tied nodes (node-a, node-b, node-c all have count 2).
		for range 200 {
			got, ok := pickByNodeSpread(keys)
			if !ok || got != keys[0] {
				t.Fatalf("expected %v, got %v (ok=%v)", keys[0], got, ok)
			}
		}
	})

	t.Run("preserves original FIFO order after in-place NodeName update", func(t *testing.T) {
		q := queue.NewSimpleSandboxQueue()
		pool := "default/pool"
		q.Add(pool, queue.SandboxKey{Namespace: "default", Name: "sb-1"})
		q.Add(pool, queue.SandboxKey{Namespace: "default", Name: "sb-2", NodeName: "node-a"})
		// Updating NodeName in place keeps sb-1 ahead of sb-2 in FIFO order.
		q.Add(pool, queue.SandboxKey{Namespace: "default", Name: "sb-1", NodeName: "node-a"})

		got, ok := q.GetWithStrategy(pool, pickByNodeSpread)
		want := queue.SandboxKey{Namespace: "default", Name: "sb-1", NodeName: "node-a"}
		if !ok || got != want {
			t.Fatalf("expected %v, got %v (ok=%v)", want, got, ok)
		}
	})

	t.Run("distinct nodes exceeding maxPooledNodeStats", func(t *testing.T) {
		n := maxPooledNodeStats + 64
		keys := make([]queue.SandboxKey, 0, n+1)
		for i := range n {
			keys = append(keys, queue.SandboxKey{
				Namespace: "default",
				Name:      fmt.Sprintf("sb-%04d", i),
				NodeName:  fmt.Sprintf("node-%04d", i),
			})
		}
		// Give node-0042 count=2 so it must win unambiguously.
		keys = append(keys, queue.SandboxKey{
			Namespace: "default",
			Name:      "sb-extra",
			NodeName:  "node-0042",
		})
		got, ok := pickByNodeSpread(keys)
		if !ok || got != keys[42] {
			t.Fatalf("expected %v, got %v (ok=%v)", keys[42], got, ok)
		}
	})

	t.Run("pooled stats map cleared between calls of shrinking lengths", func(t *testing.T) {
		// Call 1 populates node-a with a high count and higher indices; call 2
		// passes a shorter slice containing only node-b. A stale pooled entry
		// would either pick node-a or panic indexing out of bounds.
		longKeys := []queue.SandboxKey{
			{Namespace: "default", Name: "sb-0", NodeName: "node-x"},
			{Namespace: "default", Name: "sb-1", NodeName: "node-x"},
			{Namespace: "default", Name: "sb-2", NodeName: "node-a"},
			{Namespace: "default", Name: "sb-3", NodeName: "node-a"},
			{Namespace: "default", Name: "sb-4", NodeName: "node-a"},
			{Namespace: "default", Name: "sb-5", NodeName: "node-a"},
		}
		shortKeys := []queue.SandboxKey{
			{Namespace: "default", Name: "sb-b1", NodeName: "node-b"},
			{Namespace: "default", Name: "sb-b2", NodeName: "node-b"},
		}
		for range 50 {
			gotLong, ok := pickByNodeSpread(longKeys)
			if !ok || gotLong != longKeys[2] {
				t.Fatalf("expected %v, got %v (ok=%v)", longKeys[2], gotLong, ok)
			}
			gotShort, ok := pickByNodeSpread(shortKeys)
			if !ok || gotShort != shortKeys[0] {
				t.Fatalf("expected %v, got %v (ok=%v)", shortKeys[0], gotShort, ok)
			}
		}
	})
}

func TestPickByNodeSpread_Concurrent(t *testing.T) {
	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(id int) {
			defer wg.Done()
			winNode := fmt.Sprintf("node-win-%d", id)
			otherNode := fmt.Sprintf("node-other-%d", id)
			keys := []queue.SandboxKey{
				{Namespace: "default", Name: "sb-other", NodeName: otherNode},
				{Namespace: "default", Name: "sb-win-1", NodeName: winNode},
				{Namespace: "default", Name: "sb-win-2", NodeName: winNode},
			}
			for range 200 {
				got, ok := pickByNodeSpread(keys)
				if !ok || got != keys[1] {
					t.Errorf("worker %d: expected %v, got %v (ok=%v)", id, keys[1], got, ok)
					return
				}
			}
		}(w)
	}
	wg.Wait()
}

func seedBenchmarkQueue(pool string, poolSize, numNodes int) *queue.SimpleSandboxQueue {
	q := queue.NewSimpleSandboxQueue()
	for i := range poolSize {
		q.Add(pool, queue.SandboxKey{
			Namespace: "default",
			Name:      fmt.Sprintf("sb-%05d", i),
			NodeName:  fmt.Sprintf("node-%03d", i%numNodes),
		})
	}
	return q
}

func BenchmarkWarmSandboxQueue_GetWithStrategy_Serial(b *testing.B) {
	for _, poolSize := range []int{150, 1050, 3700} {
		b.Run(fmt.Sprintf("N=%d_K=100", poolSize), func(b *testing.B) {
			pool := "default/pool"
			q := seedBenchmarkQueue(pool, poolSize, 100)
			b.ReportAllocs()
			for b.Loop() {
				key, ok := q.GetWithStrategy(pool, pickByNodeSpread)
				if !ok {
					b.Fatal("queue unexpectedly empty")
				}
				q.Add(pool, key)
			}
		})
	}
}

func BenchmarkWarmSandboxQueue_GetWithStrategy_ConcurrentBurst(b *testing.B) {
	cases := []struct {
		poolSize int
		nodes    int
		workers  int
		claims   int
	}{
		{poolSize: 1050, nodes: 100, workers: 50, claims: 750},
		{poolSize: 1050, nodes: 100, workers: 150, claims: 750},
		{poolSize: 3700, nodes: 100, workers: 150, claims: 1000},
		{poolSize: 1050, nodes: 100, workers: 500, claims: 750},
	}
	for _, tc := range cases {
		name := fmt.Sprintf("N=%d_K=%d_W=%d_Claims=%d", tc.poolSize, tc.nodes, tc.workers, tc.claims)
		b.Run(name, func(b *testing.B) {
			pool := "default/pool"
			var totalPicks atomic.Int64
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				q := seedBenchmarkQueue(pool, tc.poolSize, tc.nodes)
				var remaining atomic.Int64
				remaining.Store(int64(tc.claims))
				start := make(chan struct{})
				var ready, wg sync.WaitGroup
				ready.Add(tc.workers)
				wg.Add(tc.workers)
				for range tc.workers {
					go func() {
						defer wg.Done()
						ready.Done()
						<-start
						for remaining.Add(-1) >= 0 {
							_, ok := q.GetWithStrategy(pool, func(keys []queue.SandboxKey) (queue.SandboxKey, bool) {
								totalPicks.Add(1)
								return pickByNodeSpread(keys)
							})
							if !ok {
								return
							}
						}
					}()
				}
				ready.Wait()
				b.StartTimer()
				close(start)
				wg.Wait()
			}
			b.ReportMetric(float64(totalPicks.Load())/float64(b.N*tc.claims), "pickCalls/claim")
		})
	}
}
