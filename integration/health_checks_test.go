//go:build requires_docker

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/grafana/rollout-operator/pkg/config"
)

func TestStatefulSetHealthChecksPauseAndResume(t *testing.T) {
	ctx := context.Background()
	cluster := createKindCluster(t, "rollout-operator:latest", "mock-service:latest")
	api := cluster.API()
	path := initManifestFiles(t, "health-checks")
	crd := loadCustomResourceDefinitionFromDisk(t, "../operations/rollout-operator/crds/rollout-health-check.yaml")
	_, err := cluster.ExtAPI().ApiextensionsV1().CustomResourceDefinitions().Create(ctx, crd, metav1.CreateOptions{})
	require.NoError(t, err)
	createRolloutOperator(t, ctx, api, cluster.ExtAPI(), path, true)
	operatorPod := eventuallyGetFirstPod(ctx, t, api, "name=rollout-operator")
	requireEventuallyPod(t, api, ctx, operatorPod, expectPodPhase(corev1.PodRunning), expectReady())
	resource := cluster.DynK().Resource(schema.GroupVersionResource{Group: "rollout-operator.grafana.com", Version: "v1", Resource: "rollouthealthchecks"}).Namespace(corev1.NamespaceDefault)
	policy := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "rollout-operator.grafana.com/v1", "kind": "RolloutHealthCheck",
		"metadata": map[string]interface{}{"name": "health"},
		"spec": map[string]interface{}{
			"selector": map[string]interface{}{"matchLabels": map[string]interface{}{"rollout-group": "mock"}},
			// Connection refused exercises a real evaluator error without an external service.
			"prometheusURL": "http://127.0.0.1:1",
			"checks": []interface{}{map[string]interface{}{
				"name": "availability", "query": "scalar(sum(rate(up{${targetMatchers}}[${range}])))", "successQuery": "${current} >= bool ${baseline}",
				"errorPolicy": map[string]interface{}{"retryInterval": "1s", "maxAttempts": int64(1), "exhaustedAction": "Pause"},
			}},
		},
	}}
	for _, zone := range []string{"mock-zone-a", "mock-zone-b", "mock-zone-c"} {
		createMockServiceZone(t, ctx, api, corev1.NamespaceDefault, zone, 1)
		requireEventuallyPod(t, api, ctx, zone+"-0", expectReady(), expectVersion("1"))
	}
	for _, zone := range []string{"mock-zone-a", "mock-zone-b", "mock-zone-c"} {
		sts := mockServiceStatefulSet(zone, "2", false, 1)
		sts.Annotations = map[string]string{config.RolloutHealthCheckAnnotationKey: "health"}
		_, err = api.AppsV1().StatefulSets(corev1.NamespaceDefault).Update(ctx, sts, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	requireEventuallyPod(t, api, ctx, "mock-zone-a-0", expectNotReady(), expectVersion("2"))
	makeMockReady(t, cluster, "mock-zone-a")
	requireEventuallyPod(t, api, ctx, "mock-zone-a-0", expectReady(), expectVersion("2"))
	// An explicit binding must hold the next zone even before its policy exists.
	require.Eventually(t, func() bool {
		events, err := api.CoreV1().Events(corev1.NamespaceDefault).List(ctx, metav1.ListOptions{})
		if err != nil {
			return false
		}
		for _, event := range events.Items {
			if event.InvolvedObject.Name == "mock-zone-b" && event.Reason == "RolloutHealthCheckMisconfigured" {
				return true
			}
		}
		return false
	}, time.Minute, time.Second)
	requireEventuallyPod(t, api, ctx, "mock-zone-b-0", expectReady(), expectVersion("1"))
	requireEventuallyPod(t, api, ctx, "mock-zone-c-0", expectReady(), expectVersion("1"))
	// Policy creation is picked up automatically; its unreachable endpoint then
	// exercises the normal evaluator error path while the next zone stays held.
	require.Eventually(t, func() bool { _, err = resource.Create(ctx, policy, metav1.CreateOptions{}); return err == nil }, time.Minute, time.Second, "health API must become available")
	// Events prove that the policy watch, gate, evaluator and event RBAC are active.
	require.Eventually(t, func() bool {
		events, err := api.CoreV1().Events(corev1.NamespaceDefault).List(ctx, metav1.ListOptions{})
		if err != nil {
			return false
		}
		for _, event := range events.Items {
			if event.InvolvedObject.Name == "mock-zone-b" && event.Reason == "RolloutBlockedByHealthCheck" {
				return true
			}
		}
		return false
	}, time.Minute, time.Second)
	requireEventuallyPod(t, api, ctx, "mock-zone-b-0", expectReady(), expectVersion("1"))
	requireEventuallyPod(t, api, ctx, "mock-zone-c-0", expectReady(), expectVersion("1"))
	// An explicit policy disable is observed and releases the next zone.
	_, err = resource.Patch(ctx, "health", types.JSONPatchType, []byte(`[{"op":"add","path":"/spec/checks/0/disabled","value":true}]`), metav1.PatchOptions{})
	require.NoError(t, err)
	requireEventuallyPod(t, api, ctx, "mock-zone-b-0", expectNotReady(), expectVersion("2"))
	makeMockReady(t, cluster, "mock-zone-b")
	requireEventuallyPod(t, api, ctx, "mock-zone-c-0", expectNotReady(), expectVersion("2"))
	makeMockReady(t, cluster, "mock-zone-c")
	requireEventuallyPod(t, api, ctx, "mock-zone-c-0", expectReady(), expectVersion("2"))
	require.Eventually(t, func() bool {
		sts, err := api.AppsV1().StatefulSets(corev1.NamespaceDefault).Get(ctx, "mock-zone-a", metav1.GetOptions{})
		return err == nil && sts.Annotations["grafana.com/rollout-health-check-started-at"] == ""
	}, time.Minute, time.Second)
}
