package healthcheck

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/record"

	"github.com/grafana/rollout-operator/pkg/config"
)

type staticProvider struct {
	cfg *Config
}

func (s staticProvider) Lookup(name string) (*Config, error) {
	if s.cfg != nil && s.cfg.Name == name {
		return s.cfg, nil
	}
	return nil, nil
}

func TestGate_MisconfiguredPauses(t *testing.T) {
	recorder := record.NewFakeRecorder(10)
	eval := NewEvaluator(func(string) (Querier, error) {
		t.Fatal("should not query")
		return nil, nil
	}, nil, log.NewNopLogger())
	gate := NewGate(staticProvider{}, eval, nil, recorder, log.NewNopLogger())

	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ingester-zone-b",
			Annotations: map[string]string{
				config.RolloutHealthCheckAnnotationKey: "missing",
			},
			Labels: map[string]string{"rollout-group": "ingester"},
		},
	}
	decision := gate.Evaluate(context.Background(), Request{
		RolloutGroup:      "ingester",
		Namespace:         "ns",
		TargetName:        sts.Name,
		TargetKind:        "StatefulSet",
		TargetLabels:      sts.Labels,
		TargetAnnotations: sts.Annotations,
		EventTarget:       sts,
	})
	require.True(t, decision.ShouldPause)
	require.Positive(t, decision.RequeueAfter)
	require.Contains(t, decision.Reason, "was not found")
}

func TestGate_SelectorMismatchPauses(t *testing.T) {
	recorder := record.NewFakeRecorder(10)
	cfg := &Config{
		Name:     "hc",
		Selector: labels.SelectorFromSet(labels.Set{"rollout-group": "other"}),
	}
	gate := NewGate(staticProvider{cfg: cfg}, NewEvaluator(nil, nil, log.NewNopLogger()), nil, recorder, log.NewNopLogger())
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ingester-zone-b",
			Annotations: map[string]string{
				config.RolloutHealthCheckAnnotationKey: "hc",
			},
			Labels: map[string]string{"rollout-group": "ingester"},
		},
	}
	decision := gate.Evaluate(context.Background(), Request{
		RolloutGroup:      "ingester",
		TargetName:        sts.Name,
		TargetKind:        "StatefulSet",
		TargetLabels:      sts.Labels,
		TargetAnnotations: sts.Annotations,
		EventTarget:       sts,
	})
	require.True(t, decision.ShouldPause)
	require.Positive(t, decision.RequeueAfter)
	require.Contains(t, decision.Reason, "selector does not match")
}

func TestGate_ConsecutiveFailures(t *testing.T) {
	check := testCheck()
	check.FailurePolicy.ConsecutiveFailures = 3
	check.FailurePolicy.ConsecutiveSuccesses = 1
	check.FailurePolicy.ReevaluationInterval = time.Millisecond
	cfg := &Config{
		Name:          "hc",
		PrometheusURL: "http://prometheus",
		Selector:      labels.SelectorFromSet(labels.Set{"rollout-group": "ingester"}),
		Checks:        []Check{check},
	}

	failSeq := func() []func() (model.Value, error) {
		return []func() (model.Value, error){
			func() (model.Value, error) { return scalar(5), nil },
			func() (model.Value, error) { return scalar(0.1), nil },
			func() (model.Value, error) { return scalar(0), nil },
		}
	}

	q := &fakeQuerier{sequence: failSeq()}
	gate := NewGate(staticProvider{cfg: cfg}, NewEvaluator(func(string) (Querier, error) { return q, nil }, nil, log.NewNopLogger()), nil, record.NewFakeRecorder(10), log.NewNopLogger())
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "ingester-zone-b",
			Annotations: map[string]string{config.RolloutHealthCheckAnnotationKey: "hc"},
			Labels:      map[string]string{"rollout-group": "ingester"},
		},
	}

	now := time.Now()
	for i := 1; i <= 3; i++ {
		q.sequence = failSeq()
		q.seqIdx = 0

		req := requestForStatefulSet(sts)
		req.Now = now.Add(time.Duration(i) * time.Second)
		decision := gate.Evaluate(context.Background(), req)
		require.True(t, decision.ShouldPause, "iteration %d", i)
		if i < 3 {
			require.Contains(t, decision.Reason, "consecutive failures")
		}
	}
}

func TestGate_PausedDecisionReturnsNextEvaluationDelay(t *testing.T) {
	check := testCheck()
	check.FailurePolicy.ReevaluationInterval = time.Minute
	cfg := &Config{
		Name:          "hc",
		PrometheusURL: "http://prometheus",
		Selector:      labels.SelectorFromSet(labels.Set{"rollout-group": "ingester"}),
		Checks:        []Check{check},
	}
	failSequence := func() []func() (model.Value, error) {
		return []func() (model.Value, error){
			func() (model.Value, error) { return scalar(5), nil },
			func() (model.Value, error) { return scalar(0.1), nil },
			func() (model.Value, error) { return scalar(0), nil },
		}
	}
	q := &fakeQuerier{sequence: failSequence()}
	gate := NewGate(staticProvider{cfg: cfg}, NewEvaluator(func(string) (Querier, error) { return q, nil }, nil, log.NewNopLogger()), nil, nil, log.NewNopLogger())
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "ingester-zone-b",
			Annotations: map[string]string{config.RolloutHealthCheckAnnotationKey: "hc"},
			Labels:      map[string]string{"rollout-group": "ingester"},
		},
	}
	now := time.Now()
	req := requestForStatefulSet(sts)
	req.Now = now

	decision := gate.Evaluate(context.Background(), req)
	require.True(t, decision.ShouldPause)
	require.Equal(t, time.Minute, decision.RequeueAfter)
	require.Len(t, q.calls, 3)

	req.Now = now.Add(20 * time.Second)
	decision = gate.Evaluate(context.Background(), req)
	require.True(t, decision.ShouldPause)
	require.Equal(t, 40*time.Second, decision.RequeueAfter)
	require.Len(t, q.calls, 3, "cached decision must not query before the deadline")

	q.sequence = failSequence()
	q.seqIdx = 0
	req.Now = now.Add(time.Minute)
	decision = gate.Evaluate(context.Background(), req)
	require.True(t, decision.ShouldPause)
	require.Equal(t, time.Minute, decision.RequeueAfter)
	require.Len(t, q.calls, 6)
}

func TestGate_LogsPolicyOutcomeWithoutQueries(t *testing.T) {
	check := testCheck()
	cfg := &Config{
		Name:          "hc",
		PrometheusURL: "http://prometheus",
		Selector:      labels.SelectorFromSet(labels.Set{"rollout-group": "ingester"}),
		Checks:        []Check{check},
	}
	q := &fakeQuerier{sequence: []func() (model.Value, error){
		func() (model.Value, error) { return scalar(5), nil },
		func() (model.Value, error) { return scalar(0.1), nil },
		func() (model.Value, error) { return scalar(0), nil },
	}}
	var logs bytes.Buffer
	logger := log.NewLogfmtLogger(&logs)
	gate := NewGate(staticProvider{cfg: cfg}, NewEvaluator(func(string) (Querier, error) { return q, nil }, nil, logger), nil, nil, logger)
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "ingester-zone-b",
			Annotations: map[string]string{config.RolloutHealthCheckAnnotationKey: "hc"},
			Labels:      map[string]string{"rollout-group": "ingester"},
		},
	}

	req := requestForStatefulSet(sts)
	req.Now = time.Now()
	decision := gate.Evaluate(context.Background(), req)

	require.True(t, decision.ShouldPause)
	output := logs.String()
	require.Contains(t, output, "msg=\"health check policy applied\"")
	require.Contains(t, output, "policy=hc")
	require.Contains(t, output, "check=errors")
	require.Contains(t, output, "action=pause")
	require.Contains(t, output, "current_value=5")
	require.Contains(t, output, "baseline_value=0.1")
	require.Contains(t, output, "consecutive_results=1")
	require.False(t, strings.Contains(output, check.Query))
	require.False(t, strings.Contains(output, check.SuccessQuery))
}

func TestGate_WarnOnFailureExceeded(t *testing.T) {
	check := testCheck()
	check.FailurePolicy.ConsecutiveFailures = 1
	check.FailurePolicy.ExceededAction = ActionWarn
	check.FailurePolicy.ReevaluationInterval = time.Millisecond
	cfg := &Config{
		Name:          "hc",
		PrometheusURL: "http://prometheus",
		Selector:      labels.SelectorFromSet(labels.Set{"rollout-group": "ingester"}),
		Checks:        []Check{check},
	}
	q := &fakeQuerier{sequence: []func() (model.Value, error){
		func() (model.Value, error) { return scalar(5), nil },
		func() (model.Value, error) { return scalar(0.1), nil },
		func() (model.Value, error) { return scalar(0), nil },
	}}
	gate := NewGate(staticProvider{cfg: cfg}, NewEvaluator(func(string) (Querier, error) { return q, nil }, nil, log.NewNopLogger()), nil, record.NewFakeRecorder(10), log.NewNopLogger())
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "ingester-zone-b",
			Annotations: map[string]string{config.RolloutHealthCheckAnnotationKey: "hc"},
			Labels:      map[string]string{"rollout-group": "ingester"},
		},
	}
	req := requestForStatefulSet(sts)
	req.Now = time.Now()
	decision := gate.Evaluate(context.Background(), req)
	require.False(t, decision.ShouldPause)
	require.NotEmpty(t, decision.Reason)
}

func TestGate_ErrorRetriesAcrossReconciles(t *testing.T) {
	check := testCheck()
	check.ErrorPolicy.MaxAttempts = 3
	check.ErrorPolicy.RetryInterval = time.Millisecond
	check.ErrorPolicy.ExhaustedAction = ActionPause
	cfg := &Config{
		Name:          "hc",
		PrometheusURL: "http://prometheus",
		Selector:      labels.SelectorFromSet(labels.Set{"rollout-group": "ingester"}),
		Checks:        []Check{check},
	}
	q := &fakeQuerier{sequence: []func() (model.Value, error){
		func() (model.Value, error) { return nil, errors.New("boom") },
	}}
	gate := NewGate(staticProvider{cfg: cfg}, NewEvaluator(func(string) (Querier, error) { return q, nil }, nil, log.NewNopLogger()), nil, record.NewFakeRecorder(10), log.NewNopLogger())
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "ingester-zone-b",
			Annotations: map[string]string{config.RolloutHealthCheckAnnotationKey: "hc"},
			Labels:      map[string]string{"rollout-group": "ingester"},
		},
	}
	now := time.Now()
	for i := 1; i <= 3; i++ {
		q.seqIdx = 0
		q.sequence = []func() (model.Value, error){
			func() (model.Value, error) { return nil, errors.New("boom") },
		}
		req := requestForStatefulSet(sts)
		req.Now = now.Add(time.Duration(i) * time.Second)
		decision := gate.Evaluate(context.Background(), req)
		require.True(t, decision.ShouldPause, "attempt %d", i)
		if i < 3 {
			require.Contains(t, decision.Reason, "attempt")
		} else {
			require.Contains(t, decision.Reason, "after 3 attempts")
		}
	}
}

func TestGate_ConsecutiveSuccessesRequired(t *testing.T) {
	check := testCheck()
	check.FailurePolicy.ConsecutiveSuccesses = 2
	check.FailurePolicy.ConsecutiveFailures = 3
	check.FailurePolicy.ReevaluationInterval = time.Millisecond
	cfg := &Config{
		Name:          "hc",
		PrometheusURL: "http://prometheus",
		Selector:      labels.SelectorFromSet(labels.Set{"rollout-group": "ingester"}),
		Checks:        []Check{check},
	}
	passSeq := func() []func() (model.Value, error) {
		return []func() (model.Value, error){
			func() (model.Value, error) { return scalar(0.1), nil },
			func() (model.Value, error) { return scalar(0.2), nil },
			func() (model.Value, error) { return scalar(1), nil },
		}
	}
	q := &fakeQuerier{sequence: passSeq()}
	gate := NewGate(staticProvider{cfg: cfg}, NewEvaluator(func(string) (Querier, error) { return q, nil }, nil, log.NewNopLogger()), nil, record.NewFakeRecorder(10), log.NewNopLogger())
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "ingester-zone-b",
			Annotations: map[string]string{config.RolloutHealthCheckAnnotationKey: "hc"},
			Labels:      map[string]string{"rollout-group": "ingester"},
		},
	}
	now := time.Now()
	q.sequence = passSeq()
	req := requestForStatefulSet(sts)
	req.Now = now
	decision := gate.Evaluate(context.Background(), req)
	require.True(t, decision.ShouldPause)
	require.Contains(t, decision.Reason, "consecutive successes")

	q.seqIdx = 0
	q.sequence = passSeq()
	req.Now = now.Add(time.Second)
	decision = gate.Evaluate(context.Background(), req)
	require.False(t, decision.ShouldPause)
	require.Empty(t, decision.Reason)
}

func requestForStatefulSet(sts *appsv1.StatefulSet) Request {
	return Request{
		WorkloadUID:       "workload-1",
		RolloutRevision:   "revision-1",
		RolloutStep:       "step-1",
		BaselineTime:      time.Unix(1000, 0),
		CandidatePods:     []*corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Name: "candidate"}}},
		StablePods:        []*corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Name: "stable"}}},
		RolloutGroup:      "ingester",
		Namespace:         "ns",
		TargetName:        sts.Name,
		TargetKind:        "StatefulSet",
		TargetLabels:      sts.Labels,
		TargetAnnotations: sts.Annotations,
		EventTarget:       sts,
	}
}

// A change of result kind starts a fresh streak; failures must not accumulate
// through errors, nor query errors through no-data responses.
func TestPolicyResultStreaks(t *testing.T) {
	g := NewGate(nil, nil, nil, nil, log.NewNopLogger())
	check := Check{Name: "check", ErrorPolicy: RetryPolicy{MaxAttempts: 2, ExhaustedAction: ActionWarn}, NoDataPolicy: RetryPolicy{MaxAttempts: 2, ExhaustedAction: ActionDisabled}, FailurePolicy: FailurePolicy{ConsecutiveSuccesses: 2, ConsecutiveFailures: 2, ExceededAction: ActionWarn}}
	for i, tc := range []struct {
		result  EvaluationResult
		outcome CheckOutcome
	}{
		{ResultPass, OutcomePause}, {ResultFail, OutcomePause},
		{ResultPass, OutcomePause}, {ResultPass, OutcomePass},
		{ResultError, OutcomePause}, {ResultNoData, OutcomePause},
		{ResultError, OutcomePause}, {ResultError, OutcomeWarn},
		{ResultNoData, OutcomePause}, {ResultNoData, OutcomeSkipped},
		{ResultFail, OutcomePause}, {ResultFail, OutcomeWarn},
		{ResultSkipped, OutcomeSkipped}, {ResultFail, OutcomePause},
	} {
		outcome, _ := g.applyCheckPolicy("workload", "policy", check, CheckEvaluation{Result: tc.result}, time.Unix(int64(i), 0))
		require.Equal(t, tc.outcome, outcome, "evaluation %d", i)
	}
}
