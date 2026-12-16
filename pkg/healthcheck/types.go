package healthcheck

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// EvaluationResult is the raw outcome of evaluating a single check before policy mapping.
type EvaluationResult string

const (
	ResultPass    EvaluationResult = "pass"
	ResultFail    EvaluationResult = "fail"
	ResultNoData  EvaluationResult = "no_data"
	ResultError   EvaluationResult = "error"
	ResultSkipped EvaluationResult = "skipped"
)

// CheckOutcome is the action taken after mapping an EvaluationResult through policies.
type CheckOutcome string

const (
	OutcomePass    CheckOutcome = "pass"
	OutcomePause   CheckOutcome = "pause"
	OutcomeWarn    CheckOutcome = "warn"
	OutcomeSkipped CheckOutcome = "skipped"
)

// TargetPods describes pods for ${targetMatchers} substitution.
type TargetPods struct {
	Names []string
	// Zones are optional metric target identifiers (typically the pod "name" label).
	Zones []string
}

// EvaluateRequest holds inputs for evaluating a RolloutHealthCheck against a rollout group.
type EvaluateRequest struct {
	Config        *Config
	Namespace     string
	RolloutGroup  string
	CandidatePods TargetPods
	StablePods    TargetPods
	BaselineTime  time.Time
	Now           time.Time
}

// CheckEvaluation is the raw result of one check.
type CheckEvaluation struct {
	Name          string
	Result        EvaluationResult
	Message       string
	CurrentValue  *float64
	BaselineValue *float64
	QueryType     string
}

// EvaluateResponse is the aggregate raw result of all checks.
type EvaluateResponse struct {
	Checks  []CheckEvaluation
	Results map[string]EvaluationResult
	// ClientError is set when the Prometheus client could not be created.
	ClientError string
}

// Decision is the gate result for a single rollout step.
type Decision struct {
	// ShouldPause is true when the next rollout step must not start rolling yet.
	ShouldPause bool
	// Reason is a human-readable explanation when ShouldPause or a warning/misconfiguration occurred.
	Reason string
	// RequeueAfter is the delay until a paused decision should be evaluated again.
	RequeueAfter time.Duration
}

// Request is the input for a workload-neutral gate evaluation.
type Request struct {
	RolloutGroup string
	// StateKey isolates cached policy progress when workloads share a rollout group.
	// Controllers must include workload identity and rollout revision to avoid sharing
	// policy progress across workloads or successive rollouts.
	StateKey          string
	Namespace         string
	TargetName        string
	TargetKind        string
	TargetLabels      map[string]string
	TargetAnnotations map[string]string
	EventTarget       runtime.Object
	CandidatePods     []*corev1.Pod
	StablePods        []*corev1.Pod
	BaselineTime      time.Time
	Now               time.Time
}
