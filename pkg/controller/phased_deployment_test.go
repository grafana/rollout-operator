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
func phasedTestController(t *testing.T, objects ...runtime.Object) (*PhasedDeploymentController, *fake.Clientset, *record.FakeRecorder) {
	t.Helper()
	client := fake.NewSimpleClientset(objects...)
	events := record.NewFakeRecorder(100)
	c := NewPhasedDeploymentController(client, "test", time.Millisecond, prometheus.NewRegistry(), events, log.NewNopLogger())
	t.Cleanup(c.unregister)
	return c, client, events
}
func TestPhasedDeploymentOrderedRelease(t *testing.T) {
	ctx := context.Background()
	a, b, c := phasedTestDeployment("a", ""), phasedTestDeployment("b", "a"), phasedTestDeployment("c", "b")
	a.Status.ReadyReplicas = 0
	controller, client, _ := phasedTestController(t, a, b, c)
	require.NoError(t, controller.reconcile(ctx))
	got, err := client.AppsV1().Deployments("test").Get(ctx, "b", metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, got.Spec.Paused)
	a.Status.ReadyReplicas = 1
	_, err = client.AppsV1().Deployments("test").UpdateStatus(ctx, a, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, controller.reconcileDeployment(ctx, "b"))
	got, err = client.AppsV1().Deployments("test").Get(ctx, "b", metav1.GetOptions{})
	require.NoError(t, err)
	require.False(t, got.Spec.Paused)
	// Fake clients don't increment generation for spec changes; model the API's behavior.
	got.Generation++
	_, err = client.AppsV1().Deployments("test").Update(ctx, got, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, controller.reconcileDeployment(ctx, "c"))
	next, err := client.AppsV1().Deployments("test").Get(ctx, "c", metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, next.Spec.Paused)
	got.Status.ObservedGeneration = got.Generation
	_, err = client.AppsV1().Deployments("test").UpdateStatus(ctx, got, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, controller.reconcileDeployment(ctx, "c"))
	next, err = client.AppsV1().Deployments("test").Get(ctx, "c", metav1.GetOptions{})
	require.NoError(t, err)
	require.False(t, next.Spec.Paused)
}

func TestPhasedDeploymentPredecessorRequirements(t *testing.T) {
	cases := map[string]func(*appsv1.Deployment){
		"old revision":     func(a *appsv1.Deployment) { a.Annotations[config.RolloutRevisionAnnotationKey] = "old" },
		"unobserved":       func(a *appsv1.Deployment) { a.Status.ObservedGeneration-- },
		"not ready":        func(a *appsv1.Deployment) { a.Status.ReadyReplicas = 0 },
		"not available":    func(a *appsv1.Deployment) { a.Status.AvailableReplicas = 0 },
		"old replicas":     func(a *appsv1.Deployment) { a.Status.Replicas = 2 },
		"not updated":      func(a *appsv1.Deployment) { a.Status.UpdatedReplicas = 0 },
		"paused":           func(a *appsv1.Deployment) { a.Spec.Paused = true },
		"deleting":         func(a *appsv1.Deployment) { now := metav1.Now(); a.DeletionTimestamp = &now },
		"not opted in":     func(a *appsv1.Deployment) { a.Labels = nil },
		"upstream missing": func(a *appsv1.Deployment) { a.Annotations[config.RolloutDependenciesAnnotationKey] = "missing" },
		"cycle":            func(a *appsv1.Deployment) { a.Annotations[config.RolloutDependenciesAnnotationKey] = "b" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			a, b := phasedTestDeployment("a", ""), phasedTestDeployment("b", "a")
			change(a)
			c, client, _ := phasedTestController(t, a, b)
			require.NoError(t, c.reconcileDeployment(context.Background(), "b"))
			got, err := client.AppsV1().Deployments("test").Get(context.Background(), "b", metav1.GetOptions{})
			require.NoError(t, err)
			require.True(t, got.Spec.Paused)
			require.Equal(t, config.RolloutDependencyPhaseWaiting, got.Annotations[config.RolloutDependencyPhaseAnnotationKey])
		})
	}
}

func TestPhasedDeploymentMissingDependencyRecovers(t *testing.T) {
	ctx := context.Background()
	b := phasedTestDeployment("b", "a")
	c, client, events := phasedTestController(t, b)
	require.NoError(t, c.reconcile(ctx))
	require.NoError(t, c.reconcile(ctx))
	require.Len(t, events.Events, 1, "unchanged failures must not flood events")
	require.Equal(t, float64(1), testutil.ToFloat64(c.phase.WithLabelValues("b", "invalid")))
	_, err := client.AppsV1().Deployments("test").Create(ctx, phasedTestDeployment("a", ""), metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.reconcileDeployment(ctx, "b"))
	got, err := client.AppsV1().Deployments("test").Get(ctx, "b", metav1.GetOptions{})
	require.NoError(t, err)
	require.False(t, got.Spec.Paused)
	require.NoError(t, client.AppsV1().Deployments("test").Delete(ctx, "b", metav1.DeleteOptions{}))
	require.NoError(t, c.reconcile(ctx))
	require.NotContains(t, c.reported, "b")
	require.Equal(t, 1, testutil.CollectAndCount(c.phase), "only root Deployment's phase remains")
}

func TestPhasedDeploymentBypassExpiryAndManualPause(t *testing.T) {
	for _, manual := range []bool{false, true} {
		t.Run(fmt.Sprint(manual), func(t *testing.T) {
			ctx := context.Background()
			b := phasedTestDeployment("b", "missing")
			b.Annotations[config.RolloutHadPausedAnnotationKey] = fmt.Sprint(manual)
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			b.Annotations[config.RolloutBypassUntilAnnotationKey] = now.Add(time.Minute).Format(time.RFC3339)
			c, client, _ := phasedTestController(t, b)
			c.now = func() time.Time { return now }
			require.NoError(t, c.reconcileDeployment(ctx, "b"))
			got, err := client.AppsV1().Deployments("test").Get(ctx, "b", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, manual, got.Spec.Paused)
			now = now.Add(2 * time.Minute)
			require.NoError(t, c.reconcileDeployment(ctx, "b"))
			got, err = client.AppsV1().Deployments("test").Get(ctx, "b", metav1.GetOptions{})
			require.NoError(t, err)
			require.Equal(t, config.RolloutDependencyPhaseComplete, got.Annotations[config.RolloutDependencyPhaseAnnotationKey])
			require.Equal(t, manual, got.Spec.Paused)
			got.Annotations[config.RolloutRevisionAnnotationKey] = "release-3"
			_, err = client.AppsV1().Deployments("test").Update(ctx, got, metav1.UpdateOptions{})
			require.NoError(t, err)
			require.NoError(t, c.reconcileDeployment(ctx, "b"))
			require.NoError(t, c.reconcileDeployment(ctx, "b"))
			got, err = client.AppsV1().Deployments("test").Get(ctx, "b", metav1.GetOptions{})
			require.NoError(t, err)
			require.True(t, got.Spec.Paused)
			require.Equal(t, config.RolloutDependencyPhaseWaiting, got.Annotations[config.RolloutDependencyPhaseAnnotationKey])
		})
	}
}

func TestPhasedDeploymentPromotionUsesPreconditions(t *testing.T) {
	ctx := context.Background()
	a, b := phasedTestDeployment("a", ""), phasedTestDeployment("b", "a")
	c, client, _ := phasedTestController(t, a, b)
	client.PrependReactor("patch", "deployments", func(action ktesting.Action) (bool, runtime.Object, error) {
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
	require.Error(t, c.reconcileDeployment(ctx, "b"))
	require.NotContains(t, c.reported, "b", "failed promotion must not report release")
}

func TestPhasedDeploymentFreshSnapshotAndAdmissionResult(t *testing.T) {
	ctx := context.Background()
	a, b := phasedTestDeployment("a", ""), phasedTestDeployment("b", "a")
	c, client, _ := phasedTestController(t, a, b)
	// Stale informer data must not authorize a release.
	require.NoError(t, c.informer.GetStore().Add(a.DeepCopy()))
	a.Status.ReadyReplicas = 0
	_, err := client.AppsV1().Deployments("test").UpdateStatus(ctx, a, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.reconcileDeployment(ctx, "b"))
	require.Contains(t, c.reported["b"], "waiting")
	a.Status.ReadyReplicas = 1
	_, err = client.AppsV1().Deployments("test").UpdateStatus(ctx, a, metav1.UpdateOptions{})
	require.NoError(t, err)
	client.PrependReactor("patch", "deployments", func(ktesting.Action) (bool, runtime.Object, error) { return true, b.DeepCopy(), nil })
	require.ErrorContains(t, c.reconcileDeployment(ctx, "b"), "did not persist")
	require.Contains(t, c.reported["b"], "waiting")
}

func TestPhasedDeploymentWatchAndShutdown(t *testing.T) {
	c, client, _ := phasedTestController(t, phasedTestDeployment("b", "a"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop, err := c.Start(ctx)
	require.NoError(t, err)
	defer stop()
	_, err = client.AppsV1().Deployments("test").Create(ctx, phasedTestDeployment("a", ""), metav1.CreateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		got, err := client.AppsV1().Deployments("test").Get(ctx, "b", metav1.GetOptions{})
		return err == nil && !got.Spec.Paused
	}, time.Second, time.Millisecond)
	cancel()
}

func TestPhasedDeploymentMultiplePredecessorsAndDurableCompletion(t *testing.T) {
	ctx := context.Background()
	a, b, c := phasedTestDeployment("a", ""), phasedTestDeployment("b", "a,c"), phasedTestDeployment("c", "")
	c.Status.AvailableReplicas = 0
	controller, client, _ := phasedTestController(t, a, b, c)
	require.NoError(t, controller.reconcileDeployment(ctx, "b"))
	got, err := client.AppsV1().Deployments("test").Get(ctx, "b", metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, got.Spec.Paused)
	c.Status.AvailableReplicas = 1
	_, err = client.AppsV1().Deployments("test").UpdateStatus(ctx, c, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, controller.reconcileDeployment(ctx, "b"))
	got, err = client.AppsV1().Deployments("test").Get(ctx, "b", metav1.GetOptions{})
	require.NoError(t, err)
	require.False(t, got.Spec.Paused)
	// Completion survives process restart, scaling and subsequent predecessor degradation.
	a.Status.ReadyReplicas = 0
	_, err = client.AppsV1().Deployments("test").UpdateStatus(ctx, a, metav1.UpdateOptions{})
	require.NoError(t, err)
	*got.Spec.Replicas = 2
	_, err = client.AppsV1().Deployments("test").Update(ctx, got, metav1.UpdateOptions{})
	require.NoError(t, err)
	restarted := NewPhasedDeploymentController(client, "test", time.Second, prometheus.NewRegistry(), nil, log.NewNopLogger())
	defer restarted.unregister()
	require.NoError(t, restarted.reconcileDeployment(ctx, "b"))
	got, err = client.AppsV1().Deployments("test").Get(ctx, "b", metav1.GetOptions{})
	require.NoError(t, err)
	require.False(t, got.Spec.Paused)
}

func TestPhasedDeploymentIgnoresUnmanagedAndDeletingTargets(t *testing.T) {
	a, b := phasedTestDeployment("a", "missing"), phasedTestDeployment("b", "missing")
	a.Labels = nil
	now := metav1.Now()
	b.DeletionTimestamp = &now
	c, client, _ := phasedTestController(t, a, b)
	require.NoError(t, c.reconcile(context.Background()))
	for _, action := range client.Actions() {
		require.NotEqual(t, "patch", action.GetVerb())
	}
}
