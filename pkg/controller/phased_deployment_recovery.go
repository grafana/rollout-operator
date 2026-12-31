package controller

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/grafana/rollout-operator/pkg/phased"
)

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
	return false, c.persistDeploymentBaseline(ctx, d, baseline, map[string]string{})
}
