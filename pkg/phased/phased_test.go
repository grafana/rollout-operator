package phased

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/grafana/rollout-operator/pkg/config"
)

func zone(name, deps string) *appsv1.Deployment {
	return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test", Generation: 2, Labels: map[string]string{config.RolloutPhasedLabelKey: "true"}, Annotations: map[string]string{config.RolloutDependenciesAnnotationKey: deps, config.RolloutRevisionAnnotationKey: "release-2"}}, Status: appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}}
}

func TestDependencyContract(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		want    []string
		invalid bool
	}{
		{"", nil, false}, {"  ", nil, false}, {"zone-a", []string{"zone-a"}, false}, {"zone-b, zone-a,zone-b", []string{"zone-a", "zone-b"}, false},
		{"zone-a,", nil, true}, {",", nil, true}, {"other/zone-a", nil, true}, {"UPPER", nil, true}, {"zone-c", nil, true},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			got, err := Dependencies(zone("zone-c", tc.raw))
			if tc.invalid {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			}
		})
	}
	d := zone("zone-a", "")
	delete(d.Annotations, config.RolloutRevisionAnnotationKey)
	require.Error(t, ValidateContract(d), "even the first zone needs a shared revision")
	delete(d.Labels, config.RolloutPhasedLabelKey)
	require.NoError(t, ValidateContract(d), "unannotated workloads remain outside the contract")
}

func TestZoneDependencyGraph(t *testing.T) {
	for _, scenario := range []string{"chain", "diamond", "cycle", "upstream cycle", "missing", "not opted in", "different namespace", "invalid upstream"} {
		t.Run(scenario, func(t *testing.T) {
			a, b, c := zone("zone-a", ""), zone("zone-b", "zone-a"), zone("zone-c", "zone-b")
			graph := map[string]*appsv1.Deployment{a.Name: a, b.Name: b, c.Name: c}
			switch scenario {
			case "diamond":
				c.Annotations[config.RolloutDependenciesAnnotationKey] = "zone-a,zone-b"
			case "cycle":
				a.Annotations[config.RolloutDependenciesAnnotationKey] = "zone-c"
			case "upstream cycle":
				a.Annotations[config.RolloutDependenciesAnnotationKey] = "zone-b"
			case "missing":
				delete(graph, a.Name)
			case "not opted in":
				delete(a.Labels, config.RolloutPhasedLabelKey)
			case "different namespace":
				a.Namespace = "other"
			case "invalid upstream":
				a.Annotations[config.RolloutRevisionAnnotationKey] = ""
			}
			err := ValidateDependencies(c, graph)
			if scenario == "chain" || scenario == "diamond" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestGateIdentity(t *testing.T) {
	original := zone("zone-c", "zone-a,zone-b")
	id, err := GateID(original)
	require.NoError(t, err)
	for _, change := range []string{"scale", "dependency order", "template", "revision", "dependencies"} {
		t.Run(change, func(t *testing.T) {
			next := original.DeepCopy()
			switch change {
			case "scale":
				n := int32(10)
				next.Spec.Replicas = &n
				next.Generation++
			case "dependency order":
				next.Annotations[config.RolloutDependenciesAnnotationKey] = "zone-b,zone-a,zone-b"
			case "template":
				next.Spec.Template.Annotations = map[string]string{"restart": "now"}
			case "revision":
				next.Annotations[config.RolloutRevisionAnnotationKey] = "rollback-attempt-3"
			case "dependencies":
				next.Annotations[config.RolloutDependenciesAnnotationKey] = "zone-a"
			}
			got, err := GateID(next)
			require.NoError(t, err)
			if change == "scale" || change == "dependency order" {
				require.Equal(t, id, got)
			} else {
				require.NotEqual(t, id, got)
			}
		})
	}
}

func TestPredecessorReadiness(t *testing.T) {
	for _, scenario := range []string{"ready", "old revision", "unobserved", "old replicas", "not ready", "not available", "surge", "terminating", "paused", "not opted in", "zero", "zero with old replicas"} {
		t.Run(scenario, func(t *testing.T) {
			d := zone("zone-a", "")
			switch scenario {
			case "old revision":
				d.Annotations[config.RolloutRevisionAnnotationKey] = "release-1"
			case "unobserved":
				d.Status.ObservedGeneration--
			case "old replicas":
				d.Status.UpdatedReplicas = 0
			case "not ready":
				d.Status.ReadyReplicas = 0
			case "not available":
				d.Status.AvailableReplicas = 0
			case "surge":
				d.Status.Replicas++
			case "terminating":
				n := int32(1)
				d.Status.TerminatingReplicas = &n
			case "paused":
				d.Spec.Paused = true
			case "not opted in":
				delete(d.Labels, config.RolloutPhasedLabelKey)
			case "zero", "zero with old replicas":
				n := int32(0)
				d.Spec.Replicas = &n
				d.Status = appsv1.DeploymentStatus{ObservedGeneration: 2}
				if scenario == "zero with old replicas" {
					d.Status.Replicas = 1
				}
			}
			require.Equal(t, scenario == "ready" || scenario == "zero", DependencyReady(d, "release-2"))
		})
	}
}

func TestBypassExpiry(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	d := zone("zone-b", "zone-a")
	d.Annotations[config.RolloutBypassUntilAnnotationKey] = now.Add(time.Minute).Format(time.RFC3339)
	require.True(t, BypassActive(d, now))
	require.False(t, BypassActive(d, now.Add(time.Minute)))
	d.Annotations[config.RolloutBypassUntilAnnotationKey] = "tomorrow"
	require.Error(t, ValidateContract(d))
	require.False(t, BypassActive(d, now))
}

func TestDeletingPredecessorIsNotReady(t *testing.T) {
	d := zone("zone-a", "")
	require.True(t, DependencyReady(d, "release-2"), "the predecessor otherwise qualifies")
	// Deployment deletion can precede any change to its healthy replica status.
	deletedAt := metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	d.DeletionTimestamp = &deletedAt
	require.Nil(t, d.Status.TerminatingReplicas)
	require.False(t, IsFullyRolledOut(d))
	require.False(t, DependencyReady(d, "release-2"), "a deleting predecessor must not release its successor")
}
