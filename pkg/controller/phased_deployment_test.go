package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"

	"github.com/grafana/rollout-operator/pkg/config"
	"github.com/grafana/rollout-operator/pkg/phased"
)

func phasedTestDeployment(name, dependency string) *appsv1.Deployment {
	one := int32(1)
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test", UID: types.UID(name), ResourceVersion: "10", Generation: 2, Labels: map[string]string{config.RolloutPhasedLabelKey: "true"}, Annotations: map[string]string{config.RolloutRevisionAnnotationKey: "release-2", config.RolloutDependenciesAnnotationKey: dependency}}, Spec: appsv1.DeploymentSpec{Replicas: &one}, Status: appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}}
	if dependency != "" {
		d.Spec.Paused = true
		gate, _ := phased.GateID(d)
		d.Annotations[config.RolloutDependencyGateAnnotationKey] = gate
		d.Annotations[config.RolloutDependencyPhaseAnnotationKey] = config.RolloutDependencyPhaseWaiting
		d.Annotations[config.RolloutHadPausedAnnotationKey] = "false"
	}
	return d
}

type deploymentFixture struct {
	*PhasedDeploymentController
	t      *testing.T
	client *fake.Clientset
	events *record.FakeRecorder
}

func phasedTestController(t *testing.T, objects ...runtime.Object) *deploymentFixture {
	t.Helper()
	f := &deploymentFixture{t: t, client: fake.NewSimpleClientset(objects...), events: record.NewFakeRecorder(100)}
	f.PhasedDeploymentController = f.restart()
	f.interval = time.Millisecond
	return f
}

func (f *deploymentFixture) restart() *PhasedDeploymentController {
	f.t.Helper()
	c := NewPhasedDeploymentController(f.client, "test", time.Second, prometheus.NewRegistry(), f.events, log.NewNopLogger())
	f.t.Cleanup(c.unregister)
	return c
}

func (f *deploymentFixture) deployment(name string) *appsv1.Deployment {
	f.t.Helper()
	d, err := f.client.AppsV1().Deployments("test").Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(f.t, err)
	return d
}

func (f *deploymentFixture) updateDeployment(d *appsv1.Deployment) {
	f.t.Helper()
	_, err := f.client.AppsV1().Deployments("test").Update(context.Background(), d, metav1.UpdateOptions{})
	require.NoError(f.t, err)
}

func (f *deploymentFixture) updateStatus(d *appsv1.Deployment) {
	f.t.Helper()
	_, err := f.client.AppsV1().Deployments("test").UpdateStatus(context.Background(), d, metav1.UpdateOptions{})
	require.NoError(f.t, err)
}

func (f *deploymentFixture) createDeployment(d *appsv1.Deployment) {
	f.t.Helper()
	_, err := f.client.AppsV1().Deployments("test").Create(context.Background(), d, metav1.CreateOptions{})
	require.NoError(f.t, err)
}

func TestPhasedDeploymentOrderedRelease(t *testing.T) {
	ctx := context.Background()
	a, b, c := phasedTestDeployment("a", ""), phasedTestDeployment("b", "a"), phasedTestDeployment("c", "b")
	a.Status.ReadyReplicas = 0
	f := phasedTestController(t, a, b, c)
	require.NoError(t, f.reconcile(ctx))
	got := f.deployment("b")
	require.True(t, got.Spec.Paused)
	a.Status.ReadyReplicas = 1
	f.updateStatus(a)
	require.NoError(t, f.reconcileDeployment(ctx, "b"))
	got = f.deployment("b")
	require.False(t, got.Spec.Paused)
	// Fake clients don't increment generation for spec changes; model the API's behavior.
	got.Generation++
	f.updateDeployment(got)
	require.NoError(t, f.reconcileDeployment(ctx, "c"))
	next := f.deployment("c")
	require.True(t, next.Spec.Paused)
	got.Status.ObservedGeneration = got.Generation
	f.updateStatus(got)
	require.NoError(t, f.reconcileDeployment(ctx, "c"))
	next = f.deployment("c")
	require.False(t, next.Spec.Paused)
}

func TestPhasedDeploymentRejectsInvalidDependencyGraph(t *testing.T) {
	cases := map[string]func(*appsv1.Deployment){
		"upstream missing": func(a *appsv1.Deployment) { a.Annotations[config.RolloutDependenciesAnnotationKey] = "missing" },
		"cycle":            func(a *appsv1.Deployment) { a.Annotations[config.RolloutDependenciesAnnotationKey] = "b" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			a, b := phasedTestDeployment("a", ""), phasedTestDeployment("b", "a")
			change(a)
			f := phasedTestController(t, a, b)
			require.NoError(t, f.reconcileDeployment(context.Background(), "b"))
			got := f.deployment("b")
			require.True(t, got.Spec.Paused)
			require.Equal(t, config.RolloutDependencyPhaseWaiting, got.Annotations[config.RolloutDependencyPhaseAnnotationKey])
		})
	}
}

func TestPhasedDeploymentMissingDependencyRecovers(t *testing.T) {
	ctx := context.Background()
	b := phasedTestDeployment("b", "a")
	f := phasedTestController(t, b)
	require.NoError(t, f.reconcile(ctx))
	require.NoError(t, f.reconcile(ctx))
	require.Len(t, f.events.Events, 1, "unchanged failures must not flood events")
	require.Equal(t, float64(1), testutil.ToFloat64(f.phase.WithLabelValues("b", "invalid")))
	f.createDeployment(phasedTestDeployment("a", ""))
	require.NoError(t, f.reconcileDeployment(ctx, "b"))
	got := f.deployment("b")
	require.False(t, got.Spec.Paused)
	require.NoError(t, f.client.AppsV1().Deployments("test").Delete(ctx, "b", metav1.DeleteOptions{}))
	require.NoError(t, f.reconcile(ctx))
	require.Equal(t, 1, testutil.CollectAndCount(f.phase), "only root Deployment's phase remains")
}

func TestPhasedDeploymentBypassExpiryAndManualPause(t *testing.T) {
	for _, manual := range []bool{false, true} {
		t.Run(fmt.Sprint(manual), func(t *testing.T) {
			ctx := context.Background()
			b := phasedTestDeployment("b", "missing")
			b.Annotations[config.RolloutHadPausedAnnotationKey] = fmt.Sprint(manual)
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			b.Annotations[config.RolloutBypassUntilAnnotationKey] = now.Add(time.Minute).Format(time.RFC3339)
			f := phasedTestController(t, b)
			f.now = func() time.Time { return now }
			require.NoError(t, f.reconcileDeployment(ctx, "b"))
			got := f.deployment("b")
			require.Equal(t, manual, got.Spec.Paused)
			now = now.Add(2 * time.Minute)
			require.NoError(t, f.reconcileDeployment(ctx, "b"))
			got = f.deployment("b")
			require.Equal(t, config.RolloutDependencyPhaseComplete, got.Annotations[config.RolloutDependencyPhaseAnnotationKey])
			require.Equal(t, manual, got.Spec.Paused)
			got.Annotations[config.RolloutRevisionAnnotationKey] = "release-3"
			f.updateDeployment(got)
			require.NoError(t, f.reconcileDeployment(ctx, "b"))
			require.NoError(t, f.reconcileDeployment(ctx, "b"))
			got = f.deployment("b")
			require.True(t, got.Spec.Paused)
			require.Equal(t, config.RolloutDependencyPhaseWaiting, got.Annotations[config.RolloutDependencyPhaseAnnotationKey])
		})
	}
}

func TestPhasedDeploymentPromotionUsesPreconditions(t *testing.T) {
	ctx := context.Background()
	a, b := phasedTestDeployment("a", ""), phasedTestDeployment("b", "a")
	f := phasedTestController(t, a, b)
	f.client.PrependReactor("patch", "deployments", func(action ktesting.Action) (bool, runtime.Object, error) {
		var patch struct {
			Metadata struct {
				UID             types.UID `json:"uid"`
				ResourceVersion string    `json:"resourceVersion"`
			} `json:"metadata"`
		}
		require.NoError(t, json.Unmarshal(action.(ktesting.PatchAction).GetPatch(), &patch))
		require.Equal(t, b.UID, patch.Metadata.UID)
		require.Equal(t, b.ResourceVersion, patch.Metadata.ResourceVersion)
		return true, nil, apierrors.NewConflict(schema.GroupResource{Group: "apps", Resource: "deployments"}, "b", fmt.Errorf("concurrent revision or pause change"))
	})
	require.Error(t, f.reconcileDeployment(ctx, "b"))
	require.NotContains(t, f.reported, "b", "failed promotion must not report release")
}

func TestPhasedDeploymentFreshSnapshotAndAdmissionResult(t *testing.T) {
	ctx := context.Background()
	a, b := phasedTestDeployment("a", ""), phasedTestDeployment("b", "a")
	f := phasedTestController(t, a, b)
	// Stale informer data must not authorize a release.
	require.NoError(t, f.informer.GetStore().Add(a.DeepCopy()))
	a.Status.ReadyReplicas = 0
	f.updateStatus(a)
	require.NoError(t, f.reconcileDeployment(ctx, "b"))
	require.Contains(t, f.reported["b"], "waiting")
	a.Status.ReadyReplicas = 1
	f.updateStatus(a)
	f.client.PrependReactor("patch", "deployments", func(ktesting.Action) (bool, runtime.Object, error) { return true, b.DeepCopy(), nil })
	require.ErrorContains(t, f.reconcileDeployment(ctx, "b"), "did not persist")
	require.Contains(t, f.reported["b"], "waiting")
}

func TestPhasedDeploymentMultiplePredecessorsAndDurableCompletion(t *testing.T) {
	ctx := context.Background()
	a, b, c := phasedTestDeployment("a", ""), phasedTestDeployment("b", "a,c"), phasedTestDeployment("c", "")
	c.Status.AvailableReplicas = 0
	f := phasedTestController(t, a, b, c)
	require.NoError(t, f.reconcileDeployment(ctx, "b"))
	got := f.deployment("b")
	require.True(t, got.Spec.Paused)
	c.Status.AvailableReplicas = 1
	f.updateStatus(c)
	require.NoError(t, f.reconcileDeployment(ctx, "b"))
	got = f.deployment("b")
	require.False(t, got.Spec.Paused)
	// Completion survives process restart, scaling and subsequent predecessor degradation.
	a.Status.ReadyReplicas = 0
	f.updateStatus(a)
	*got.Spec.Replicas = 2
	f.updateDeployment(got)
	restarted := f.restart()
	require.NoError(t, restarted.reconcileDeployment(ctx, "b"))
	got = f.deployment("b")
	require.False(t, got.Spec.Paused)
}

func TestPhasedDeploymentIgnoresUnmanagedAndDeletingTargets(t *testing.T) {
	a, b := phasedTestDeployment("a", "missing"), phasedTestDeployment("b", "missing")
	a.Labels = nil
	now := metav1.Now()
	b.DeletionTimestamp = &now
	f := phasedTestController(t, a, b)
	require.NoError(t, f.reconcile(context.Background()))
	for _, action := range f.client.Actions() {
		require.NotEqual(t, "patch", action.GetVerb())
	}
}
