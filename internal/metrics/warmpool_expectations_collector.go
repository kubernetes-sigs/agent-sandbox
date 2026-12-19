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
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// WarmPoolExpectationSnapshot is the outstanding expectation state of one
// warm pool, exported by the expectations tracker for metrics collection.
type WarmPoolExpectationSnapshot struct {
	Namespace        string
	WarmPoolName     string
	PendingCreations int
	PendingDeletions int
	RaisedAt         time.Time
}

// WarmPoolExpectationsSource supplies live expectation state at scrape time.
type WarmPoolExpectationsSource interface {
	Snapshot() []WarmPoolExpectationSnapshot
}

// WarmPoolExpectationsCollector exports the warm pool expectations gate state.
// It reads the source on every scrape, so wait_seconds keeps growing even
// while a stalled gate produces no events.
type WarmPoolExpectationsCollector struct {
	source WarmPoolExpectationsSource
	// now is a test hook; defaults to time.Now.
	now func() time.Time
}

// NewWarmPoolExpectationsCollector initializes a WarmPoolExpectationsCollector.
func NewWarmPoolExpectationsCollector(source WarmPoolExpectationsSource) *WarmPoolExpectationsCollector {
	return &WarmPoolExpectationsCollector{source: source, now: time.Now}
}

// RegisterWarmPoolExpectationsCollector registers the expectations gate
// collector with the global controller-runtime registry.
func RegisterWarmPoolExpectationsCollector(source WarmPoolExpectationsSource, logger logr.Logger) {
	collector := NewWarmPoolExpectationsCollector(source)
	if err := metrics.Registry.Register(collector); err != nil {
		if _, ok := err.(prometheus.AlreadyRegisteredError); !ok {
			logger.Error(err, "Failed to register WarmPoolExpectationsCollector")
		} else {
			logger.Info("WarmPoolExpectationsCollector already registered, ignoring")
		}
	}
}

// Describe sends the metric descriptors to the channel.
func (c *WarmPoolExpectationsCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- AgentSandboxWarmPoolExpectationsPendingDesc
	ch <- AgentSandboxWarmPoolExpectationsWaitSecondsDesc
}

// Collect snapshots the tracker and emits current gate state per pool.
func (c *WarmPoolExpectationsCollector) Collect(ch chan<- prometheus.Metric) {
	snap := c.source.Snapshot()
	// Read the clock after the snapshot so no included record can carry a
	// later RaisedAt and yield a negative wait_seconds.
	now := c.now()
	for _, s := range snap {
		// Descriptors are referenced by name (not via fields) so
		// metrics-docs-gen can determine the metric type.
		ch <- prometheus.MustNewConstMetric(
			AgentSandboxWarmPoolExpectationsPendingDesc,
			prometheus.GaugeValue,
			float64(s.PendingCreations),
			s.Namespace, s.WarmPoolName, ExpectationTypeCreate,
		)
		ch <- prometheus.MustNewConstMetric(
			AgentSandboxWarmPoolExpectationsPendingDesc,
			prometheus.GaugeValue,
			float64(s.PendingDeletions),
			s.Namespace, s.WarmPoolName, ExpectationTypeDelete,
		)
		ch <- prometheus.MustNewConstMetric(
			AgentSandboxWarmPoolExpectationsWaitSecondsDesc,
			prometheus.GaugeValue,
			now.Sub(s.RaisedAt).Seconds(),
			s.Namespace, s.WarmPoolName,
		)
	}
}
