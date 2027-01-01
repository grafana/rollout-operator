package admission

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/grafana/rollout-operator/pkg/config"
	"github.com/grafana/rollout-operator/pkg/phased"
)

func establishedRecoveryZone(t *testing.T, name, deps string) *appsv1.Deployment {
	d := phasedZone(name, deps)
	d.Annotations[config.RolloutRevisionAnnotationKey] = "release-1"
	d.Annotations[config.RolloutHealthCheckAnnotationKey] = "health"
	one := int32(1)
	d.Spec.Replicas = &one
	d.Spec.Template.Spec.Containers = []corev1.Container{{Name: "app", Image: "app:1"}}
	d = applyPhased(t, d, nil, "gitops", phasedTestNow)
	d.UID = types.UID(name)
	d = completePhased(t, d)
	d.Generation = 1
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
	return d
}

func TestPhasedRecoveryCheckpointLifecycle(t *testing.T) {
	v1 := establishedRecoveryZone(t, "a", "")
	desired := v1.DeepCopy()
	desired.Spec.Template.Spec.Containers[0].Image = "app:2"
	desired.Annotations[config.RolloutRevisionAnnotationKey] = "release-2"
	v2 := applyPhased(t, desired, v1, "gitops", phasedTestNow)
	cp, ok := phased.ReadRecoveryCheckpoint(v2)
	require.True(t, ok)
	require.Equal(t, phased.TemplateFingerprint(v1.Spec.Template), cp.Template)
	require.Equal(t, v2.Annotations[config.RolloutDependencyGateAnnotationKey], cp.UpgradeGate)
	require.True(t, cp.StartedAt.IsZero(), "admission records identity, not a group-start baseline timestamp")
	cp.StartedAt = phasedTestNow
	cp.Pods = []phased.RecoveryPod{{Name: "a-v1-pod", UID: "a-v1-pod"}}
	data, err := json.Marshal(cp)
	require.NoError(t, err)
	captured := v2.DeepCopy()
	captured.Annotations[phased.RecoveryCheckpointAnnotation] = string(data)
	v2 = applyPhased(t, captured, v2, phasedControllerUser, phasedTestNow)
	v2 = completePhased(t, v2)
	v2.Status.ReadyReplicas = 0
	rollback := v2.DeepCopy()
	rollback.Spec.Template = v1.Spec.Template
	rollback.Annotations[config.RolloutRevisionAnnotationKey] = "rollback-3"
	restored := applyPhased(t, rollback, v2, "gitops", phasedTestNow)
	saved, ok := phased.Recovery(restored)
	require.True(t, ok)
	require.Equal(t, cp, saved)
	require.True(t, restored.Spec.Paused)
	require.Empty(t, restored.Annotations[phased.HealthBaselineAnnotation])
	require.Empty(t, restored.Annotations[phased.HealthInitialRolloutAnnotation])
	// Routine reapplication cannot delete or forge the checkpoint or recovery identity.
	forged := restored.DeepCopy()
	forged.Annotations[phased.RecoveryCheckpointAnnotation] = "forged"
	delete(forged.Annotations, phased.RecoveryGateAnnotation)
	protected := applyPhased(t, forged, restored, "gitops", phasedTestNow)
	require.Equal(t, restored.Annotations[phased.RecoveryCheckpointAnnotation], protected.Annotations[phased.RecoveryCheckpointAnnotation])
	require.Equal(t, restored.Annotations[phased.RecoveryGateAnnotation], protected.Annotations[phased.RecoveryGateAnnotation])
	// Once restored, a forward rollout replaces the single checkpoint rather than appending history.
	ready := completePhased(t, protected)
	ready.Status.ReadyReplicas = 1
	forward := ready.DeepCopy()
	forward.Annotations[config.RolloutRevisionAnnotationKey] = "release-4"
	forward.Spec.Template.Spec.Containers[0].Image = "app:4"
	forward = applyPhased(t, forward, ready, "gitops", phasedTestNow.Add(time.Hour))
	next, ok := phased.ReadRecoveryCheckpoint(forward)
	require.True(t, ok)
	require.Equal(t, phased.TemplateFingerprint(v1.Spec.Template), next.Template)
	require.NotEqual(t, cp.UpgradeGate, next.UpgradeGate)
	require.Empty(t, next.Pods)
	require.True(t, next.StartedAt.IsZero())
	require.Empty(t, forward.Annotations[phased.RecoveryGateAnnotation])
}

func TestPhasedRecoveryUntouchedZoneAndTrustBoundaries(t *testing.T) {
	v1 := establishedRecoveryZone(t, "b", "a")
	desired := v1.DeepCopy()
	desired.Spec.Template.Spec.Containers[0].Image = "app:2"
	desired.Annotations[config.RolloutRevisionAnnotationKey] = "release-2"
	waiting := applyPhased(t, desired, v1, "gitops", phasedTestNow)
	rollback := waiting.DeepCopy()
	rollback.Spec.Template = v1.Spec.Template
	rollback.Annotations[config.RolloutRevisionAnnotationKey] = "rollback-3"
	result := applyPhased(t, rollback, waiting, "gitops", phasedTestNow)
	cp, ok := phased.Recovery(result)
	require.True(t, ok)
	require.True(t, cp.StartedAt.IsZero())
	for _, scenario := range []string{"recreated", "partial revert", "unprotected old", "opt-out"} {
		t.Run(scenario, func(t *testing.T) {
			next, old := rollback.DeepCopy(), waiting.DeepCopy()
			switch scenario {
			case "recreated":
				old = nil
				next.UID = "new-b"
			case "partial revert":
				next.Spec.Template.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "NEW", Value: "value"}}
			case "unprotected old":
				old.Labels = nil
			case "opt-out":
				next.Labels = nil
			}
			next.Annotations[phased.RecoveryGateAnnotation] = result.Annotations[phased.RecoveryGateAnnotation]
			next.Annotations[phased.RecoveryCheckpointAnnotation] = result.Annotations[phased.RecoveryCheckpointAnnotation]
			got := applyPhased(t, next, old, "gitops", phasedTestNow)
			_, valid := phased.Recovery(got)
			require.False(t, valid)
			require.Empty(t, got.Annotations[phased.RecoveryGateAnnotation])
		})
	}
}
