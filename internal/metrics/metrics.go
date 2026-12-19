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
	"time"

	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	extensionsv1beta1 "sigs.k8s.io/agent-sandbox/extensions/api/v1beta1"
	"sigs.k8s.io/agent-sandbox/internal/utils"
	"sigs.k8s.io/agent-sandbox/internal/version"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	LaunchTypeWarm    = "warm"    // Pod from a SandboxWarmPool
	LaunchTypeCold    = "cold"    // Pod not from a SandboxWarmPool
	LaunchTypeUnknown = "unknown" // Used when Sandbox is nil during failure

	OwnedBySandboxClaim    = extensionsv1beta1.SandboxClaimKind
	OwnedBySandboxWarmPool = extensionsv1beta1.SandboxWarmPoolKind

	// Stage names for agent_sandbox_stage_latency_seconds.
	StagePodCreated   = "pod_created"
	StagePodScheduled = "pod_scheduled"
	StagePodRunning   = "pod_running"
	StagePodReady     = "pod_ready"
	StagePVCBound     = "pvc_bound"
	StageServiceReady = "service_ready"

	// Child resource names for agent_sandbox_child_reconcile_errors_total.
	ResourcePod           = "pod"
	ResourcePVC           = "pvc"
	ResourceService       = "service"
	ResourceNetworkPolicy = "networkpolicy"

	// Allowlisted reconcile error reasons.
	ReasonCreateFailed      = "create_failed"
	ReasonUpdateConflict    = "update_conflict"
	ReasonOwnershipConflict = "ownership_conflict"
	ReasonAdoptRefused      = "adopt_refused"
	ReasonDeleteFailed      = "delete_failed"
	ReasonForbidden         = "forbidden"
	ReasonOther             = "other"

	// SuspendResult values for agent_sandbox_suspend_total.
	SuspendResultRequested     = "requested"
	SuspendResultPodTerminated = "pod_terminated"
	SuspendResultError         = "error"

	// ResumeResult values for agent_sandbox_resume_total.
	ResumeResultRequested = "requested"
	ResumeResultReady     = "ready"
	ResumeResultError     = "error"

	// OwnedByNone is the fallback owned_by label value when a Sandbox is not
	// controlled by an extensions resource (SandboxClaim or SandboxWarmPool).
	OwnedByNone = "None"

	// UnknownTemplateSentinel is the fallback sandbox_template label value on
	// Sandbox-scoped metrics when no template annotation is present.
	UnknownTemplateSentinel = "unknown"

	// ClientAnnotation is the annotation key for the client request time.
	ClientAnnotation = "agents.x-k8s.io/client-first-requested-at"

	// Sandbox status values for the agent_sandbox_warmpool_size metric.
	// Derived from Sandbox.Status.Conditions, not Pod state.
	SandboxStatusReady     = "ready"
	SandboxStatusPending   = "pending"
	SandboxStatusSucceeded = "succeeded"
	SandboxStatusFailed    = "failed"

	// ObservabilityAnnotation is the annotation key for the time the controller first observed the claim.
	ObservabilityAnnotation = "agents.x-k8s.io/controller-first-observed-at"

	// ClaimFirstReadyAnnotation is the annotation key for the time the SandboxClaim first reached Ready state.
	// It is usually an RFC3339Nano timestamp, but may be ClaimFirstReadyUnknownSentinel
	// when the controller has to backfill the guard after the original timestamp Patch fails.
	ClaimFirstReadyAnnotation = "agents.x-k8s.io/claim-first-ready-at"

	// ClaimFirstReadyUnknownSentinel marks a claim as already counted when the controller
	// can no longer recover the original first-ready timestamp.
	ClaimFirstReadyUnknownSentinel = "unknown"

	// WebhookAnnotation is the annotation key for the time the webhook first saw the claim.
	WebhookAnnotation = "agents.x-k8s.io/webhook-first-observed-at"
)

// creationLatencyBuckets are for SandboxCreationLatency, which records milliseconds.
var creationLatencyBuckets = []float64{50, 100, 250, 500, 1000, 2500, 5000, 10000, 30000, 60000, 120000, 240000, 300000, 600000}

// stageLatencyBuckets are whole-second boundaries for SandboxStageLatency.
var stageLatencyBuckets = []float64{1, 2, 5, 10, 30, 60, 120, 240, 300, 600}

// claimLatencyBuckets covers 10ms to 4 minutes. The sub-100ms buckets keep fast
// warm-pool claims from collapsing into the first bucket.
var claimLatencyBuckets = []float64{10, 25, 50, 100, 250, 500, 750, 1000, 1250, 1500, 2000, 2500, 5000, 10000, 30000, 60000, 120000, 240000}

// New latency metrics must use base-unit names (_seconds). The _ms families
// below predate that convention and have shipped in releases, so they keep
// their names until a breaking-change window allows the rename (#2340).
var (
	// ClaimStartupLatency measures the time from the webhook first observing the SandboxClaim to SandboxClaim Ready state.
	// Labels:
	// - launch_type: "warm", "cold", "unknown"
	// - sandbox_template: the resolved SandboxTemplateRef used to create the Sandbox, or "__unknown__"
	//   when the Sandbox carries no template annotation, or when no Sandbox was resolved at all.
	ClaimStartupLatency = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{ //nolint:promlinter // _ms name has shipped; rename to _seconds tracked in #2340.
			Name: "agent_sandbox_claim_startup_latency_ms",
			Help: "End-to-end latency from a mutating admission webhook first observing the SandboxClaim (the " +
				"agents.x-k8s.io/webhook-first-observed-at annotation) to the claim reaching Ready in milliseconds. " +
				"Note: Only recorded for claims carrying that annotation.",
			Buckets: claimLatencyBuckets,
		},
		[]string{"launch_type", "sandbox_template"},
	)

	// ClaimControllerStartupLatency measures the time from controller first observed timestamp to SandboxClaim Ready state.
	// Labels:
	// - launch_type: "warm", "cold", "unknown"
	// - sandbox_template: the resolved SandboxTemplateRef used to create the Sandbox, or "__unknown__"
	//   when the Sandbox carries no template annotation, or when no Sandbox was resolved at all.
	ClaimControllerStartupLatency = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{ //nolint:promlinter // _ms name has shipped; rename to _seconds tracked in #2340.
			Name:    "agent_sandbox_claim_controller_startup_latency_ms",
			Help:    "Latency from the controller first observing the SandboxClaim to the claim reaching Ready in milliseconds.",
			Buckets: claimLatencyBuckets,
		},
		[]string{"launch_type", "sandbox_template"},
	)

	// ClientClaimStartupLatency measures the time from client request to SandboxClaim Ready state.
	// Labels:
	// - launch_type: "warm", "cold", "unknown"
	// - sandbox_template: the resolved SandboxTemplateRef used to create the Sandbox, or "__unknown__"
	//   when the Sandbox carries no template annotation, or when no Sandbox was resolved at all.
	ClientClaimStartupLatency = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{ //nolint:promlinter // _ms name has shipped; rename to _seconds tracked in #2340.
			Name: "agent_sandbox_client_claim_startup_latency_ms",
			Help: "End-to-end latency from the client-recorded request time (the " +
				"agents.x-k8s.io/client-first-requested-at annotation) to the claim reaching Ready in milliseconds. " +
				"Note: Only recorded for claims carrying that annotation, and may be affected by clock skew " +
				"between the client and controller.",
			Buckets: claimLatencyBuckets,
		},
		[]string{"launch_type", "sandbox_template"},
	)

	// SandboxCreationLatency measures the time from Sandbox creation to the Sandbox Ready condition.
	// Labels:
	// - namespace: the namespace of the sandbox
	// - launch_type: "warm" | "cold" (defaults to cold when the launch-type label is absent)
	// - sandbox_template: the SandboxTemplateRef, or "__unknown__" when the Sandbox carries no template annotation.
	//
	// Recorded once by the core Sandbox reconciler for newly observed Sandboxes
	// outside its initial inventory. In-memory UID eligibility prevents readiness
	// flaps from recording another sample. Startups spanning controller restarts,
	// upgrades, or leader failover may be omitted. For warm-pool sandboxes this
	// fires when the pool member becomes Ready (including sandboxes that are never
	// claimed), not at claim adoption time.
	SandboxCreationLatency = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{ //nolint:promlinter // _ms name has shipped; rename to _seconds tracked in #2340.
			Name:    "agent_sandbox_creation_latency_ms",
			Help:    "Latency from Sandbox creation to its first transition to Ready in milliseconds; source timestamps have second-level Kubernetes precision. Sandboxes in the controller's initial inventory are excluded, so startups spanning restarts, upgrades, or leader failover may be omitted. Readiness flaps do not record another sample. For warm-pool sandboxes, observed at pool-member Ready (including unclaimed pool sandboxes), not at claim adoption.",
			Buckets: creationLatencyBuckets,
		},
		[]string{"namespace", "launch_type", "sandbox_template"},
	)

	// SandboxStageLatency measures time from Sandbox first-observed to each Ready-path stage.
	// Labels:
	// - namespace: the namespace of the sandbox
	// - launch_type: "warm", "cold", "unknown"
	// - owned_by: "SandboxClaim" | "SandboxWarmPool" | "None"
	// - stage: allowlisted stage name (see Stage* constants).
	// sandbox_template is omitted: template names are unbounded user input.
	SandboxStageLatency = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name: "agent_sandbox_stage_latency_seconds",
			Help: "Latency from the first active Sandbox reconcile to each Ready-path stage in seconds. " +
				"Baseline and stage timestamps are truncated to whole seconds, including controller-observed PVC binding; stages in the baseline's second record zero. " +
				"Sandboxes in the initial informer inventory and stages reached before the baseline are omitted. Tracking is in memory, so startups spanning controller restarts may be omitted. Each stage is recorded at most once; readiness flaps do not record another sample.",
			Buckets: stageLatencyBuckets,
		},
		[]string{"namespace", "launch_type", "owned_by", "stage"},
	)

	// ChildReconcileErrors counts Sandbox child-resource reconcile failures.
	// Labels:
	// - namespace: the namespace of the sandbox
	// - resource: "pod" | "pvc" | "service" | "networkpolicy"
	// - reason: allowlisted reconcile error reason.
	ChildReconcileErrors = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "agent_sandbox_child_reconcile_errors_total",
			Help: "Total number of Sandbox child-resource reconcile failures, labeled by namespace, resource, and allowlisted reason.",
		},
		[]string{"namespace", "resource", "reason"},
	)

	// TemplateReconcileErrors counts SandboxTemplate controller reconcile failures.
	// Labels:
	// - namespace: the namespace of the template
	// - reason: allowlisted reconcile error reason.
	TemplateReconcileErrors = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "agent_sandbox_template_reconcile_errors_total",
			Help: "Total number of SandboxTemplate reconcile failures, labeled by namespace and allowlisted reason.",
		},
		[]string{"namespace", "reason"},
	)

	// SandboxSuspendTotal counts Sandbox suspend lifecycle transitions by result.
	// Labels:
	// - namespace: the namespace of the sandbox
	// - sandbox_template: the SandboxTemplateRef annotation for claim/warm-pool Sandboxes, or "unknown" when absent or unowned.
	// - owned_by: "SandboxClaim" | "SandboxWarmPool" | "None".
	// - result: "requested" | "pod_terminated" | "error".
	SandboxSuspendTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "agent_sandbox_suspend_total",
			Help: "Total number of Sandbox suspend lifecycle events by result (requested: suspend initiated; " +
				"pod_terminated: backing Pod terminated and Suspended=True reached; error: suspend hit an error reason, " +
				"counted at most once per suspend). Note: pod_terminated and error are not recorded across controller restarts or leader changes.",
		},
		[]string{"namespace", "sandbox_template", "owned_by", "result"},
	)

	// SandboxSuspendLatency measures the time from the controller first observing operatingMode=Suspended
	// to the Sandbox reaching Suspended=True (PodTerminated).
	// Labels:
	// - namespace: the namespace of the sandbox
	// - sandbox_template: the SandboxTemplateRef annotation for claim/warm-pool Sandboxes, or "unknown" when absent or unowned.
	// - owned_by: "SandboxClaim" | "SandboxWarmPool" | "None".
	SandboxSuspendLatency = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{ //nolint:promlinter // _ms name has shipped; rename to _seconds tracked in #2340.
			Name: "agent_sandbox_suspend_latency_ms",
			Help: "Latency from the controller first observing operatingMode=Suspended to the Sandbox reaching " +
				"Suspended=True (PodTerminated), in milliseconds. Note: Not recorded across controller restarts or " +
				"leader changes, or for transitions that complete in the pass that starts them.",
			// Buckets for latency from 50ms to 10 minutes
			Buckets: []float64{50, 100, 250, 500, 1000, 2500, 5000, 10000, 30000, 60000, 120000, 240000, 300000, 600000},
		},
		[]string{"namespace", "sandbox_template", "owned_by"},
	)

	// SandboxResumeTotal counts Sandbox resume lifecycle transitions by result.
	// Labels:
	// - namespace: the namespace of the sandbox
	// - sandbox_template: the SandboxTemplateRef annotation for claim/warm-pool Sandboxes, or "unknown" when absent or unowned.
	// - owned_by: "SandboxClaim" | "SandboxWarmPool" | "None".
	// - result: "requested" | "ready" | "error".
	SandboxResumeTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "agent_sandbox_resume_total",
			Help: "Total number of Sandbox resume lifecycle events by result (requested: resume initiated from Suspended=True; " +
				"ready: Sandbox reached Ready=True; error: resume hit an error reason, counted at most once per resume). " +
				"Note: ready and error are not recorded across controller restarts or leader changes.",
		},
		[]string{"namespace", "sandbox_template", "owned_by", "result"},
	)

	// SandboxResumeLatency measures the time from the controller first observing a Sandbox leaving
	// a fully-suspended state (operatingMode set back to Running) to the Sandbox Ready condition becoming True.
	// Labels:
	// - namespace: the namespace of the sandbox
	// - sandbox_template: the SandboxTemplateRef annotation for claim/warm-pool Sandboxes, or "unknown" when absent or unowned.
	// - owned_by: "SandboxClaim" | "SandboxWarmPool" | "None".
	SandboxResumeLatency = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{ //nolint:promlinter // _ms name has shipped; rename to _seconds tracked in #2340.
			Name: "agent_sandbox_resume_latency_ms",
			Help: "Latency from the controller first observing operatingMode=Running (after a fully-suspended state) " +
				"to Sandbox Ready, in milliseconds. Note: Not recorded across controller restarts or leader changes, " +
				"or for transitions that complete in the pass that starts them.",
			// Buckets for latency from 50ms to 10 minutes; resume recreates the Pod.
			Buckets: []float64{50, 100, 250, 500, 1000, 2500, 5000, 10000, 30000, 60000, 120000, 240000, 300000, 600000},
		},
		[]string{"namespace", "sandbox_template", "owned_by"},
	)

	// SandboxFinishedTotal counts Sandboxes whose backing Pod reached a terminal phase (Finished=True).
	// Labels:
	// - namespace: the namespace of the sandbox
	// - sandbox_template: the SandboxTemplateRef annotation for claim/warm-pool Sandboxes, or "unknown" when absent or unowned.
	// - owned_by: "SandboxClaim" | "SandboxWarmPool" | "None".
	// - reason: "PodSucceeded" | "PodFailed".
	SandboxFinishedTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "agent_sandbox_finished_total",
			Help: "Total number of Sandboxes whose backing Pod reached a terminal phase (Finished=True).",
		},
		[]string{"namespace", "sandbox_template", "owned_by", "reason"},
	)

	// SandboxExpiredTotal counts Sandboxes that reached their shutdownTime and expired.
	// Labels:
	// - namespace: the namespace of the sandbox
	// - sandbox_template: the SandboxTemplateRef annotation for claim/warm-pool Sandboxes, or "unknown" when absent or unowned.
	// - owned_by: "SandboxClaim" | "SandboxWarmPool" | "None".
	// - shutdown_policy: "Delete" | "Retain".
	SandboxExpiredTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "agent_sandbox_expired_total",
			Help: "Total number of Sandboxes that reached their spec.shutdownTime and expired. " +
				"Note: SandboxClaim lifecycle expiry is not counted.",
		},
		[]string{"namespace", "sandbox_template", "owned_by", "shutdown_policy"},
	)

	// SandboxClaimCreationTotal counts the Sandboxes created or adopted for a SandboxClaim.
	// Labels:
	// - namespace: the namespace of the claim
	// - sandbox_template: the SandboxTemplateRef, or "__unknown__" when the created or adopted
	//   Sandbox carries no template annotation.
	// - launch_type: "warm", "cold"
	// - warmpool_name: for warm launches, the SandboxWarmPool owning the adopted Sandbox; always
	//   set, because verifySandboxCandidate rejects a candidate with no pool owner before adoption.
	//   For cold launches, the requested warm pool reference name (from
	//   SandboxClaim spec.warmPoolRef.name).
	// - pod_condition: "ready" when the Sandbox has Ready=True at creation/adoption time; otherwise "not_ready".
	// - created_by: the component that created the claim (e.g. "go-client", "python-client", "controller", "unknown").
	SandboxClaimCreationTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "agent_sandbox_claim_creation_total",
			Help: "Total number of Sandboxes created or adopted for a SandboxClaim.",
		},
		[]string{"namespace", "sandbox_template", "launch_type", "warmpool_name", "pod_condition", "created_by"},
	)

	// AgentSandboxesDesc describes the agent_sandboxes metric point-in-time counts.
	// Labels:
	// - namespace: the namespace of the sandbox
	// - ready_condition: "true" | "false"
	// - expired: "true" | "false"
	// - operating_mode: "Running" | "Suspended", from spec.operatingMode.
	// - launch_type: "warm" | "cold"
	// - sandbox_template: the SandboxTemplateRef, or "unknown" when the Sandbox carries no
	//   template annotation.
	//   This differs from the "__unknown__" sentinel used by SandboxClaim metrics.
	// - owned_by: "SandboxClaim" | "SandboxWarmPool" | "None".
	// - created_by: the component that created the sandbox (e.g. "go-client", "python-client", "controller", "unknown").
	AgentSandboxesDesc = prometheus.NewDesc(
		"agent_sandboxes",
		"Monitor the point-in-time number of sandboxes in the cluster.",
		[]string{"namespace", "ready_condition", "expired", "operating_mode", "launch_type", "sandbox_template", "owned_by", "created_by"},
		nil,
	)

	// AgentSandboxWarmPoolSizeDesc describes the agent_sandbox_warmpool_size metric.
	// Labels:
	// - namespace: the namespace of the warm pool
	// - warmpool_name: the name of the warm pool
	// - sandbox_template: the SandboxTemplateRef
	// - sandbox_status: "ready" | "pending" | "succeeded" | "failed".
	AgentSandboxWarmPoolSizeDesc = prometheus.NewDesc(
		"agent_sandbox_warmpool_size",
		"Number of sandboxes currently in each warm pool, labeled by sandbox status.",
		[]string{"namespace", "warmpool_name", "sandbox_template", "sandbox_status"},
		nil,
	)

	buildVersionInfo = version.Get()

	// BuildInfo exposes agent-sandbox-controller build metadata as a constant gauge.
	BuildInfo = prometheus.NewGaugeFunc(
		prometheus.GaugeOpts{
			Name: "agent_sandbox_build_info",
			Help: "Agent sandbox controller build metadata exposed as labels with a constant value of 1.",
			ConstLabels: prometheus.Labels{
				"git_version": buildVersionInfo.GitVersion,
				"git_commit":  buildVersionInfo.GitSHA,
				"build_date":  buildVersionInfo.BuildDate,
				"go_version":  buildVersionInfo.GoVersion,
				"compiler":    buildVersionInfo.Compiler,
				"platform":    buildVersionInfo.Platform,
			},
		},
		func() float64 { return 1 },
	)
)

// init registers custom metrics with the global controller-runtime registry.
func init() {
	metrics.Registry.MustRegister(ClaimStartupLatency)
	metrics.Registry.MustRegister(ClaimControllerStartupLatency)
	metrics.Registry.MustRegister(ClientClaimStartupLatency)
	metrics.Registry.MustRegister(SandboxCreationLatency)
	metrics.Registry.MustRegister(SandboxStageLatency)
	metrics.Registry.MustRegister(ChildReconcileErrors)
	metrics.Registry.MustRegister(TemplateReconcileErrors)
	metrics.Registry.MustRegister(SandboxSuspendTotal)
	metrics.Registry.MustRegister(SandboxSuspendLatency)
	metrics.Registry.MustRegister(SandboxResumeTotal)
	metrics.Registry.MustRegister(SandboxResumeLatency)
	metrics.Registry.MustRegister(SandboxFinishedTotal)
	metrics.Registry.MustRegister(SandboxExpiredTotal)
	metrics.Registry.MustRegister(SandboxClaimCreationTotal)
	metrics.Registry.MustRegister(BuildInfo)
}

// RecordClaimStartupLatency records the duration since the provided start time.
func RecordClaimStartupLatency(startTime time.Time, launchType, templateName string) {
	recordLatencyDuration(ClaimStartupLatency, time.Since(startTime), launchType, templateName)
}

// RecordClaimControllerStartupLatency records the duration since the provided controller start time.
func RecordClaimControllerStartupLatency(startTime time.Time, launchType, templateName string) {
	recordLatencyDuration(ClaimControllerStartupLatency, time.Since(startTime), launchType, templateName)
}

// RecordClientClaimStartupLatency records the duration since the client request time.
func RecordClientClaimStartupLatency(ctx context.Context, startTime time.Time, launchType, templateName string) {
	duration := float64(time.Since(startTime).Milliseconds())
	if duration < 0 {
		logger := log.FromContext(ctx)
		logger.V(1).Info("negative latency", "duration", duration, "launchType", launchType, "templateName", templateName)
		return
	}
	ClientClaimStartupLatency.WithLabelValues(launchType, templateName).Observe(duration)
}

// RecordSandboxCreationLatency records the measured latency duration for a sandbox creation.
func RecordSandboxCreationLatency(duration time.Duration, namespace, launchType, templateName string) {
	recordLatencyDuration(SandboxCreationLatency, duration, namespace, launchType, templateName)
}

func recordLatencyDuration(histogram *prometheus.HistogramVec, duration time.Duration, labelValues ...string) {
	if duration < 0 {
		return
	}
	histogram.WithLabelValues(labelValues...).Observe(float64(duration.Milliseconds()))
}

// RecordStageLatency records the measured latency for a single Sandbox Ready-path stage.
// The stage value is normalized to the allowlist; unknown stages become ReasonOther-equivalent "other".
func RecordStageLatency(duration time.Duration, namespace, launchType, ownedBy, stage string) {
	SandboxStageLatency.WithLabelValues(
		namespace,
		launchType,
		ownedBy,
		NormalizeStage(stage),
	).Observe(duration.Seconds())
}

// RecordChildReconcileError increments the child reconcile error counter.
func RecordChildReconcileError(namespace, resource, reason string) {
	ChildReconcileErrors.WithLabelValues(namespace, NormalizeResource(resource), NormalizeReason(reason)).Inc()
}

// RecordTemplateReconcileError increments the template reconcile error counter.
func RecordTemplateReconcileError(namespace, reason string) {
	TemplateReconcileErrors.WithLabelValues(namespace, NormalizeReason(reason)).Inc()
}

// NormalizeCreatedBy returns the createdBy label normalized to a known allow-list
// (go-client, python-client, controller) or "unknown" for anything else.
func NormalizeCreatedBy(createdBy string) string {
	switch createdBy {
	case "go-client", "python-client", "controller":
		return createdBy
	default:
		return "unknown"
	}
}

// NormalizeStage returns an allowlisted stage name or "other".
func NormalizeStage(stage string) string {
	switch stage {
	case StagePodCreated, StagePodScheduled, StagePodRunning, StagePodReady, StagePVCBound, StageServiceReady:
		return stage
	default:
		return ReasonOther
	}
}

// NormalizeResource returns an allowlisted child resource name or "other".
func NormalizeResource(resource string) string {
	switch resource {
	case ResourcePod, ResourcePVC, ResourceService, ResourceNetworkPolicy:
		return resource
	default:
		return ReasonOther
	}
}

// NormalizeReason returns an allowlisted reconcile error reason or "other".
func NormalizeReason(reason string) string {
	switch reason {
	case ReasonCreateFailed, ReasonUpdateConflict, ReasonOwnershipConflict, ReasonAdoptRefused, ReasonDeleteFailed, ReasonForbidden, ReasonOther:
		return reason
	default:
		return ReasonOther
	}
}

// ClassifyReconcileError maps an API error and optional semantic hint to an allowlisted reason.
// Forbidden and conflict take precedence over the hint so label values stay tied to API semantics.
func ClassifyReconcileError(err error, hint string) string {
	if err != nil {
		if apierrors.IsForbidden(err) {
			return ReasonForbidden
		}
		if apierrors.IsConflict(err) {
			return ReasonUpdateConflict
		}
	}
	return NormalizeReason(hint)
}

// SandboxMetricLabels holds common Prometheus labels derived from a Sandbox.
type SandboxMetricLabels struct {
	Namespace  string
	LaunchType string
	OwnedBy    string
}

// LabelsFromSandbox derives metric labels from a Sandbox's metadata and controller owner.
func LabelsFromSandbox(sandbox *sandboxv1beta1.Sandbox) SandboxMetricLabels {
	labels := SandboxMetricLabels{
		Namespace:  sandbox.Namespace,
		LaunchType: LaunchTypeCold,
		OwnedBy:    OwnedByNone,
	}
	if sandbox.Labels[sandboxv1beta1.SandboxLaunchTypeLabel] == sandboxv1beta1.SandboxLaunchTypeWarm {
		labels.LaunchType = LaunchTypeWarm
	}
	labels.OwnedBy = SandboxOwnedByLabel(sandbox)
	return labels
}

// SandboxTemplateLabel extracts the sandbox_template label value from a Sandbox's annotations,
// defaulting to "unknown" when absent.
func SandboxTemplateLabel(sandbox *sandboxv1beta1.Sandbox) string {
	if template, ok := sandbox.Annotations[sandboxv1beta1.SandboxTemplateRefAnnotation]; ok && template != "" {
		return template
	}
	return UnknownTemplateSentinel
}

// SandboxOwnedByLabel extracts the normalized owned_by label value ("SandboxClaim",
// "SandboxWarmPool", or "None") from a Sandbox's controller owner reference.
func SandboxOwnedByLabel(sandbox *sandboxv1beta1.Sandbox) string {
	controllerRef := metav1.GetControllerOf(sandbox)
	// Owner references keep the apiVersion that was current when they
	// were written; sandboxes created before the v1beta1 upgrade still
	// carry the v1alpha1 group version. Match on group, not version.
	if g, k := utils.GetGroupKind(controllerRef); g == extensionsv1beta1.GroupVersion.Group &&
		(k == extensionsv1beta1.SandboxClaimKind || k == extensionsv1beta1.SandboxWarmPoolKind) {
		return k
	}
	return OwnedByNone
}

// SandboxShutdownPolicyLabel extracts the shutdown_policy label value ("Delete" or "Retain")
// from a Sandbox's spec, defaulting to "Retain" when unset.
func SandboxShutdownPolicyLabel(sandbox *sandboxv1beta1.Sandbox) string {
	if sandbox.Spec.ShutdownPolicy != nil {
		return string(*sandbox.Spec.ShutdownPolicy)
	}
	return string(sandboxv1beta1.ShutdownPolicyRetain)
}

// SandboxOperatingModeLabel extracts the operating_mode label value ("Running" or "Suspended")
// from a Sandbox's spec, defaulting to "Running" when unset.
func SandboxOperatingModeLabel(sandbox *sandboxv1beta1.Sandbox) string {
	if sandbox.Spec.OperatingMode != "" {
		return string(sandbox.Spec.OperatingMode)
	}
	return string(sandboxv1beta1.SandboxOperatingModeRunning)
}

// RecordSandboxSuspend increments the total count of Sandbox suspend lifecycle events.
func RecordSandboxSuspend(namespace, templateName, ownedBy, result string) {
	SandboxSuspendTotal.WithLabelValues(namespace, templateName, ownedBy, result).Inc()
}

// RecordSandboxSuspendLatency records the measured latency duration for a Sandbox suspend.
func RecordSandboxSuspendLatency(duration time.Duration, namespace, templateName, ownedBy string) {
	recordLatencyDuration(SandboxSuspendLatency, duration, namespace, templateName, ownedBy)
}

// RecordSandboxResume increments the total count of Sandbox resume lifecycle events.
func RecordSandboxResume(namespace, templateName, ownedBy, result string) {
	SandboxResumeTotal.WithLabelValues(namespace, templateName, ownedBy, result).Inc()
}

// RecordSandboxResumeLatency records the measured latency duration for a Sandbox resume.
func RecordSandboxResumeLatency(duration time.Duration, namespace, templateName, ownedBy string) {
	recordLatencyDuration(SandboxResumeLatency, duration, namespace, templateName, ownedBy)
}

// RecordSandboxFinished increments the total count of Sandboxes reaching Finished=True.
func RecordSandboxFinished(namespace, templateName, ownedBy, reason string) {
	SandboxFinishedTotal.WithLabelValues(namespace, templateName, ownedBy, reason).Inc()
}

// RecordSandboxExpired increments the total count of Sandboxes that expired.
func RecordSandboxExpired(namespace, templateName, ownedBy, shutdownPolicy string) {
	SandboxExpiredTotal.WithLabelValues(namespace, templateName, ownedBy, shutdownPolicy).Inc()
}

// RecordSandboxClaimCreation increments the total count of Sandboxes created or adopted for a SandboxClaim.
// The createdBy value is automatically normalized.
func RecordSandboxClaimCreation(namespace, templateName, launchType, warmPoolName, podCondition, createdBy string) {
	SandboxClaimCreationTotal.WithLabelValues(namespace, templateName, launchType, warmPoolName, podCondition, NormalizeCreatedBy(createdBy)).Inc()
}
