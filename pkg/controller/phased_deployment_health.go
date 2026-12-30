package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/grafana/rollout-operator/pkg/config"
	"github.com/grafana/rollout-operator/pkg/healthcheck"
	"github.com/grafana/rollout-operator/pkg/phased"
)

// Each zone owns its historical population. Pod names change across Deployment
// revisions, so history cannot be reconstructed from the current ReplicaSet.
type deploymentHealthBaseline struct {
	Unchanged      bool                `json:"unchanged,omitempty"`
	HistoryMissing bool                `json:"historyMissing,omitempty"`
	Initial        bool                `json:"initial,omitempty"`
	WorkloadUID    types.UID           `json:"workloadUID"`
	Gate           string              `json:"gate"`
	StartedAt      time.Time           `json:"startedAt"`
	Pods           []healthBaselinePod `json:"pods"`
}

// SetHealthCheck must be called before Start. An explicit binding fails closed
// when no engine is configured; unbound Deployments need no health-check API.
func (c *PhasedDeploymentController) SetHealthCheck(gate HealthGate) { c.healthGate = gate }

func (c *PhasedDeploymentController) nextReconcileDelay() time.Duration {
	delay := c.interval
	if !c.healthDeadline.IsZero() {
		remaining := c.healthDeadline.Sub(c.now())
		if remaining < time.Millisecond {
			remaining = time.Millisecond
		}
		if remaining < delay {
			delay = remaining
		}
	}
	return delay
}

func (c *PhasedDeploymentController) forgetHealth(name string) {
	for _, req := range c.healthRequests[name] {
		if c.healthGate != nil {
			c.healthGate.Forget(req)
		}
	}
	delete(c.healthRequests, name)
}

func (c *PhasedDeploymentController) rememberHealth(name, dependency string, req healthcheck.Request) {
	if c.healthRequests[name] == nil {
		c.healthRequests[name] = map[string]healthcheck.Request{}
	}
	if old, ok := c.healthRequests[name][dependency]; ok &&
		(old.WorkloadUID != req.WorkloadUID || old.RolloutRevision != req.RolloutRevision || old.RolloutStep != req.RolloutStep) {
		c.healthGate.Forget(old)
	}
	c.healthRequests[name][dependency] = req
}

func deploymentBaseline(d *appsv1.Deployment) (*deploymentHealthBaseline, error) {
	var b deploymentHealthBaseline
	gate, err := phased.GateID(d)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(d.Annotations[phased.HealthBaselineAnnotation]), &b); err != nil {
		return nil, fmt.Errorf("zone %s has no valid pre-rollout baseline", d.Name)
	}
	if b.WorkloadUID != d.UID || b.Gate != gate || (b.StartedAt.IsZero() && !b.HistoryMissing) {
		return nil, fmt.Errorf("zone %s baseline belongs to another workload or rollout", d.Name)
	}
	if b.Initial && (d.Annotations[phased.HealthInitialRolloutAnnotation] != gate || len(b.Pods) != 0) {
		return nil, fmt.Errorf("zone %s has no trusted first-deployment marker", d.Name)
	}
	if b.Unchanged || b.HistoryMissing {
		if _, ok := phased.Recovery(d); !ok {
			return nil, fmt.Errorf("zone %s has no trusted recovery identity", d.Name)
		}
	}
	return &b, nil
}

func sameDeploymentTemplate(a, b corev1.PodTemplateSpec) bool {
	a, b = *a.DeepCopy(), *b.DeepCopy()
	delete(a.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
	delete(b.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
	return equality.Semantic.DeepEqual(a, b)
}

// Follow controller ownership through ReplicaSets, rather than trusting labels
// shared with unrelated workloads. Require a settled population on either side.
func (c *PhasedDeploymentController) deploymentPods(ctx context.Context, d *appsv1.Deployment, current bool) ([]*corev1.Pod, error) {
	sets, err := c.client.AppsV1().ReplicaSets(c.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	owners := map[types.UID]bool{}
	for i := range sets.Items {
		rs := &sets.Items[i]
		owner := metav1.GetControllerOf(rs)
		if owner != nil && owner.Kind == "Deployment" && owner.UID == d.UID {
			owners[rs.UID] = sameDeploymentTemplate(rs.Spec.Template, d.Spec.Template)
		}
	}
	list, err := c.client.CoreV1().Pods(c.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var pods []*corev1.Pod
	for i := range list.Items {
		pod := &list.Items[i]
		// Retained evicted/completed pods are not part of the active population.
		if pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
			continue
		}
		owner := metav1.GetControllerOf(pod)
		if owner == nil || owner.Kind != "ReplicaSet" {
			continue
		}
		desired, owned := owners[owner.UID]
		if !owned {
			continue
		}
		if desired != current || pod.DeletionTimestamp != nil {
			return nil, fmt.Errorf("zone %s pod population is not settled on the expected version", d.Name)
		}
		ready := false
		for _, condition := range pod.Status.Conditions {
			if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
				ready = true
			}
		}
		if !ready {
			return nil, fmt.Errorf("zone %s pod %s is not ready", d.Name, pod.Name)
		}
		pods = append(pods, pod)
	}
	sort.Slice(pods, func(i, j int) bool { return pods[i].Name < pods[j].Name })
	return pods, nil
}

func (c *PhasedDeploymentController) captureDeploymentBaseline(ctx context.Context, d *appsv1.Deployment, gate string) (bool, error) {
	if checkpoint, ok := phased.Recovery(d); ok {
		return c.prepareDeploymentRecovery(ctx, d, gate, checkpoint)
	}
	if c.healthGate == nil {
		c.report(d, "health-blocked", "Health checks are bound but the health-check engine is disabled")
		return false, nil
	}
	if _, err := deploymentBaseline(d); err == nil {
		return true, nil
	}
	// Never replace an invalid persisted record with a later timestamp. Admission
	// removes old records when the identity changes, including recreation.
	if d.Annotations[phased.HealthBaselineAnnotation] != "" {
		c.report(d, "health-blocked", "Invalid persisted baseline; refusing to recapture rollout history")
		return false, nil
	}
	pods, err := c.deploymentPods(ctx, d, false)
	if err != nil {
		c.report(d, "health-blocked", err.Error())
		return false, nil
	}
	baseline := deploymentHealthBaseline{WorkloadUID: d.UID, Gate: gate, StartedAt: c.now(), Initial: len(pods) == 0 && d.Annotations[phased.HealthInitialRolloutAnnotation] == gate}
	for _, pod := range pods {
		baseline.Pods = append(baseline.Pods, healthBaselinePod{Name: pod.Name, UID: pod.UID, Zone: pod.Labels[corev1.LabelTopologyZone]})
	}
	data, err := json.Marshal(baseline)
	if err != nil {
		return false, err
	}
	annotations := map[string]string{phased.HealthBaselineAnnotation: string(data)}
	if checkpoint, ok := phased.ReadRecoveryCheckpoint(d); ok && checkpoint.UpgradeGate == gate {
		checkpoint.StartedAt = baseline.StartedAt
		checkpoint.Pods = nil
		for _, pod := range baseline.Pods {
			checkpoint.Pods = append(checkpoint.Pods, phased.RecoveryPod{Name: pod.Name, UID: pod.UID, Zone: pod.Zone})
		}
		// The old ReplicaSet must actually be the template recorded by admission.
		if err := c.verifyCheckpointPopulation(ctx, d, checkpoint, pods); err != nil {
			return false, err
		}
		encoded, _ := json.Marshal(checkpoint)
		annotations[phased.RecoveryCheckpointAnnotation] = string(encoded)
	}
	patch, err := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{
		"uid": d.UID, "resourceVersion": d.ResourceVersion,
		"annotations": annotations,
	}})
	if err != nil {
		return false, err
	}
	result, err := c.client.AppsV1().Deployments(c.namespace).Patch(ctx, d.Name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: "rollout-operator"})
	if err != nil {
		return false, err
	}
	if result.Annotations[phased.HealthBaselineAnnotation] != string(data) {
		return false, fmt.Errorf("admission did not persist baseline")
	}
	// Re-read workloads and re-evaluate predecessors before releasing. No pod
	// replacement is authorized unless the zone's record was durably persisted.
	return false, nil
}

func (c *PhasedDeploymentController) checkDeploymentHealth(ctx context.Context, target *appsv1.Deployment, deps []string, deployments map[string]*appsv1.Deployment) (bool, error) {
	pending := false
	populations := map[string][]*corev1.Pod{}
	skipped := map[string]healthcheck.Request{}
	for _, name := range deps {
		d := deployments[name]
		if !phased.HasHealthBinding(d) {
			if req, ok := c.healthRequests[target.Name][name]; ok {
				if c.healthGate != nil {
					c.healthGate.Forget(req)
				}
				delete(c.healthRequests[target.Name], name)
			}
			continue
		}
		if c.healthGate == nil {
			c.report(target, "health-blocked", "Health checks are bound but the health-check engine is disabled")
			return false, nil
		}
		baseline, baselineErr := deploymentBaseline(d)
		pods, podsErr := c.deploymentPods(ctx, d, true)
		var stable []*corev1.Pod
		var baselineTime time.Time
		if baseline != nil {
			baselineTime = baseline.StartedAt
			for _, pod := range baseline.Pods {
				stable = append(stable, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: d.Namespace, UID: pod.UID, Labels: map[string]string{corev1.LabelTopologyZone: pod.Zone}}})
			}
		}
		targetGate, _ := phased.GateID(target)
		identities := make([]healthBaselinePod, 0, len(pods))
		for _, pod := range pods {
			identities = append(identities, healthBaselinePod{Name: pod.Name, UID: pod.UID, Zone: pod.Labels[corev1.LabelTopologyZone]})
		}
		req := healthcheck.Request{
			Namespace: d.Namespace, TargetKind: "Deployment", TargetName: d.Name, WorkloadUID: d.UID,
			RolloutGroup: "deployment/" + d.Namespace + "/" + d.Name, RolloutRevision: phased.Revision(d),
			RolloutStep:  healthDigest([]interface{}{target.UID, targetGate, d.Annotations[phased.HealthBaselineAnnotation], identities, d.Labels, d.Annotations[config.RolloutHealthCheckAnnotationKey]}),
			TargetLabels: d.Labels, TargetAnnotations: d.Annotations, EventTarget: d,
			CandidatePods: pods, StablePods: stable, BaselineTime: baselineTime, Now: c.now(),
		}
		c.rememberHealth(target.Name, name, req)
		required, decision := c.comparisonRequired(ctx, req)
		if !decision.ShouldPause && !required {
			// Explicit all-disabled policies do not need comparison inputs.
			skipped[name] = req
		} else if !decision.ShouldPause {
			if baselineErr != nil || podsErr != nil {
				c.forgetHealth(target.Name)
				problem := baselineErr
				if problem == nil {
					problem = podsErr
				}
				c.report(target, "health-blocked", problem.Error())
				return false, nil
			}
			if baseline.HistoryMissing {
				c.forgetHealth(target.Name)
				c.report(target, "health-blocked", "Zone "+name+" was restored without historical comparison data")
				return false, nil
			}
			if baseline.Unchanged {
				var unchanged []healthBaselinePod
				for _, pod := range pods {
					unchanged = append(unchanged, healthBaselinePod{Name: pod.Name, UID: pod.UID, Zone: pod.Labels[corev1.LabelTopologyZone]})
				}
				if healthDigest(unchanged) != healthDigest(baseline.Pods) {
					c.forgetHealth(target.Name)
					c.report(target, "health-blocked", "Zone "+name+" changed after its unchanged recovery was recorded")
					return false, nil
				}
			}
			populations[name] = pods
			if !baseline.Initial && !baseline.Unchanged && (len(pods) != len(baseline.Pods) || len(pods) == 0) {
				c.forgetHealth(target.Name)
				c.report(target, "health-blocked", "Zone "+name+" has no matching pre-rollout population; enabled checks require history")
				return false, nil
			}
			if baseline.Initial || baseline.Unchanged {
				validator, ok := c.healthGate.(interface {
					ValidateBinding(context.Context, healthcheck.Request) healthcheck.Decision
				})
				if !ok {
					return false, fmt.Errorf("health gate does not support initial-rollout binding validation")
				}
				decision = validator.ValidateBinding(ctx, req)
			} else {
				decision = c.healthGate.Evaluate(ctx, req)
			}
		}
		if decision.RequeueAfter > 0 {
			deadline := c.now().Add(decision.RequeueAfter)
			if c.healthDeadline.IsZero() || deadline.Before(c.healthDeadline) {
				c.healthDeadline = deadline
			}
		}
		if decision.ShouldPause {
			pending = true
			c.report(target, "health-blocked", "Zone "+name+": "+decision.Reason)
		}
	}
	if ctx.Err() != nil {
		c.forgetHealth(target.Name)
		return false, ctx.Err()
	}
	if err := c.revalidateDeployments(ctx, deployments, append([]string{target.Name}, deps...)); err != nil {
		c.forgetHealth(target.Name)
		return false, err
	}
	for name, previous := range populations {
		current, err := c.deploymentPods(ctx, deployments[name], true)
		if err != nil || healthDigest(current) != healthDigest(previous) {
			c.forgetHealth(target.Name)
			return false, fmt.Errorf("zone %s pod inputs changed during health evaluation", name)
		}
	}
	// A different predecessor may have taken time to query. Do not release on
	// an all-disabled policy that was enabled or invalidated in the meantime.
	for name, req := range skipped {
		required, decision := c.comparisonRequired(ctx, req)
		if required || decision.ShouldPause {
			c.forgetHealth(target.Name)
			c.report(target, "health-blocked", "Zone "+name+" policy changed before release")
			return false, nil
		}
	}
	return !pending, nil
}

// Fresh reads narrow the stale-input window. Kubernetes does not provide an
// atomic transaction across predecessor workloads, pods, policies and target.
func (c *PhasedDeploymentController) revalidateDeployments(ctx context.Context, previous map[string]*appsv1.Deployment, names []string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	for _, name := range names {
		old := previous[name]
		if old == nil {
			continue
		} // Active bypass may intentionally name a missing dependency.
		current, err := c.client.AppsV1().Deployments(c.namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if !equality.Semantic.DeepEqual(old, current) {
			return fmt.Errorf("deployment %s changed before release", name)
		}
	}
	return nil
}

// Gates without policy inspection still require comparison; only the shared engine can
// explicitly declare that a valid policy has no enabled checks.
func (c *PhasedDeploymentController) comparisonRequired(ctx context.Context, req healthcheck.Request) (bool, healthcheck.Decision) {
	if inspector, ok := c.healthGate.(interface {
		ComparisonRequired(context.Context, healthcheck.Request) (bool, healthcheck.Decision)
	}); ok {
		return inspector.ComparisonRequired(ctx, req)
	}
	return true, healthcheck.Decision{}
}
