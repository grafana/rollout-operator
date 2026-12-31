package controller

import (
	"context"
	"encoding/json"
	"testing"
	"time"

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
	f, _ := deploymentHealthFixture(t, a, rs, pod)
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f.now = func() time.Time { return at }
	require.NoError(t, f.reconcileDeployment(ctx, "a"))
	a = f.deployment("a")
	cp, ok := phased.ReadRecoveryCheckpoint(a)
	require.True(t, ok)
	require.True(t, a.Spec.Paused)
	require.Equal(t, at, cp.StartedAt)
	require.Len(t, cp.Pods, 1)
	require.Equal(t, pod.UID, cp.Pods[0].UID)
	baseline, err := deploymentBaseline(a)
	require.NoError(t, err)
	require.Equal(t, baseline.StartedAt, cp.StartedAt)
	require.NoError(t, f.reconcileDeployment(ctx, "a"))
	require.False(t, f.deployment("a").Spec.Paused)
}

func TestDeploymentRollbackRestoresUnreadyZoneAndReusesPreviousHistory(t *testing.T) {
	ctx := context.Background()
	a := recoveryZone(t, "a", "", true)
	// The currently running v2 pod is broken; the desired v1 is from Git.
	rs, pod := deploymentHealthPopulation(a, true)
	rs.Spec.Template.Spec.Containers[0].Image = "app:2"
	pod.Status.Conditions = nil
	a.Status.ReadyReplicas = 0
	f, recording := deploymentHealthFixture(t, a, rs, pod)
	require.NoError(t, f.reconcileDeployment(ctx, "a"))
	saved := f.deployment("a")
	baseline, err := deploymentBaseline(saved)
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), baseline.StartedAt)
	require.Equal(t, "a-old-pod", baseline.Pods[0].Name)
	require.True(t, saved.Spec.Paused)
	restarted := f.restart()
	restarted.SetHealthCheck(recording)
	require.NoError(t, restarted.reconcileDeployment(ctx, "a"))
	released := f.deployment("a")
	require.False(t, released.Spec.Paused, "broken v2 readiness must not prevent Git's requested v1 restoration")
	require.Equal(t, "app:1", released.Spec.Template.Spec.Containers[0].Image)
	require.Equal(t, saved.Annotations[phased.HealthBaselineAnnotation], released.Annotations[phased.HealthBaselineAnnotation])
	require.Empty(t, recording.requests, "A has no predecessor and does not need a pre-restoration health pass")
	// Model Kubernetes completing the requested restoration. B must then evaluate
	// recovered A against v1 history, not against the broken v2 pod.
	rs.Spec.Template = released.Spec.Template
	_, err = f.client.AppsV1().ReplicaSets("test").Update(ctx, rs, metav1.UpdateOptions{})
	require.NoError(t, err)
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	f.updatePod(pod)
	released.Status.ReadyReplicas = 1
	f.updateDeployment(released)
	b := phasedTestDeployment("b", "a")
	b.Annotations[config.RolloutRevisionAnnotationKey] = "rollback-3"
	bg, _ := phased.GateID(b)
	b.Annotations[config.RolloutDependencyGateAnnotationKey] = bg
	f.createDeployment(b)
	recording.decision = healthcheck.Decision{ShouldPause: true, Reason: "recovery not healthy yet"}
	require.NoError(t, restarted.reconcileDeployment(ctx, "b"))
	require.True(t, f.deployment("b").Spec.Paused)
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
	f := phasedTestController(t, b, rs, pod)
	gate := &recoveryTestGate{}
	f.SetHealthCheck(gate)
	require.NoError(t, f.reconcileDeployment(ctx, "b"))
	saved := f.deployment("b")
	baseline, err := deploymentBaseline(saved)
	require.NoError(t, err)
	require.True(t, baseline.Unchanged)
	require.False(t, baseline.Initial)
	require.NoError(t, f.reconcileDeployment(ctx, "b"))
	b = f.deployment("b")
	require.False(t, b.Spec.Paused)
	next := phasedTestDeployment("c", "b")
	next.Annotations[config.RolloutRevisionAnnotationKey] = "rollback-3"
	ng, _ := phased.GateID(next)
	next.Annotations[config.RolloutDependencyGateAnnotationKey] = ng
	f.createDeployment(next)
	require.NoError(t, f.reconcileDeployment(ctx, "c"))
	require.False(t, f.deployment("c").Spec.Paused)
	require.Empty(t, gate.requests)
	require.Equal(t, 1, gate.validations)
	got, err := f.client.CoreV1().Pods("test").Get(ctx, pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, pod.UID, got.UID)
	for _, action := range f.client.Actions() {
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
	f, gate := deploymentHealthFixture(t, a, rs, pod)
	require.NoError(t, f.reconcileDeployment(ctx, "a"))
	require.NoError(t, f.reconcileDeployment(ctx, "a"))
	a = f.deployment("a")
	require.False(t, a.Spec.Paused)
	baseline, err := deploymentBaseline(a)
	require.NoError(t, err)
	require.True(t, baseline.HistoryMissing)
	require.True(t, baseline.StartedAt.IsZero())
	rs.Spec.Template = a.Spec.Template
	_, err = f.client.AppsV1().ReplicaSets("test").Update(ctx, rs, metav1.UpdateOptions{})
	require.NoError(t, err)
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	f.updatePod(pod)
	a.Status.ReadyReplicas = 1
	f.updateDeployment(a)
	b := phasedTestDeployment("b", "a")
	b.Annotations[config.RolloutRevisionAnnotationKey] = "rollback-3"
	bg, _ := phased.GateID(b)
	b.Annotations[config.RolloutDependencyGateAnnotationKey] = bg
	f.createDeployment(b)
	require.NoError(t, f.reconcileDeployment(ctx, "b"))
	require.True(t, f.deployment("b").Spec.Paused)
	require.Empty(t, gate.requests)
}

func TestDeploymentRollbackStillPreservesManualPause(t *testing.T) {
	a := recoveryZone(t, "a", "", true)
	a.Annotations[config.RolloutHadPausedAnnotationKey] = "true"
	f, _ := deploymentHealthFixture(t, a)
	require.NoError(t, f.reconcileDeployment(context.Background(), "a"))
	got := f.deployment("a")
	require.True(t, got.Spec.Paused)
	require.Empty(t, got.Annotations[phased.HealthBaselineAnnotation])
}

func TestDeploymentCheckpointRejectsDifferentHistoricalTemplate(t *testing.T) {
	d := deploymentHealthZone("a", "")
	rs, pod := deploymentHealthPopulation(d, false)
	gate, err := phased.GateID(d)
	require.NoError(t, err)
	setRecoveryCheckpoint(t, d, &phased.RecoveryCheckpoint{WorkloadUID: d.UID, UpgradeGate: gate, Template: "different-template"})
	f, _ := deploymentHealthFixture(t, d, rs, pod)
	require.NoError(t, f.reconcileDeployment(context.Background(), d.Name))
	saved := f.deployment(d.Name)
	require.True(t, saved.Spec.Paused)
	require.Empty(t, saved.Annotations[phased.HealthBaselineAnnotation])
	cp, ok := phased.ReadRecoveryCheckpoint(saved)
	require.True(t, ok)
	require.True(t, cp.StartedAt.IsZero(), "mismatched history must not populate the checkpoint")
}
