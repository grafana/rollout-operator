package controller

import (
	"context"
	"encoding/json"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/grafana/rollout-operator/pkg/phased"
)

func (c *PhasedDeploymentController) verifyCheckpointPopulation(ctx context.Context, d *appsv1.Deployment, cp *phased.RecoveryCheckpoint, pods []*corev1.Pod) error {
	sets, err := c.client.AppsV1().ReplicaSets(c.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	valid := map[types.UID]bool{}
	for _, rs := range sets.Items {
		owner := metav1.GetControllerOf(&rs)
		if owner != nil && owner.Kind == "Deployment" && owner.UID == d.UID && phased.TemplateFingerprint(rs.Spec.Template) == cp.Template {
			valid[rs.UID] = true
		}
	}
	for _, pod := range pods {
		owner := metav1.GetControllerOf(pod)
		if owner == nil || !valid[owner.UID] {
			return fmt.Errorf("zone %s checkpoint does not match the pre-update pod template", d.Name)
		}
	}
	return nil
}

// Restore only the template already requested by the user. An unhealthy current
// version must not prevent that restoration. Historical evaluation remains a
// separate prerequisite for releasing successors after the recovery is Ready.
func (c *PhasedDeploymentController) prepareDeploymentRecovery(ctx context.Context, d *appsv1.Deployment, gate string, cp *phased.RecoveryCheckpoint) (bool, error) {
	if _, err := deploymentBaseline(d); err == nil {
		return true, nil
	}
	if d.Annotations[phased.HealthBaselineAnnotation] != "" {
		return false, fmt.Errorf("zone %s has an invalid recovery baseline", d.Name)
	}
	baseline := deploymentHealthBaseline{WorkloadUID: d.UID, Gate: gate, StartedAt: cp.StartedAt}
	for _, pod := range cp.Pods {
		baseline.Pods = append(baseline.Pods, healthBaselinePod{Name: pod.Name, UID: pod.UID, Zone: pod.Zone})
	}
	if cp.StartedAt.IsZero() || len(cp.Pods) == 0 {
		// An untouched later zone can finish without restarting its existing pods.
		pods, err := c.deploymentPods(ctx, d, true)
		replicas := int32(1)
		if d.Spec.Replicas != nil {
			replicas = *d.Spec.Replicas
		}
		if err == nil && len(pods) == int(replicas) {
			baseline.Unchanged = true
			baseline.StartedAt = c.now()
			for _, pod := range pods {
				baseline.Pods = append(baseline.Pods, healthBaselinePod{Name: pod.Name, UID: pod.UID, Zone: pod.Labels[corev1.LabelTopologyZone]})
			}
		} else {
			// Missing history cannot obstruct restoration, but cannot count as a
			// successful health comparison once the replacement pods become ready.
			baseline.HistoryMissing = true
		}
	}
	encoded, err := json.Marshal(baseline)
	if err != nil {
		return false, err
	}
	patch, err := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{"uid": d.UID, "resourceVersion": d.ResourceVersion, "annotations": map[string]string{phased.HealthBaselineAnnotation: string(encoded)}}})
	if err != nil {
		return false, err
	}
	result, err := c.client.AppsV1().Deployments(c.namespace).Patch(ctx, d.Name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: "rollout-operator"})
	if err != nil {
		return false, err
	}
	if result.Annotations[phased.HealthBaselineAnnotation] != string(encoded) {
		return false, fmt.Errorf("admission did not persist recovery baseline")
	}
	return false, nil
}
