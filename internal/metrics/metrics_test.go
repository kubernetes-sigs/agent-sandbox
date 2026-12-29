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
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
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
			ClaimStartupLatency.WithLabelValues(tc.launchType, "test-tmpl", "test-pool").Observe(1000)

			if testutil.CollectAndCount(ClaimStartupLatency) != 1 {
				t.Errorf("Expected 1 observation for ClaimStartupLatency")
			}

			ClaimControllerStartupLatency.Reset()
			ClaimControllerStartupLatency.WithLabelValues(tc.launchType, "test-tmpl", "test-pool").Observe(1000)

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
			RecordClientClaimStartupLatency(ctx, time.Now().Add(-1*time.Second), tc.launchType, "test-tmpl", "test-pool")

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
			RecordSandboxCreationLatency(1000*time.Millisecond, "default", tc.launchType, "test-tmpl", "test-pool")

			if testutil.CollectAndCount(SandboxCreationLatency) != 1 {
				t.Errorf("Expected 1 observation")
			}
		})
	}
}

func TestLatencyHelpersSkipNegativeDurations(t *testing.T) {
	t.Run("claim controller startup skips future observed time", func(t *testing.T) {
		ClaimControllerStartupLatency.Reset()
		RecordClaimControllerStartupLatency(time.Now().Add(1*time.Second), LaunchTypeCold, "test-tmpl", "test-pool")
		require.Equal(t, 0, testutil.CollectAndCount(ClaimControllerStartupLatency))
	})

	t.Run("sandbox creation skips negative duration", func(t *testing.T) {
		SandboxCreationLatency.Reset()
		RecordSandboxCreationLatency(-1*time.Second, "default", LaunchTypeCold, "test-tmpl", "test-pool")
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

func TestSandboxWarmPoolNameLabel(t *testing.T) {
	controller := true
	testCases := []struct {
		name     string
		sandbox  *sandboxv1beta1.Sandbox
		claim    *extensionsv1beta1.SandboxClaim
		wantName string
	}{
		{
			name: "annotation survives claim adoption",
			sandbox: &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{sandboxv1beta1.SandboxWarmPoolNameAnnotation: "pool-annotation"},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: extensionsv1beta1.GroupVersion.String(),
					Kind:       extensionsv1beta1.SandboxClaimKind,
					Name:       "claim",
					Controller: &controller,
				}},
			}},
			wantName: "pool-annotation",
		},
		{
			name: "warm pool owner fallback",
			sandbox: &sandboxv1beta1.Sandbox{ObjectMeta: metav1.ObjectMeta{
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: extensionsv1beta1.GroupVersion.String(),
					Kind:       extensionsv1beta1.SandboxWarmPoolKind,
					Name:       "pool-owner",
					Controller: &controller,
				}},
			}},
			wantName: "pool-owner",
		},
		{
			name:     "claim warm pool ref fallback",
			sandbox:  &sandboxv1beta1.Sandbox{},
			claim:    &extensionsv1beta1.SandboxClaim{Spec: extensionsv1beta1.SandboxClaimSpec{WarmPoolRef: extensionsv1beta1.SandboxWarmPoolRef{Name: "pool-claim"}}},
			wantName: "pool-claim",
		},
		{
			name:     "unattributed sandbox",
			sandbox:  &sandboxv1beta1.Sandbox{},
			wantName: "",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.claim != nil {
				require.Equal(t, tc.wantName, ClaimWarmPoolNameLabel(tc.claim, tc.sandbox))
				return
			}
			require.Equal(t, tc.wantName, SandboxWarmPoolNameLabel(tc.sandbox))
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
