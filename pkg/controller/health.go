package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	v1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	"github.com/grafana/rollout-operator/pkg/config"
	"github.com/grafana/rollout-operator/pkg/healthcheck"
	"github.com/grafana/rollout-operator/pkg/util"
)

const healthZoneBaselineAnnotation = "grafana.com/rollout-health-check-baseline"

// HealthGate evaluates a zone transition and releases its state when no longer needed.
type HealthGate interface {
	Evaluate(context.Context, healthcheck.Request) healthcheck.Decision
	Forget(healthcheck.Request)
}

func (c *RolloutController) SetHealthCheck(gate HealthGate, metrics *healthcheck.Metrics) {
	c.healthGate, c.healthMetrics = gate, metrics
	c.healthRequests = make(map[string]healthcheck.Request)
}

// Each participating zone owns one record. A zero StartedAt marks a waiting
// zone, not authorization. The timestamp and population are persisted together
// immediately before its first controller-driven replacement. Predecessor keeps
// a missing/incidentally replaced zone from silently disappearing from the chain.
type healthZoneBaseline struct {
	WorkloadUID      types.UID         `json:"workloadUID"`
	WorkloadVersion  string            `json:"workloadVersion"`
	Predecessor      types.UID         `json:"predecessor,omitempty"`
	StartedAt        time.Time         `json:"startedAt,omitempty"`
	Sequence         uint64            `json:"sequence,omitempty"`
	Binding          string            `json:"binding,omitempty"`
	Labels           map[string]string `json:"labels,omitempty"`
	StartOrdinal     int32             `json:"startOrdinal,omitempty"`
	Replicas         int32             `json:"replicas,omitempty"`
	ExcludedOrdinals []int32           `json:"excludedOrdinals,omitempty"`
}

// healthRollout is reconstructed from zone records, never stored on an anchor.
type healthRollout struct {
	Zones map[types.UID]healthZoneBaseline
}

func healthDigest(value interface{}) string {
	data, _ := json.Marshal(value) // Inputs are JSON-compatible Kubernetes API values.
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func hasHealthBinding(sts *v1.StatefulSet) bool {
	return strings.TrimSpace(sts.Annotations[config.RolloutHealthCheckAnnotationKey]) != ""
}

func (c *RolloutController) prepareHealthRollout(ctx context.Context, group string, sets []*v1.StatefulSet) (*healthRollout, error) {
	if c.healthGate == nil || len(sets) == 0 {
		return nil, nil
	}
	state := &healthRollout{Zones: map[types.UID]healthZoneBaseline{}}
	bound, allReady, outdated := false, true, false
	for _, sts := range sets {
		bound = bound || hasHealthBinding(sts)
	}
	for _, sts := range sets {
		if !bound {
			break
		}
		if sts.UID == "" || sts.Status.UpdateRevision == "" || sts.Status.ObservedGeneration < sts.Generation {
			return nil, fmt.Errorf("waiting for observed StatefulSet revision for %s", sts.Name)
		}
		pods, err := c.healthPods(sts)
		if err != nil {
			return nil, err
		}
		allReady = allReady && len(pods) == int(expectedReplicas(sts)) && len(notRunningAndReady(pods)) == 0
		zone, valid := readHealthZone(sts)
		needsUpdate := false
		for _, pod := range pods {
			needsUpdate = needsUpdate || pod.Labels[v1.ControllerRevisionHashLabelKey] != sts.Status.UpdateRevision
		}
		outdated = outdated || needsUpdate
		if valid {
			state.Zones[sts.UID] = zone
		} else if needsUpdate {
			zone = healthZoneBaseline{WorkloadUID: sts.UID, WorkloadVersion: healthWorkloadVersion(sts)}
			if err := c.writeHealthZone(ctx, sts, zone); err != nil {
				return nil, err
			}
			state.Zones[sts.UID] = zone
		}
	}
	if !bound || (!outdated && allReady) {
		c.forgetHealthGroup(group)
		for _, sts := range sets {
			if sts.Annotations[healthZoneBaselineAnnotation] != "" {
				if err := c.patchHealthAnnotation(ctx, sts, healthZoneBaselineAnnotation, nil); err != nil {
					return nil, err
				}
			}
		}
		return nil, nil
	}
	// Removed bindings/workloads must release counters even when readiness blocks evaluation.
	if req, ok := c.healthRequests[group]; ok {
		found := false
		for _, sts := range sets {
			found = found || (sts.UID == req.WorkloadUID && hasHealthBinding(sts) && healthWorkloadVersion(sts) == req.RolloutRevision)
		}
		if !found {
			c.forgetHealthGroup(group)
		}
	}
	return state, nil
}

// Use the StatefulSet selector and controller UID, rather than assuming a pod
// naming label. Informer objects are never modified.
func (c *RolloutController) healthPods(sts *v1.StatefulSet) ([]*corev1.Pod, error) {
	selector, err := metav1.LabelSelectorAsSelector(sts.Spec.Selector)
	if err != nil {
		return nil, err
	}
	if selector == nil {
		selector = labels.Nothing()
	}
	pods, err := c.podLister.Pods(sts.Namespace).List(selector)
	if err != nil {
		return nil, err
	}
	owned := make([]*corev1.Pod, 0, len(pods))
	for _, pod := range pods {
		if owner := metav1.GetControllerOf(pod); owner != nil && owner.UID == sts.UID {
			owned = append(owned, pod)
		}
	}
	return owned, nil
}

func readHealthZone(sts *v1.StatefulSet) (healthZoneBaseline, bool) {
	var zone healthZoneBaseline
	err := json.Unmarshal([]byte(sts.Annotations[healthZoneBaselineAnnotation]), &zone)
	return zone, err == nil && sts.UID != "" && zone.WorkloadUID == sts.UID && zone.WorkloadVersion == healthWorkloadVersion(sts)
}

func (c *RolloutController) writeHealthZone(ctx context.Context, sts *v1.StatefulSet, zone healthZoneBaseline) error {
	data, err := json.Marshal(zone)
	if err != nil {
		return err
	}
	value := string(data)
	return c.patchHealthAnnotation(ctx, sts, healthZoneBaselineAnnotation, &value)
}

func (c *RolloutController) patchHealthAnnotation(ctx context.Context, sts *v1.StatefulSet, key string, value *string) error {
	// ResourceVersion prevents recording a baseline against a concurrently changed
	// spec; UID prevents writing it onto a recreated workload with the same name.
	data, err := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{
		"uid": sts.UID, "resourceVersion": sts.ResourceVersion,
		"annotations": map[string]*string{key: value},
	}})
	if err != nil {
		return err
	}
	updated, err := c.kubeClient.AppsV1().StatefulSets(sts.Namespace).Patch(ctx, sts.Name, types.MergePatchType, data, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("persist health-check baseline for %s: %w", sts.Name, err)
	}
	// The caller owns a copy; retain the patch resourceVersion for subsequent status updates.
	*sts = *updated
	return nil
}

func (c *RolloutController) evaluateStatefulSetHealth(ctx context.Context, group string, sets []*v1.StatefulSet, next *v1.StatefulSet, state *healthRollout) (bool, error) {
	if c.healthGate == nil || state == nil {
		return false, nil
	}
	zone, participates := state.Zones[next.UID]
	if !participates {
		return false, nil
	}
	podsByUID := map[types.UID][]*corev1.Pod{}
	var allPods []*corev1.Pod
	outdated := false
	for _, sts := range sets {
		pods, err := c.healthPods(sts)
		if err != nil {
			return false, err
		}
		podsByUID[sts.UID] = pods
		allPods = append(allPods, pods...)
		if sts.UID == next.UID {
			for _, pod := range pods {
				outdated = outdated || pod.Labels[v1.ControllerRevisionHashLabelKey] != sts.Status.UpdateRevision
			}
		}
	}
	if !outdated || (!zone.StartedAt.IsZero() && zone.Binding == strings.TrimSpace(next.Annotations[config.RolloutHealthCheckAnnotationKey]) && healthDigest(zone.Labels) == healthDigest(next.Labels)) {
		if req, ok := c.healthRequests[group]; ok && req.WorkloadUID == next.UID {
			c.forgetHealthGroup(group)
		}
		return false, nil
	}
	req := healthcheck.Request{RolloutGroup: group, Namespace: next.Namespace, TargetKind: "StatefulSet", TargetName: next.Name,
		WorkloadUID: next.UID, RolloutRevision: healthWorkloadVersion(next), TargetLabels: next.Labels, TargetAnnotations: next.Annotations, EventTarget: next, Now: time.Now()}
	predecessor := zone.Predecessor
	// Select the latest started zone by durable sequence, independent of clock changes. The saved predecessor also detects lost history.
	for uid, previous := range state.Zones {
		if uid != next.UID && !previous.StartedAt.IsZero() && (state.Zones[predecessor].StartedAt.IsZero() || previous.Sequence > state.Zones[predecessor].Sequence) {
			predecessor = uid
		}
	}
	if zone.Predecessor != "" && state.Zones[zone.Predecessor].StartedAt.IsZero() {
		req.ComparisonProblem = "preceding zone has no recorded pre-update baseline"
	} else if predecessor == "" {
		req.ComparisonException = healthcheck.FirstZone
		// An already updated participant with no authorization cannot establish history.
		for uid, record := range state.Zones {
			if !record.StartedAt.IsZero() {
				continue
			}
			for _, pod := range podsByUID[uid] {
				if pod.Labels[v1.ControllerRevisionHashLabelKey] == revisionForUID(sets, uid) {
					req.ComparisonProblem = "updated participating zone has no pre-update baseline"
				}
			}
		}
	} else {
		previous := state.Zones[predecessor]
		req.CandidatePods, req.BaselineTime = podsByUID[predecessor], previous.StartedAt
		var err error
		req.StablePods, err = historicalZonePods(previous, req.CandidatePods)
		if err != nil {
			req.ComparisonProblem = err.Error()
		}
	}
	// An entirely incidentally replaced waiting zone must still gate its successor.
	for uid, record := range state.Zones {
		if uid == next.UID || !record.StartedAt.IsZero() {
			continue
		}
		for _, pod := range podsByUID[uid] {
			if pod.Labels[v1.ControllerRevisionHashLabelKey] == revisionForUID(sets, uid) {
				req.ComparisonProblem = "updated participating zone has no pre-update baseline"
			}
		}
	}
	req.RolloutStep = healthDigest([]interface{}{predecessor, req.BaselineTime, healthPodInputs(req.CandidatePods), req.ComparisonException, req.ComparisonProblem})
	if old, ok := c.healthRequests[group]; ok && (old.WorkloadUID != req.WorkloadUID || old.RolloutRevision != req.RolloutRevision || old.RolloutStep != req.RolloutStep) {
		c.forgetHealthGroup(group)
	}
	c.healthRequests[group] = req
	decision := c.healthGate.Evaluate(ctx, req)
	after := decision.RequeueAfter
	if after <= 0 && decision.ShouldPause {
		after = c.reconcileInterval
	}
	c.scheduleHealthEvaluation(after)
	if decision.ShouldPause {
		return true, nil
	}
	fresh, err := c.healthInputsUnchanged(ctx, sets, allPods)
	if err != nil || !fresh {
		c.forgetHealthGroup(group)
		c.scheduleHealthEvaluation(time.Second)
		return true, err
	}
	return false, nil
}

func revisionForUID(sets []*v1.StatefulSet, uid types.UID) string {
	for _, sts := range sets {
		if sts.UID == uid {
			return sts.Status.UpdateRevision
		}
	}
	return ""
}

// Names are deterministic; historical UIDs are not Prometheus matchers. Current
// pod UIDs still participate in the gate identity so replacements reset progress.
func historicalZonePods(zone healthZoneBaseline, current []*corev1.Pod) ([]*corev1.Pod, error) {
	if zone.StartedAt.IsZero() || len(current) == 0 || len(current) != int(zone.Replicas)-len(zone.ExcludedOrdinals) {
		return nil, fmt.Errorf("zone pod population changed since its pre-update baseline")
	}
	excluded := map[int32]bool{}
	for _, ordinal := range zone.ExcludedOrdinals {
		excluded[ordinal] = true
	}
	var historical []*corev1.Pod
	for _, pod := range current {
		ordinal, err := strconv.ParseInt(pod.Name[strings.LastIndex(pod.Name, "-")+1:], 10, 32)
		if err != nil || int32(ordinal) < zone.StartOrdinal || int32(ordinal) >= zone.StartOrdinal+zone.Replicas || excluded[int32(ordinal)] {
			return nil, fmt.Errorf("pod %s has no recorded pre-update history", pod.Name)
		}
		historical = append(historical, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: pod.Name, Namespace: pod.Namespace}})
	}
	return historical, nil
}

// Persist the pending zones' predecessor before this zone's authorization. A
// partial write can only hold successors; retry preserves the original baseline.
func (c *RolloutController) captureHealthZone(ctx context.Context, group string, sets []*v1.StatefulSet, next *v1.StatefulSet, state *healthRollout) error {
	if state == nil {
		return nil
	}
	zone := state.Zones[next.UID]
	if !zone.StartedAt.IsZero() && zone.Binding == strings.TrimSpace(next.Annotations[config.RolloutHealthCheckAnnotationKey]) && healthDigest(zone.Labels) == healthDigest(next.Labels) {
		return nil
	}
	var allPods []*corev1.Pod
	population := map[string]*corev1.Pod{}
	for _, sts := range sets {
		pods, err := c.healthPods(sts)
		if err != nil {
			return err
		}
		allPods = append(allPods, pods...)
		if sts.UID == next.UID {
			for _, pod := range pods {
				population[pod.Name] = pod
			}
		}
	}
	fresh, err := c.healthInputsUnchanged(ctx, sets, allPods)
	if err != nil {
		return err
	}
	if !fresh {
		c.forgetHealthGroup(group)
		c.scheduleHealthEvaluation(time.Second)
		return fmt.Errorf("workload inputs changed before recording zone baseline")
	}
	if zone.StartedAt.IsZero() {
		zone.StartedAt = time.Now().UTC()
		zone.Replicas = expectedReplicas(next)
		if next.Spec.Ordinals != nil {
			zone.StartOrdinal = next.Spec.Ordinals.Start
		}
		for ordinal := zone.StartOrdinal; ordinal < zone.StartOrdinal+zone.Replicas; ordinal++ {
			pod := population[fmt.Sprintf("%s-%d", next.Name, ordinal)]
			if pod == nil || pod.Labels[v1.ControllerRevisionHashLabelKey] == next.Status.UpdateRevision {
				zone.ExcludedOrdinals = append(zone.ExcludedOrdinals, ordinal)
			}
		}
		for _, previous := range state.Zones {
			if previous.Sequence >= zone.Sequence {
				zone.Sequence = previous.Sequence + 1
			}
		}
		for _, sts := range sets {
			pending, exists := state.Zones[sts.UID]
			if sts.UID == next.UID || !exists || !pending.StartedAt.IsZero() {
				continue
			}
			pending.Predecessor = next.UID
			if err := c.writeHealthZone(ctx, sts, pending); err != nil {
				return err
			}
			state.Zones[sts.UID] = pending
		}
	}
	zone.Binding, zone.Labels = strings.TrimSpace(next.Annotations[config.RolloutHealthCheckAnnotationKey]), next.Labels
	if err := c.writeHealthZone(ctx, next, zone); err != nil {
		return err
	}
	state.Zones[next.UID] = zone
	return nil
}

func (c *RolloutController) forgetHealthGroup(group string) {
	if req, ok := c.healthRequests[group]; ok {
		c.healthGate.Forget(req)
		delete(c.healthRequests, group)
	}
}

func (c *RolloutController) forgetRemovedHealthGroups(groups map[string][]*v1.StatefulSet) {
	for group := range c.healthRequests {
		if _, ok := groups[group]; !ok {
			c.forgetHealthGroup(group)
			c.healthMetrics.DeleteGroup(group)
		}
	}
	for group := range c.discoveredGroups {
		if _, ok := groups[group]; !ok {
			c.forgetHealthGroup(group)
			c.healthMetrics.DeleteGroup(group)
		}
	}
}

// A scale changes Generation but not the desired pod version. UID separates
// recreations; UpdateRevision and the pod template distinguish updates/rollbacks.
func healthWorkloadVersion(sts *v1.StatefulSet) string {
	return healthDigest([]interface{}{sts.UID, sts.Status.UpdateRevision, sts.Spec.Template})
}

func (c *RolloutController) scheduleHealthEvaluation(after time.Duration) {
	if after <= 0 {
		return
	}
	due := time.Now().Add(after)
	if c.healthRequeueAt.IsZero() || due.Before(c.healthRequeueAt) {
		c.healthRequeueAt = due
	}
}

// These reads are a freshness check, not an atomic transaction across resources.
// Each zone patch also uses UID/resourceVersion preconditions, but another
// object can still change between its read and a later pod deletion.
func (c *RolloutController) healthInputsUnchanged(ctx context.Context, sets []*v1.StatefulSet, pods []*corev1.Pod) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	group := sets[0].Labels[config.RolloutGroupLabelKey]
	live, err := c.kubeClient.AppsV1().StatefulSets(sets[0].Namespace).List(ctx, metav1.ListOptions{LabelSelector: labels.Set{config.RolloutGroupLabelKey: group}.AsSelector().String()})
	if err != nil {
		return false, fmt.Errorf("refresh health-check workloads: %w", err)
	}
	expected := map[types.UID]string{}
	for _, sts := range sets {
		expected[sts.UID] = healthWorkloadInputs(sts)
	}
	if len(live.Items) != len(expected) {
		return false, nil
	}
	var owned []*corev1.Pod
	for i := range live.Items {
		sts := &live.Items[i]
		if expected[sts.UID] != healthWorkloadInputs(sts) {
			return false, nil
		}
		selector, err := metav1.LabelSelectorAsSelector(sts.Spec.Selector)
		if err != nil {
			return false, err
		}
		if sts.Spec.Selector == nil || selector.Empty() {
			return false, fmt.Errorf("StatefulSet %s requires a nonempty pod selector", sts.Name)
		}
		livePods, err := c.kubeClient.CoreV1().Pods(sts.Namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
		if err != nil {
			return false, fmt.Errorf("refresh health-check pods: %w", err)
		}
		for i := range livePods.Items {
			pod := &livePods.Items[i]
			if owner := metav1.GetControllerOf(pod); owner != nil && owner.UID == sts.UID {
				owned = append(owned, pod)
			}
		}
		for _, previous := range sets {
			if previous.UID == sts.UID {
				previous.ResourceVersion = sts.ResourceVersion
			}
		}
	}
	return healthPodInputs(pods) == healthPodInputs(owned), nil
}

func healthWorkloadInputs(sts *v1.StatefulSet) string {
	return healthDigest([]interface{}{sts.Name, sts.UID, sts.DeletionTimestamp, healthWorkloadVersion(sts), sts.Spec.Selector, sts.Spec.Replicas, sts.Spec.Ordinals, sts.Spec.UpdateStrategy, sts.Labels,
		sts.Annotations[config.RolloutHealthCheckAnnotationKey], sts.Annotations[config.RolloutPausedAnnotationKey], sts.Annotations[config.RolloutMaxUnavailableAnnotationKey], sts.Annotations[healthZoneBaselineAnnotation], sts.Status.ObservedGeneration >= sts.Generation})
}

func healthPodInputs(pods []*corev1.Pod) string {
	inputs := make([]string, 0, len(pods))
	for _, pod := range pods {
		inputs = append(inputs, healthDigest([]interface{}{pod.Name, pod.UID, pod.Labels[v1.ControllerRevisionHashLabelKey], metav1.GetControllerOf(pod), pod.DeletionTimestamp, util.IsPodRunningAndReady(pod)}))
	}
	sort.Strings(inputs)
	return healthDigest(inputs)
}
