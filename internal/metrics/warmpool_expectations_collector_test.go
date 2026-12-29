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

// nolint:revive
package metrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

type fakeExpectationsSource struct {
	snap []WarmPoolExpectationSnapshot
}

func (f *fakeExpectationsSource) Snapshot() []WarmPoolExpectationSnapshot { return f.snap }

// gatherExpectations scrapes the collector through a fresh registry and
// flattens the result into "family{label:value ...}" -> value.
func gatherExpectations(t *testing.T, c *WarmPoolExpectationsCollector) map[string]float64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	mfs, err := reg.Gather()
	require.NoError(t, err)
	out := make(map[string]float64)
	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			labelStr := ""
			for _, l := range m.GetLabel() {
				labelStr += l.GetName() + ":" + l.GetValue() + " "
			}
			if len(labelStr) > 0 {
				labelStr = labelStr[:len(labelStr)-1]
			}
			out[mf.GetName()+"{"+labelStr+"}"] = m.GetGauge().GetValue()
		}
	}
	return out
}

func TestWarmPoolExpectationsCollector(t *testing.T) {
	now := time.Now()
	source := &fakeExpectationsSource{snap: []WarmPoolExpectationSnapshot{{
		Namespace:        "default",
		WarmPoolName:     "pool-a",
		PendingCreations: 2,
		PendingDeletions: 1,
		RaisedAt:         now.Add(-30 * time.Second),
	}}}
	c := NewWarmPoolExpectationsCollector(source)
	c.now = func() time.Time { return now }

	require.Equal(t, map[string]float64{
		"agent_sandbox_warmpool_expectations_pending{namespace:default type:create warmpool_name:pool-a}": 2,
		"agent_sandbox_warmpool_expectations_pending{namespace:default type:delete warmpool_name:pool-a}": 1,
		"agent_sandbox_warmpool_expectations_wait_seconds{namespace:default warmpool_name:pool-a}":        30,
	}, gatherExpectations(t, c))
}

func TestWarmPoolExpectationsCollectorSeriesLifecycle(t *testing.T) {
	now := time.Now()
	source := &fakeExpectationsSource{}
	c := NewWarmPoolExpectationsCollector(source)
	c.now = func() time.Time { return now }

	// No outstanding expectations: no series at all.
	require.Empty(t, gatherExpectations(t, c))

	source.snap = []WarmPoolExpectationSnapshot{{
		Namespace: "default", WarmPoolName: "pool-a",
		PendingCreations: 1, RaisedAt: now,
	}}
	require.Len(t, gatherExpectations(t, c), 3)

	// Satisfied, expired, or forgotten records drop their series without
	// any explicit DeleteLabelValues bookkeeping.
	source.snap = nil
	require.Empty(t, gatherExpectations(t, c))
}

// TestWarmPoolExpectationsCollectorWaitGrowsWithoutEvents is the regression
// that rules out mutation-time gauges: a stalled gate produces no events, so
// the record never changes, yet wait_seconds must keep growing between
// scrapes or a "held open > 60s" alert can never fire.
func TestWarmPoolExpectationsCollectorWaitGrowsWithoutEvents(t *testing.T) {
	now := time.Now()
	source := &fakeExpectationsSource{snap: []WarmPoolExpectationSnapshot{{
		Namespace: "default", WarmPoolName: "pool-a",
		PendingCreations: 1, RaisedAt: now.Add(-30 * time.Second),
	}}}
	c := NewWarmPoolExpectationsCollector(source)
	c.now = func() time.Time { return now }

	first := gatherExpectations(t, c)
	require.InDelta(t, float64(30),
		first["agent_sandbox_warmpool_expectations_wait_seconds{namespace:default warmpool_name:pool-a}"], 1e-9)

	// Only the clock advances; the source record is untouched.
	now = now.Add(60 * time.Second)
	second := gatherExpectations(t, c)
	require.InDelta(t, float64(90),
		second["agent_sandbox_warmpool_expectations_wait_seconds{namespace:default warmpool_name:pool-a}"], 1e-9)
}

// raisingExpectationsSource advances the shared clock during Snapshot, so the
// returned record is raised after any clock read taken before the snapshot.
type raisingExpectationsSource struct {
	now *time.Time
}

func (s *raisingExpectationsSource) Snapshot() []WarmPoolExpectationSnapshot {
	*s.now = s.now.Add(time.Second)
	return []WarmPoolExpectationSnapshot{{
		Namespace: "default", WarmPoolName: "pool-a",
		PendingCreations: 1, RaisedAt: *s.now,
	}}
}

// TestWarmPoolExpectationsCollectorClockAfterSnapshot pins the read order: a
// raise that lands while the snapshot is taken must not produce a negative
// wait_seconds.
func TestWarmPoolExpectationsCollectorClockAfterSnapshot(t *testing.T) {
	now := time.Now()
	source := &raisingExpectationsSource{now: &now}
	c := NewWarmPoolExpectationsCollector(source)
	c.now = func() time.Time { return now }

	got := gatherExpectations(t, c)
	require.InDelta(t, float64(0),
		got["agent_sandbox_warmpool_expectations_wait_seconds{namespace:default warmpool_name:pool-a}"], 1e-9)
}
