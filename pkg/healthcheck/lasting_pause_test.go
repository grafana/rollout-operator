package healthcheck

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/record"
)

// A lasting pause retries slowly. It sends one event for each new reason, not one event for each retry.
func TestLastingPauseRetriesSlowlyAndReportsEachReasonOnce(t *testing.T) {
	g, q, _, req := engineFixture(t, testCheck())
	recorder := record.NewFakeRecorder(20)
	g.recorder = recorder
	req.ComparisonProblem = "preceding zone has no recorded pre-update baseline"
	for i := 0; i < 5; i++ {
		decision := g.Evaluate(context.Background(), req)
		require.True(t, decision.ShouldPause)
		require.Equal(t, lastingPauseRetry, decision.RequeueAfter)
	}
	require.Empty(t, q.calls)
	require.Len(t, recorder.Events, 1)
	require.Contains(t, <-recorder.Events, eventBlocked)

	// A different reason is a new pause, so the gate reports it.
	req.ComparisonProblem = "zone pod population changed since its pre-update baseline"
	g.Evaluate(context.Background(), req)
	require.Len(t, recorder.Events, 1)
	<-recorder.Events

	// After a proceed decision, the same reason is new again.
	req.ComparisonProblem = ""
	req.ComparisonException = FirstZone
	require.False(t, g.Evaluate(context.Background(), req).ShouldPause)
	req.ComparisonException = ""
	req.ComparisonProblem = "zone pod population changed since its pre-update baseline"
	g.Evaluate(context.Background(), req)
	require.Len(t, recorder.Events, 1)
}

// Missing inputs pause even when the policy lets errors and missing data proceed.
func TestMissingInputsPauseDespiteProceedExceptions(t *testing.T) {
	check := testCheck()
	check.OnError = ResultPolicy{After: 1, Action: ActionProceed}
	check.OnNoData = ResultPolicy{After: 1, Action: ActionProceed}
	for name, change := range map[string]func(*Request){
		"no candidate pods": func(r *Request) { r.CandidatePods = nil },
		"no stable pods":    func(r *Request) { r.StablePods = []*corev1.Pod{nil} },
		"no baseline time":  func(r *Request) { r.BaselineTime = time.Time{} },
	} {
		t.Run(name, func(t *testing.T) {
			g, q, _, req := engineFixture(t, check)
			change(&req)
			for i := 0; i < 3; i++ {
				decision := g.Evaluate(context.Background(), req)
				require.True(t, decision.ShouldPause)
				require.Equal(t, lastingPauseRetry, decision.RequeueAfter)
				require.Contains(t, decision.Reason, "are required")
			}
			require.Empty(t, q.calls)
		})
	}
}

// A policy without checks pauses as a misconfiguration. It does not proceed.
func TestPolicyWithoutChecksPauses(t *testing.T) {
	g, q, _, req := engineFixture(t)
	g.metrics = NewMetrics(prometheus.NewRegistry())
	decision := g.Evaluate(context.Background(), req)
	require.True(t, decision.ShouldPause)
	require.Contains(t, decision.Reason, "has no checks")
	require.Empty(t, q.calls)
	require.Equal(t, 1.0, testutil.ToFloat64(g.metrics.Misconfigured.WithLabelValues(req.RolloutGroup)))
}

// The Prometheus querier sends the remaining context time as the server-side query timeout.
func TestPrometheusQuerierSendsServerTimeout(t *testing.T) {
	var timeouts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		timeouts = append(timeouts, r.Form.Get("timeout"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"scalar","result":[2000,"1"]}}`))
	}))
	defer server.Close()
	q, err := NewPrometheusQuerier(server.URL)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, _, err = q.Query(ctx, "1", time.Unix(2000, 0))
	require.NoError(t, err)
	_, _, err = q.Query(context.Background(), "1", time.Unix(2000, 0))
	require.NoError(t, err)

	require.Len(t, timeouts, 2)
	timeout, err := time.ParseDuration(timeouts[0])
	require.NoError(t, err)
	require.Greater(t, timeout, 50*time.Second)
	require.LessOrEqual(t, timeout, time.Minute)
	require.Empty(t, timeouts[1], "a context without a deadline sends no timeout")
}

// An informer resync sends the same generation again. The observer does not count it as an ignored update.
func TestObserverResyncIsNotAnIgnoredUpdate(t *testing.T) {
	metrics := NewMetrics(prometheus.NewRegistry())
	o := &Observer{cache: newConfigCache(), metrics: metrics, logger: log.NewNopLogger()}
	obj := observedPolicy()
	obj.SetGeneration(2)
	o.addOrUpdate(obj)
	o.addOrUpdate(obj)
	o.addOrUpdate(obj)
	require.Equal(t, 1.0, testutil.ToFloat64(metrics.ConfigurationsObserved.WithLabelValues("updated")))
	require.Zero(t, testutil.ToFloat64(metrics.ConfigurationsObserved.WithLabelValues("ignored")))

	older := obj.DeepCopy()
	older.SetGeneration(1)
	o.addOrUpdate(older)
	require.Equal(t, 1.0, testutil.ToFloat64(metrics.ConfigurationsObserved.WithLabelValues("ignored")))

	invalid := obj.DeepCopy()
	invalid.SetGeneration(3)
	require.NoError(t, unstructured.SetNestedField(invalid.Object, int64(42), "spec", "prometheusURL"))
	o.addOrUpdate(invalid)
	o.addOrUpdate(invalid)
	require.Equal(t, 1.0, testutil.ToFloat64(metrics.ConfigurationsObserved.WithLabelValues("invalid")), "a resync of an invalid policy is not a new error")
}
