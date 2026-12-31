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

func unhealthyRollbackFixture(t *testing.T, history bool) (*deploymentFixture, *controllerHealthGate, *appsv1.ReplicaSet, *corev1.Pod) {
	t.Helper()
	a := recoveryZone(t, "a", "", history)
	rs, pod := deploymentHealthPopulation(a, true)
	rs.Spec.Template.Spec.Containers[0].Image = "app:2"
	pod.Status.Conditions = nil
	a.Status.ReadyReplicas = 0
	f, gate := deploymentHealthFixture(t, a, rs, pod)
	return f, gate, rs, pod
}

// Model Kubernetes finishing Git's requested restoration, without running a gate.
func (f *deploymentFixture) completeRestoration(d *appsv1.Deployment, rs *appsv1.ReplicaSet, pod *corev1.Pod) {
	f.t.Helper()
	rs.Spec.Template = d.Spec.Template
	_, err := f.client.AppsV1().ReplicaSets("test").Update(context.Background(), rs, metav1.UpdateOptions{})
	require.NoError(f.t, err)
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	f.updatePod(pod)
	d.Status.ReadyReplicas = 1
	f.updateDeployment(d)
}

func (f *deploymentFixture) addRollbackSuccessor(name, predecessor string) {
	f.t.Helper()
	d := phasedTestDeployment(name, predecessor)
	d.Annotations[config.RolloutRevisionAnnotationKey] = "rollback-3"
	gate, err := phased.GateID(d)
	require.NoError(f.t, err)
	d.Annotations[config.RolloutDependencyGateAnnotationKey] = gate
	f.createDeployment(d)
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
	a = f.reconcileZone(ctx, "a")
	cp, ok := phased.ReadRecoveryCheckpoint(a)
	require.True(t, ok)
	require.True(t, a.Spec.Paused)
	require.Equal(t, at, cp.StartedAt)
	require.Len(t, cp.Pods, 1)
	require.Equal(t, pod.UID, cp.Pods[0].UID)
	baseline, err := deploymentBaseline(a)
	require.NoError(t, err)
	require.Equal(t, baseline.StartedAt, cp.StartedAt)
	require.False(t, f.reconcileZone(ctx, "a").Spec.Paused)
}

func TestDeploymentRollbackRestoresUnreadyZoneAndReusesPreviousHistory(t *testing.T) {
	ctx := context.Background()
	f, recording, rs, pod := unhealthyRollbackFixture(t, true)
	saved := f.reconcileZone(ctx, "a")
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
	f.completeRestoration(released, rs, pod)
	f.addRollbackSuccessor("b", "a")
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

func (g *recoveryTestGate) Evaluate(ctx context.Context, req healthcheck.Request) healthcheck.Decision {
	if req.ComparisonException == healthcheck.UnchangedRecovery {
		g.validations++
	}
	return g.controllerHealthGate.Evaluate(ctx, req)
}

func TestDeploymentRollbackUnchangedZoneDoesNotRestartOrInventHistory(t *testing.T) {
	ctx := context.Background()
	b := recoveryZone(t, "b", "", false)
	rs, pod := deploymentHealthPopulation(b, true)
	f := phasedTestController(t, b, rs, pod)
	gate := &recoveryTestGate{}
	f.SetHealthCheck(gate)
	saved := f.reconcileZone(ctx, "b")
	baseline, err := deploymentBaseline(saved)
	require.NoError(t, err)
	require.True(t, baseline.Unchanged)
	require.False(t, baseline.Initial)
	b = f.reconcileZone(ctx, "b")
	require.False(t, b.Spec.Paused)
	f.addRollbackSuccessor("c", "b")
	require.False(t, f.reconcileZone(ctx, "c").Spec.Paused)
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
	f, gate, rs, pod := unhealthyRollbackFixture(t, false)
	require.NoError(t, f.reconcileDeployment(ctx, "a"))
	a := f.reconcileZone(ctx, "a")
	require.False(t, a.Spec.Paused)
	baseline, err := deploymentBaseline(a)
	require.NoError(t, err)
	require.True(t, baseline.HistoryMissing)
	require.True(t, baseline.StartedAt.IsZero())
	f.completeRestoration(a, rs, pod)
	f.addRollbackSuccessor("b", "a")
	require.True(t, f.reconcileZone(ctx, "b").Spec.Paused)
	require.Empty(t, gate.requests)
}

func TestDeploymentRollbackStillPreservesManualPause(t *testing.T) {
	a := recoveryZone(t, "a", "", true)
	a.Annotations[config.RolloutHadPausedAnnotationKey] = "true"
	f, _ := deploymentHealthFixture(t, a)
	got := f.reconcileZone(context.Background(), "a")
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
	saved := f.reconcileZone(context.Background(), d.Name)
	require.True(t, saved.Spec.Paused)
	require.Empty(t, saved.Annotations[phased.HealthBaselineAnnotation])
	cp, ok := phased.ReadRecoveryCheckpoint(saved)
	require.True(t, ok)
	require.True(t, cp.StartedAt.IsZero(), "mismatched history must not populate the checkpoint")
}
