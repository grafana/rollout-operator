package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/grafana/rollout-operator/pkg/config"
	"github.com/grafana/rollout-operator/pkg/healthcheck"
	"github.com/grafana/rollout-operator/pkg/phased"
)

func deploymentHealthZone(name, dep string) *appsv1.Deployment {
	d := phasedTestDeployment(name, dep)
	d.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"name": name}}
	d.Annotations[config.RolloutHealthCheckAnnotationKey] = "health"
	d.Spec.Template = corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"name": name}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "app:2"}}}}
	gate, _ := phased.GateID(d)
	d.Annotations[config.RolloutDependencyGateAnnotationKey] = gate
	d.Annotations[config.RolloutDependencyPhaseAnnotationKey] = config.RolloutDependencyPhaseWaiting
	d.Annotations[config.RolloutHadPausedAnnotationKey] = "false"
	d.Spec.Paused = true
	return d
}
func deploymentHealthPopulation(d *appsv1.Deployment, current bool) (*appsv1.ReplicaSet, *corev1.Pod) {
	version := "old"
	template := *d.Spec.Template.DeepCopy()
	if current {
		version = "new"
	} else {
		template.Spec.Containers[0].Image = "app:1"
	}
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: d.Name + "-" + version, Namespace: d.Namespace, Labels: template.Labels, UID: types.UID(d.Name + "-" + version), OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(d, appsv1.SchemeGroupVersion.WithKind("Deployment"))}}, Spec: appsv1.ReplicaSetSpec{Template: template}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: rs.Name + "-pod", Namespace: d.Namespace, Labels: template.Labels, UID: types.UID(rs.Name + "-pod"), OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}}, Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
	return rs, pod
}
func addDeploymentHistory(t *testing.T, d *appsv1.Deployment, at time.Time) {
	t.Helper()
	gate, err := phased.GateID(d)
	require.NoError(t, err)
	_, pod := deploymentHealthPopulation(d, false)
	data, err := json.Marshal(deploymentHealthBaseline{WorkloadUID: d.UID, Gate: gate, StartedAt: at, Pods: []healthBaselinePod{{Name: pod.Name, UID: pod.UID}}})
	require.NoError(t, err)
	d.Annotations[phased.HealthBaselineAnnotation] = string(data)
	d.Annotations[config.RolloutDependencyPhaseAnnotationKey] = config.RolloutDependencyPhaseComplete
	d.Spec.Paused = false
}
func readDeployment(t *testing.T, client *fake.Clientset, name string) *appsv1.Deployment {
	t.Helper()
	d, err := client.AppsV1().Deployments("test").Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	return d
}

func TestDeploymentHealthBaselineBeforeReleaseAndRestart(t *testing.T) {
	ctx := context.Background()
	a := deploymentHealthZone("a", "")
	rs, pod := deploymentHealthPopulation(a, false)
	c, client, _ := phasedTestController(t, a, rs, pod)
	gate := &controllerHealthGate{}
	c.SetHealthCheck(gate)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	require.NoError(t, c.reconcileDeployment(ctx, "a"))
	saved := readDeployment(t, client, "a")
	require.True(t, saved.Spec.Paused, "persist history before release")
	baseline, err := deploymentBaseline(saved)
	require.NoError(t, err)
	require.Equal(t, now, baseline.StartedAt)
	require.Equal(t, pod.Name, baseline.Pods[0].Name)
	require.Equal(t, pod.UID, baseline.Pods[0].UID)
	restarted := NewPhasedDeploymentController(client, "test", time.Hour, prometheus.NewRegistry(), nil, log.NewNopLogger())
	defer restarted.unregister()
	restarted.SetHealthCheck(gate)
	restarted.now = func() time.Time { return now.Add(time.Hour) }
	require.NoError(t, restarted.reconcileDeployment(ctx, "a"))
	released := readDeployment(t, client, "a")
	require.False(t, released.Spec.Paused)
	require.Equal(t, saved.Annotations[phased.HealthBaselineAnnotation], released.Annotations[phased.HealthBaselineAnnotation])
	require.Empty(t, gate.requests, "the first zone captures history without evaluating a predecessor")
}

func TestDeploymentHealthIndependentZoneTransitions(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a, b, d := deploymentHealthZone("a", ""), deploymentHealthZone("b", "a"), deploymentHealthZone("c", "b")
	addDeploymentHistory(t, a, at)
	ar, ap := deploymentHealthPopulation(a, true)
	br, bp := deploymentHealthPopulation(b, false)
	c, client, _ := phasedTestController(t, a, b, d, ar, ap, br, bp)
	gate := &controllerHealthGate{decision: healthcheck.Decision{ShouldPause: true, Reason: "regression", RequeueAfter: 2 * time.Second}}
	c.SetHealthCheck(gate)
	c.interval = time.Minute
	c.now = func() time.Time { return at.Add(time.Minute) }
	require.NoError(t, c.reconcileDeployment(ctx, "b"))
	require.True(t, readDeployment(t, client, "b").Spec.Paused)
	require.Empty(t, readDeployment(t, client, "b").Annotations[phased.HealthBaselineAnnotation], "B baseline must wait for A approval")
	require.Equal(t, 2*time.Second, c.nextReconcileDelay())
	require.Len(t, gate.requests, 1)
	req := gate.requests[0]
	require.Equal(t, "a", req.TargetName)
	require.Equal(t, "Deployment", req.TargetKind)
	require.Equal(t, "a-new-pod", req.CandidatePods[0].Name)
	require.Equal(t, "a-old-pod", req.StablePods[0].Name)
	require.Equal(t, at, req.BaselineTime)
	gate.decision = healthcheck.Decision{}
	require.NoError(t, c.reconcileDeployment(ctx, "b")) // capture B only after A passes
	b = readDeployment(t, client, "b")
	history, err := deploymentBaseline(b)
	require.NoError(t, err)
	require.Equal(t, at.Add(time.Minute), history.StartedAt)
	require.Equal(t, "b-old-pod", history.Pods[0].Name)
	require.NoError(t, c.reconcileDeployment(ctx, "b"))
	require.False(t, readDeployment(t, client, "b").Spec.Paused)
	require.NotEmpty(t, gate.forgotten)
	require.NoError(t, client.CoreV1().Pods("test").Delete(ctx, bp.Name, metav1.DeleteOptions{}))
	b = readDeployment(t, client, "b")
	nr, np := deploymentHealthPopulation(b, true)
	_, err = client.AppsV1().ReplicaSets("test").Create(ctx, nr, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = client.CoreV1().Pods("test").Create(ctx, np, metav1.CreateOptions{})
	require.NoError(t, err)
	gate.decision = healthcheck.Decision{ShouldPause: true, Reason: "B regressed"}
	require.NoError(t, c.reconcileDeployment(ctx, "c"))
	last := gate.requests[len(gate.requests)-1]
	require.Equal(t, "b", last.TargetName)
	require.Equal(t, "b-new-pod", last.CandidatePods[0].Name)
	require.Equal(t, "b-old-pod", last.StablePods[0].Name)
	require.Equal(t, history.StartedAt, last.BaselineTime)
	require.True(t, readDeployment(t, client, "c").Spec.Paused, "A approval must not approve C")
}

func TestDeploymentHealthRejectsUnsafeHistory(t *testing.T) {
	for _, scenario := range []string{"recreation", "new revision", "missing", "scale", "empty", "disabled engine"} {
		t.Run(scenario, func(t *testing.T) {
			a, b := deploymentHealthZone("a", ""), phasedTestDeployment("b", "a")
			addDeploymentHistory(t, a, time.Now().Add(-time.Hour))
			rs, pod := deploymentHealthPopulation(a, true)
			var objects []runtime.Object
			switch scenario {
			case "recreation":
				a.UID = "replacement"
			case "new revision":
				a.Annotations[config.RolloutRevisionAnnotationKey] = "release-3"
				b.Annotations[config.RolloutRevisionAnnotationKey] = "release-3"
				g, _ := phased.GateID(b)
				b.Annotations[config.RolloutDependencyGateAnnotationKey] = g
			case "missing":
				delete(a.Annotations, phased.HealthBaselineAnnotation)
			case "scale":
				extra := pod.DeepCopy()
				extra.Name += "-extra"
				extra.UID = "extra"
				objects = append(objects, extra)
			case "empty":
				raw, _ := json.Marshal(deploymentHealthBaseline{WorkloadUID: a.UID, Gate: a.Annotations[config.RolloutDependencyGateAnnotationKey], StartedAt: time.Now()})
				a.Annotations[phased.HealthBaselineAnnotation] = string(raw)
			}
			objects = append(objects, a, b, rs, pod)
			c, client, _ := phasedTestController(t, objects...)
			gate := &controllerHealthGate{}
			if scenario != "disabled engine" {
				c.SetHealthCheck(gate)
			}
			require.NoError(t, c.reconcileDeployment(context.Background(), "b"))
			require.True(t, readDeployment(t, client, "b").Spec.Paused)
			require.Empty(t, gate.requests)
		})
	}
}

func TestDeploymentHealthDiscardChangedInputs(t *testing.T) {
	for _, scenario := range []string{"binding", "labels", "revision", "pause", "delete", "pod replacement", "target pause", "cancel"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			a, b := deploymentHealthZone("a", ""), phasedTestDeployment("b", "a")
			addDeploymentHistory(t, a, time.Now().Add(-time.Hour))
			rs, pod := deploymentHealthPopulation(a, true)
			c, client, _ := phasedTestController(t, a, b, rs, pod)
			entered, release := make(chan struct{}), make(chan struct{})
			gate := &controllerHealthGate{onEvaluate: func() { close(entered); <-release }}
			c.SetHealthCheck(gate)
			done := make(chan error, 1)
			go func() { done <- c.reconcileDeployment(ctx, "b") }()
			<-entered
			switch scenario {
			case "binding":
				a.Annotations[config.RolloutHealthCheckAnnotationKey] = "other"
			case "labels":
				a.Labels["selected"] = "false"
			case "revision":
				a.Annotations[config.RolloutRevisionAnnotationKey] = "release-3"
			case "pause":
				a.Spec.Paused = true
			case "delete":
				now := metav1.Now()
				a.DeletionTimestamp = &now
			case "pod replacement":
				pod.UID = "replacement"
				_, err := client.CoreV1().Pods("test").Update(context.Background(), pod, metav1.UpdateOptions{})
				require.NoError(t, err)
			case "target pause":
				b.Annotations[config.RolloutHadPausedAnnotationKey] = "true"
				_, err := client.AppsV1().Deployments("test").Update(context.Background(), b, metav1.UpdateOptions{})
				require.NoError(t, err)
			case "cancel":
				cancel()
			}
			_, err := client.AppsV1().Deployments("test").Update(context.Background(), a, metav1.UpdateOptions{})
			require.NoError(t, err)
			close(release)
			require.Error(t, <-done)
			require.True(t, readDeployment(t, client, "b").Spec.Paused)
			require.NotEmpty(t, gate.forgotten)
		})
	}
}

func TestDeploymentHealthPersistenceFailureAndManualPause(t *testing.T) {
	for _, scenario := range []string{"write failed", "manual pause", "incidental desired pod", "invalid record"} {
		t.Run(scenario, func(t *testing.T) {
			a := deploymentHealthZone("a", "")
			rs, pod := deploymentHealthPopulation(a, false)
			switch scenario {
			case "manual pause":
				a.Annotations[config.RolloutHadPausedAnnotationKey] = "true"
			case "incidental desired pod":
				rs, pod = deploymentHealthPopulation(a, true)
			case "invalid record":
				a.Annotations[phased.HealthBaselineAnnotation] = "invalid"
			}
			c, client, _ := phasedTestController(t, a, rs, pod)
			c.SetHealthCheck(&controllerHealthGate{})
			if scenario == "write failed" {
				client.PrependReactor("patch", "deployments", func(ktesting.Action) (bool, runtime.Object, error) { return true, nil, fmt.Errorf("write failed") })
			}
			err := c.reconcileDeployment(context.Background(), "a")
			if scenario == "write failed" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.True(t, readDeployment(t, client, "a").Spec.Paused)
			require.Equal(t, a.Annotations[phased.HealthBaselineAnnotation], readDeployment(t, client, "a").Annotations[phased.HealthBaselineAnnotation])
		})
	}
}

func TestDeploymentHealthStateCleanup(t *testing.T) {
	for _, scenario := range []string{"complete", "bypass", "opt-out", "delete", "remove binding", "new revision", "invalid revision", "release conflict"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			a, b := deploymentHealthZone("a", ""), phasedTestDeployment("b", "a")
			addDeploymentHistory(t, a, time.Now().Add(-time.Hour))
			rs, pod := deploymentHealthPopulation(a, true)
			c, client, _ := phasedTestController(t, a, b, rs, pod)
			gate := &controllerHealthGate{decision: healthcheck.Decision{ShouldPause: true}}
			c.SetHealthCheck(gate)
			require.NoError(t, c.reconcile(ctx))
			require.NotEmpty(t, c.healthRequests["b"])
			switch scenario {
			case "complete":
				gate.decision = healthcheck.Decision{}
			case "bypass":
				b.Annotations[config.RolloutBypassUntilAnnotationKey] = time.Now().Add(time.Hour).Format(time.RFC3339)
			case "opt-out":
				b.Labels = nil
			case "delete":
				require.NoError(t, client.AppsV1().Deployments("test").Delete(ctx, "b", metav1.DeleteOptions{}))
			case "remove binding":
				delete(a.Annotations, config.RolloutHealthCheckAnnotationKey)
				_, err := client.AppsV1().Deployments("test").Update(ctx, a, metav1.UpdateOptions{})
				require.NoError(t, err)
			case "new revision":
				b.Annotations[config.RolloutRevisionAnnotationKey] = "release-3"
			case "invalid revision":
				b.Annotations[config.RolloutRevisionAnnotationKey] = ""
			case "release conflict":
				gate.decision = healthcheck.Decision{}
				client.PrependReactor("patch", "deployments", func(ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, fmt.Errorf("concurrent target change")
				})
			}
			if scenario != "delete" {
				_, err := client.AppsV1().Deployments("test").Update(ctx, b, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			err := c.reconcile(ctx)
			if scenario == "release conflict" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.NotEmpty(t, gate.forgotten)
			require.Empty(t, c.healthRequests["b"])
		})
	}
}

func TestDeploymentHealthSharedEngineRecovery(t *testing.T) {
	for _, scenario := range []string{"missing policy", "invalid policy", "selector mismatch", "namespace mismatch", "observer unready", "failed check", "disabled check"} {
		t.Run(scenario, func(t *testing.T) {
			a, b := deploymentHealthZone("a", ""), phasedTestDeployment("b", "a")
			at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			addDeploymentHistory(t, a, at)
			rs, pod := deploymentHealthPopulation(a, true)
			c, client, _ := phasedTestController(t, a, b, rs, pod)
			now := at.Add(time.Minute)
			c.now = func() time.Time { return now }
			q := &healthQuerier{pass: true}
			cfg := &healthcheck.Config{Name: "health", Namespace: "test", UID: "policy", Selector: labels.Everything(), PrometheusURL: "http://prometheus", Checks: []healthcheck.Check{{Name: "availability", CurrentRange: time.Minute, BaselineRange: time.Minute, QueryTimeout: time.Second, Query: "sum(up{${targetMatchers}}[${range}])", SuccessQuery: "${current} > bool ${baseline}", FailurePolicy: healthcheck.FailurePolicy{ConsecutiveFailures: 1, ConsecutiveSuccesses: 1, ReevaluationInterval: 2 * time.Second, ExceededAction: healthcheck.ActionPause}}}}
			provider := &healthProvider{ready: true, cfg: cfg}
			switch scenario {
			case "missing policy":
				provider.cfg = nil
			case "invalid policy":
				provider.err = fmt.Errorf("invalid policy")
			case "selector mismatch":
				cfg.Selector = labels.SelectorFromSet(labels.Set{"absent": "label"})
			case "namespace mismatch":
				cfg.Namespace = "other"
			case "observer unready":
				provider.ready = false
			case "failed check", "disabled check":
				q.pass = false
			}
			recording := &controllerHealthGate{delegate: healthcheck.NewGate(provider, healthcheck.NewEvaluator(func(string) (healthcheck.Querier, error) { return q, nil }, nil, log.NewNopLogger()), nil, nil, log.NewNopLogger())}
			c.SetHealthCheck(recording)
			require.NoError(t, c.reconcileDeployment(context.Background(), "b"))
			require.True(t, readDeployment(t, client, "b").Spec.Paused)
			calls := q.calls
			require.NoError(t, c.reconcileDeployment(context.Background(), "b"))
			require.Equal(t, calls, q.calls, "retry before policy deadline must not query again")
			provider.cfg = cfg
			provider.err = nil
			provider.ready = true
			cfg.Namespace = "test"
			cfg.Selector = labels.Everything()
			q.pass = true
			if scenario == "disabled check" {
				cfg.Checks[0].Disabled = true
			}
			now = now.Add(3 * time.Second)
			require.NoError(t, c.reconcileDeployment(context.Background(), "b"))
			require.False(t, readDeployment(t, client, "b").Spec.Paused)
			require.Empty(t, c.healthRequests["b"])
			require.NotEmpty(t, recording.forgotten)
		})
	}
}

func TestDeploymentHealthReconcilesAtPolicyDeadline(t *testing.T) {
	a, b := deploymentHealthZone("a", ""), phasedTestDeployment("b", "a")
	addDeploymentHistory(t, a, time.Now().Add(-time.Hour))
	rs, pod := deploymentHealthPopulation(a, true)
	c, client, _ := phasedTestController(t, a, b, rs, pod)
	c.interval = time.Hour
	gate := &controllerHealthGate{}
	gate.onEvaluate = func() {
		gate.decision = healthcheck.Decision{}
		if len(gate.requests) == 1 {
			gate.decision = healthcheck.Decision{ShouldPause: true, RequeueAfter: 20 * time.Millisecond}
		}
	}
	c.SetHealthCheck(gate)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop, err := c.Start(ctx)
	require.NoError(t, err)
	defer stop()
	require.Eventually(t, func() bool {
		got, err := client.AppsV1().Deployments("test").Get(ctx, "b", metav1.GetOptions{})
		return err == nil && !got.Spec.Paused
	}, time.Second, 5*time.Millisecond, "policy deadline must wake controller before its hourly fallback")
}

func TestDeploymentInitialRolloutValidatesBindingWithoutHistory(t *testing.T) {
	ctx := context.Background()
	a, b := deploymentHealthZone("a", ""), phasedTestDeployment("b", "a")
	gateID, _ := phased.GateID(a)
	a.Annotations[phased.HealthInitialRolloutAnnotation] = gateID
	c, client, _ := phasedTestController(t, a, b)
	q := &healthQuerier{pass: false}
	provider := &healthProvider{ready: true}
	engine := healthcheck.NewGate(provider, healthcheck.NewEvaluator(func(string) (healthcheck.Querier, error) { return q, nil }, nil, log.NewNopLogger()), nil, nil, log.NewNopLogger())
	c.SetHealthCheck(engine)
	require.NoError(t, c.reconcileDeployment(ctx, "a"))
	a = readDeployment(t, client, "a")
	baseline, err := deploymentBaseline(a)
	require.NoError(t, err)
	require.True(t, baseline.Initial)
	require.Empty(t, baseline.Pods)
	require.NoError(t, c.reconcileDeployment(ctx, "a"))
	require.False(t, readDeployment(t, client, "a").Spec.Paused)
	a = readDeployment(t, client, "a")
	rs, pod := deploymentHealthPopulation(a, true)
	_, err = client.AppsV1().ReplicaSets("test").Create(ctx, rs, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = client.CoreV1().Pods("test").Create(ctx, pod, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.reconcileDeployment(ctx, "b"))
	require.True(t, readDeployment(t, client, "b").Spec.Paused, "first rollout must not silently bypass a missing explicit policy")
	cfg := &healthcheck.Config{Name: "health", Namespace: "test", UID: "policy", Selector: labels.Everything()}
	provider.cfg = cfg
	for _, problem := range []string{"invalid", "selector", "namespace", "observer"} {
		switch problem {
		case "invalid":
			provider.err = fmt.Errorf("invalid policy")
		case "selector":
			cfg.Selector = labels.SelectorFromSet(labels.Set{"missing": "label"})
		case "namespace":
			cfg.Namespace = "other"
		case "observer":
			provider.ready = false
		}
		require.NoError(t, c.reconcileDeployment(ctx, "b"))
		require.True(t, readDeployment(t, client, "b").Spec.Paused, problem)
		provider.err = nil
		cfg.Selector = labels.Everything()
		cfg.Namespace = "test"
		provider.ready = true
	}
	require.NoError(t, c.reconcileDeployment(ctx, "b"))
	require.False(t, readDeployment(t, client, "b").Spec.Paused)
	require.Zero(t, q.calls, "initial rollout validates configuration without querying historical data")
}

func (g *controllerHealthGate) ValidateBinding(ctx context.Context, req healthcheck.Request) healthcheck.Decision {
	if gate, ok := g.delegate.(DeploymentHealthGate); ok {
		return gate.ValidateBinding(ctx, req)
	}
	return g.decision
}

func (g *controllerHealthGate) ComparisonRequired(ctx context.Context, req healthcheck.Request) (bool, healthcheck.Decision) {
	if inspector, ok := g.delegate.(interface {
		ComparisonRequired(context.Context, healthcheck.Request) (bool, healthcheck.Decision)
	}); ok {
		return inspector.ComparisonRequired(ctx, req)
	}
	return true, healthcheck.Decision{}
}

func TestDeploymentHealthIgnoresRetainedTerminalPods(t *testing.T) {
	for _, phase := range []corev1.PodPhase{corev1.PodFailed, corev1.PodSucceeded} {
		for _, current := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/current=%t", phase, current), func(t *testing.T) {
				a := deploymentHealthZone("a", "")
				rs, pod := deploymentHealthPopulation(a, current)
				oldRS, retained := deploymentHealthPopulation(a, !current)
				retained.Status.Phase = phase
				retained.Status.Conditions = nil
				c, client, _ := phasedTestController(t, a, rs, pod, oldRS, retained)
				actual, err := c.deploymentPods(context.Background(), a, current)
				require.NoError(t, err)
				require.Len(t, actual, 1)
				require.Equal(t, pod.UID, actual[0].UID)
				if !current {
					c.SetHealthCheck(&controllerHealthGate{})
					gate, _ := phased.GateID(a)
					_, err = c.captureDeploymentBaseline(context.Background(), a, gate)
					require.NoError(t, err)
					baseline, err := deploymentBaseline(readDeployment(t, client, "a"))
					require.NoError(t, err)
					require.Len(t, baseline.Pods, 1)
					require.Equal(t, pod.UID, baseline.Pods[0].UID)
				} else {
					addDeploymentHistory(t, a, time.Now().Add(-time.Hour))
					_, err = client.AppsV1().Deployments("test").Update(context.Background(), a, metav1.UpdateOptions{})
					require.NoError(t, err)
					b := phasedTestDeployment("b", "a")
					_, err = client.AppsV1().Deployments("test").Create(context.Background(), b, metav1.CreateOptions{})
					require.NoError(t, err)
					recording := &controllerHealthGate{}
					c.SetHealthCheck(recording)
					require.NoError(t, c.reconcileDeployment(context.Background(), "b"))
					require.False(t, readDeployment(t, client, "b").Spec.Paused)
					require.Len(t, recording.requests, 1)
					require.Len(t, recording.requests[0].CandidatePods, 1)
				}
				// Active old pods and terminating active pods still prevent authorization.
				retained.Status.Phase = corev1.PodRunning
				_, err = client.CoreV1().Pods("test").Update(context.Background(), retained, metav1.UpdateOptions{})
				require.NoError(t, err)
				_, err = c.deploymentPods(context.Background(), a, current)
				require.Error(t, err)
				now := metav1.Now()
				pod.DeletionTimestamp = &now
				_, err = client.CoreV1().Pods("test").Update(context.Background(), pod, metav1.UpdateOptions{})
				require.NoError(t, err)
				require.NoError(t, client.CoreV1().Pods("test").Delete(context.Background(), retained.Name, metav1.DeleteOptions{}))
				_, err = c.deploymentPods(context.Background(), a, current)
				require.Error(t, err)
			})
		}
	}
}

func TestDeploymentAllDisabledChecksRecoverWithoutHistory(t *testing.T) {
	for _, history := range []string{"missing", "invalid", "population changed"} {
		t.Run(history, func(t *testing.T) {
			a, b := deploymentHealthZone("a", ""), phasedTestDeployment("b", "a")
			addDeploymentHistory(t, a, time.Now().Add(-time.Hour))
			rs, pod := deploymentHealthPopulation(a, true)
			objects := []runtime.Object{a, b, rs, pod}
			switch history {
			case "missing":
				delete(a.Annotations, phased.HealthBaselineAnnotation)
			case "invalid":
				a.Annotations[phased.HealthBaselineAnnotation] = "invalid"
			case "population changed":
				two := int32(2)
				a.Spec.Replicas = &two
				a.Status.Replicas, a.Status.UpdatedReplicas, a.Status.ReadyReplicas, a.Status.AvailableReplicas = 2, 2, 2, 2
				extra := pod.DeepCopy()
				extra.Name += "-extra"
				extra.UID = "extra"
				objects = append(objects, extra)
			}
			c, client, _ := phasedTestController(t, objects...)
			cfg := &healthcheck.Config{Name: "health", Namespace: "test", UID: "policy", Selector: labels.Everything(), Checks: []healthcheck.Check{{Name: "disabled", Disabled: true}, {Name: "enabled"}}}
			provider := &healthProvider{ready: true, cfg: cfg}
			q := &healthQuerier{pass: true}
			engine := healthcheck.NewGate(provider, healthcheck.NewEvaluator(func(string) (healthcheck.Querier, error) { return q, nil }, nil, log.NewNopLogger()), nil, nil, log.NewNopLogger())
			c.SetHealthCheck(engine)
			require.NoError(t, c.reconcileDeployment(context.Background(), "b"))
			require.True(t, readDeployment(t, client, "b").Spec.Paused, "one enabled check still requires history")
			require.Zero(t, q.calls)
			cfg.Checks[1].Disabled = true
			for _, invalid := range []string{"missing", "invalid", "selector", "namespace", "unready", "not ready"} {
				switch invalid {
				case "missing":
					provider.cfg = nil
				case "invalid":
					provider.err = fmt.Errorf("invalid policy")
				case "selector":
					cfg.Selector = labels.SelectorFromSet(labels.Set{"absent": "label"})
				case "namespace":
					cfg.Namespace = "other"
				case "unready":
					provider.ready = false
				case "not ready":
					a.Status.ReadyReplicas = 0
					_, err := client.AppsV1().Deployments("test").Update(context.Background(), a, metav1.UpdateOptions{})
					require.NoError(t, err)
				}
				require.NoError(t, c.reconcileDeployment(context.Background(), "b"))
				require.True(t, readDeployment(t, client, "b").Spec.Paused, invalid)
				provider.cfg = cfg
				provider.err = nil
				provider.ready = true
				cfg.Namespace = "test"
				cfg.Selector = labels.Everything()
				a.Status.ReadyReplicas = *a.Spec.Replicas
				_, err := client.AppsV1().Deployments("test").Update(context.Background(), a, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			require.NoError(t, c.reconcileDeployment(context.Background(), "b"))
			require.False(t, readDeployment(t, client, "b").Spec.Paused)
			require.Zero(t, q.calls, "all-disabled recovery must not query or invent history")
			require.Empty(t, c.healthRequests["b"])
		})
	}
}

func TestExistingZeroReplicaDeploymentDoesNotAcquireInitialException(t *testing.T) {
	ctx := context.Background()
	a := deploymentHealthZone("a", "")
	zero := int32(0)
	a.Spec.Replicas = &zero
	a.Status = appsv1.DeploymentStatus{ObservedGeneration: a.Generation}
	c, client, _ := phasedTestController(t, a)
	recording := &controllerHealthGate{}
	c.SetHealthCheck(recording)
	require.NoError(t, c.reconcileDeployment(ctx, "a"))
	a = readDeployment(t, client, "a")
	baseline, err := deploymentBaseline(a)
	require.NoError(t, err)
	require.False(t, baseline.Initial, "empty pods without a trusted CREATE marker are not initial")
	require.NoError(t, c.reconcileDeployment(ctx, "a"))
	a = readDeployment(t, client, "a")
	one := int32(1)
	a.Spec.Replicas = &one
	a.Status = appsv1.DeploymentStatus{ObservedGeneration: a.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
	_, err = client.AppsV1().Deployments("test").Update(ctx, a, metav1.UpdateOptions{})
	require.NoError(t, err)
	rs, pod := deploymentHealthPopulation(a, true)
	_, err = client.AppsV1().ReplicaSets("test").Create(ctx, rs, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = client.CoreV1().Pods("test").Create(ctx, pod, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = client.AppsV1().Deployments("test").Create(ctx, phasedTestDeployment("b", "a"), metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.reconcileDeployment(ctx, "b"))
	require.True(t, readDeployment(t, client, "b").Spec.Paused)
	require.Empty(t, recording.requests)
}

type deploymentPolicyProvider map[string]*healthcheck.Config

func (p deploymentPolicyProvider) Lookup(name string) (*healthcheck.Config, error) {
	return p[name], nil
}

func TestDeploymentDisabledPolicyRecheckedAfterOtherQuery(t *testing.T) {
	ctx := context.Background()
	a, z, b := deploymentHealthZone("a", ""), deploymentHealthZone("z", ""), phasedTestDeployment("b", "a,z")
	addDeploymentHistory(t, a, time.Now().Add(-time.Hour))
	delete(a.Annotations, phased.HealthBaselineAnnotation)
	addDeploymentHistory(t, z, time.Now().Add(-time.Hour))
	z.Annotations[config.RolloutHealthCheckAnnotationKey] = "other"
	ar, ap := deploymentHealthPopulation(a, true)
	zr, zp := deploymentHealthPopulation(z, true)
	c, client, _ := phasedTestController(t, a, z, b, ar, ap, zr, zp)
	disabled := &healthcheck.Config{Name: "health", Namespace: "test", UID: "one", Selector: labels.Everything(), Checks: []healthcheck.Check{{Name: "check", Disabled: true}}}
	enabled := &healthcheck.Config{Name: "other", Namespace: "test", UID: "two", Selector: labels.Everything(), PrometheusURL: "http://prometheus", Checks: []healthcheck.Check{{Name: "check", Query: "sum(up{${targetMatchers}}[${range}])", SuccessQuery: "${current} > bool ${baseline}", CurrentRange: time.Minute, BaselineRange: time.Minute, QueryTimeout: time.Second, FailurePolicy: healthcheck.FailurePolicy{ConsecutiveSuccesses: 1, ReevaluationInterval: time.Second}}}}
	q := &healthQuerier{pass: true, onQuery: func() { disabled.Checks[0].Disabled = false }}
	engine := healthcheck.NewGate(deploymentPolicyProvider{"health": disabled, "other": enabled}, healthcheck.NewEvaluator(func(string) (healthcheck.Querier, error) { return q, nil }, nil, log.NewNopLogger()), nil, nil, log.NewNopLogger())
	c.SetHealthCheck(engine)
	require.NoError(t, c.reconcileDeployment(ctx, "b"))
	require.Positive(t, q.calls)
	require.True(t, readDeployment(t, client, "b").Spec.Paused, "A's policy was enabled while Z queried; its missing history must block")
	require.Empty(t, c.healthRequests["b"])
}

func TestDeploymentPopulationReadsUseWorkloadSelector(t *testing.T) {
	d := deploymentHealthZone("a", "")
	rs, pod := deploymentHealthPopulation(d, false)
	c, client, _ := phasedTestController(t, d, rs, pod)
	for _, resource := range []string{"pods", "replicasets"} {
		client.PrependReactor("list", resource, func(action ktesting.Action) (bool, runtime.Object, error) {
			require.Equal(t, "name=a", action.(ktesting.ListAction).GetListRestrictions().Labels.String())
			return false, nil, nil
		})
	}
	pods, err := c.deploymentPods(context.Background(), d, false)
	require.NoError(t, err)
	require.Len(t, pods, 1)
}
