//go:build requires_docker

package integration

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/grafana/rollout-operator/pkg/config"
	"github.com/grafana/rollout-operator/pkg/phased"
)

func TestPhasedDeploymentZoneOrdering(t *testing.T) { testPhasedDeploymentRollout(t, false, false) }
func TestPhasedDeploymentHealthChecks(t *testing.T) { testPhasedDeploymentRollout(t, true, false) }

func TestPhasedDeploymentRollback(t *testing.T) { testPhasedDeploymentRollout(t, true, true) }

func testPhasedDeploymentRollout(t *testing.T, healthChecks, recovery bool) {
	ctx := context.Background()
	cluster := createKindCluster(t, "rollout-operator:latest", "mock-service:latest")
	api := cluster.API()
	fixture := "phased-deployments"
	if healthChecks {
		fixture = "phased-deployment-health"
		crd := loadCustomResourceDefinitionFromDisk(t, "../operations/rollout-operator/crds/rollout-health-check.yaml")
		_, err := cluster.ExtAPI().ApiextensionsV1().CustomResourceDefinitions().Create(ctx, crd, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	path := initManifestFiles(t, fixture)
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
	if healthChecks {
		for _, zone := range []string{"mock-zone-a", "mock-zone-b", "mock-zone-c"} {
			require.Eventually(t, func() bool {
				_, err := cluster.DynK().Resource(schema.GroupVersionResource{Group: "rollout-operator.grafana.com", Version: "v1", Resource: "rollouthealthchecks"}).Namespace("default").Create(ctx, phasedHealthPolicy(zone), metav1.CreateOptions{})
				return err == nil
			}, time.Minute, time.Second)
		}
	}
	// Create dependents first: admission does not depend on creation order.
	for _, zone := range []struct{ name, dep string }{{"mock-zone-c", "mock-zone-b"}, {"mock-zone-b", "mock-zone-a"}, {"mock-zone-a", ""}} {
		svc, err := mockServiceService(zone.name)
		require.NoError(t, err)
		_, err = api.CoreV1().Services("default").Create(ctx, svc, metav1.CreateOptions{})
		require.NoError(t, err)
		desired := makeDeployment(zone.name, zone.dep)
		if healthChecks {
			desired.Annotations[config.RolloutHealthCheckAnnotationKey] = zone.name
		}
		d, err := api.AppsV1().Deployments("default").Create(ctx, desired, metav1.CreateOptions{})
		require.NoError(t, err)
		require.Equal(t, healthChecks || zone.dep != "", d.Spec.Paused)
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
	if healthChecks {
		// All initial zones must finish despite an unreachable Prometheus endpoint:
		// trusted first deployments validate bindings without historical queries.
		for _, zone := range []string{"mock-zone-a", "mock-zone-b", "mock-zone-c"} {
			d, err := api.AppsV1().Deployments("default").Get(ctx, zone, metav1.GetOptions{})
			require.NoError(t, err)
			require.Contains(t, d.Annotations[phased.HealthBaselineAnnotation], `"initial":true`)
			require.NotEmpty(t, d.Annotations[phased.HealthInitialRolloutAnnotation])
			err = cluster.DynK().Resource(schema.GroupVersionResource{Group: "rollout-operator.grafana.com", Version: "v1", Resource: "rollouthealthchecks"}).Namespace("default").Delete(ctx, zone, metav1.DeleteOptions{})
			require.NoError(t, err)
		}
	}
	// A new shared revision re-arms admission on UPDATE, holding B/C at version 1.
	for _, zone := range []struct{ name, dep string }{{"mock-zone-c", "mock-zone-b"}, {"mock-zone-b", "mock-zone-a"}, {"mock-zone-a", ""}} {
		d, err := api.AppsV1().Deployments("default").Get(ctx, zone.name, metav1.GetOptions{})
		require.NoError(t, err)
		d.Annotations[config.RolloutRevisionAnnotationKey] = "release-2"
		if healthChecks {
			d.Annotations[config.RolloutHealthCheckAnnotationKey] = zone.name
		}
		d.Spec.Template = mockServiceStatefulSet(zone.name, "2", false, 1).Spec.Template
		d, err = api.AppsV1().Deployments("default").Update(ctx, d, metav1.UpdateOptions{})
		require.NoError(t, err)
		require.Equal(t, healthChecks || zone.dep != "", d.Spec.Paused)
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
	if healthChecks {
		finishPhasedHealthRollout(t, ctx, cluster, map[string]string{"mock-zone-a": a, "mock-zone-b": b, "mock-zone-c": c}, recovery)
	}
}

func finishPhasedHealthRollout(t *testing.T, ctx context.Context, cluster *kindCluster, original map[string]string, recovery bool) {
	t.Helper()
	api := cluster.API()
	// Do not reuse a connection to a pod deleted by the upgrade. Bound each
	// request so an old NodePort connection cannot stall the retry loop.
	httpClient := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	makeReady := func(zone string) {
		t.Helper()
		port, err := cluster.ServicePort(zone)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			response, err := httpClient.Post(fmt.Sprintf("http://127.0.0.1:%d/ready", port), "text/plain", nil)
			if err != nil {
				return false
			}
			defer response.Body.Close()
			return response.StatusCode == http.StatusOK
		}, time.Minute, time.Second)
	}
	resource := cluster.DynK().Resource(schema.GroupVersionResource{Group: "rollout-operator.grafana.com", Version: "v1", Resource: "rollouthealthchecks"}).Namespace("default")
	waitNewPod := func(zone string) string {
		t.Helper()
		var name string
		require.Eventually(t, func() bool {
			pods, err := api.CoreV1().Pods("default").List(ctx, metav1.ListOptions{LabelSelector: "name=" + zone})
			if err != nil {
				return false
			}
			for _, p := range pods.Items {
				if p.Name != original[zone] && p.DeletionTimestamp == nil {
					name = p.Name
					return true
				}
			}
			return false
		}, time.Minute, time.Second)
		requireEventuallyPod(t, api, ctx, name, expectVersion("2"), expectNotReady())
		return name
	}
	waitEvent := func(zone, reason string) {
		t.Helper()
		require.Eventually(t, func() bool {
			events, err := api.CoreV1().Events("default").List(ctx, metav1.ListOptions{})
			if err != nil {
				return false
			}
			for _, e := range events.Items {
				if e.InvolvedObject.Kind == "Deployment" && e.InvolvedObject.Name == zone && e.Reason == reason {
					return true
				}
			}
			return false
		}, time.Minute, time.Second)
	}
	assertHeld := func(zone string) {
		t.Helper()
		d, err := api.AppsV1().Deployments("default").Get(ctx, zone, metav1.GetOptions{})
		require.NoError(t, err)
		require.True(t, d.Spec.Paused)
		requireEventuallyPod(t, api, ctx, original[zone], expectVersion("1"), expectReady())
	}
	// Missing explicit bindings hold the first zone too. Restoring the policy
	// releases it without requiring historical metrics before its own update.
	waitEvent("mock-zone-a", "RolloutHealthCheckMisconfigured")
	assertHeld("mock-zone-a")
	_, err := resource.Create(ctx, phasedHealthPolicy("mock-zone-a"), metav1.CreateOptions{})
	require.NoError(t, err)
	first := waitNewPod("mock-zone-a")
	makeReady("mock-zone-a")
	requireEventuallyPod(t, api, ctx, first, expectReady())
	waitEvent("mock-zone-a", "RolloutHealthCheckMisconfigured")
	assertHeld("mock-zone-b")
	assertHeld("mock-zone-c")
	for _, zone := range []string{"mock-zone-b"} {
		policy := phasedHealthPolicy(zone)
		_, err := resource.Create(ctx, policy, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	waitEvent("mock-zone-a", "RolloutBlockedByHealthCheck")
	assertHeld("mock-zone-b")
	disable := func(zone string) {
		t.Helper()
		_, err := resource.Patch(ctx, zone, types.JSONPatchType, []byte(`[{"op":"add","path":"/spec/checks/0/disabled","value":true}]`), metav1.PatchOptions{})
		require.NoError(t, err)
	}
	if recovery {
		exercisePhasedRollback(t, ctx, cluster, original, first, httpClient, makeReady)
		return
	}
	disable("mock-zone-a")
	second := waitNewPod("mock-zone-b")
	makeReady("mock-zone-b")
	requireEventuallyPod(t, api, ctx, second, expectReady())
	waitEvent("mock-zone-b", "RolloutBlockedByHealthCheck")
	assertHeld("mock-zone-c")
	// Disabling A's check cannot approve B's independent health decision.
	disable("mock-zone-b")
	third := waitNewPod("mock-zone-c")
	makeReady("mock-zone-c")
	requireEventuallyPod(t, api, ctx, third, expectReady())
	for _, zone := range []string{"mock-zone-a", "mock-zone-b", "mock-zone-c"} {
		d, err := api.AppsV1().Deployments("default").Get(ctx, zone, metav1.GetOptions{})
		require.NoError(t, err)
		require.Contains(t, d.Annotations[phased.HealthBaselineAnnotation], original[zone])
		require.Contains(t, d.Annotations[phased.HealthBaselineAnnotation], string(d.UID))
	}
}

func phasedHealthPolicy(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "rollout-operator.grafana.com/v1", "kind": "RolloutHealthCheck", "metadata": map[string]interface{}{"name": name},
		"spec": map[string]interface{}{"selector": map[string]interface{}{"matchLabels": map[string]interface{}{config.RolloutPhasedLabelKey: "true"}}, "prometheusURL": "http://127.0.0.1:1",
			"checks": []interface{}{map[string]interface{}{"name": "availability", "query": "scalar(sum(rate(up{${targetMatchers}}[${range}])))", "successQuery": "${current} >= bool ${baseline}", "interval": "1s", "onError": map[string]interface{}{"action": "Pause"}}}},
	}}
}

// The only version changes below are explicit user/API desired-template updates.
// No bypass or disabled health check authorizes the rollback.
func exercisePhasedRollback(t *testing.T, ctx context.Context, cluster *kindCluster, original map[string]string, failedPod string, httpClient *http.Client, makeReady func(string)) {
	t.Helper()
	api := cluster.API()
	before, err := api.AppsV1().Deployments("default").Get(ctx, "mock-zone-a", metav1.GetOptions{})
	require.NoError(t, err)
	checkpoint := before.Annotations[phased.RecoveryCheckpointAnnotation]
	require.Contains(t, checkpoint, original["mock-zone-a"])
	port, err := cluster.ServicePort("mock-zone-a")
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(ctx, http.MethodDelete, fmt.Sprintf("http://127.0.0.1:%d/ready", port), nil)
	require.NoError(t, err)
	response, err := httpClient.Do(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusOK, response.StatusCode)
	requireEventuallyPod(t, api, ctx, failedPod, expectNotReady())
	for _, zone := range []string{"mock-zone-c", "mock-zone-b", "mock-zone-a"} {
		d, err := api.AppsV1().Deployments("default").Get(ctx, zone, metav1.GetOptions{})
		require.NoError(t, err)
		d.Spec.Template = mockServiceStatefulSet(zone, "1", false, 1).Spec.Template
		d.Annotations[config.RolloutRevisionAnnotationKey] = "rollback-3"
		d, err = api.AppsV1().Deployments("default").Update(ctx, d, metav1.UpdateOptions{})
		require.NoError(t, err)
		_, recognized := phased.Recovery(d)
		require.True(t, recognized, zone)
		require.Empty(t, d.Annotations[config.RolloutBypassUntilAnnotationKey])
	}
	var restoredPod string
	require.Eventually(t, func() bool {
		pods, err := api.CoreV1().Pods("default").List(ctx, metav1.ListOptions{LabelSelector: "name=mock-zone-a"})
		if err != nil {
			return false
		}
		for _, pod := range pods.Items {
			if pod.Name != failedPod && pod.DeletionTimestamp == nil {
				restoredPod = pod.Name
				return true
			}
		}
		return false
	}, time.Minute, time.Second, "unready v2 must not prevent replacing it with Git-requested v1")
	requireEventuallyPod(t, api, ctx, restoredPod, expectVersion("1"), expectNotReady())
	makeReady("mock-zone-a")
	requireEventuallyPod(t, api, ctx, restoredPod, expectReady())
	restored, err := api.AppsV1().Deployments("default").Get(ctx, "mock-zone-a", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, checkpoint, restored.Annotations[phased.RecoveryCheckpointAnnotation])
	require.Contains(t, restored.Annotations[phased.HealthBaselineAnnotation], original["mock-zone-a"])
	held, err := api.AppsV1().Deployments("default").Get(ctx, "mock-zone-b", metav1.GetOptions{})
	require.NoError(t, err)
	require.True(t, held.Spec.Paused, "restoration is distinct from passing the recovery health gate")
	resource := cluster.DynK().Resource(schema.GroupVersionResource{Group: "rollout-operator.grafana.com", Version: "v1", Resource: "rollouthealthchecks"}).Namespace("default")
	_, err = resource.Patch(ctx, "mock-zone-a", types.MergePatchType, []byte(`{"spec":{"prometheusURL":"http://mock-zone-a:8080"}}`), metav1.PatchOptions{})
	require.NoError(t, err)
	for _, zone := range []string{"mock-zone-b", "mock-zone-c"} {
		require.Eventually(t, func() bool {
			d, err := api.AppsV1().Deployments("default").Get(ctx, zone, metav1.GetOptions{})
			return err == nil && phased.IsFullyRolledOut(d) && d.Annotations[config.RolloutDependencyPhaseAnnotationKey] == config.RolloutDependencyPhaseComplete
		}, time.Minute, time.Second)
		requireEventuallyPod(t, api, ctx, original[zone], expectReady(), expectVersion("1"))
		d, err := api.AppsV1().Deployments("default").Get(ctx, zone, metav1.GetOptions{})
		require.NoError(t, err)
		require.Contains(t, d.Annotations[phased.HealthBaselineAnnotation], `"unchanged":true`)
		require.Empty(t, d.Annotations[config.RolloutBypassUntilAnnotationKey])
	}
}
