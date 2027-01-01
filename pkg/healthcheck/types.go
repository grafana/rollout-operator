package healthcheck

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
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
	OutcomeProceed CheckOutcome = "proceed"
	OutcomeSkipped CheckOutcome = "skipped"
)

// TargetPods describes pods for ${targetMatchers} substitution.
type TargetPods struct {
	Names []string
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
	Checks []CheckEvaluation
	// ClientError is set when the Prometheus client could not be created.
	ClientError string
}

// Decision is the gate result for a single rollout step.
type Decision struct {
	// ShouldPause is true when the next rollout step must not start rolling yet.
	ShouldPause bool
	// Reason is a human-readable explanation when ShouldPause or a warning/misconfiguration occurred.
	Reason string
	// RequeueAfter is the delay until the next check is due, including when the
	// current decision permits progress. For a pause that the next call cannot fix
	// by itself, such as a broken binding, it is a fixed retry delay of 10 seconds.
	RequeueAfter time.Duration
}

// ComparisonException identifies a controller-proven transition that needs binding
// validation but no historical metric comparison. Callers must establish the proof.
type ComparisonException string

const (
	FirstZone         ComparisonException = "first zone"
	InitialDeployment ComparisonException = "first deployment"
	UnchangedRecovery ComparisonException = "unchanged recovery"
)

// Request is the input for a workload-neutral gate evaluation.
// Namespace, TargetKind, TargetName, WorkloadUID, RolloutRevision, and RolloutStep
// are required for bound-policy evaluation and jointly identify its cached state.
// RolloutGroup is for policy selection and observability, not state identity.
// Callers must supply the same identity to retry or forget an evaluation; none of
// these fields may be inferred from EventTarget, pod names, or a rollout group.
type Request struct {
	RolloutGroup string
	// WorkloadUID is metadata.uid of the workload, not its pods. It prevents a
	// recreated workload with the same namespace/kind/name from inheriting state.
	WorkloadUID types.UID
	// RolloutRevision identifies the desired workload version. It must change
	// whenever a new rollout begins, including an explicit restart or rollback.
	RolloutRevision string
	// RolloutStep identifies a transition within that revision. It must stay
	// stable across retries and change when the candidate/stable pod sets or
	// baseline timestamp change. It is an opaque identifier, not an ordinal.
	RolloutStep       string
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
	// ComparisonProblem describes unavailable or invalid comparison inputs. It is
	// ignored only for an absent binding or a policy with every check disabled.
	ComparisonProblem   string
	ComparisonException ComparisonException
}
