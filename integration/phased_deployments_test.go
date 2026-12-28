//go:build requires_docker

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/grafana/rollout-operator/pkg/config"
	"github.com/grafana/rollout-operator/pkg/phased"
)

func TestPhasedDeploymentZoneOrdering(t *testing.T) {
	ctx := context.Background()
	cluster := createKindCluster(t, "rollout-operator:latest", "mock-service:latest")
	api := cluster.API()
	path := initManifestFiles(t, "phased-deployments")
	createRolloutOperator(t, ctx, api, cluster.ExtAPI(), path, true)
	pod := eventuallyGetFirstPod(ctx, t, api, "name=rollout-operator")
	requireEventuallyPod(t, api, ctx, pod, expectReady())
	webhook := loadFromDisk[admissionregistrationv1.MutatingWebhookConfiguration](t, path+"admissionregistration.k8s.io-v1.MutatingWebhookConfiguration-phased-deployment-default.yaml", &admissionregistrationv1.MutatingWebhookConfiguration{})
	_, err := api.AdmissionregistrationV1().MutatingWebhookConfigurations().Create(ctx, webhook, metav1.CreateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		w, err := api.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(ctx, webhook.Name, metav1.GetOptions{})
		return err == nil && len(w.Webhooks[0].ClientConfig.CABundle) > 0
	}, time.Minute, time.Second)
	// A dry-run probe establishes that admission is active before real workloads.
	makeDeployment := func(name, dep string) *appsv1.Deployment {
		sts := mockServiceStatefulSet(name, "1", false, 1)
		d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{config.RolloutPhasedLabelKey: "true"}, Annotations: map[string]string{config.RolloutRevisionAnnotationKey: "release-1", config.RolloutDependenciesAnnotationKey: dep}}, Spec: appsv1.DeploymentSpec{Replicas: sts.Spec.Replicas, Selector: sts.Spec.Selector, Template: sts.Spec.Template, Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}}}
		return d
	}
	require.Eventually(t, func() bool {
		d, err := api.AppsV1().Deployments("default").Create(ctx, makeDeployment("probe", "missing"), metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		return err == nil && d.Spec.Paused
	}, time.Minute, time.Second)
	// Create dependents first: admission does not depend on creation order.
	for _, zone := range []struct{ name, dep string }{{"mock-zone-c", "mock-zone-b"}, {"mock-zone-b", "mock-zone-a"}, {"mock-zone-a", ""}} {
		svc, err := mockServiceService(zone.name)
		require.NoError(t, err)
		_, err = api.CoreV1().Services("default").Create(ctx, svc, metav1.CreateOptions{})
		require.NoError(t, err)
		d, err := api.AppsV1().Deployments("default").Create(ctx, makeDeployment(zone.name, zone.dep), metav1.CreateOptions{})
		require.NoError(t, err)
		require.Equal(t, zone.dep != "", d.Spec.Paused)
	}
	assertHeld := func(name string) {
		t.Helper()
		d, err := api.AppsV1().Deployments("default").Get(ctx, name, metav1.GetOptions{})
		require.NoError(t, err)
		require.True(t, d.Spec.Paused)
		pods, err := api.CoreV1().Pods("default").List(ctx, metav1.ListOptions{LabelSelector: "name=" + name})
		require.NoError(t, err)
		require.Empty(t, pods.Items)
	}
	a := eventuallyGetFirstPod(ctx, t, api, "name=mock-zone-a")
	requireEventuallyPod(t, api, ctx, a, expectVersion("1"), expectNotReady())
	assertHeld("mock-zone-b")
	assertHeld("mock-zone-c")
	// An ordinary user cannot forge completion or remove the operator's pause.
	_, err = api.AppsV1().Deployments("default").Patch(ctx, "mock-zone-b", types.MergePatchType, []byte(`{"metadata":{"annotations":{"grafana.com/rollout-dependency-phase":"complete"}},"spec":{"paused":false}}`), metav1.PatchOptions{})
	require.NoError(t, err)
	assertHeld("mock-zone-b")
	makeMockReady(t, cluster, "mock-zone-a")
	b := eventuallyGetFirstPod(ctx, t, api, "name=mock-zone-b")
	requireEventuallyPod(t, api, ctx, b, expectVersion("1"), expectNotReady())
	assertHeld("mock-zone-c")
	makeMockReady(t, cluster, "mock-zone-b")
	c := eventuallyGetFirstPod(ctx, t, api, "name=mock-zone-c")
	requireEventuallyPod(t, api, ctx, c, expectVersion("1"), expectNotReady())
	makeMockReady(t, cluster, "mock-zone-c")
	require.Eventually(t, func() bool {
		d, err := api.AppsV1().Deployments("default").Get(ctx, "mock-zone-c", metav1.GetOptions{})
		return err == nil && phased.IsFullyRolledOut(d)
	}, time.Minute, time.Second)
	// A new shared revision re-arms admission on UPDATE, holding B/C at version 1.
	for _, zone := range []struct{ name, dep string }{{"mock-zone-c", "mock-zone-b"}, {"mock-zone-b", "mock-zone-a"}, {"mock-zone-a", ""}} {
		d, err := api.AppsV1().Deployments("default").Get(ctx, zone.name, metav1.GetOptions{})
		require.NoError(t, err)
		d.Annotations[config.RolloutRevisionAnnotationKey] = "release-2"
		d.Spec.Template = mockServiceStatefulSet(zone.name, "2", false, 1).Spec.Template
		d, err = api.AppsV1().Deployments("default").Update(ctx, d, metav1.UpdateOptions{})
		require.NoError(t, err)
		require.Equal(t, zone.dep != "", d.Spec.Paused)
	}
	// Old pods remain in later zones while the new first-zone pod is not ready.
	requireEventuallyPod(t, api, ctx, b, expectVersion("1"), expectReady())
	requireEventuallyPod(t, api, ctx, c, expectVersion("1"), expectReady())
	require.Eventually(t, func() bool {
		events, err := api.CoreV1().Events("default").List(ctx, metav1.ListOptions{})
		if err != nil {
			return false
		}
		for _, event := range events.Items {
			if event.InvolvedObject.Kind == "Deployment" && event.InvolvedObject.Name == "mock-zone-b" && event.Reason == "RolloutPhase" {
				return true
			}
		}
		return false
	}, time.Minute, time.Second)
}
