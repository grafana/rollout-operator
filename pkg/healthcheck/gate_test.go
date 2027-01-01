package healthcheck

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

// A change of result kind starts a fresh streak; neither errors nor missing data
// count toward successful measurements or toward each other's exception threshold.
func TestPolicyResultStreaks(t *testing.T) {
	state := &rolloutState{}
	check := Check{Name: "check", OnError: ResultPolicy{After: 2, Action: ActionProceed}, OnNoData: ResultPolicy{After: 2, Action: ActionProceed}, RequiredSuccesses: 2}
	for i, tc := range []struct {
		result  EvaluationResult
		outcome CheckOutcome
	}{
		{ResultPass, OutcomePause}, {ResultFail, OutcomePause},
		{ResultPass, OutcomePause}, {ResultPass, OutcomePass},
		{ResultError, OutcomePause}, {ResultNoData, OutcomePause},
		{ResultError, OutcomePause}, {ResultError, OutcomeProceed},
		{ResultNoData, OutcomePause}, {ResultNoData, OutcomeProceed},
		{ResultFail, OutcomePause}, {ResultFail, OutcomePause},
		{ResultSkipped, OutcomeSkipped}, {ResultFail, OutcomePause},
	} {
		outcome, _ := state.applyCheckPolicy(check, CheckEvaluation{Result: tc.result}, time.Unix(int64(i), 0))
		require.Equal(t, tc.outcome, outcome, "evaluation %d", i)
	}
}

func TestMeasuredFailureNeverUsesProceedException(t *testing.T) {
	check := testCheck()
	check.OnError = ResultPolicy{Action: ActionProceed, After: 1}
	check.OnNoData = check.OnError
	g, q, _, req := engineFixture(t, check)
	q.sequence = sequence(5, 0.1, 0, 5, 0.1, 0, 5, 0.1, 0)
	for range 3 {
		require.True(t, g.Evaluate(context.Background(), req).ShouldPause)
		req.Now = req.Now.Add(check.Interval)
	}
	require.Len(t, q.calls, 9)
}

func TestGateLogsOutcomeWithoutRawQueries(t *testing.T) {
	check := testCheck()
	g, q, _, req := engineFixture(t, check)
	var logs bytes.Buffer
	g.logger = log.NewLogfmtLogger(&logs)
	q.sequence = sequence(5, 0.1, 0)
	require.True(t, g.Evaluate(context.Background(), req).ShouldPause)
	require.Contains(t, logs.String(), "action=pause")
	require.NotContains(t, logs.String(), check.Query)
	require.NotContains(t, logs.String(), check.SuccessQuery)
}
