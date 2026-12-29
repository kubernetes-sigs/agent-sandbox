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
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"sigs.k8s.io/agent-sandbox/internal/version"
)

func TestClaimLatencyBucketsResolveFastClaims(t *testing.T) {
	require.Less(t, claimLatencyBuckets[0], float64(100))
	require.IsIncreasing(t, claimLatencyBuckets)
}

func TestClaimLatencyRecording(t *testing.T) {
	testCases := []struct {
		name       string
		launchType string
	}{
		{"Warm", LaunchTypeWarm},
		{"Cold", LaunchTypeCold},
		{"Unknown", LaunchTypeUnknown},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ClaimStartupLatency.Reset()
			ClaimStartupLatency.WithLabelValues(tc.launchType, "test-tmpl").Observe(1000)

			if testutil.CollectAndCount(ClaimStartupLatency) != 1 {
				t.Errorf("Expected 1 observation for ClaimStartupLatency")
			}

			ClaimControllerStartupLatency.Reset()
			ClaimControllerStartupLatency.WithLabelValues(tc.launchType, "test-tmpl").Observe(1000)

			if testutil.CollectAndCount(ClaimControllerStartupLatency) != 1 {
				t.Errorf("Expected 1 observation for ClaimControllerStartupLatency")
			}
		})
	}
}

func TestClientClaimLatencyRecording(t *testing.T) {
	ctx := context.Background()
	testCases := []struct {
		name       string
		launchType string
	}{
		{"Warm", LaunchTypeWarm},
		{"Cold", LaunchTypeCold},
		{"Unknown", LaunchTypeUnknown},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ClientClaimStartupLatency.Reset()
			RecordClientClaimStartupLatency(ctx, time.Now().Add(-1*time.Second), tc.launchType, "test-tmpl")

			if testutil.CollectAndCount(ClientClaimStartupLatency) != 1 {
				t.Errorf("Expected 1 observation")
			}
		})
	}
}

func TestSandboxCreationLatencyRecording(t *testing.T) {
	testCases := []struct {
		name       string
		launchType string
	}{
		{"Warm", LaunchTypeWarm},
		{"Cold", LaunchTypeCold},
		{"Unknown", LaunchTypeUnknown},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			SandboxCreationLatency.Reset()
			RecordSandboxCreationLatency(1000*time.Millisecond, "default", tc.launchType, "test-tmpl")

			if testutil.CollectAndCount(SandboxCreationLatency) != 1 {
				t.Errorf("Expected 1 observation")
			}
		})
	}
}

func TestLatencyHelpersSkipNegativeDurations(t *testing.T) {
	t.Run("claim controller startup skips future observed time", func(t *testing.T) {
		ClaimControllerStartupLatency.Reset()
		RecordClaimControllerStartupLatency(time.Now().Add(1*time.Second), LaunchTypeCold, "test-tmpl")
		require.Equal(t, 0, testutil.CollectAndCount(ClaimControllerStartupLatency))
	})

	t.Run("sandbox creation skips negative duration", func(t *testing.T) {
		SandboxCreationLatency.Reset()
		RecordSandboxCreationLatency(-1*time.Second, "default", LaunchTypeCold, "test-tmpl")
		require.Equal(t, 0, testutil.CollectAndCount(SandboxCreationLatency))
	})

}

func TestSandboxClaimCreationRecording(t *testing.T) {
	testCases := []struct {
		name         string
		launchType   string
		podCondition string
	}{
		{"WarmReady", LaunchTypeWarm, "ready"},
		{"WarmNotReady", LaunchTypeWarm, "not_ready"},
		{"Cold", LaunchTypeCold, "not_ready"},
		{"Unknown", LaunchTypeUnknown, "not_ready"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			SandboxClaimCreationTotal.Reset()
			SandboxClaimCreationTotal.WithLabelValues("default", "test-tmpl", tc.launchType, "test-pool", tc.podCondition, "unknown").Inc()

			if testutil.CollectAndCount(SandboxClaimCreationTotal) != 1 {
				t.Errorf("Expected 1 observation")
			}
		})
	}
}

func TestBuildInfo(t *testing.T) {
	expected := strings.TrimSpace(`
		# HELP agent_sandbox_build_info Agent sandbox controller build metadata exposed as labels with a constant value of 1.
		# TYPE agent_sandbox_build_info gauge
		agent_sandbox_build_info{build_date="`+version.Get().BuildDate+`",compiler="`+version.Get().Compiler+`",git_commit="`+version.Get().GitSHA+`",git_version="`+version.Get().GitVersion+`",go_version="`+version.Get().GoVersion+`",platform="`+version.Get().Platform+`"} 1
	`) + "\n"

	if err := testutil.CollectAndCompare(BuildInfo, strings.NewReader(expected)); err != nil {
		t.Errorf("BuildInfo metric mismatch: %v", err)
	}
}

func TestStartSpanEndFuncEndsSpan(t *testing.T) {
	// StartSpan returns an end func; if the caller never invokes it, span.End is never called and
	// the span is never exported, a span resource leak. This mini test just proves the func closes the span.
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	inst := &otelInstrumenter{
		tracer:     tp.Tracer("test"),
		propagator: propagation.TraceContext{},
		logger:     logr.Discard(),
	}

	_, end := inst.StartSpan(context.Background(), nil, "op", nil)
	end()

	spans := exp.GetSpans()
	require.Len(t, spans, 1)
	require.False(t, spans[0].EndTime.IsZero(), "end func must call span.End")
}

func histogramSum(t *testing.T, h *prometheus.HistogramVec, labels ...string) float64 {
	t.Helper()
	m := &dto.Metric{}
	require.NoError(t, h.WithLabelValues(labels...).(prometheus.Metric).Write(m))
	return m.GetHistogram().GetSampleSum()
}

func TestLatencyRecordsBothUnits(t *testing.T) {
	ClaimStartupLatency.Reset()
	ClaimStartupLatencySeconds.Reset()
	RecordClaimStartupLatency(time.Now().Add(-2*time.Second), LaunchTypeCold, "tmpl")
	require.InDelta(t, 2000, histogramSum(t, ClaimStartupLatency, LaunchTypeCold, "tmpl"), 100)
	require.InDelta(t, 2, histogramSum(t, ClaimStartupLatencySeconds, LaunchTypeCold, "tmpl"), 0.1)

	SandboxResumeLatency.Reset()
	SandboxResumeLatencySeconds.Reset()
	RecordSandboxResumeLatency(1500*time.Millisecond, "ns", "tmpl", OwnedByNone)
	require.InDelta(t, 1500, histogramSum(t, SandboxResumeLatency, "ns", "tmpl", OwnedByNone), 1e-9)
	require.InDelta(t, 1.5, histogramSum(t, SandboxResumeLatencySeconds, "ns", "tmpl", OwnedByNone), 1e-9)
}

func TestLatencyIgnoresNegativeDuration(t *testing.T) {
	SandboxCreationLatency.Reset()
	SandboxCreationLatencySeconds.Reset()
	RecordSandboxCreationLatency(-time.Second, "ns", LaunchTypeWarm, "tmpl")
	require.Zero(t, testutil.CollectAndCount(SandboxCreationLatency))
	require.Zero(t, testutil.CollectAndCount(SandboxCreationLatencySeconds))
}

func TestSecondsBuckets(t *testing.T) {
	require.Equal(t, []float64{0.01, 0.5, 240}, secondsBuckets([]float64{10, 500, 240000}))
}
