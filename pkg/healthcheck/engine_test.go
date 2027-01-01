package healthcheck

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	promv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/record"

	"github.com/grafana/rollout-operator/pkg/config"
)

func engineFixture(t *testing.T, checks ...Check) (*Gate, *fakeQuerier, *Config, Request) {
	t.Helper()
	cfg := &Config{Name: "hc", UID: "policy-1", Namespace: "ns", Generation: 1, PrometheusURL: "http://prometheus", Selector: labels.SelectorFromSet(labels.Set{"rollout-group": "ingester"}), Checks: checks}
	q := &fakeQuerier{}
	g := NewGate(staticProvider{cfg}, NewEvaluator(func(string) (Querier, error) { return q, nil }, nil, log.NewNopLogger()), nil, nil, log.NewNopLogger())
	target := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: "ns", Labels: map[string]string{"rollout-group": "ingester"}, Annotations: map[string]string{config.RolloutHealthCheckAnnotationKey: "hc"}}}
	req := requestForStatefulSet(target)
	req.Now = time.Unix(2000, 0)
	return g, q, cfg, req
}
func sequence(values ...float64) []func() (model.Value, error) {
	out := make([]func() (model.Value, error), 0, len(values))
	for _, v := range values {
		out = append(out, func() (model.Value, error) { return scalar(v), nil })
	}
	return out
}
func TestGateIndependentDeadlines(t *testing.T) {
	fast, slow := testCheck(), testCheck()
	fast.Name = "fast"
	slow.Name = "slow"
	fast.Interval = 10 * time.Second
	slow.Interval = time.Minute
	slow.RequiredSuccesses = 2
	g, q, _, req := engineFixture(t, fast, slow)
	q.sequence = append([]func() (model.Value, error){func() (model.Value, error) { return nil, errors.New("unreachable") }}, sequence(1, 1, 1)...)
	d := g.Evaluate(context.Background(), req)
	require.True(t, d.ShouldPause)
	require.Equal(t, 10*time.Second, d.RequeueAfter)
	require.Len(t, q.calls, 4)
	req.Now = req.Now.Add(10 * time.Second)
	q.sequence = append(q.sequence, sequence(1, 1, 1)...)
	d = g.Evaluate(context.Background(), req)
	require.True(t, d.ShouldPause)
	require.Len(t, q.calls, 7, "only the due check may query")
	require.Contains(t, d.Reason, "consecutive successes")
	require.Equal(t, fast.Interval, d.RequeueAfter)
}
func TestGateStateInvalidation(t *testing.T) {
	for _, change := range []string{"policy generation", "policy recreation", "workload", "workload recreation", "rollout revision", "rollout step", "binding removal", "selector mismatch"} {
		t.Run(change, func(t *testing.T) {
			c := testCheck()
			c.RequiredSuccesses = 2
			c.Interval = time.Minute
			g, q, cfg, req := engineFixture(t, c)
			q.sequence = sequence(1, 1, 1, 1, 1, 1)
			require.True(t, g.Evaluate(context.Background(), req).ShouldPause)
			switch change {
			case "policy generation":
				cfg.Generation++
			case "policy recreation":
				cfg.UID = "policy-2"
			case "workload":
				req.TargetName = "other"
			case "rollout revision":
				req.RolloutRevision = "revision-2"
			case "workload recreation":
				req.WorkloadUID = "workload-2"
			case "rollout step":
				req.RolloutStep = "step-2"
			case "binding removal":
				req.TargetAnnotations = nil
				require.False(t, g.Evaluate(context.Background(), req).ShouldPause)
				req.TargetAnnotations = map[string]string{config.RolloutHealthCheckAnnotationKey: "hc"}
			case "selector mismatch":
				req.TargetLabels = nil
				require.True(t, g.Evaluate(context.Background(), req).ShouldPause)
				req.TargetLabels = map[string]string{"rollout-group": "ingester"}
			}
			req.Now = req.Now.Add(time.Second)
			d := g.Evaluate(context.Background(), req)
			require.True(t, d.ShouldPause)
			require.Contains(t, d.Reason, "have 1")
			require.Len(t, q.calls, 6)
		})
	}
}
func TestGateErrorsBreakConsecutiveSuccesses(t *testing.T) {
	c := testCheck()
	c.RequiredSuccesses = 2
	c.Interval = time.Second
	g, q, _, req := engineFixture(t, c)
	q.sequence = append(sequence(1, 1, 1), func() (model.Value, error) { return nil, errors.New("timeout") })
	q.sequence = append(q.sequence, sequence(1, 1, 1)...)
	for i := 0; i < 3; i++ {
		require.True(t, g.Evaluate(context.Background(), req).ShouldPause)
		req.Now = req.Now.Add(time.Second)
	}
	require.Len(t, q.calls, 7)
}
func TestGateAllDisabledDoesNotCreateClient(t *testing.T) {
	c := testCheck()
	c.Disabled = true
	g, _, _, req := engineFixture(t, c)
	g.evaluator.factory = func(string) (Querier, error) { t.Fatal("disabled checks must not create a client"); return nil, nil }
	require.False(t, g.Evaluate(context.Background(), req).ShouldPause)
}
func TestGateNoDataAndClientFailuresFollowPolicies(t *testing.T) {
	for _, clientError := range []bool{false, true} {
		c := testCheck()
		c.Interval = time.Second
		c.OnNoData = ResultPolicy{After: 2, Action: ActionProceed}
		c.OnError = c.OnNoData
		g, q, _, req := engineFixture(t, c)
		q.sequence = []func() (model.Value, error){func() (model.Value, error) { return model.Vector{}, nil }, func() (model.Value, error) { return model.Vector{}, nil }}
		if clientError {
			g.evaluator.factory = func(string) (Querier, error) { return nil, errors.New("client error") }
		}
		d := g.Evaluate(context.Background(), req)
		require.True(t, d.ShouldPause)
		require.Equal(t, time.Second, d.RequeueAfter)
		req.Now = req.Now.Add(time.Second)
		d = g.Evaluate(context.Background(), req)
		require.False(t, d.ShouldPause)
		require.NotEmpty(t, d.Reason)
	}
}
func TestGateSerializesConcurrentReconciles(t *testing.T) {
	c := testCheck()
	c.Interval = time.Minute
	g, q, _, req := engineFixture(t, c)
	q.sequence = sequence(1, 1, 1)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); g.Evaluate(context.Background(), req) }()
	}
	wg.Wait()
	require.Len(t, q.calls, 3)
}
func TestGateGroupMetricsAndEvents(t *testing.T) {
	c := testCheck()
	c.Interval = time.Minute
	g, q, _, req := engineFixture(t, c)
	reg := prometheus.NewRegistry()
	g.metrics = NewMetrics(reg)
	rec := record.NewFakeRecorder(10)
	g.recorder = rec
	q.sequence = sequence(1, 1, 0)
	require.True(t, g.Evaluate(context.Background(), req).ShouldPause)
	require.Contains(t, <-rec.Events, eventBlocked)
	bypass := req
	bypass.TargetName = "another-workload"
	bypass.TargetAnnotations = nil
	require.False(t, g.Evaluate(context.Background(), bypass).ShouldPause)
	require.Equal(t, 1.0, testutil.ToFloat64(g.metrics.Blocked.WithLabelValues("ingester")))
	g.Forget(req)
	require.Equal(t, 0.0, testutil.ToFloat64(g.metrics.Blocked.WithLabelValues("ingester")))
}
func TestScalarContract(t *testing.T) {
	for _, value := range []model.Value{scalar(math.NaN()), model.Vector{}} {
		v, err := valueToScalar(value)
		require.NoError(t, err)
		require.Nil(t, v)
	}
	for _, value := range []model.Value{scalar(math.Inf(1)), model.Vector{&model.Sample{Value: 1}}, model.Matrix{}} {
		_, err := valueToScalar(value)
		require.Error(t, err)
	}
	require.Equal(t, `namespace="ns",pod=~"a\\.b"`, buildTargetMatchers("ns", TargetPods{Names: []string{"a.b"}}))
	require.Equal(t, `(-1) * (2)`, substituteSuccessQuery(`${current} * ${baseline}`, -1, 2))
}
func TestPrometheusHTTPQueries(t *testing.T) {
	var times, queries []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		times = append(times, r.Form.Get("time"))
		queries = append(queries, r.Form.Get("query"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"scalar","result":[2000,%q]}}`, []string{"0.1", "0.2", "1"}[len(queries)-1])
	}))
	defer server.Close()
	c := testCheck()
	e := NewEvaluator(nil, nil, log.NewNopLogger())
	resp := e.Evaluate(context.Background(), EvaluateRequest{Config: &Config{PrometheusURL: server.URL, Checks: []Check{c}}, Namespace: "ns", CandidatePods: TargetPods{Names: []string{"candidate"}}, StablePods: TargetPods{Names: []string{"stable"}}, BaselineTime: time.Unix(1000, 0), Now: time.Unix(2000, 0)})
	require.Equal(t, ResultPass, resp.Checks[0].Result)
	require.Equal(t, []string{"2000", "1000", "2000"}, times)
	require.Contains(t, queries[0], `pod=~"candidate"`)
	require.Contains(t, queries[1], `pod=~"stable"`)
	require.Contains(t, queries[0], `[1m]`)
	require.Contains(t, queries[1], `[2m]`)
	require.Contains(t, queries[2], "(0.1)")
	require.Contains(t, queries[2], "(0.2)")
}

type warningQuerier struct{}

func (warningQuerier) Query(context.Context, string, time.Time) (model.Value, promv1.Warnings, error) {
	return scalar(1), promv1.Warnings{"partial response"}, nil
}
func TestUncertainQueryResults(t *testing.T) {
	e := NewEvaluator(nil, nil, log.NewNopLogger())
	c := testCheck()
	_, result, _ := e.queryScalarOnce(context.Background(), warningQuerier{}, "query", time.Now(), "group", c, "current")
	require.Equal(t, ResultError, result)
	for _, value := range []float64{2, -1, math.Inf(1)} {
		q := &fakeQuerier{sequence: sequence(1, 1, value)}
		req := EvaluateRequest{Namespace: "ns", CandidatePods: TargetPods{Names: []string{"candidate"}}, StablePods: TargetPods{Names: []string{"stable"}}, BaselineTime: time.Unix(1000, 0), Now: time.Unix(2000, 0)}
		result := e.evaluateCheck(context.Background(), q, c, "candidate", "stable", req)
		require.Equal(t, ResultError, result.Result)
	}
}
func TestInvalidTargetsDoNotQuery(t *testing.T) {
	e := NewEvaluator(nil, nil, log.NewNopLogger())
	c := testCheck()
	for _, req := range []EvaluateRequest{
		{Namespace: "ns", BaselineTime: time.Unix(1000, 0)},
		{Namespace: "ns", CandidatePods: TargetPods{Names: []string{"candidate"}}, StablePods: TargetPods{Names: []string{"stable"}}},
	} {
		q := &fakeQuerier{}
		result := e.evaluateCheck(context.Background(), q, c, "candidate", "stable", req)
		require.Contains(t, []EvaluationResult{ResultNoData, ResultError}, result.Result)
		require.Empty(t, q.calls)
	}
}
func TestGateExplicitDisableAndBindingMetrics(t *testing.T) {
	c := testCheck()
	c.Disabled = true
	g, q, cfg, req := engineFixture(t, c)
	q.sequence = sequence(1, 1, 0)
	require.False(t, g.Evaluate(context.Background(), req).ShouldPause)
	g.metrics = NewMetrics(prometheus.NewRegistry())
	req.TargetLabels = nil
	require.True(t, g.Evaluate(context.Background(), req).ShouldPause)
	require.Equal(t, 1.0, testutil.ToFloat64(g.metrics.Misconfigured.WithLabelValues(req.RolloutGroup)))
	req.TargetLabels = map[string]string{"rollout-group": "ingester"}
	cfg.Checks[0].Disabled = true
	require.False(t, g.Evaluate(context.Background(), req).ShouldPause)
	require.Zero(t, testutil.ToFloat64(g.metrics.Misconfigured.WithLabelValues(req.RolloutGroup)))
}

func TestGateRequiresExplicitIdentity(t *testing.T) {
	for _, field := range []string{"namespace", "kind", "name", "uid", "revision", "step"} {
		t.Run(field, func(t *testing.T) {
			g, q, cfg, req := engineFixture(t, testCheck())
			cfg.Namespace = ""
			switch field {
			case "namespace":
				req.Namespace = ""
			case "kind":
				req.TargetKind = ""
			case "name":
				req.TargetName = ""
			case "uid":
				req.WorkloadUID = ""
			case "revision":
				req.RolloutRevision = ""
			case "step":
				req.RolloutStep = ""
			}
			d := g.Evaluate(context.Background(), req)
			require.True(t, d.ShouldPause)
			require.Contains(t, d.Reason, "are required")
			require.Empty(t, q.calls)
		})
	}
}
func TestInvalidPolicyPausesUntilCorrectedOrBindingRemoved(t *testing.T) {
	g, q, _, req := engineFixture(t, testCheck())
	cache := newConfigCache()
	g.provider = cache
	policy := observedPolicy()
	policy.SetName("hc")
	_, _, err := cache.addOrUpdateRaw(policy)
	require.NoError(t, err)
	invalid := policy.DeepCopy()
	invalid.SetGeneration(2)
	require.NoError(t, unstructured.SetNestedField(invalid.Object, int64(42), "spec", "prometheusURL"))
	_, _, err = cache.addOrUpdateRaw(invalid)
	require.Error(t, err)
	d := g.Evaluate(context.Background(), req)
	require.True(t, d.ShouldPause)
	require.Contains(t, d.Reason, "is invalid")
	require.Empty(t, q.calls)
	// An older valid event must not overwrite the invalid newer version.
	_, _, err = cache.addOrUpdateRaw(policy)
	require.NoError(t, err)
	d = g.Evaluate(context.Background(), req)
	require.True(t, d.ShouldPause)
	policy.SetGeneration(3)
	_, _, err = cache.addOrUpdateRaw(policy)
	require.NoError(t, err)
	q.sequence = sequence(1, 1, 1)
	require.False(t, g.Evaluate(context.Background(), req).ShouldPause)
	invalid.SetGeneration(4)
	_, _, err = cache.addOrUpdateRaw(invalid)
	require.Error(t, err)
	deleted, _ := cache.delete(string(invalid.GetUID()), 4, invalid.GetName())
	require.True(t, deleted)
	d = g.Evaluate(context.Background(), req)
	require.True(t, d.ShouldPause)
	require.Contains(t, d.Reason, "was not found")
	req.TargetAnnotations = nil
	require.False(t, g.Evaluate(context.Background(), req).ShouldPause)
}

type blockingEvaluation struct {
	started, release chan struct{}
	once             sync.Once
}

func (q *blockingEvaluation) Query(ctx context.Context, _ string, _ time.Time) (model.Value, promv1.Warnings, error) {
	q.once.Do(func() { close(q.started) })
	select {
	case <-q.release:
		return scalar(1), nil, nil
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
}
func TestForgetSerializesWithEvaluation(t *testing.T) {
	c := testCheck()
	c.RequiredSuccesses = 2
	c.Interval = time.Minute
	g, _, _, req := engineFixture(t, c)
	q := &blockingEvaluation{started: make(chan struct{}), release: make(chan struct{})}
	g.evaluator.factory = func(string) (Querier, error) { return q, nil }
	evaluated := make(chan Decision, 1)
	go func() { evaluated <- g.Evaluate(context.Background(), req) }()
	<-q.started
	forgotten := make(chan struct{})
	go func() { g.Forget(req); close(forgotten) }()
	select {
	case <-forgotten:
		t.Fatal("cleanup overtook in-flight evaluation")
	case <-time.After(20 * time.Millisecond):
	}
	close(q.release)
	require.True(t, (<-evaluated).ShouldPause)
	<-forgotten
	// A fresh call must start again at one success rather than inheriting state.
	require.True(t, g.Evaluate(context.Background(), req).ShouldPause)
}

func TestGateDiscardsResultsWhenPolicyChangesDuringQuery(t *testing.T) {
	for _, change := range []string{"updated", "deleted", "invalid", "unready", "selector mismatch", "namespace mismatch"} {
		t.Run(change, func(t *testing.T) {
			g, _, cfg, req := engineFixture(t, testCheck())
			o := &Observer{cache: newConfigCache()}
			_, _ = o.cache.addOrUpdate(cfg)
			o.ready.Store(true)
			g.provider = o
			q := &blockingEvaluation{started: make(chan struct{}), release: make(chan struct{})}
			g.evaluator.factory = func(string) (Querier, error) { return q, nil }
			done := make(chan Decision, 1)
			go func() { done <- g.Evaluate(context.Background(), req) }()
			<-q.started
			switch change {
			case "updated":
				next := *cfg
				next.Generation++
				_, _ = o.cache.addOrUpdate(&next)
			case "selector mismatch", "namespace mismatch":
				next := *cfg
				next.Generation++
				if change == "selector mismatch" {
					next.Selector = labels.Nothing()
				} else {
					next.Namespace = "other"
				}
				_, _ = o.cache.addOrUpdate(&next)
			case "deleted":
				o.cache.delete(cfg.UID, cfg.Generation, cfg.Name)
			case "invalid":
				obj := observedPolicy()
				obj.SetName(cfg.Name)
				obj.SetGeneration(cfg.Generation + 1)
				require.NoError(t, unstructured.SetNestedField(obj.Object, int64(42), "spec", "prometheusURL"))
				_, _, err := o.cache.addOrUpdateRaw(obj)
				require.Error(t, err)
			case "unready":
				o.ready.Store(false)
			}
			close(q.release)
			select {
			case decision := <-done:
				require.True(t, decision.ShouldPause)
				require.Contains(t, decision.Reason, "during evaluation")
			case <-time.After(time.Second):
				t.Fatal("evaluation did not finish")
			}
			require.Empty(t, progressForTest(g, req), "obsolete results must not count as successes or failures")
		})
	}
}

func TestGateCancellationPreservesPolicyCounters(t *testing.T) {
	c := testCheck()
	c.RequiredSuccesses = 2
	g, q, _, req := engineFixture(t, c)
	q.sequence = sequence(1, 1, 1)
	require.True(t, g.Evaluate(context.Background(), req).ShouldPause)
	before := progressForTest(g, req)[c.Name]
	req.Now = req.Now.Add(c.Interval)
	blocked := &blockingEvaluation{started: make(chan struct{}), release: make(chan struct{})}
	g.evaluator.factory = func(string) (Querier, error) { return blocked, nil }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan Decision, 1)
	go func() { done <- g.Evaluate(ctx, req) }()
	<-blocked.started
	cancel()
	select {
	case decision := <-done:
		require.True(t, decision.ShouldPause)
		require.Contains(t, decision.Reason, "interrupted")
	case <-time.After(time.Second):
		t.Fatal("canceled evaluation did not finish")
	}
	require.Equal(t, before, progressForTest(g, req)[c.Name], "cancellation must preserve prior success and retry state")
}

func TestGateCancellationWhileWaitingForLockSkipsQueries(t *testing.T) {
	g, q, _, req := engineFixture(t, testCheck())
	key := requestStateKey(req)
	_, unlock := g.acquireState(key)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan Decision, 1)
	go func() { done <- g.Evaluate(ctx, req) }()
	require.Eventually(t, func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.states[key].users == 2
	}, time.Second, time.Millisecond)
	cancel()
	unlock()
	select {
	case decision := <-done:
		require.True(t, decision.ShouldPause)
		require.Contains(t, decision.Reason, "interrupted")
	case <-time.After(time.Second):
		t.Fatal("canceled waiter did not finish")
	}
	require.Empty(t, q.calls)
}

func TestExplicitBindingPausesAndRecoversWithoutStaleApproval(t *testing.T) {
	for _, scenario := range []string{"missing policy", "invalid policy", "binding typo", "workload labels", "policy selector", "namespace mismatch"} {
		t.Run(scenario, func(t *testing.T) {
			check := testCheck()
			check.RequiredSuccesses = 2
			check.Interval = time.Minute
			g, q, cfg, req := engineFixture(t, check)
			g.metrics = NewMetrics(prometheus.NewRegistry())
			recorder := record.NewFakeRecorder(20)
			g.recorder = recorder
			q.sequence = sequence(1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1)
			// Establish a cached approval before breaking the binding.
			require.True(t, g.Evaluate(context.Background(), req).ShouldPause)
			req.Now = req.Now.Add(time.Minute)
			require.False(t, g.Evaluate(context.Background(), req).ShouldPause)
			for len(recorder.Events) > 0 {
				<-recorder.Events
			}
			var repair func()
			switch scenario {
			case "missing policy":
				g.provider = staticProvider{}
				repair = func() { g.provider = staticProvider{cfg} }
			case "invalid policy":
				cache := newConfigCache()
				invalid := observedPolicy()
				invalid.SetName(cfg.Name)
				require.NoError(t, unstructured.SetNestedField(invalid.Object, int64(42), "spec", "prometheusURL"))
				_, _, err := cache.addOrUpdateRaw(invalid)
				require.Error(t, err)
				g.provider = cache
				repair = func() { g.provider = staticProvider{cfg} }
			case "binding typo":
				req.TargetAnnotations[config.RolloutHealthCheckAnnotationKey] = "typo"
				repair = func() { req.TargetAnnotations[config.RolloutHealthCheckAnnotationKey] = "hc" }
			case "workload labels":
				req.TargetLabels = map[string]string{}
				repair = func() { req.TargetLabels = map[string]string{"rollout-group": "ingester"} }
			case "policy selector":
				cfg.Selector = labels.Nothing()
				repair = func() { cfg.Selector = labels.SelectorFromSet(labels.Set{"rollout-group": "ingester"}) }
			case "namespace mismatch":
				cfg.Namespace = "other"
				repair = func() { cfg.Namespace = req.Namespace }
			}
			for i := 0; i < 2; i++ {
				decision := g.Evaluate(context.Background(), req)
				require.True(t, decision.ShouldPause)
				require.Positive(t, decision.RequeueAfter)
				require.NotEmpty(t, decision.Reason)
			}
			require.Len(t, q.calls, 6, "broken bindings must not query or reuse approval")
			require.Equal(t, 1.0, testutil.ToFloat64(g.metrics.Blocked.WithLabelValues(req.RolloutGroup)))
			require.Equal(t, 1.0, testutil.ToFloat64(g.metrics.Misconfigured.WithLabelValues(req.RolloutGroup)))
			require.Equal(t, 1.0, testutil.ToFloat64(g.metrics.MisconfiguredTotal.WithLabelValues(req.RolloutGroup)))
			require.Len(t, recorder.Events, 1)
			require.Contains(t, <-recorder.Events, eventMisconfigured)
			repair()
			// The restored policy must earn both successes again, even before the old cache expires.
			decision := g.Evaluate(context.Background(), req)
			require.True(t, decision.ShouldPause)
			require.Contains(t, decision.Reason, "have 1")
			require.Zero(t, testutil.ToFloat64(g.metrics.Misconfigured.WithLabelValues(req.RolloutGroup)))
			req.Now = req.Now.Add(time.Minute)
			require.False(t, g.Evaluate(context.Background(), req).ShouldPause)
			require.Zero(t, testutil.ToFloat64(g.metrics.Blocked.WithLabelValues(req.RolloutGroup)))
			require.Len(t, q.calls, 12)
		})
	}
}

func TestMissingBindingRecoveryAndExplicitOptOut(t *testing.T) {
	g, q, cfg, req := engineFixture(t, testCheck())
	cache := newConfigCache()
	g.provider = cache
	g.metrics = NewMetrics(prometheus.NewRegistry())
	require.True(t, g.Evaluate(context.Background(), req).ShouldPause)
	require.Empty(t, q.calls)
	changed, _ := cache.addOrUpdate(cfg)
	require.True(t, changed)
	q.sequence = sequence(1, 1, 1)
	require.False(t, g.Evaluate(context.Background(), req).ShouldPause, "policy creation must recover without restart")
	cache.delete(cfg.UID, cfg.Generation, cfg.Name)
	require.True(t, g.Evaluate(context.Background(), req).ShouldPause)
	req.TargetAnnotations = nil
	require.False(t, g.Evaluate(context.Background(), req).ShouldPause, "explicit opt-out remains supported")
	require.Zero(t, testutil.ToFloat64(g.metrics.Misconfigured.WithLabelValues(req.RolloutGroup)))
	require.Zero(t, testutil.ToFloat64(g.metrics.Blocked.WithLabelValues(req.RolloutGroup)))
}

// An observer outage expires the cached approval but keeps the consecutive counts.
func TestObserverUnavailabilityExpiresCachedApprovalAndKeepsProgress(t *testing.T) {
	check := testCheck()
	check.RequiredSuccesses = 2
	g, q, cfg, req := engineFixture(t, check)
	observer := &Observer{cache: newConfigCache()}
	observer.ready.Store(true)
	observer.cache.addOrUpdate(cfg)
	g.provider = observer
	q.sequence = sequence(1, 1, 1, 1, 1, 1, 1, 1, 1)
	require.True(t, g.Evaluate(context.Background(), req).ShouldPause)
	req.Now = req.Now.Add(check.Interval)
	require.False(t, g.Evaluate(context.Background(), req).ShouldPause)
	observer.ready.Store(false)
	unready := g.Evaluate(context.Background(), req)
	require.True(t, unready.ShouldPause)
	require.Equal(t, lastingPauseRetry, unready.RequeueAfter)
	calls := len(q.calls)
	observer.ready.Store(true)
	// The interval has not elapsed, but the gate must query again.
	decision := g.Evaluate(context.Background(), req)
	require.Greater(t, len(q.calls), calls, "an observer outage must expire the cached approval")
	require.False(t, decision.ShouldPause, decision.Reason)

	// A failed measurement after the outage still pauses.
	observer.ready.Store(false)
	g.Evaluate(context.Background(), req)
	observer.ready.Store(true)
	q.sequence, q.seqIdx = sequence(1, 1, 0), 0
	failed := g.Evaluate(context.Background(), req)
	require.True(t, failed.ShouldPause)
	require.Contains(t, failed.Reason, "failed")
}

// Every query in one measurement must receive the same deadline. Blocking the
// baseline query consumes the remaining budget instead of starting a new timeout.
type deadlineQuerier struct {
	deadlines     []time.Time
	blockBaseline bool
}

func (q *deadlineQuerier) Query(ctx context.Context, _ string, _ time.Time) (model.Value, promv1.Warnings, error) {
	deadline, _ := ctx.Deadline()
	q.deadlines = append(q.deadlines, deadline)
	if q.blockBaseline && len(q.deadlines) == 2 {
		<-ctx.Done()
		return nil, nil, ctx.Err()
	}
	return scalar(1), nil, nil
}
func TestCheckTimeoutSharedAcrossQueries(t *testing.T) {
	for _, block := range []bool{false, true} {
		q := &deadlineQuerier{blockBaseline: block}
		c := testCheck()
		c.Timeout = 20 * time.Millisecond
		e := NewEvaluator(func(string) (Querier, error) { return q, nil }, nil, log.NewNopLogger())
		result := e.Evaluate(context.Background(), EvaluateRequest{Config: &Config{Checks: []Check{c}}, Namespace: "ns", CandidatePods: TargetPods{Names: []string{"candidate"}}, StablePods: TargetPods{Names: []string{"stable"}}, BaselineTime: time.Unix(1000, 0)})
		require.NotEmpty(t, q.deadlines)
		require.False(t, q.deadlines[0].IsZero())
		for _, deadline := range q.deadlines {
			require.Equal(t, q.deadlines[0], deadline)
		}
		if block {
			require.Equal(t, ResultError, result.Checks[0].Result)
			require.Equal(t, "baseline", result.Checks[0].QueryType)
			require.Len(t, q.deadlines, 2, "must not run the success query after timeout")
		} else {
			require.Equal(t, ResultPass, result.Checks[0].Result)
			require.Len(t, q.deadlines, 3)
		}
	}
}

func TestEveryOutcomeUsesSingleInterval(t *testing.T) {
	for _, result := range []EvaluationResult{ResultPass, ResultFail, ResultError, ResultNoData} {
		t.Run(string(result), func(t *testing.T) {
			c := testCheck()
			c.Interval = time.Minute
			c.RequiredSuccesses = 2
			g, q, _, req := engineFixture(t, c)
			switch result {
			case ResultPass:
				q.sequence = sequence(1, 1, 1)
			case ResultFail:
				q.sequence = sequence(1, 1, 0)
			case ResultError:
				q.sequence = []func() (model.Value, error){func() (model.Value, error) { return nil, errors.New("unreachable") }}
			case ResultNoData:
				q.sequence = []func() (model.Value, error){func() (model.Value, error) { return model.Vector{}, nil }}
			}
			require.Equal(t, time.Minute, g.Evaluate(context.Background(), req).RequeueAfter)
			calls := len(q.calls)
			req.Now = req.Now.Add(30 * time.Second)
			require.Equal(t, 30*time.Second, g.Evaluate(context.Background(), req).RequeueAfter)
			require.Len(t, q.calls, calls)
		})
	}
}

func TestProceedExceptionCannotOverrideAnotherUnhealthyCheck(t *testing.T) {
	permitted, healthy := testCheck(), testCheck()
	permitted.Name = "optional-signal"
	permitted.OnError = ResultPolicy{Action: ActionProceed, After: 1}
	healthy.Name = "required-signal"
	g, q, _, req := engineFixture(t, permitted, healthy)
	q.sequence = append([]func() (model.Value, error){func() (model.Value, error) { return nil, errors.New("unreachable") }}, sequence(1, 1, 0)...)
	decision := g.Evaluate(context.Background(), req)
	require.True(t, decision.ShouldPause)
	require.Contains(t, decision.Reason, "required-signal")
}

// Snapshot progress under the same identity lock used by evaluations and Forget.
func progressForTest(g *Gate, req Request) map[string]checkProgress {
	state, release := g.acquireState(requestStateKey(req))
	defer release()
	progress := map[string]checkProgress{}
	for name, check := range state.checks {
		progress[name] = *check
	}
	return progress
}

func TestForgetPreservesOtherRolloutProgress(t *testing.T) {
	check := testCheck()
	check.RequiredSuccesses = 2
	g, q, _, first := engineFixture(t, check)
	q.sequence = sequence(1, 1, 1, 1, 1, 1, 1, 1, 1)
	second := first
	second.WorkloadUID, second.TargetName = "other", "other"
	require.True(t, g.Evaluate(context.Background(), first).ShouldPause)
	require.True(t, g.Evaluate(context.Background(), second).ShouldPause)
	g.Forget(first)
	second.Now = second.Now.Add(check.Interval)
	require.False(t, g.Evaluate(context.Background(), second).ShouldPause, "the other rollout must retain its first success")
}

func TestMisconfiguredRecordsShareGroupGaugeUntilBothAreForgotten(t *testing.T) {
	g, _, _, first := engineFixture(t, testCheck())
	g.provider = staticProvider{}
	g.metrics = NewMetrics(prometheus.NewRegistry())
	second := first
	second.WorkloadUID, second.TargetName = "other", "other"
	for _, req := range []Request{first, second, first, second} {
		require.True(t, g.Evaluate(context.Background(), req).ShouldPause)
	}
	require.Equal(t, 2.0, testutil.ToFloat64(g.metrics.MisconfiguredTotal.WithLabelValues(first.RolloutGroup)))
	g.Forget(first)
	require.Equal(t, 1.0, testutil.ToFloat64(g.metrics.Misconfigured.WithLabelValues(first.RolloutGroup)))
	require.Equal(t, 1.0, testutil.ToFloat64(g.metrics.Blocked.WithLabelValues(first.RolloutGroup)))
	g.Forget(second)
	require.Zero(t, testutil.ToFloat64(g.metrics.Misconfigured.WithLabelValues(first.RolloutGroup)))
	require.Zero(t, testutil.ToFloat64(g.metrics.Blocked.WithLabelValues(first.RolloutGroup)))
}

func TestBindingValidationDoesNotQueryOrCacheHealthApproval(t *testing.T) {
	check := testCheck()
	g, q, _, req := engineFixture(t, check)
	q.sequence = sequence(1, 1, 0, 1, 1, 0)
	require.True(t, g.Evaluate(context.Background(), req).ShouldPause)
	calls := len(q.calls)
	req.ComparisonException = InitialDeployment
	require.False(t, g.Evaluate(context.Background(), req).ShouldPause)
	require.Len(t, q.calls, calls, "binding-only validation must not query")
	require.Empty(t, progressForTest(g, req), "initial-rollout validation must not retain health progress")
	req.ComparisonException = ""
	require.True(t, g.Evaluate(context.Background(), req).ShouldPause, "binding validity is not a cached health approval")
	require.Len(t, q.calls, calls+3)
	req.WorkloadUID = ""
	require.True(t, g.Evaluate(context.Background(), req).ShouldPause, "bound state still requires explicit workload identity")
}

func TestDisabledChecksSkipMissingHistoryAndResetProgress(t *testing.T) {
	check := testCheck()
	check.RequiredSuccesses = 2
	g, q, cfg, req := engineFixture(t, check)
	q.sequence = sequence(1, 1, 1, 1, 1, 1)
	require.True(t, g.Evaluate(context.Background(), req).ShouldPause)
	cfg.Checks[0].Disabled = true
	req.ComparisonProblem = "missing history"
	require.False(t, g.Evaluate(context.Background(), req).ShouldPause)
	require.Len(t, q.calls, 3)
	cfg.Checks[0].Disabled = false
	require.True(t, g.Evaluate(context.Background(), req).ShouldPause)
	require.Len(t, q.calls, 3)
	req.ComparisonProblem = ""
	req.Now = req.Now.Add(time.Hour)
	require.True(t, g.Evaluate(context.Background(), req).ShouldPause, "reenabling requires fresh consecutive successes")
}
