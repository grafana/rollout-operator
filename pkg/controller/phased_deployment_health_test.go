package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ktesting "k8s.io/client-go/testing"

	"github.com/grafana/rollout-operator/pkg/config"
	"github.com/grafana/rollout-operator/pkg/healthcheck"
	"github.com/grafana/rollout-operator/pkg/phased"
)

func deploymentHealthFixture(t *testing.T, objects ...runtime.Object) (*deploymentFixture, *controllerHealthGate) {
	t.Helper()
	f := phasedTestController(t, objects...)
	gate := &controllerHealthGate{}
	f.SetHealthCheck(gate)
	return f, gate
}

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

func (f *deploymentFixture) createPopulation(rs *appsv1.ReplicaSet, pod *corev1.Pod) {
	f.t.Helper()
	_, err := f.client.AppsV1().ReplicaSets("test").Create(context.Background(), rs, metav1.CreateOptions{})
	require.NoError(f.t, err)
	_, err = f.client.CoreV1().Pods("test").Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(f.t, err)
}

func (f *deploymentFixture) updatePod(pod *corev1.Pod) {
	f.t.Helper()
	_, err := f.client.CoreV1().Pods("test").Update(context.Background(), pod, metav1.UpdateOptions{})
	require.NoError(f.t, err)
}

func TestDeploymentHealthBaselineBeforeReleaseAndRestart(t *testing.T) {
	ctx := context.Background()
	a := deploymentHealthZone("a", "")
	rs, pod := deploymentHealthPopulation(a, false)
	f, gate := deploymentHealthFixture(t, a, rs, pod)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f.now = func() time.Time { return now }
	require.NoError(t, f.reconcileDeployment(ctx, "a"))
	saved := f.deployment("a")
	require.True(t, saved.Spec.Paused, "persist history before release")
	baseline, err := deploymentBaseline(saved)
	require.NoError(t, err)
	require.Equal(t, now, baseline.StartedAt)
	require.Equal(t, pod.Name, baseline.Pods[0].Name)
	require.Equal(t, pod.UID, baseline.Pods[0].UID)
	restarted := f.restart()
	restarted.SetHealthCheck(gate)
	restarted.now = func() time.Time { return now.Add(time.Hour) }
	require.NoError(t, restarted.reconcileDeployment(ctx, "a"))
	released := f.deployment("a")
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
	f, gate := deploymentHealthFixture(t, a, b, d, ar, ap, br, bp)
	gate.decision = healthcheck.Decision{ShouldPause: true, Reason: "regression", RequeueAfter: 2 * time.Second}
	f.interval = time.Minute
	f.now = func() time.Time { return at.Add(time.Minute) }
	require.NoError(t, f.reconcileDeployment(ctx, "b"))
	require.True(t, f.deployment("b").Spec.Paused)
	require.Empty(t, f.deployment("b").Annotations[phased.HealthBaselineAnnotation], "B baseline must wait for A approval")
	require.Equal(t, 2*time.Second, f.nextReconcileDelay())
	require.Len(t, gate.requests, 1)
	req := gate.requests[0]
	require.Equal(t, "a", req.TargetName)
	require.Equal(t, "Deployment", req.TargetKind)
	require.Equal(t, "a-new-pod", req.CandidatePods[0].Name)
	require.Equal(t, "a-old-pod", req.StablePods[0].Name)
	require.Equal(t, at, req.BaselineTime)
	gate.decision = healthcheck.Decision{}
	require.NoError(t, f.reconcileDeployment(ctx, "b")) // capture B only after A passes
	b = f.deployment("b")
	history, err := deploymentBaseline(b)
	require.NoError(t, err)
	require.Equal(t, at.Add(time.Minute), history.StartedAt)
	require.Equal(t, "b-old-pod", history.Pods[0].Name)
	require.NoError(t, f.reconcileDeployment(ctx, "b"))
	require.False(t, f.deployment("b").Spec.Paused)
	require.NotEmpty(t, gate.forgotten)
	require.NoError(t, f.client.CoreV1().Pods("test").Delete(ctx, bp.Name, metav1.DeleteOptions{}))
	b = f.deployment("b")
	nr, np := deploymentHealthPopulation(b, true)
	f.createPopulation(nr, np)
	gate.decision = healthcheck.Decision{ShouldPause: true, Reason: "B regressed"}
	require.NoError(t, f.reconcileDeployment(ctx, "c"))
	last := gate.requests[len(gate.requests)-1]
	require.Equal(t, "b", last.TargetName)
	require.Equal(t, "b-new-pod", last.CandidatePods[0].Name)
	require.Equal(t, "b-old-pod", last.StablePods[0].Name)
	require.Equal(t, history.StartedAt, last.BaselineTime)
	require.True(t, f.deployment("c").Spec.Paused, "A approval must not approve C")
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
			f := phasedTestController(t, objects...)
			gate := &controllerHealthGate{}
			if scenario != "disabled engine" {
				f.SetHealthCheck(gate)
			}
			require.NoError(t, f.reconcileDeployment(context.Background(), "b"))
			require.True(t, f.deployment("b").Spec.Paused)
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
			f := phasedTestController(t, a, b, rs, pod)
			entered, release := make(chan struct{}), make(chan struct{})
			gate := &controllerHealthGate{onEvaluate: func() { close(entered); <-release }}
			f.SetHealthCheck(gate)
			done := make(chan error, 1)
			go func() { done <- f.reconcileDeployment(ctx, "b") }()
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
				f.updatePod(pod)
			case "target pause":
				b.Annotations[config.RolloutHadPausedAnnotationKey] = "true"
				f.updateDeployment(b)
			case "cancel":
				cancel()
			}
			f.updateDeployment(a)
			close(release)
			require.Error(t, <-done)
			require.True(t, f.deployment("b").Spec.Paused)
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
			f, _ := deploymentHealthFixture(t, a, rs, pod)
			if scenario == "write failed" {
				f.client.PrependReactor("patch", "deployments", func(ktesting.Action) (bool, runtime.Object, error) { return true, nil, fmt.Errorf("write failed") })
			}
			err := f.reconcileDeployment(context.Background(), "a")
			if scenario == "write failed" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.True(t, f.deployment("a").Spec.Paused)
			require.Equal(t, a.Annotations[phased.HealthBaselineAnnotation], f.deployment("a").Annotations[phased.HealthBaselineAnnotation])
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
			f, gate := deploymentHealthFixture(t, a, b, rs, pod)
			gate.decision = healthcheck.Decision{ShouldPause: true}
			require.NoError(t, f.reconcile(ctx))
			require.NotEmpty(t, f.healthRequests["b"])
			switch scenario {
			case "complete":
				gate.decision = healthcheck.Decision{}
			case "bypass":
				b.Annotations[config.RolloutBypassUntilAnnotationKey] = time.Now().Add(time.Hour).Format(time.RFC3339)
			case "opt-out":
				b.Labels = nil
			case "delete":
				require.NoError(t, f.client.AppsV1().Deployments("test").Delete(ctx, "b", metav1.DeleteOptions{}))
			case "remove binding":
				delete(a.Annotations, config.RolloutHealthCheckAnnotationKey)
				f.updateDeployment(a)
			case "new revision":
				b.Annotations[config.RolloutRevisionAnnotationKey] = "release-3"
			case "invalid revision":
				b.Annotations[config.RolloutRevisionAnnotationKey] = ""
			case "release conflict":
				gate.decision = healthcheck.Decision{}
				f.client.PrependReactor("patch", "deployments", func(ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, fmt.Errorf("concurrent target change")
				})
			}
			if scenario != "delete" {
				f.updateDeployment(b)
			}
			err := f.reconcile(ctx)
			if scenario == "release conflict" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.NotEmpty(t, gate.forgotten)
			require.Empty(t, f.healthRequests["b"])
		})
	}
}

func TestDeploymentHealthSharedEngineRecovery(t *testing.T) {
	a, b := deploymentHealthZone("a", ""), phasedTestDeployment("b", "a")
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	addDeploymentHistory(t, a, at)
	rs, pod := deploymentHealthPopulation(a, true)
	f := phasedTestController(t, a, b, rs, pod)
	now := at.Add(time.Minute)
	f.now = func() time.Time { return now }
	q := &healthQuerier{}
	cfg := &healthcheck.Config{Name: "health", Namespace: "test", UID: "policy", Selector: labels.Everything(), PrometheusURL: "http://prometheus", Checks: []healthcheck.Check{{Name: "availability", CurrentRange: time.Minute, BaselineRange: time.Minute, Timeout: time.Second, Query: "sum(up{${targetMatchers}}[${range}])", SuccessQuery: "${current} > bool ${baseline}", RequiredSuccesses: 1, Interval: 2 * time.Second}}}
	provider := &healthProvider{ready: true, cfg: cfg}
	recording := &controllerHealthGate{delegate: healthcheck.NewGate(provider, healthcheck.NewEvaluator(func(string) (healthcheck.Querier, error) { return q, nil }, nil, log.NewNopLogger()), nil, nil, log.NewNopLogger())}
	f.SetHealthCheck(recording)
	require.NoError(t, f.reconcileDeployment(context.Background(), "b"))
	require.True(t, f.deployment("b").Spec.Paused)
	calls := q.calls
	require.NoError(t, f.reconcileDeployment(context.Background(), "b"))
	require.Equal(t, calls, q.calls, "retry before policy deadline must not query again")
	q.pass = true
	now = now.Add(3 * time.Second)
	require.NoError(t, f.reconcileDeployment(context.Background(), "b"))
	require.False(t, f.deployment("b").Spec.Paused)
	require.Empty(t, f.healthRequests["b"])
	require.NotEmpty(t, recording.forgotten)
}

func TestDeploymentHealthReconcilesAtPolicyDeadline(t *testing.T) {
	a, b := deploymentHealthZone("a", ""), phasedTestDeployment("b", "a")
	addDeploymentHistory(t, a, time.Now().Add(-time.Hour))
	rs, pod := deploymentHealthPopulation(a, true)
	f := phasedTestController(t, a, b, rs, pod)
	f.interval = time.Hour
	gate := &controllerHealthGate{}
	gate.onEvaluate = func() {
		gate.decision = healthcheck.Decision{}
		if len(gate.requests) == 1 {
			gate.decision = healthcheck.Decision{ShouldPause: true, RequeueAfter: 20 * time.Millisecond}
		}
	}
	f.SetHealthCheck(gate)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop, err := f.Start(ctx)
	require.NoError(t, err)
	defer stop()
	require.Eventually(t, func() bool {
		got, err := f.client.AppsV1().Deployments("test").Get(ctx, "b", metav1.GetOptions{})
		return err == nil && !got.Spec.Paused
	}, time.Second, 5*time.Millisecond, "policy deadline must wake controller before its hourly fallback")
}

func TestDeploymentInitialRolloutValidatesBindingWithoutHistory(t *testing.T) {
	ctx := context.Background()
	a, b := deploymentHealthZone("a", ""), phasedTestDeployment("b", "a")
	gateID, _ := phased.GateID(a)
	a.Annotations[phased.HealthInitialRolloutAnnotation] = gateID
	f := phasedTestController(t, a, b)
	q := &healthQuerier{pass: false}
	provider := &healthProvider{ready: true}
	engine := healthcheck.NewGate(provider, healthcheck.NewEvaluator(func(string) (healthcheck.Querier, error) { return q, nil }, nil, log.NewNopLogger()), nil, nil, log.NewNopLogger())
	f.SetHealthCheck(engine)
	require.NoError(t, f.reconcileDeployment(ctx, "a"))
	a = f.deployment("a")
	baseline, err := deploymentBaseline(a)
	require.NoError(t, err)
	require.True(t, baseline.Initial)
	require.Empty(t, baseline.Pods)
	require.NoError(t, f.reconcileDeployment(ctx, "a"))
	require.False(t, f.deployment("a").Spec.Paused)
	a = f.deployment("a")
	rs, pod := deploymentHealthPopulation(a, true)
	f.createPopulation(rs, pod)
	require.NoError(t, f.reconcileDeployment(ctx, "b"))
	require.True(t, f.deployment("b").Spec.Paused, "first rollout must not silently bypass a missing explicit policy")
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
		require.NoError(t, f.reconcileDeployment(ctx, "b"))
		require.True(t, f.deployment("b").Spec.Paused, problem)
		provider.err = nil
		cfg.Selector = labels.Everything()
		cfg.Namespace = "test"
		provider.ready = true
	}
	require.NoError(t, f.reconcileDeployment(ctx, "b"))
	require.False(t, f.deployment("b").Spec.Paused)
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
				f := phasedTestController(t, a, rs, pod, oldRS, retained)
				var err error
				if !current {
					f.SetHealthCheck(&controllerHealthGate{})
					gate, _ := phased.GateID(a)
					_, err = f.captureDeploymentBaseline(context.Background(), a, gate)
					require.NoError(t, err)
					baseline, err := deploymentBaseline(f.deployment("a"))
					require.NoError(t, err)
					require.Len(t, baseline.Pods, 1)
					require.Equal(t, pod.UID, baseline.Pods[0].UID)
				} else {
					addDeploymentHistory(t, a, time.Now().Add(-time.Hour))
					f.updateDeployment(a)
					b := phasedTestDeployment("b", "a")
					f.createDeployment(b)
					recording := &controllerHealthGate{}
					f.SetHealthCheck(recording)
					require.NoError(t, f.reconcileDeployment(context.Background(), "b"))
					require.False(t, f.deployment("b").Spec.Paused)
					require.Len(t, recording.requests, 1)
					require.Len(t, recording.requests[0].CandidatePods, 1)
				}
				// Active old pods and terminating active pods still prevent authorization.
				retained.Status.Phase = corev1.PodRunning
				f.updatePod(retained)
				_, err = f.deploymentPods(context.Background(), a, current)
				require.Error(t, err)
				now := metav1.Now()
				pod.DeletionTimestamp = &now
				f.updatePod(pod)
				require.NoError(t, f.client.CoreV1().Pods("test").Delete(context.Background(), retained.Name, metav1.DeleteOptions{}))
				_, err = f.deploymentPods(context.Background(), a, current)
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
			f := phasedTestController(t, objects...)
			cfg := &healthcheck.Config{Name: "health", Namespace: "test", UID: "policy", Selector: labels.Everything(), Checks: []healthcheck.Check{{Name: "disabled", Disabled: true}, {Name: "enabled"}}}
			provider := &healthProvider{ready: true, cfg: cfg}
			q := &healthQuerier{pass: true}
			engine := healthcheck.NewGate(provider, healthcheck.NewEvaluator(func(string) (healthcheck.Querier, error) { return q, nil }, nil, log.NewNopLogger()), nil, nil, log.NewNopLogger())
			f.SetHealthCheck(engine)
			require.NoError(t, f.reconcileDeployment(context.Background(), "b"))
			require.True(t, f.deployment("b").Spec.Paused, "one enabled check still requires history")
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
					f.updateDeployment(a)
				}
				require.NoError(t, f.reconcileDeployment(context.Background(), "b"))
				require.True(t, f.deployment("b").Spec.Paused, invalid)
				provider.cfg = cfg
				provider.err = nil
				provider.ready = true
				cfg.Namespace = "test"
				cfg.Selector = labels.Everything()
				a.Status.ReadyReplicas = *a.Spec.Replicas
				f.updateDeployment(a)
			}
			require.NoError(t, f.reconcileDeployment(context.Background(), "b"))
			require.False(t, f.deployment("b").Spec.Paused)
			require.Zero(t, q.calls, "all-disabled recovery must not query or invent history")
			require.Empty(t, f.healthRequests["b"])
		})
	}
}

func TestExistingZeroReplicaDeploymentDoesNotAcquireInitialException(t *testing.T) {
	ctx := context.Background()
	a := deploymentHealthZone("a", "")
	zero := int32(0)
	a.Spec.Replicas = &zero
	a.Status = appsv1.DeploymentStatus{ObservedGeneration: a.Generation}
	f, recording := deploymentHealthFixture(t, a)
	require.NoError(t, f.reconcileDeployment(ctx, "a"))
	a = f.deployment("a")
	baseline, err := deploymentBaseline(a)
	require.NoError(t, err)
	require.False(t, baseline.Initial, "empty pods without a trusted CREATE marker are not initial")
	require.NoError(t, f.reconcileDeployment(ctx, "a"))
	a = f.deployment("a")
	one := int32(1)
	a.Spec.Replicas = &one
	a.Status = appsv1.DeploymentStatus{ObservedGeneration: a.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
	f.updateDeployment(a)
	rs, pod := deploymentHealthPopulation(a, true)
	f.createPopulation(rs, pod)
	f.createDeployment(phasedTestDeployment("b", "a"))
	require.NoError(t, f.reconcileDeployment(ctx, "b"))
	require.True(t, f.deployment("b").Spec.Paused)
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
	f := phasedTestController(t, a, z, b, ar, ap, zr, zp)
	disabled := &healthcheck.Config{Name: "health", Namespace: "test", UID: "one", Selector: labels.Everything(), Checks: []healthcheck.Check{{Name: "check", Disabled: true}}}
	enabled := &healthcheck.Config{Name: "other", Namespace: "test", UID: "two", Selector: labels.Everything(), PrometheusURL: "http://prometheus", Checks: []healthcheck.Check{{Name: "check", Query: "sum(up{${targetMatchers}}[${range}])", SuccessQuery: "${current} > bool ${baseline}", CurrentRange: time.Minute, BaselineRange: time.Minute, Timeout: time.Second, RequiredSuccesses: 1, Interval: time.Second}}}
	q := &healthQuerier{pass: true, onQuery: func() { disabled.Checks[0].Disabled = false }}
	engine := healthcheck.NewGate(deploymentPolicyProvider{"health": disabled, "other": enabled}, healthcheck.NewEvaluator(func(string) (healthcheck.Querier, error) { return q, nil }, nil, log.NewNopLogger()), nil, nil, log.NewNopLogger())
	f.SetHealthCheck(engine)
	require.NoError(t, f.reconcileDeployment(ctx, "b"))
	require.Positive(t, q.calls)
	require.True(t, f.deployment("b").Spec.Paused, "A's policy was enabled while Z queried; its missing history must block")
	require.Empty(t, f.healthRequests["b"])
}

func TestDeploymentPopulationReadsUseWorkloadSelector(t *testing.T) {
	d := deploymentHealthZone("a", "")
	rs, pod := deploymentHealthPopulation(d, false)
	f := phasedTestController(t, d, rs, pod)
	for _, resource := range []string{"pods", "replicasets"} {
		f.client.PrependReactor("list", resource, func(action ktesting.Action) (bool, runtime.Object, error) {
			require.Equal(t, "name=a", action.(ktesting.ListAction).GetListRestrictions().Labels.String())
			return false, nil, nil
		})
	}
	pods, err := f.deploymentPods(context.Background(), d, false)
	require.NoError(t, err)
	require.Len(t, pods, 1)
}
