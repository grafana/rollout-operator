package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/go-kit/log/level"
	v1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	"github.com/grafana/rollout-operator/pkg/config"
	"github.com/grafana/rollout-operator/pkg/healthcheck"
	"github.com/grafana/rollout-operator/pkg/util"
)

const healthRolloutAnnotation = "grafana.com/rollout-health-check-started-at"
const healthZoneBaselineAnnotation = "grafana.com/rollout-health-check-baseline"

// HealthGate evaluates a zone transition and releases its state when no longer needed.
type HealthGate interface {
	Evaluate(context.Context, healthcheck.Request) healthcheck.Decision
	Forget(healthcheck.Request)
}

// SetHealthCheck enables optional health gating. Call before Init or Run.
func (c *RolloutController) SetHealthCheck(gate HealthGate, metrics *healthcheck.Metrics) {
	c.healthGate, c.healthMetrics = gate, metrics
	c.healthRequests = make(map[string]healthcheck.Request)
}

// The first StatefulSet in name order stores group coordination before any pod
// is deleted. Participants distinguish zones being updated from unchanged zones:
// an unchanged zone's matching pods must not gate the first zone of a new rollout.
// Desired pod versions exclude replica counts, so scaling cannot erase progress.
// A completed rollout drops this record; a new rollout gets a fresh start time.
type healthRollout struct {
	Revision     string                           `json:"revision"`
	StartedAt    time.Time                        `json:"startedAt"`
	Participants map[types.UID]string             `json:"participants"`
	Authorized   map[types.UID]string             `json:"authorized,omitempty"`
	Zones        map[types.UID]healthZoneBaseline `json:"-"`
	Order        []types.UID                      `json:"order,omitempty"`
	anchor       *v1.StatefulSet
}

// Names pair the pre-update and post-update pods; UIDs deliberately differ
// after replacement. Keep the historical UID in the evaluation identity, not in
// the Prometheus matcher, so historical samples still refer to the old pod.
type healthBaselinePod struct {
	Name string    `json:"name"`
	UID  types.UID `json:"uid"`
	Zone string    `json:"zone,omitempty"`
}
type healthZoneBaseline struct {
	Namespace        string              `json:"namespace"`
	Name             string              `json:"name"`
	WorkloadUID      types.UID           `json:"workloadUID"`
	WorkloadVersion  string              `json:"workloadVersion"`
	RolloutStartedAt time.Time           `json:"rolloutStartedAt"`
	StartedAt        time.Time           `json:"startedAt"`
	Pods             []healthBaselinePod `json:"pods"`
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
	bound := false
	for _, sts := range sets {
		bound = bound || hasHealthBinding(sts)
	}
	if !bound {
		c.forgetHealthGroup(group)
		return nil, c.clearHealthRollout(ctx, sets)
	}
	var versions []string
	participants := map[types.UID]string{}
	versionsByUID := map[types.UID]string{}
	allReady := true
	for _, sts := range sets {
		version := healthWorkloadVersion(sts)
		versions = append(versions, version)
		versionsByUID[sts.UID] = version
		if sts.UID == "" || sts.Status.UpdateRevision == "" || sts.Status.ObservedGeneration < sts.Generation {
			return nil, fmt.Errorf("waiting for observed StatefulSet revision for %s", sts.Name)
		}
		pods, err := c.healthPods(sts)
		if err != nil {
			return nil, err
		}
		if len(pods) < int(expectedReplicas(sts)) {
			allReady = false
		}
		for _, pod := range pods {
			if pod.Labels[v1.ControllerRevisionHashLabelKey] != sts.Status.UpdateRevision {
				participants[sts.UID] = version
			}
		}
		if len(notRunningAndReady(pods)) > 0 {
			allReady = false
		}
	}
	sort.Strings(versions)
	revision := healthDigest(versions)
	anchor := sets[0] // The caller sorts sets before preparing the baseline.
	if len(participants) == 0 && allReady {
		c.forgetHealthGroup(group)
		return nil, c.clearHealthRollout(ctx, sets)
	}
	var baseline healthRollout
	valid := json.Unmarshal([]byte(anchor.Annotations[healthRolloutAnnotation]), &baseline) == nil && !baseline.StartedAt.IsZero() && len(baseline.Participants) > 0
	if !valid || baseline.Revision != revision {
		c.forgetHealthGroup(group)
		startedAt := time.Now().UTC()
		authorized := map[types.UID]string{}
		var order []types.UID
		if valid {
			// Desired versions can arrive one zone at a time. Retain participants
			// whose desired version is unchanged, including a zone already rolled,
			// so the next arriving update cannot masquerade as the first zone.
			for uid, version := range baseline.Participants {
				if versionsByUID[uid] == version {
					participants[uid] = version
					if approval := baseline.Authorized[uid]; approval != "" {
						authorized[uid] = approval
					}
					startedAt = baseline.StartedAt
				}
			}
		}
		for _, uid := range baseline.Order {
			if baseline.Participants[uid] != "" && baseline.Participants[uid] == versionsByUID[uid] {
				order = append(order, uid)
			}
		}
		baseline = healthRollout{Revision: revision, StartedAt: startedAt, Participants: participants, Authorized: authorized, Order: order}
		if len(participants) == 0 {
			// Only waiting for readiness; no transition can start.
			return nil, nil
		}
		data, err := json.Marshal(baseline)
		if err != nil {
			return nil, err
		}
		value := string(data)
		if err := c.patchHealthRollout(ctx, anchor, &value); err != nil {
			return nil, err
		}
	}
	// Recover only records owned by this exact StatefulSet and rollout attempt.
	// The group annotation carries no historical pod populations.
	baseline.Zones = map[types.UID]healthZoneBaseline{}
	for _, sts := range sets {
		if baseline.Participants[sts.UID] == healthWorkloadVersion(sts) {
			if zone, ok := readHealthZone(sts, &baseline); ok {
				baseline.Zones[sts.UID] = zone
			}
		}
	}
	// Forget a removed binding or workload even if readiness prevents reaching its gate.
	if req, ok := c.healthRequests[group]; ok {
		found := false
		for _, sts := range sets {
			if sts.UID == req.WorkloadUID && hasHealthBinding(sts) && req.RolloutRevision == baseline.Revision+"/"+baseline.StartedAt.Format(time.RFC3339Nano) {
				found = true
			}
		}
		if !found {
			c.forgetHealthGroup(group)
		}
	}
	baseline.anchor = anchor
	return &baseline, nil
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

func readHealthZone(sts *v1.StatefulSet, rollout *healthRollout) (healthZoneBaseline, bool) {
	var zone healthZoneBaseline
	if json.Unmarshal([]byte(sts.Annotations[healthZoneBaselineAnnotation]), &zone) != nil {
		return zone, false
	}
	valid := zone.Namespace == sts.Namespace && zone.Name == sts.Name && zone.WorkloadUID == sts.UID && sts.UID != "" && zone.WorkloadVersion == healthWorkloadVersion(sts) && !zone.StartedAt.IsZero() && !zone.RolloutStartedAt.IsZero() && zone.RolloutStartedAt.Equal(rollout.StartedAt)
	return zone, valid
}

func (c *RolloutController) clearHealthRollout(ctx context.Context, sets []*v1.StatefulSet) error {
	// Clear per-zone records first. Retain coordination until every cleanup write
	// succeeds, so partial cleanup is safe to retry after an operator restart.
	for _, sts := range sets {
		if sts.Annotations[healthZoneBaselineAnnotation] != "" {
			if err := c.patchHealthAnnotation(ctx, sts, healthZoneBaselineAnnotation, nil); err != nil {
				return err
			}
		}
	}
	if sets[0].Annotations[healthRolloutAnnotation] != "" {
		return c.patchHealthRollout(ctx, sets[0], nil)
	}
	return nil
}

func (c *RolloutController) patchHealthRollout(ctx context.Context, sts *v1.StatefulSet, value *string) error {
	return c.patchHealthAnnotation(ctx, sts, healthRolloutAnnotation, value)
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

func (c *RolloutController) evaluateStatefulSetHealth(ctx context.Context, group string, sets []*v1.StatefulSet, next *v1.StatefulSet, baseline *healthRollout) (bool, error) {
	if c.healthGate == nil || baseline == nil {
		return false, nil
	}
	if baseline.Participants[next.UID] == "" {
		return false, nil
	}
	var allPods []*corev1.Pod
	podsByUID := map[types.UID][]*corev1.Pod{}
	nextOutdated, updatedParticipants := 0, 0
	for _, sts := range sets {
		pods, err := c.healthPods(sts)
		if err != nil {
			return false, err
		}
		podsByUID[sts.UID] = pods
		allPods = append(allPods, pods...)
		for _, pod := range pods {
			updated := pod.Labels[v1.ControllerRevisionHashLabelKey] == sts.Status.UpdateRevision
			if sts.UID == next.UID && !updated {
				nextOutdated++
			}
			if baseline.Participants[sts.UID] != "" && updated {
				updatedParticipants++
			}
		}
	}
	// Only persisted controller authorization lets a zone finish. Incidental
	// replacement pods never supply authorization or historical baseline data.
	approval := healthZoneApproval(next)
	if nextOutdated == 0 || baseline.Authorized[next.UID] == approval {
		if req, ok := c.healthRequests[group]; ok && req.WorkloadUID == next.UID {
			c.forgetHealthGroup(group)
		}
		return false, nil
	}
	firstZone := len(baseline.Authorized) == 0 && updatedParticipants == 0
	if firstZone || !hasHealthBinding(next) {
		return c.authorizeHealthZone(ctx, group, sets, next, baseline, allPods, approval)
	}
	// A participating zone may have been entirely replaced incidentally while
	// blocked. It must not disappear from the health chain merely because it has
	// no outdated pods left; its successor still needs its own recorded history.
	for _, sts := range sets {
		if sts.UID == next.UID || baseline.Participants[sts.UID] == "" {
			continue
		}
		if _, recorded := baseline.Zones[sts.UID]; recorded {
			continue
		}
		for _, pod := range podsByUID[sts.UID] {
			if pod.Labels[v1.ControllerRevisionHashLabelKey] == sts.Status.UpdateRevision {
				return c.pauseForMissingZoneHistory(group, next, "updated participating zone "+sts.Name+" has no pre-update baseline"), nil
			}
		}
	}
	// Follow the actual controller-driven zone order, which may differ from name
	// order when a zone is manually paused. Never aggregate earlier healthy zones.
	var predecessor types.UID
	for _, uid := range baseline.Order {
		if uid != next.UID {
			predecessor = uid
		}
	}
	zone, ok := baseline.Zones[predecessor]
	if !ok || zone.StartedAt.IsZero() {
		return c.pauseForMissingZoneHistory(group, next, "preceding zone has no recorded pre-update baseline"), nil
	}
	candidates := podsByUID[predecessor]
	stable, err := historicalZonePods(zone, candidates)
	if err != nil {
		return c.pauseForMissingZoneHistory(group, next, err.Error()), nil
	}
	var candidateIDs, stableIDs []string
	for _, pod := range candidates {
		candidateIDs = append(candidateIDs, pod.Name+"/"+string(pod.UID))
	}
	for _, pod := range stable {
		stableIDs = append(stableIDs, pod.Name+"/"+string(pod.UID))
	}
	sort.Strings(candidateIDs)
	sort.Strings(stableIDs)
	req := healthcheck.Request{
		RolloutGroup: group, Namespace: next.Namespace, TargetKind: "StatefulSet", TargetName: next.Name,
		WorkloadUID: next.UID, RolloutRevision: baseline.Revision + "/" + baseline.StartedAt.Format(time.RFC3339Nano),
		RolloutStep:  healthDigest([][]string{{string(predecessor), zone.StartedAt.Format(time.RFC3339Nano)}, candidateIDs, stableIDs}),
		TargetLabels: next.Labels, TargetAnnotations: next.Annotations, EventTarget: next,
		CandidatePods: candidates, StablePods: stable, BaselineTime: zone.StartedAt, Now: time.Now(),
	}
	if old, ok := c.healthRequests[group]; ok && (old.WorkloadUID != req.WorkloadUID || old.RolloutRevision != req.RolloutRevision || old.RolloutStep != req.RolloutStep) {
		c.forgetHealthGroup(group)
	}
	c.healthRequests[group] = req
	decision := c.healthGate.Evaluate(ctx, req)
	// Prometheus queries can outlive changes to bindings, pause state, desired
	// versions, group membership, and pods. Re-read them before accepting results.
	fresh, err := c.healthInputsUnchanged(ctx, sets, baseline, allPods)
	if err != nil || !fresh {
		c.forgetHealthGroup(group)
		c.scheduleHealthEvaluation(time.Second)
		return true, err
	}
	after := decision.RequeueAfter
	if after <= 0 && decision.ShouldPause {
		after = c.reconcileInterval
	}
	c.scheduleHealthEvaluation(after)
	if decision.ShouldPause {
		return true, nil
	}
	return c.persistHealthAuthorization(ctx, next, baseline, approval)
}

// A full zone comparison requires a historical counterpart for every current
// pod. Scaling must not silently mix unmeasured new pods into the comparison.
func historicalZonePods(zone healthZoneBaseline, current []*corev1.Pod) ([]*corev1.Pod, error) {
	if len(current) == 0 || len(current) != len(zone.Pods) {
		return nil, fmt.Errorf("zone pod population changed since its pre-update baseline")
	}
	byName := map[string]healthBaselinePod{}
	for _, pod := range zone.Pods {
		byName[pod.Name] = pod
	}
	var historical []*corev1.Pod
	for _, pod := range current {
		old, ok := byName[pod.Name]
		if !ok || old.UID == "" {
			return nil, fmt.Errorf("pod %s has no recorded pre-update history", pod.Name)
		}
		historical = append(historical, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: old.Name, Namespace: pod.Namespace, UID: old.UID, Labels: map[string]string{"name": old.Zone}}})
	}
	return historical, nil
}

func (c *RolloutController) pauseForMissingZoneHistory(group string, next *v1.StatefulSet, reason string) bool {
	c.forgetHealthGroup(group)
	c.scheduleHealthEvaluation(time.Second)
	level.Warn(c.logger).Log("msg", "pausing rollout: historical zone baseline unavailable", "statefulset", next.Name, "reason", reason)
	return true
}

// captureHealthZone runs after disruption checks, immediately before the first
// attempted pod deletion. Persisting may succeed even if deletion fails: retain
// that pre-update timestamp across retries rather than sampling an updated zone.
func (c *RolloutController) captureHealthZone(ctx context.Context, group string, sets []*v1.StatefulSet, next *v1.StatefulSet, baseline *healthRollout) error {
	if baseline == nil {
		return nil
	}
	zone, recorded := baseline.Zones[next.UID]
	for _, uid := range baseline.Order {
		if uid == next.UID {
			if recorded {
				return nil
			}
			return fmt.Errorf("zone %s baseline is missing or invalid after its rollout started", next.Name)
		}
	}
	var allPods []*corev1.Pod
	var history []healthBaselinePod
	for _, sts := range sets {
		pods, err := c.healthPods(sts)
		if err != nil {
			return err
		}
		allPods = append(allPods, pods...)
		if sts.UID == next.UID {
			for _, pod := range pods {
				// An incidental replacement already running the target revision cannot
				// establish that revision's historical baseline.
				if pod.Labels[v1.ControllerRevisionHashLabelKey] != sts.Status.UpdateRevision {
					history = append(history, healthBaselinePod{Name: pod.Name, UID: pod.UID, Zone: pod.Labels["name"]})
				}
			}
		}
	}
	fresh, err := c.healthInputsUnchanged(ctx, sets, baseline, allPods)
	if err != nil {
		return err
	}
	if !fresh {
		c.forgetHealthGroup(group)
		c.scheduleHealthEvaluation(time.Second)
		return fmt.Errorf("workload inputs changed before recording zone baseline")
	}
	if !recorded {
		sort.Slice(history, func(i, j int) bool { return history[i].Name < history[j].Name })
		zone = healthZoneBaseline{Namespace: next.Namespace, Name: next.Name, WorkloadUID: next.UID, WorkloadVersion: healthWorkloadVersion(next), RolloutStartedAt: baseline.StartedAt, StartedAt: time.Now().UTC(), Pods: history}
		data, err := json.Marshal(zone)
		if err != nil {
			return err
		}
		value := string(data)
		// Persist on the zone itself before recording its place in group order. If
		// the second write fails, restart/retry must reuse this exact timestamp.
		if err := c.patchHealthAnnotation(ctx, next, healthZoneBaselineAnnotation, &value); err != nil {
			return err
		}
	}
	if baseline.Zones == nil {
		baseline.Zones = map[types.UID]healthZoneBaseline{}
	}
	baseline.Zones[next.UID] = zone
	baseline.Order = append(baseline.Order, next.UID)
	data, err := json.Marshal(baseline)
	if err != nil {
		return err
	}
	value := string(data)
	return c.patchHealthRollout(ctx, baseline.anchor, &value)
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

func healthZoneApproval(sts *v1.StatefulSet) string {
	return healthDigest([]interface{}{healthWorkloadVersion(sts), strings.TrimSpace(sts.Annotations[config.RolloutHealthCheckAnnotationKey]), sts.Labels})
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

func (c *RolloutController) authorizeHealthZone(ctx context.Context, group string, sets []*v1.StatefulSet, next *v1.StatefulSet, baseline *healthRollout, pods []*corev1.Pod, approval string) (bool, error) {
	fresh, err := c.healthInputsUnchanged(ctx, sets, baseline, pods)
	if err != nil || !fresh {
		c.forgetHealthGroup(group)
		c.scheduleHealthEvaluation(time.Second)
		return true, err
	}
	return c.persistHealthAuthorization(ctx, next, baseline, approval)
}

func (c *RolloutController) persistHealthAuthorization(ctx context.Context, next *v1.StatefulSet, baseline *healthRollout, approval string) (bool, error) {
	if baseline.Authorized == nil {
		baseline.Authorized = map[types.UID]string{}
	}
	baseline.Authorized[next.UID] = approval
	data, err := json.Marshal(baseline)
	if err != nil {
		return true, err
	}
	value := string(data)
	// Persist before deleting pods so a restart can distinguish an approved zone
	// from one containing incidental replacement pods. Failure prevents deletion.
	err = c.patchHealthRollout(ctx, baseline.anchor, &value)
	return err != nil, err
}

// These reads are a freshness check, not an atomic transaction across resources.
// The anchor patch also uses UID/resourceVersion preconditions, but another
// object can still change between its read and a later pod deletion.
func (c *RolloutController) healthInputsUnchanged(ctx context.Context, sets []*v1.StatefulSet, baseline *healthRollout, pods []*corev1.Pod) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	group := baseline.anchor.Labels[config.RolloutGroupLabelKey]
	live, err := c.kubeClient.AppsV1().StatefulSets(baseline.anchor.Namespace).List(ctx, metav1.ListOptions{LabelSelector: labels.Set{config.RolloutGroupLabelKey: group}.AsSelector().String()})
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
		if sts.UID == baseline.anchor.UID {
			// Status may have been updated earlier in this reconciliation. Use the
			// current resourceVersion for the authorization patch after comparison.
			baseline.anchor.ResourceVersion = sts.ResourceVersion
		}
	}
	return healthPodInputs(pods) == healthPodInputs(owned), nil
}

func healthWorkloadInputs(sts *v1.StatefulSet) string {
	return healthDigest([]interface{}{sts.Name, sts.UID, sts.Generation, sts.Spec, sts.Labels, sts.Annotations, sts.Status.UpdateRevision, sts.Status.ObservedGeneration, sts.Status.Replicas, sts.Status.ReadyReplicas})
}

func healthPodInputs(pods []*corev1.Pod) string {
	inputs := make([]string, 0, len(pods))
	for _, pod := range pods {
		inputs = append(inputs, healthDigest([]interface{}{pod.Name, pod.UID, pod.Labels, pod.OwnerReferences, pod.DeletionTimestamp, util.IsPodRunningAndReady(pod)}))
	}
	sort.Strings(inputs)
	return healthDigest(inputs)
}
