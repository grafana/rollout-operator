package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/grafana/rollout-operator/pkg/config"
	"github.com/grafana/rollout-operator/pkg/healthcheck"
	"github.com/grafana/rollout-operator/pkg/phased"
)

type healthBaselinePod struct {
	Name string    `json:"name"`
	UID  types.UID `json:"uid"`
	Zone string    `json:"zone,omitempty"`
}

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
	if req, ok := c.healthRequests[name]; ok && c.healthGate != nil {
		c.healthGate.Forget(req)
	}
	delete(c.healthRequests, name)
}

func (c *PhasedDeploymentController) rememberHealth(name string, req healthcheck.Request) {
	if old, ok := c.healthRequests[name]; ok && (old.WorkloadUID != req.WorkloadUID || old.RolloutRevision != req.RolloutRevision || old.RolloutStep != req.RolloutStep) {
		c.healthGate.Forget(old)
	}
	c.healthRequests[name] = req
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

// Follow controller ownership through ReplicaSets, rather than trusting labels
// shared with unrelated workloads. Require a settled population on either side.
func (c *PhasedDeploymentController) deploymentPods(ctx context.Context, d *appsv1.Deployment, current bool) ([]*corev1.Pod, error) {
	selector, err := metav1.LabelSelectorAsSelector(d.Spec.Selector)
	if err != nil {
		return nil, err
	}
	if d.Spec.Selector == nil || selector.Empty() {
		return nil, fmt.Errorf("deployment %s requires a nonempty pod selector", d.Name)
	}
	options := metav1.ListOptions{LabelSelector: selector.String()}
	sets, err := c.client.AppsV1().ReplicaSets(d.Namespace).List(ctx, options)
	if err != nil {
		return nil, err
	}
	owners := map[types.UID]bool{}
	desiredTemplate := phased.TemplateFingerprint(d.Spec.Template)
	checkpoint, hasCheckpoint := phased.ReadRecoveryCheckpoint(d)
	gate, _ := phased.GateID(d)
	verifyHistory := !current && hasCheckpoint && checkpoint.UpgradeGate == gate
	for i := range sets.Items {
		rs := &sets.Items[i]
		owner := metav1.GetControllerOf(rs)
		if owner != nil && owner.Kind == "Deployment" && owner.UID == d.UID {
			template := phased.TemplateFingerprint(rs.Spec.Template)
			owners[rs.UID] = (template == desiredTemplate) == current && (!verifyHistory || template == checkpoint.Template)
		}
	}
	list, err := c.client.CoreV1().Pods(d.Namespace).List(ctx, options)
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
		matches, owned := owners[owner.UID]
		if !owned {
			continue
		}
		if !matches || pod.DeletionTimestamp != nil {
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
	annotations := map[string]string{}
	if checkpoint, ok := phased.ReadRecoveryCheckpoint(d); ok && checkpoint.UpgradeGate == gate {
		checkpoint.StartedAt = baseline.StartedAt
		checkpoint.Pods = nil
		for _, pod := range baseline.Pods {
			checkpoint.Pods = append(checkpoint.Pods, phased.RecoveryPod{Name: pod.Name, UID: pod.UID, Zone: pod.Zone})
		}
		encoded, _ := json.Marshal(checkpoint)
		annotations[phased.RecoveryCheckpointAnnotation] = string(encoded)
	}
	// Persist before releasing; the next reconciliation revalidates predecessors.
	return false, c.persistDeploymentBaseline(ctx, d, baseline, annotations)
}

// Both upgrades and recoveries write history with the same identity precondition.
func (c *PhasedDeploymentController) persistDeploymentBaseline(ctx context.Context, d *appsv1.Deployment, baseline deploymentHealthBaseline, annotations map[string]string) error {
	data, err := json.Marshal(baseline)
	if err != nil {
		return err
	}
	annotations[phased.HealthBaselineAnnotation] = string(data)
	patch, err := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{
		"uid": d.UID, "resourceVersion": d.ResourceVersion, "annotations": annotations,
	}})
	if err != nil {
		return err
	}
	result, err := c.client.AppsV1().Deployments(d.Namespace).Patch(ctx, d.Name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: "rollout-operator"})
	if err != nil {
		return err
	}
	if result.Annotations[phased.HealthBaselineAnnotation] != string(data) {
		return fmt.Errorf("admission did not persist baseline")
	}
	return nil
}

func (c *PhasedDeploymentController) checkDeploymentHealth(ctx context.Context, target *appsv1.Deployment, predecessor string, deployments map[string]*appsv1.Deployment) (bool, error) {
	d := deployments[predecessor]
	exception := healthcheck.ComparisonException("")
	if predecessor == "" {
		d = target
		exception = healthcheck.FirstZone
	}
	if !phased.HasHealthBinding(d) {
		c.forgetHealth(target.Name)
		return true, nil
	}
	if c.healthGate == nil {
		c.report(target, "health-blocked", "Health checks are bound but the health-check engine is disabled")
		return false, nil
	}
	req := healthcheck.Request{
		Namespace: d.Namespace, TargetKind: "Deployment", TargetName: d.Name, WorkloadUID: d.UID,
		RolloutGroup: "deployment/" + d.Namespace + "/" + d.Name, RolloutRevision: phased.Revision(d),
		TargetLabels: d.Labels, TargetAnnotations: d.Annotations, EventTarget: d, Now: c.now(), ComparisonException: exception,
	}
	var pods []*corev1.Pod
	if predecessor != "" {
		baseline, baselineErr := deploymentBaseline(d)
		var podsErr error
		pods, podsErr = c.deploymentPods(ctx, d, true)
		switch {
		case baselineErr != nil:
			req.ComparisonProblem = baselineErr.Error()
		case podsErr != nil:
			req.ComparisonProblem = podsErr.Error()
		case baseline.HistoryMissing:
			req.ComparisonProblem = "Zone " + d.Name + " was restored without historical comparison data"
		case baseline.Unchanged && healthDigest(deploymentPodIdentities(pods)) != healthDigest(baseline.Pods):
			req.ComparisonProblem = "Zone " + d.Name + " changed after its unchanged recovery was recorded"
		case baseline.Initial:
			req.ComparisonException = healthcheck.InitialDeployment
		case baseline.Unchanged:
			req.ComparisonException = healthcheck.UnchangedRecovery
		case len(pods) == 0 || len(pods) != len(baseline.Pods):
			req.ComparisonProblem = "Zone " + d.Name + " has no matching pre-rollout population; enabled checks require history"
		default:
			req.CandidatePods, req.BaselineTime = pods, baseline.StartedAt
			for _, pod := range baseline.Pods {
				req.StablePods = append(req.StablePods, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: d.Namespace}})
			}
		}
	}
	targetGate, _ := phased.GateID(target)
	req.RolloutStep = healthDigest([]interface{}{target.UID, targetGate, d.Annotations[phased.HealthBaselineAnnotation], deploymentPodIdentities(pods), d.Labels, d.Annotations[config.RolloutHealthCheckAnnotationKey]})
	c.rememberHealth(target.Name, req)
	decision := c.healthGate.Evaluate(ctx, req)
	if decision.RequeueAfter > 0 {
		deadline := c.now().Add(decision.RequeueAfter)
		if c.healthDeadline.IsZero() || deadline.Before(c.healthDeadline) {
			c.healthDeadline = deadline
		}
	}
	if decision.ShouldPause {
		c.report(target, "health-blocked", "Zone "+d.Name+": "+decision.Reason)
		return false, nil
	}
	if pods != nil {
		current, err := c.deploymentPods(ctx, d, true)
		if err != nil || healthPodInputs(current) != healthPodInputs(pods) {
			c.forgetHealth(target.Name)
			return false, fmt.Errorf("zone %s pod inputs changed during health evaluation", d.Name)
		}
	}
	return true, nil
}

func deploymentPodIdentities(pods []*corev1.Pod) []healthBaselinePod {
	var identities []healthBaselinePod
	for _, pod := range pods {
		identities = append(identities, healthBaselinePod{Name: pod.Name, UID: pod.UID, Zone: pod.Labels[corev1.LabelTopologyZone]})
	}
	return identities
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
		if deploymentHealthInputs(old) != deploymentHealthInputs(current) {
			return fmt.Errorf("deployment %s changed before release", name)
		}
		old.ResourceVersion = current.ResourceVersion
	}
	return nil
}

func deploymentHealthInputs(d *appsv1.Deployment) string {
	return healthDigest([]interface{}{d.UID, d.DeletionTimestamp, d.Spec.Template, d.Spec.Selector, d.Spec.Replicas, d.Spec.Paused, d.Labels,
		phased.Revision(d), d.Annotations[config.RolloutDependenciesAnnotationKey], d.Annotations[config.RolloutHealthCheckAnnotationKey],
		d.Annotations[config.RolloutBypassUntilAnnotationKey], d.Annotations[config.RolloutDependencyGateAnnotationKey], d.Annotations[config.RolloutDependencyPhaseAnnotationKey],
		d.Annotations[config.RolloutHadPausedAnnotationKey], d.Annotations[phased.ResumeGateAnnotation], d.Annotations[phased.HealthBaselineAnnotation],
		d.Annotations[phased.HealthInitialRolloutAnnotation], d.Annotations[phased.RecoveryGateAnnotation], d.Annotations[phased.RecoveryCheckpointAnnotation], phased.IsFullyRolledOut(d)})
}
