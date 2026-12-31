package controller

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/grafana/rollout-operator/pkg/config"
	"github.com/grafana/rollout-operator/pkg/healthcheck"
	"github.com/grafana/rollout-operator/pkg/phased"
)

func setRecoveryCheckpoint(t *testing.T, d *appsv1.Deployment, cp *phased.RecoveryCheckpoint) {
	t.Helper()
	data, err := json.Marshal(cp)
	require.NoError(t, err)
	d.Annotations[phased.RecoveryCheckpointAnnotation] = string(data)
}
func recoveryZone(t *testing.T, name, deps string, history bool) *appsv1.Deployment {
	d := deploymentHealthZone(name, deps)
	upgradeGate, _ := phased.GateID(d)
	oldRS, oldPod := deploymentHealthPopulation(d, false)
	cp := &phased.RecoveryCheckpoint{WorkloadUID: d.UID, UpgradeGate: upgradeGate, Template: phased.TemplateFingerprint(oldRS.Spec.Template)}
	if history {
		cp.StartedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		cp.Pods = []phased.RecoveryPod{{Name: oldPod.Name, UID: oldPod.UID}}
	}
	d.Spec.Template = oldRS.Spec.Template
	d.Annotations[config.RolloutRevisionAnnotationKey] = "rollback-3"
	gate, _ := phased.GateID(d)
	d.Annotations[config.RolloutDependencyGateAnnotationKey] = gate
	d.Annotations[phased.RecoveryGateAnnotation] = gate
	setRecoveryCheckpoint(t, d, cp)
	return d
}

func TestDeploymentCheckpointCapturesLocalHistoryBeforeUpgrade(t *testing.T) {
	ctx := context.Background()
	a := deploymentHealthZone("a", "")
	rs, pod := deploymentHealthPopulation(a, false)
	gate, _ := phased.GateID(a)
	setRecoveryCheckpoint(t, a, &phased.RecoveryCheckpoint{WorkloadUID: a.UID, UpgradeGate: gate, Template: phased.TemplateFingerprint(rs.Spec.Template)})
	c, client, _ := phasedTestController(t, a, rs, pod)
	c.SetHealthCheck(&controllerHealthGate{})
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return at }
	require.NoError(t, c.reconcileDeployment(ctx, "a"))
	a = readDeployment(t, client, "a")
	cp, ok := phased.ReadRecoveryCheckpoint(a)
	require.True(t, ok)
	require.True(t, a.Spec.Paused)
	require.Equal(t, at, cp.StartedAt)
	require.Len(t, cp.Pods, 1)
	require.Equal(t, pod.UID, cp.Pods[0].UID)
	baseline, err := deploymentBaseline(a)
	require.NoError(t, err)
	require.Equal(t, baseline.StartedAt, cp.StartedAt)
	require.NoError(t, c.reconcileDeployment(ctx, "a"))
	require.False(t, readDeployment(t, client, "a").Spec.Paused)
}

func TestDeploymentRollbackRestoresUnreadyZoneAndReusesPreviousHistory(t *testing.T) {
	ctx := context.Background()
	a := recoveryZone(t, "a", "", true)
	// The currently running v2 pod is broken; the desired v1 is from Git.
	rs, pod := deploymentHealthPopulation(a, true)
	rs.Spec.Template.Spec.Containers[0].Image = "app:2"
	pod.Status.Conditions = nil
	a.Status.ReadyReplicas = 0
	c, client, _ := phasedTestController(t, a, rs, pod)
	recording := &controllerHealthGate{}
	c.SetHealthCheck(recording)
	require.NoError(t, c.reconcileDeployment(ctx, "a"))
	saved := readDeployment(t, client, "a")
	baseline, err := deploymentBaseline(saved)
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), baseline.StartedAt)
	require.Equal(t, "a-old-pod", baseline.Pods[0].Name)
	require.True(t, saved.Spec.Paused)
	restarted := NewPhasedDeploymentController(client, "test", time.Second, prometheus.NewRegistry(), nil, log.NewNopLogger())
	defer restarted.unregister()
	restarted.SetHealthCheck(recording)
	require.NoError(t, restarted.reconcileDeployment(ctx, "a"))
	released := readDeployment(t, client, "a")
	require.False(t, released.Spec.Paused, "broken v2 readiness must not prevent Git's requested v1 restoration")
	require.Equal(t, "app:1", released.Spec.Template.Spec.Containers[0].Image)
	require.Equal(t, saved.Annotations[phased.HealthBaselineAnnotation], released.Annotations[phased.HealthBaselineAnnotation])
	require.Empty(t, recording.requests, "A has no predecessor and does not need a pre-restoration health pass")
	// Model Kubernetes completing the requested restoration. B must then evaluate
	// recovered A against v1 history, not against the broken v2 pod.
	rs.Spec.Template = released.Spec.Template
	_, err = client.AppsV1().ReplicaSets("test").Update(ctx, rs, metav1.UpdateOptions{})
	require.NoError(t, err)
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	_, err = client.CoreV1().Pods("test").Update(ctx, pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	released.Status.ReadyReplicas = 1
	_, err = client.AppsV1().Deployments("test").Update(ctx, released, metav1.UpdateOptions{})
	require.NoError(t, err)
	b := phasedTestDeployment("b", "a")
	b.Annotations[config.RolloutRevisionAnnotationKey] = "rollback-3"
	bg, _ := phased.GateID(b)
	b.Annotations[config.RolloutDependencyGateAnnotationKey] = bg
	_, err = client.AppsV1().Deployments("test").Create(ctx, b, metav1.CreateOptions{})
	require.NoError(t, err)
	recording.decision = healthcheck.Decision{ShouldPause: true, Reason: "recovery not healthy yet"}
	require.NoError(t, restarted.reconcileDeployment(ctx, "b"))
	require.True(t, readDeployment(t, client, "b").Spec.Paused)
	require.Len(t, recording.requests, 1)
	require.Equal(t, "a-old-pod", recording.requests[0].StablePods[0].Name)
	require.Equal(t, baseline.StartedAt, recording.requests[0].BaselineTime)
}

type recoveryTestGate struct {
	controllerHealthGate
	validations int
}

func (g *recoveryTestGate) ValidateBinding(context.Context, healthcheck.Request) healthcheck.Decision {
	g.validations++
	return g.decision
}

func TestDeploymentRollbackUnchangedZoneDoesNotRestartOrInventHistory(t *testing.T) {
	ctx := context.Background()
	b := recoveryZone(t, "b", "", false)
	rs, pod := deploymentHealthPopulation(b, true)
	c, client, _ := phasedTestController(t, b, rs, pod)
	gate := &recoveryTestGate{}
	c.SetHealthCheck(gate)
	require.NoError(t, c.reconcileDeployment(ctx, "b"))
	saved := readDeployment(t, client, "b")
	baseline, err := deploymentBaseline(saved)
	require.NoError(t, err)
	require.True(t, baseline.Unchanged)
	require.False(t, baseline.Initial)
	require.NoError(t, c.reconcileDeployment(ctx, "b"))
	b = readDeployment(t, client, "b")
	require.False(t, b.Spec.Paused)
	next := phasedTestDeployment("c", "b")
	next.Annotations[config.RolloutRevisionAnnotationKey] = "rollback-3"
	ng, _ := phased.GateID(next)
	next.Annotations[config.RolloutDependencyGateAnnotationKey] = ng
	_, err = client.AppsV1().Deployments("test").Create(ctx, next, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.reconcileDeployment(ctx, "c"))
	require.False(t, readDeployment(t, client, "c").Spec.Paused)
	require.Empty(t, gate.requests)
	require.Equal(t, 1, gate.validations)
	got, err := client.CoreV1().Pods("test").Get(ctx, pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, pod.UID, got.UID)
	for _, action := range client.Actions() {
		if action.GetResource().Resource == "pods" {
			require.NotEqual(t, "delete", action.GetVerb())
			require.NotEqual(t, "patch", action.GetVerb())
		}
	}
}

func TestDeploymentRecoveryMissingHistoryAllowsRestorationButHoldsSuccessor(t *testing.T) {
	ctx := context.Background()
	a := recoveryZone(t, "a", "", false)
	rs, pod := deploymentHealthPopulation(a, true)
	rs.Spec.Template.Spec.Containers[0].Image = "app:2"
	pod.Status.Conditions = nil
	a.Status.ReadyReplicas = 0
	c, client, _ := phasedTestController(t, a, rs, pod)
	gate := &controllerHealthGate{}
	c.SetHealthCheck(gate)
	require.NoError(t, c.reconcileDeployment(ctx, "a"))
	require.NoError(t, c.reconcileDeployment(ctx, "a"))
	a = readDeployment(t, client, "a")
	require.False(t, a.Spec.Paused)
	baseline, err := deploymentBaseline(a)
	require.NoError(t, err)
	require.True(t, baseline.HistoryMissing)
	require.True(t, baseline.StartedAt.IsZero())
	rs.Spec.Template = a.Spec.Template
	_, err = client.AppsV1().ReplicaSets("test").Update(ctx, rs, metav1.UpdateOptions{})
	require.NoError(t, err)
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	_, err = client.CoreV1().Pods("test").Update(ctx, pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	a.Status.ReadyReplicas = 1
	_, err = client.AppsV1().Deployments("test").Update(ctx, a, metav1.UpdateOptions{})
	require.NoError(t, err)
	b := phasedTestDeployment("b", "a")
	b.Annotations[config.RolloutRevisionAnnotationKey] = "rollback-3"
	bg, _ := phased.GateID(b)
	b.Annotations[config.RolloutDependencyGateAnnotationKey] = bg
	_, err = client.AppsV1().Deployments("test").Create(ctx, b, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.reconcileDeployment(ctx, "b"))
	require.True(t, readDeployment(t, client, "b").Spec.Paused)
	require.Empty(t, gate.requests)
}

func TestDeploymentRollbackStillPreservesManualPause(t *testing.T) {
	a := recoveryZone(t, "a", "", true)
	a.Annotations[config.RolloutHadPausedAnnotationKey] = "true"
	c, client, _ := phasedTestController(t, a)
	c.SetHealthCheck(&controllerHealthGate{})
	require.NoError(t, c.reconcileDeployment(context.Background(), "a"))
	got := readDeployment(t, client, "a")
	require.True(t, got.Spec.Paused)
	require.Empty(t, got.Annotations[phased.HealthBaselineAnnotation])
}

func TestDeploymentCheckpointRejectsDifferentHistoricalTemplate(t *testing.T) {
	d := deploymentHealthZone("a", "")
	rs, pod := deploymentHealthPopulation(d, false)
	gate, err := phased.GateID(d)
	require.NoError(t, err)
	setRecoveryCheckpoint(t, d, &phased.RecoveryCheckpoint{WorkloadUID: d.UID, UpgradeGate: gate, Template: "different-template"})
	c, client, _ := phasedTestController(t, d, rs, pod)
	c.SetHealthCheck(&controllerHealthGate{})
	require.NoError(t, c.reconcileDeployment(context.Background(), d.Name))
	saved := readDeployment(t, client, d.Name)
	require.True(t, saved.Spec.Paused)
	require.Empty(t, saved.Annotations[phased.HealthBaselineAnnotation])
	cp, ok := phased.ReadRecoveryCheckpoint(saved)
	require.True(t, ok)
	require.True(t, cp.StartedAt.IsZero(), "mismatched history must not populate the checkpoint")
}
