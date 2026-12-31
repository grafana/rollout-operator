package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	promv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/grafana/rollout-operator/pkg/config"
	"github.com/grafana/rollout-operator/pkg/healthcheck"
)

type controllerHealthGate struct {
	requests   []healthcheck.Request
	forgotten  []healthcheck.Request
	decision   healthcheck.Decision
	delegate   HealthGate
	onEvaluate func()
}

func (g *controllerHealthGate) Evaluate(ctx context.Context, req healthcheck.Request) healthcheck.Decision {
	if strings.TrimSpace(req.TargetAnnotations[config.RolloutHealthCheckAnnotationKey]) == "" || (req.ComparisonException != "" && req.ComparisonProblem == "") {
		if g.delegate != nil {
			return g.delegate.Evaluate(ctx, req)
		}
		return healthcheck.Decision{}
	}
	if req.ComparisonProblem != "" && g.delegate == nil {
		return healthcheck.Decision{ShouldPause: true, Reason: req.ComparisonProblem, RequeueAfter: time.Second}
	}
	g.requests = append(g.requests, req)
	if g.onEvaluate != nil {
		g.onEvaluate()
	}
	if g.delegate != nil {
		return g.delegate.Evaluate(ctx, req)
	}
	return g.decision
}
func (g *controllerHealthGate) Forget(req healthcheck.Request) {
	if req.ComparisonException == "" {
		g.forgotten = append(g.forgotten, req)
	}
	if g.delegate != nil {
		g.delegate.Forget(req)
	}
}

type statefulSetFixture struct {
	*RolloutController
	t      *testing.T
	client *fake.Clientset
	gate   *controllerHealthGate
	sets   []*v1.StatefulSet
}

func healthControllerFixture(t *testing.T) *statefulSetFixture {
	t.Helper()
	client := fake.NewClientset()
	c := NewRolloutController(client, nil, nil, nil, nil, testClusterDomain, testNamespace, NewPodInformerFactory(client, testNamespace), nil, time.Hour, prometheus.NewRegistry(), log.NewNopLogger(), &mockEvictionController{})
	t.Cleanup(c.Stop)
	f := &statefulSetFixture{RolloutController: c, t: t, client: client, gate: &controllerHealthGate{decision: healthcheck.Decision{ShouldPause: true, RequeueAfter: time.Second}}}
	c.SetHealthCheck(f.gate, nil)
	for _, name := range []string{"zone-a", "zone-b", "zone-c"} {
		sts := mockStatefulSet(name, withReplicas(1, 1), withPrevRevision(), withAnnotations(map[string]string{config.RolloutHealthCheckAnnotationKey: "health"}))
		sts.UID = types.UID(name)
		sts.Generation, sts.Status.ObservedGeneration = 2, 2
		sts.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"name": name}}
		require.NoError(t, client.Tracker().Add(sts.DeepCopy()))
		require.NoError(t, c.statefulSetsInformer.GetIndexer().Add(sts.DeepCopy()))
		f.sets = append(f.sets, sts)
		f.setPod(sts, testPrevRevisionHash)
	}
	return f
}

// API-only operations deliberately leave informer state unchanged.
func (f *statefulSetFixture) statefulSet(name string) *v1.StatefulSet {
	f.t.Helper()
	sts, err := f.client.AppsV1().StatefulSets(testNamespace).Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(f.t, err)
	return sts
}
func (f *statefulSetFixture) pod(name string) *corev1.Pod {
	f.t.Helper()
	pod, err := f.client.CoreV1().Pods(testNamespace).Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(f.t, err)
	return pod
}
func (f *statefulSetFixture) writeSet(sts *v1.StatefulSet) *v1.StatefulSet {
	f.t.Helper()
	updated, err := f.client.AppsV1().StatefulSets(testNamespace).Update(context.Background(), sts, metav1.UpdateOptions{})
	require.NoError(f.t, err)
	return updated
}
func (f *statefulSetFixture) writePod(pod *corev1.Pod) {
	f.t.Helper()
	_, err := f.client.CoreV1().Pods(testNamespace).Update(context.Background(), pod, metav1.UpdateOptions{})
	require.NoError(f.t, err)
}
func (f *statefulSetFixture) setPod(sts *v1.StatefulSet, revision string) {
	f.t.Helper()
	pod := mockStatefulSetPod(sts.Name+"-0", revision)
	pod.UID = types.UID(pod.Name + "/" + revision)
	controller := true
	pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: sts.Name, UID: sts.UID, Controller: &controller}}
	require.NoError(f.t, f.podsInformer.GetIndexer().Update(pod))
	resource := corev1.SchemeGroupVersion.WithResource("pods")
	_ = f.client.Tracker().Delete(resource, pod.Namespace, pod.Name)
	require.NoError(f.t, f.client.Tracker().Add(pod.DeepCopy()))
}
func (f *statefulSetFixture) syncSets() {
	f.t.Helper()
	sets, err := f.client.AppsV1().StatefulSets(testNamespace).List(context.Background(), metav1.ListOptions{})
	require.NoError(f.t, err)
	for i := range sets.Items {
		require.NoError(f.t, f.statefulSetsInformer.GetIndexer().Update(sets.Items[i].DeepCopy()))
	}
}
func (f *statefulSetFixture) deletedPods() []string {
	var names []string
	for _, action := range f.client.Actions() {
		if action.GetVerb() == "delete" && action.GetResource().Resource == "pods" {
			names = append(names, action.(ktesting.DeleteAction).GetName())
		}
	}
	return names
}

// Return only the pod deletions attempted by this reconciliation.
func (f *statefulSetFixture) deletedPodsAfterReconcile() []string {
	f.t.Helper()
	f.client.ClearActions()
	require.NoError(f.t, f.reconcile(context.Background()))
	return f.deletedPods()
}

// Start the first zone and model its replacement pod becoming Ready. Subsequent
// reconciliation and health decisions remain explicit in the calling test.
func (f *statefulSetFixture) completeFirstZone() {
	f.t.Helper()
	require.NoError(f.t, f.reconcile(context.Background()))
	f.syncSets()
	f.setPod(f.sets[0], testLastRevisionHash)
}

// Establish A's completed update and B's first paused health evaluation.
func blockedHealthTransition(t *testing.T) *statefulSetFixture {
	t.Helper()
	f := healthControllerFixture(t)
	f.completeFirstZone()
	require.NoError(t, f.reconcile(context.Background()))
	return f
}

func TestStatefulSetHealthZoneProgression(t *testing.T) {
	f := healthControllerFixture(t)
	require.NoError(t, f.reconcile(context.Background()))
	require.Equal(t, []string{"zone-a-0"}, f.deletedPods())
	require.Empty(t, f.gate.requests, "first zone needs no candidate health evaluation")
	persisted := f.statefulSet(f.sets[0].Name)
	require.NotEmpty(t, persisted.Annotations[healthZoneBaselineAnnotation])
	// Baseline is persisted before deletion and never written to informer objects.
	cached, err := f.statefulSetLister.StatefulSets(testNamespace).Get(f.sets[0].Name)
	require.NoError(t, err)
	require.Empty(t, cached.Annotations[healthZoneBaselineAnnotation])
	f.syncSets()
	f.setPod(f.sets[0], testLastRevisionHash)
	require.Empty(t, f.deletedPodsAfterReconcile())
	require.Len(t, f.gate.requests, 1)
	req := f.gate.requests[0]
	require.Equal(t, "zone-b", req.TargetName)
	require.Len(t, req.CandidatePods, 1)
	require.Len(t, req.StablePods, 1)
	require.Equal(t, "zone-a-0", req.StablePods[0].Name)
	require.NotEqual(t, req.CandidatePods[0].UID, req.StablePods[0].UID)
	require.Equal(t, "zone-a-0", req.CandidatePods[0].Name)
	require.False(t, req.BaselineTime.IsZero())
	require.WithinDuration(t, time.Now().Add(time.Second), f.healthRequeueAt, time.Second)
	f.syncSets()
	f.gate.decision.ShouldPause = false
	require.NoError(t, f.reconcile(context.Background()))
	require.Equal(t, []string{"zone-b-0"}, f.deletedPods())
	require.Equal(t, req.RolloutRevision, f.gate.requests[1].RolloutRevision)
	require.Equal(t, req.RolloutStep, f.gate.requests[1].RolloutStep)
	// Next zone has a distinct step and the preceding cached state is released.
	f.setPod(f.sets[1], testLastRevisionHash)
	f.syncSets()
	require.Equal(t, []string{"zone-c-0"}, f.deletedPodsAfterReconcile())
	require.NotEqual(t, req.RolloutStep, f.gate.requests[2].RolloutStep)
	require.Equal(t, "zone-b-0", f.gate.requests[2].CandidatePods[0].Name)
	require.Len(t, f.gate.requests[2].CandidatePods, 1)
	require.Equal(t, "zone-b-0", f.gate.requests[2].StablePods[0].Name)
	require.Len(t, f.gate.requests[2].StablePods, 1)
	require.True(t, f.gate.requests[2].BaselineTime.After(req.BaselineTime))
	require.NotEmpty(t, f.gate.forgotten)
	f.setPod(f.sets[2], testLastRevisionHash)
	f.syncSets()
	require.NoError(t, f.reconcile(context.Background()))
	require.Empty(t, f.healthRequests)
	persisted = f.statefulSet(f.sets[0].Name)
	require.Empty(t, persisted.Annotations[healthZoneBaselineAnnotation])
	for _, sts := range f.sets {
		current := f.statefulSet(sts.Name)
		require.Empty(t, current.Annotations[healthZoneBaselineAnnotation])
	}
}

func TestStatefulSetHealthUnchangedZoneDoesNotGateFirstZone(t *testing.T) {
	f := healthControllerFixture(t)
	f.setPod(f.sets[0], testLastRevisionHash)
	require.NoError(t, f.reconcile(context.Background()))
	require.Equal(t, []string{"zone-b-0"}, f.deletedPods())
	require.Empty(t, f.gate.requests)
	f.syncSets()
	f.setPod(f.sets[1], testLastRevisionHash)
	require.NoError(t, f.reconcile(context.Background()))
	require.Len(t, f.gate.requests, 1)
	require.Len(t, f.gate.requests[0].CandidatePods, 1)
	require.Equal(t, "zone-b-0", f.gate.requests[0].CandidatePods[0].Name)
	require.Len(t, f.gate.requests[0].StablePods, 1)
	require.Equal(t, "zone-b-0", f.gate.requests[0].StablePods[0].Name, "only the updated zone supplies its own history")
}

func TestStatefulSetHealthBaselinePersistenceAndRollback(t *testing.T) {
	f := blockedHealthTransition(t)
	original := f.gate.requests[0]
	f.syncSets()
	// Simulate loss of all in-memory gate state on restart.
	restarted := &controllerHealthGate{decision: f.gate.decision}
	f.SetHealthCheck(restarted, nil)
	require.NoError(t, f.reconcile(context.Background()))
	require.Equal(t, original.BaselineTime, restarted.requests[0].BaselineTime)
	require.Equal(t, original.RolloutRevision, restarted.requests[0].RolloutRevision)
	// Roll back to an old hash with a new generation, without observing completion.
	for _, sts := range f.sets {
		current := f.statefulSet(sts.Name)
		current.Generation++
		current.Status.ObservedGeneration = current.Generation
		current.Status.UpdateRevision = testPrevRevisionHash
		f.writeSet(current)
		f.setPod(sts, testLastRevisionHash)
	}
	f.syncSets()
	require.NoError(t, f.reconcile(context.Background()))
	f.syncSets()
	f.setPod(f.sets[0], testPrevRevisionHash)
	require.NoError(t, f.reconcile(context.Background()))
	require.NotEqual(t, original.RolloutRevision, restarted.requests[len(restarted.requests)-1].RolloutRevision)
	require.True(t, restarted.requests[len(restarted.requests)-1].BaselineTime.After(original.BaselineTime), "rollback must capture a new pre-update timestamp")
	require.NotEmpty(t, restarted.forgotten)
}

func TestStatefulSetHealthCleanup(t *testing.T) {
	for _, change := range []string{"binding removed", "workload recreated", "group removed"} {
		t.Run(change, func(t *testing.T) {
			f := blockedHealthTransition(t)
			require.Len(t, f.healthRequests, 1)
			f.syncSets()
			switch change {
			case "binding removed":
				sts, err := f.statefulSetLister.StatefulSets(testNamespace).Get("zone-b")
				require.NoError(t, err)
				copy := sts.DeepCopy()
				delete(copy.Annotations, config.RolloutHealthCheckAnnotationKey)
				require.NoError(t, f.statefulSetsInformer.GetIndexer().Update(copy))
			case "workload recreated":
				sts, err := f.statefulSetLister.StatefulSets(testNamespace).Get("zone-b")
				require.NoError(t, err)
				copy := sts.DeepCopy()
				copy.UID = "replacement"
				require.NoError(t, f.statefulSetsInformer.GetIndexer().Update(copy))
			case "group removed":
				for _, sts := range f.sets {
					require.NoError(t, f.statefulSetsInformer.GetIndexer().Delete(sts))
				}
			}
			if change == "workload recreated" {
				require.ErrorContains(t, f.reconcile(context.Background()), "workload inputs changed")
			} else {
				require.NoError(t, f.reconcile(context.Background()))
			}
			require.NotEmpty(t, f.gate.forgotten)
			require.Empty(t, f.healthRequests)
		})
	}
}

type healthProvider struct {
	cfg   *healthcheck.Config
	err   error
	ready bool
}

func (p *healthProvider) Lookup(string) (*healthcheck.Config, error) { return p.cfg, p.err }
func (p *healthProvider) Ready() bool                                { return p.ready }

type healthQuerier struct {
	pass    bool
	calls   int
	onQuery func()
}

func (q *healthQuerier) Query(_ context.Context, query string, _ time.Time) (model.Value, promv1.Warnings, error) {
	q.calls++
	if q.onQuery != nil {
		q.onQuery()
	}
	value := 1.0
	if strings.Contains(query, " > bool ") && !q.pass {
		value = 0
	}
	return &model.Scalar{Value: model.SampleValue(value)}, nil, nil
}
func TestStatefulSetHealthEnginePassPauseBypassRecovery(t *testing.T) {
	for _, scenario := range []string{"failure then recovery", "unannotated", "disabled"} {
		t.Run(scenario, func(t *testing.T) {
			f := healthControllerFixture(t)
			q := &healthQuerier{pass: true}
			provider := &healthProvider{ready: true, cfg: &healthcheck.Config{
				Name: "health", Namespace: testNamespace, UID: "policy", Generation: 1, Selector: labels.SelectorFromSet(labels.Set{config.RolloutGroupLabelKey: "ingester"}), PrometheusURL: "http://prometheus",
				Checks: []healthcheck.Check{{Name: "availability", CurrentRange: time.Minute, BaselineRange: time.Minute, Timeout: time.Second, Query: "sum(up{${targetMatchers}}[${range}])", SuccessQuery: "${current} > bool ${baseline}",
					RequiredSuccesses: 1, Interval: time.Nanosecond,
				}},
			}}
			f.gate.delegate = healthcheck.NewGate(provider, healthcheck.NewEvaluator(func(string) (healthcheck.Querier, error) { return q, nil }, nil, log.NewNopLogger()), nil, nil, log.NewNopLogger())
			if scenario == "disabled" {
				f.healthGate = nil
			}
			if scenario == "unannotated" {
				for _, sts := range f.sets {
					copy := sts.DeepCopy()
					delete(copy.Annotations, config.RolloutHealthCheckAnnotationKey)
					require.NoError(t, f.statefulSetsInformer.GetIndexer().Update(copy))
					f.writeSet(copy)
				}
			}
			f.completeFirstZone()
			q.pass = scenario != "failure then recovery"
			f.client.ClearActions()
			require.NoError(t, f.reconcile(context.Background()))
			pauses := scenario == "failure then recovery"
			if pauses {
				require.Empty(t, f.deletedPods())
				q.pass = true
				f.syncSets()
				require.NoError(t, f.reconcile(context.Background()))
			}
			require.Equal(t, []string{"zone-b-0"}, f.deletedPods(), fmt.Sprint(scenario))
			if scenario == "unannotated" || scenario == "disabled" {
				require.Zero(t, q.calls)
			}
		})
	}
}

func TestStatefulSetHealthDeadlineWakesRun(t *testing.T) {
	f := healthControllerFixture(t)
	f.completeFirstZone()
	f.gate.decision.RequeueAfter = 20 * time.Millisecond
	calls := make(chan struct{}, 10)
	f.gate.onEvaluate = func() { calls <- struct{}{} }
	f.enqueueReconcile()
	done := make(chan struct{})
	go func() { f.Run(); close(done) }()
	// Cancel through the controller context and close the stop channel only once,
	// via fixture cleanup, after assertions have completed.
	defer func() { f.cancelObserver(); f.enqueueReconcile(); <-done }()
	// Run exits on cancellation as well as Stop.
	for i := 0; i < 2; i++ {
		select {
		case <-calls:
		case <-time.After(2 * time.Second):
			t.Fatal("health deadline did not wake the hour-long reconcile interval")
		}
	}
}

func TestStatefulSetHealthReadinessAndManualPause(t *testing.T) {
	for _, scenario := range []string{"candidate not ready", "manual pause"} {
		t.Run(scenario, func(t *testing.T) {
			f := healthControllerFixture(t)
			f.completeFirstZone()
			switch scenario {
			case "candidate not ready":
				pod, err := f.podLister.Pods(testNamespace).Get("zone-a-0")
				require.NoError(t, err)
				copy := pod.DeepCopy()
				withNotReady()(copy)
				require.NoError(t, f.podsInformer.GetIndexer().Update(copy))
			case "manual pause":
				// Both remaining zones are paused so neither can start or evaluate.
				for _, name := range []string{"zone-b", "zone-c"} {
					sts, err := f.statefulSetLister.StatefulSets(testNamespace).Get(name)
					require.NoError(t, err)
					copy := sts.DeepCopy()
					copy.Annotations[config.RolloutPausedAnnotationKey] = config.RolloutPausedAnnotationValue
					require.NoError(t, f.statefulSetsInformer.GetIndexer().Update(copy))
				}
			}
			f.client.ClearActions()
			require.NoError(t, f.reconcile(context.Background()))
			require.Empty(t, f.gate.requests)
			require.Empty(t, f.deletedPods())
		})
	}
}

func TestStatefulSetHealthPodsRequireControllerOwnership(t *testing.T) {
	f := healthControllerFixture(t)
	f.setPod(f.sets[0], testLastRevisionHash)
	pod, err := f.podLister.Pods(testNamespace).Get("zone-a-0")
	require.NoError(t, err)
	foreign := pod.DeepCopy()
	foreign.Name = "unrelated"
	foreign.OwnerReferences[0].UID = "different-workload"
	require.NoError(t, f.podsInformer.GetIndexer().Add(foreign))
	pods, err := f.healthPods(f.sets[0])
	require.NoError(t, err)
	require.Len(t, pods, 1)
	require.Equal(t, "zone-a-0", pods[0].Name)
}

func TestStatefulSetHealthIncrementalDesiredVersions(t *testing.T) {
	f := healthControllerFixture(t)
	// Initially only zone-a has received its new desired spec.
	for _, sts := range f.sets[1:] {
		copy := sts.DeepCopy()
		copy.Status.UpdateRevision = testPrevRevisionHash
		f.writeSet(copy)
	}
	f.syncSets()
	require.NoError(t, f.reconcile(context.Background()))
	persisted := f.statefulSet("zone-a")
	var original healthZoneBaseline
	require.NoError(t, json.Unmarshal([]byte(persisted.Annotations[healthZoneBaselineAnnotation]), &original))
	// The first zone finishes as the other desired versions become visible.
	f.setPod(f.sets[0], testLastRevisionHash)
	for _, sts := range f.sets[1:] {
		f.writeSet(sts)
	}
	f.syncSets()
	require.Empty(t, f.deletedPodsAfterReconcile())
	require.Len(t, f.gate.requests, 1)
	require.Equal(t, "zone-b", f.gate.requests[0].TargetName)
	zone, ok := readHealthZone(persisted)
	require.True(t, ok)
	require.Equal(t, zone.StartedAt, f.gate.requests[0].BaselineTime)
	require.Equal(t, "zone-a-0", f.gate.requests[0].CandidatePods[0].Name)
}

func (f *statefulSetFixture) updateSetAndCache(name string, change func(*v1.StatefulSet)) *v1.StatefulSet {
	f.t.Helper()
	sts := f.statefulSet(name)
	change(sts)
	sts = f.writeSet(sts)
	require.NoError(f.t, f.statefulSetsInformer.GetIndexer().Update(sts))
	return sts
}

func (f *statefulSetFixture) addSecondPod(zone, revision string) {
	f.t.Helper()
	original, err := f.podLister.Pods(testNamespace).Get(zone + "-0")
	require.NoError(f.t, err)
	pod := original.DeepCopy()
	pod.Name = zone + "-1"
	pod.UID = types.UID(pod.Name + "/" + revision)
	pod.Labels[v1.ControllerRevisionHashLabelKey] = revision
	require.NoError(f.t, f.podsInformer.GetIndexer().Add(pod))
	require.NoError(f.t, f.client.Tracker().Add(pod.DeepCopy()))
}

func TestStatefulSetHealthScalePreservesBlockedTransition(t *testing.T) {
	f := blockedHealthTransition(t)
	require.Len(t, f.gate.requests, 1)
	baseline := f.gate.requests[0].BaselineTime
	f.syncSets()
	f.updateSetAndCache("zone-a", func(sts *v1.StatefulSet) {
		withReplicas(2, 2)(sts)
		sts.Generation++
		sts.Status.ObservedGeneration = sts.Generation
	})
	f.addSecondPod("zone-a", testLastRevisionHash)
	require.Empty(t, f.deletedPodsAfterReconcile())
	require.Len(t, f.gate.requests, 1, "new pods have no historical baseline: do not query an unmatched population")
	persisted := f.statefulSet("zone-a")
	var record healthZoneBaseline
	require.NoError(t, json.Unmarshal([]byte(persisted.Annotations[healthZoneBaselineAnnotation]), &record))
	zone, ok := readHealthZone(persisted)
	require.True(t, ok)
	require.Equal(t, baseline, zone.StartedAt)
	require.False(t, f.healthRequeueAt.IsZero())
}

func TestStatefulSetHealthApprovedZoneFinishesAfterRestart(t *testing.T) {
	f := healthControllerFixture(t)
	f.updateSetAndCache("zone-b", func(sts *v1.StatefulSet) {
		withReplicas(2, 2)(sts)
		sts.Annotations[config.RolloutMaxUnavailableAnnotationKey] = "1"
	})
	f.addSecondPod("zone-b", testPrevRevisionHash)
	f.completeFirstZone()
	require.NoError(t, f.reconcile(context.Background()))
	require.Len(t, f.gate.requests, 1)
	require.True(t, f.gate.decision.ShouldPause)
	f.syncSets()
	f.gate.decision.ShouldPause = false
	require.Equal(t, []string{"zone-b-0"}, f.deletedPodsAfterReconcile())
	f.syncSets()
	f.setPod(f.sets[1], testLastRevisionHash)
	beforeRestart := f.rollout().Zones[f.sets[1].UID]
	// Lose all in-memory state. Approval must come from the persisted record.
	restarted := &controllerHealthGate{decision: healthcheck.Decision{ShouldPause: true}}
	f.SetHealthCheck(restarted, nil)
	f.client.ClearActions()
	require.NoError(t, f.reconcile(context.Background()))
	require.Empty(t, restarted.requests)
	require.Equal(t, []string{"zone-b-1"}, f.deletedPods())
	require.Equal(t, beforeRestart, f.rollout().Zones[f.sets[1].UID])
}

func TestStatefulSetHealthReplacementDoesNotAuthorizeBlockedZone(t *testing.T) {
	f := healthControllerFixture(t)
	f.updateSetAndCache("zone-b", func(sts *v1.StatefulSet) { withReplicas(2, 2)(sts) })
	f.addSecondPod("zone-b", testPrevRevisionHash)
	f.completeFirstZone()
	require.NoError(t, f.reconcile(context.Background()))
	require.Len(t, f.gate.requests, 1)
	f.syncSets()
	// A ready replacement at the desired revision appears while approval is denied.
	f.setPod(f.sets[1], testLastRevisionHash)
	require.Empty(t, f.deletedPodsAfterReconcile())
	require.Len(t, f.gate.requests, 2)
	// Only an explicit successful evaluation may release the remaining outdated pod.
	f.syncSets()
	f.gate.decision.ShouldPause = false
	require.NoError(t, f.reconcile(context.Background()))
	require.Equal(t, []string{"zone-b-1"}, f.deletedPods())
}

func TestStatefulSetHealthDiscardsResultsWhenInputsChangeDuringQuery(t *testing.T) {
	for _, change := range []string{"binding", "pause", "revision", "candidate replacement", "candidate readiness", "group membership", "baseline change"} {
		t.Run(change, func(t *testing.T) {
			f := healthControllerFixture(t)
			f.completeFirstZone()
			started, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			q := &healthQuerier{pass: true, onQuery: func() { once.Do(func() { close(started); <-release }) }}
			provider := &healthProvider{ready: true, cfg: &healthcheck.Config{
				Name: "health", Namespace: testNamespace, UID: "policy", Generation: 1, Selector: labels.SelectorFromSet(labels.Set{config.RolloutGroupLabelKey: "ingester"}), PrometheusURL: "http://prometheus",
				Checks: []healthcheck.Check{{Name: "availability", CurrentRange: time.Minute, BaselineRange: time.Minute, Timeout: time.Second, Query: "sum(up{${targetMatchers}}[${range}])", SuccessQuery: "${current} > bool ${baseline}",
					RequiredSuccesses: 1, Interval: time.Second,
				}},
			}}
			f.gate.delegate = healthcheck.NewGate(provider, healthcheck.NewEvaluator(func(string) (healthcheck.Querier, error) { return q, nil }, nil, log.NewNopLogger()), nil, nil, log.NewNopLogger())
			f.client.ClearActions()
			done := make(chan error, 1)
			go func() { done <- f.reconcile(context.Background()) }()
			// Always unblock the query, even when an assertion fails.
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("evaluation did not reach query")
			}
			// Mutate only the API, leaving informers deliberately stale during the query.
			switch change {
			case "binding", "pause", "revision":
				sts := f.statefulSet("zone-b")
				switch change {
				case "binding":
					sts.Annotations[config.RolloutHealthCheckAnnotationKey] = "different-policy"
				case "pause":
					sts.Annotations[config.RolloutPausedAnnotationKey] = config.RolloutPausedAnnotationValue
				case "revision":
					sts.Status.UpdateRevision = "new-revision"
					sts.Generation++
					sts.Status.ObservedGeneration = sts.Generation
				}
				f.writeSet(sts)
			case "candidate replacement", "candidate readiness":
				pod := f.pod("zone-a-0")
				if change == "candidate replacement" {
					pod.UID = "replacement"
				} else {
					withNotReady()(pod)
				}
				f.writePod(pod)
			case "baseline change":
				sts := f.statefulSet("zone-a")
				delete(sts.Annotations, healthZoneBaselineAnnotation)
				f.writeSet(sts)
			case "group membership":
				sts := f.sets[2].DeepCopy()
				sts.Name = "zone-d"
				sts.UID = "zone-d"
				require.NoError(t, f.client.Tracker().Add(sts))
			}
			close(release)
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("evaluation did not return")
			}
			require.Equal(t, 3, q.calls, "the old inputs would have passed all queries")
			require.Empty(t, f.deletedPods())
			require.Empty(t, f.healthRequests, "discard stale consecutive-result state")
			require.Len(t, f.gate.forgotten, 1)
			require.False(t, f.healthRequeueAt.IsZero())
			zone, valid := readHealthZone(f.statefulSet("zone-b"))
			require.True(t, !valid || zone.StartedAt.IsZero(), "stale result must not persist authorization")
		})
	}
}

func TestStatefulSetHealthAuthorizationInvalidatedByRollbacksAndRecreation(t *testing.T) {
	for _, change := range []string{"rollback", "recreation"} {
		t.Run(change, func(t *testing.T) {
			f := healthControllerFixture(t)
			f.updateSetAndCache("zone-b", func(sts *v1.StatefulSet) {
				withReplicas(2, 2)(sts)
				sts.Annotations[config.RolloutMaxUnavailableAnnotationKey] = "1"
			})
			f.addSecondPod("zone-b", testPrevRevisionHash)
			f.completeFirstZone()
			f.gate.decision.ShouldPause = false
			require.NoError(t, f.reconcile(context.Background()))
			f.setPod(f.sets[1], testLastRevisionHash)
			f.syncSets()
			updated := f.updateSetAndCache("zone-b", func(sts *v1.StatefulSet) {
				sts.Generation++
				sts.Status.ObservedGeneration = sts.Generation
				if change == "rollback" {
					sts.Status.UpdateRevision = testPrevRevisionHash
				} else {
					sts.UID = "recreated-zone-b"
				}
			})
			if change == "recreation" {
				for _, name := range []string{"zone-b-0", "zone-b-1"} {
					pod := f.pod(name)
					pod.OwnerReferences[0].UID = updated.UID
					f.writePod(pod)
					require.NoError(t, f.podsInformer.GetIndexer().Update(pod))
				}
			}
			f.gate.decision.ShouldPause = true
			priorCalls := len(f.gate.requests)
			require.Empty(t, f.deletedPodsAfterReconcile())
			require.Len(t, f.gate.requests, priorCalls+1, "a different desired version or UID needs new approval")
			require.NotContains(t, f.rollout().Zones, f.sets[1].UID, "a rollback or recreation must discard the old zone baseline")
		})
	}
}

func TestStatefulSetHealthAuthorizationMustPersistBeforeDeletion(t *testing.T) {
	f := healthControllerFixture(t)
	f.completeFirstZone()
	f.gate.decision.ShouldPause = false
	f.client.PrependReactor("patch", "statefulsets", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("authorization conflict")
	})
	f.client.ClearActions()
	require.ErrorContains(t, f.reconcile(context.Background()), "authorization conflict")
	require.Empty(t, f.deletedPods())
}

// Read started records from their owning zones, as a restarted controller would.
func (f *statefulSetFixture) rollout() healthRollout {
	f.t.Helper()
	state := healthRollout{Zones: map[types.UID]healthZoneBaseline{}}
	sets, err := f.client.AppsV1().StatefulSets(testNamespace).List(context.Background(), metav1.ListOptions{})
	require.NoError(f.t, err)
	for i := range sets.Items {
		sts := &sets.Items[i]
		if zone, ok := readHealthZone(sts); ok && !zone.StartedAt.IsZero() {
			state.Zones[sts.UID] = zone
		}
	}
	return state
}

func TestStatefulSetHealthCapturesZoneImmediatelyBeforeDeletion(t *testing.T) {
	f := healthControllerFixture(t)
	f.zpdbController.(*mockEvictionController).nextErrorsIfAny = []error{errors.New("disruption denied")}
	require.NoError(t, f.reconcile(context.Background()))
	require.Empty(t, f.deletedPods())
	require.Empty(t, f.rollout().Zones, "authorization alone must not start the zone baseline")
	f.syncSets()
	beforeFirstDelete := time.Now()
	f.client.PrependReactor("delete", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
		podAction := action.(ktesting.DeleteAction)
		uid := types.UID(strings.TrimSuffix(podAction.GetName(), "-0"))
		owner, err := f.client.Tracker().Get(v1.SchemeGroupVersion.WithResource("statefulsets"), testNamespace, string(uid))
		require.NoError(t, err)
		zone, ok := readHealthZone(owner.(*v1.StatefulSet))
		require.True(t, ok, "the owning StatefulSet baseline must be persisted before deletion")
		require.False(t, zone.StartedAt.Before(beforeFirstDelete))
		require.Equal(t, int32(1), zone.Replicas)
		require.NotNil(t, podAction.GetDeleteOptions().Preconditions)
		require.NotEmpty(t, *podAction.GetDeleteOptions().Preconditions.UID)
		return false, nil, nil
	})
	require.NoError(t, f.reconcile(context.Background()))
	a := f.rollout().Zones[f.sets[0].UID]
	f.syncSets()
	f.setPod(f.sets[0], testLastRevisionHash)
	require.NoError(t, f.reconcile(context.Background()))
	require.Empty(t, f.rollout().Zones[f.sets[1].UID].StartedAt, "waiting B has no baseline yet")
	f.gate.decision.ShouldPause = false
	var evaluatedAt time.Time
	f.gate.onEvaluate = func() { evaluatedAt = time.Now() }
	f.syncSets()
	require.NoError(t, f.reconcile(context.Background()))
	state := f.rollout()
	require.Equal(t, a, state.Zones[f.sets[0].UID])
	require.False(t, state.Zones[f.sets[1].UID].StartedAt.Before(evaluatedAt))
	require.True(t, state.Zones[f.sets[1].UID].StartedAt.After(a.StartedAt))
}

type isolatedZoneQuerier struct {
	queries []string
	times   []time.Time
}

func (q *isolatedZoneQuerier) Query(_ context.Context, query string, ts time.Time) (model.Value, promv1.Warnings, error) {
	q.queries = append(q.queries, query)
	q.times = append(q.times, ts)
	value := 100.0
	switch {
	case strings.Contains(query, " >= bool "):
		var current, baseline float64
		_, err := fmt.Sscanf(strings.NewReplacer("(", "", ")", "").Replace(query), "%f >= bool %f", &current, &baseline)
		if err != nil {
			return nil, nil, err
		}
		value = 0
		if current >= baseline {
			value = 1
		}
	case strings.Contains(query, "[1m]"):
		// A is very healthy; B regressed. Aggregating A+B would hide B's failure.
		value = 0
		if strings.Contains(query, "zone-a-0") {
			value += 1000
		}
	}
	return &model.Scalar{Value: model.SampleValue(value)}, nil, nil
}

func TestStatefulSetHealthHealthyEarlierZoneCannotMaskRegression(t *testing.T) {
	f := healthControllerFixture(t)
	q := &isolatedZoneQuerier{}
	provider := &healthProvider{ready: true, cfg: &healthcheck.Config{
		Name: "health", Namespace: testNamespace, UID: "policy", Selector: labels.SelectorFromSet(labels.Set{config.RolloutGroupLabelKey: "ingester"}), PrometheusURL: "http://prometheus",
		Checks: []healthcheck.Check{{Name: "availability", CurrentRange: time.Minute, BaselineRange: 2 * time.Minute, Timeout: time.Second, Query: "sum(up{${targetMatchers}}[${range}])", SuccessQuery: "${current} >= bool ${baseline}",
			RequiredSuccesses: 1, Interval: time.Second}},
	}}
	f.gate.delegate = healthcheck.NewGate(provider, healthcheck.NewEvaluator(func(string) (healthcheck.Querier, error) { return q, nil }, nil, log.NewNopLogger()), nil, nil, log.NewNopLogger())
	require.NoError(t, f.reconcile(context.Background()))
	a := f.rollout().Zones[f.sets[0].UID]
	f.syncSets()
	f.setPod(f.sets[0], testLastRevisionHash)
	require.Equal(t, []string{"zone-b-0"}, f.deletedPodsAfterReconcile())
	require.Len(t, q.queries, 3)
	require.Contains(t, q.queries[0], `pod=~"zone-a-0"`)
	require.Contains(t, q.queries[1], `pod=~"zone-a-0"`)
	require.Equal(t, a.StartedAt, q.times[1])
	b := f.rollout().Zones[f.sets[1].UID]
	require.True(t, b.StartedAt.After(a.StartedAt))
	f.syncSets()
	f.setPod(f.sets[1], testLastRevisionHash)
	require.Empty(t, f.deletedPodsAfterReconcile(), "healthy A must not let regressed B release C")
	require.Len(t, q.queries, 6)
	require.Contains(t, q.queries[3], `pod=~"zone-b-0"`)
	require.Contains(t, q.queries[4], `pod=~"zone-b-0"`)
	require.NotContains(t, q.queries[3], "zone-a")
	require.Equal(t, b.StartedAt, q.times[4])
}

func TestStatefulSetHealthMissingHistoricalCohortPauses(t *testing.T) {
	for _, change := range []string{"lost history", "scaled down", "incidental replacement"} {
		t.Run(change, func(t *testing.T) {
			f := healthControllerFixture(t)
			if change != "lost history" {
				f.updateSetAndCache("zone-a", func(sts *v1.StatefulSet) { withReplicas(2, 2)(sts) })
				revision := testPrevRevisionHash
				if change == "incidental replacement" {
					revision = testLastRevisionHash
				}
				f.addSecondPod("zone-a", revision)
			}
			if change == "incidental replacement" {
				// Establish controller authorization without fabricating a baseline. The
				// incidentally updated pod must remain absent from the captured history.
				current, err := f.client.AppsV1().StatefulSets(testNamespace).List(context.Background(), metav1.ListOptions{})
				require.NoError(t, err)
				var all []*v1.StatefulSet
				for i := range current.Items {
					all = append(all, &current.Items[i])
				}
				base, err := f.prepareHealthRollout(context.Background(), "ingester", all)
				require.NoError(t, err)
				err = f.captureHealthZone(context.Background(), "ingester", all, all[0], base)
				require.NoError(t, err)
				f.syncSets()
			}
			f.completeFirstZone()
			if change == "lost history" {
				f.updateSetAndCache("zone-a", func(sts *v1.StatefulSet) { delete(sts.Annotations, healthZoneBaselineAnnotation) })
			}
			if change == "scaled down" {
				pod, err := f.podLister.Pods(testNamespace).Get("zone-a-1")
				require.NoError(t, err)
				require.NoError(t, f.podsInformer.GetIndexer().Delete(pod))
				_ = f.client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("pods"), testNamespace, pod.Name)
				f.updateSetAndCache("zone-a", func(sts *v1.StatefulSet) {
					withReplicas(1, 1)(sts)
					sts.Generation++
					sts.Status.ObservedGeneration = sts.Generation
				})
			}
			require.Empty(t, f.deletedPodsAfterReconcile())
			require.Empty(t, f.gate.requests, "missing historical population must never be replaced by another zone")
			require.False(t, f.healthRequeueAt.IsZero())
		})
	}
}

func TestStatefulSetHealthZoneBaselineWriteAndDeleteFailures(t *testing.T) {
	for _, failure := range []string{"baseline write", "pod delete"} {
		t.Run(failure, func(t *testing.T) {
			f := healthControllerFixture(t)
			fail := true
			if failure == "baseline write" {
				f.client.PrependReactor("patch", "statefulsets", func(action ktesting.Action) (bool, runtime.Object, error) {
					var patch struct {
						Metadata struct {
							Annotations map[string]string `json:"annotations"`
						} `json:"metadata"`
					}
					require.NoError(t, json.Unmarshal(action.(ktesting.PatchAction).GetPatch(), &patch))
					if fail && patch.Metadata.Annotations[healthZoneBaselineAnnotation] != "" {
						return true, nil, errors.New("baseline write failed")
					}
					return false, nil, nil
				})
			} else {
				f.client.PrependReactor("delete", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
					if fail {
						return true, nil, errors.New("pod delete failed")
					}
					return false, nil, nil
				})
			}
			require.ErrorContains(t, f.reconcile(context.Background()), failure+" failed")
			first := f.rollout()
			if failure == "baseline write" {
				require.Empty(t, f.deletedPods())
				require.Empty(t, first.Zones)
			} else {
				require.False(t, first.Zones[f.sets[0].UID].StartedAt.IsZero())
			}
			fail = false
			f.syncSets()
			require.Equal(t, []string{"zone-a-0"}, f.deletedPodsAfterReconcile())
			retried := f.rollout()
			if failure == "pod delete" {
				require.Equal(t, first.Zones[f.sets[0].UID], retried.Zones[f.sets[0].UID], "failed deletion must not move the pre-update baseline forward")
			}
		})
	}
}

func TestStatefulSetHealthEntireIncidentalZoneCannotSkipHistory(t *testing.T) {
	f := blockedHealthTransition(t)
	require.Len(t, f.gate.requests, 1)
	// Every B pod is replaced outside this controller while B is blocked.
	f.syncSets()
	f.setPod(f.sets[1], testLastRevisionHash)
	f.gate.decision.ShouldPause = false
	require.Empty(t, f.deletedPodsAfterReconcile(), "C must not fall back to A's healthy measurements")
	require.Len(t, f.gate.requests, 1, "there is no valid historical comparison for B")
	require.False(t, f.healthRequeueAt.IsZero())
}

func TestStatefulSetHealthBaselineOwnedByZoneAcrossRestart(t *testing.T) {
	f := healthControllerFixture(t)
	f.completeFirstZone()
	f.gate.decision.ShouldPause = false
	require.NoError(t, f.reconcile(context.Background()))
	b := f.statefulSet("zone-b")
	saved := b.Annotations[healthZoneBaselineAnnotation]
	require.NotEmpty(t, saved)
	var zone healthZoneBaseline
	require.NoError(t, json.Unmarshal([]byte(saved), &zone))
	require.Equal(t, b.UID, zone.WorkloadUID)
	require.Equal(t, healthWorkloadVersion(b), zone.WorkloadVersion)
	require.Equal(t, int32(1), zone.Replicas)
	anchor := f.statefulSet("zone-a")
	require.NotContains(t, anchor.Annotations[healthZoneBaselineAnnotation], "zone-b-0")
	// Simulate a clock change between zone starts: ordering must still select B.
	f.updateSetAndCache("zone-a", func(sts *v1.StatefulSet) {
		earlier, _ := readHealthZone(sts)
		earlier.StartedAt = zone.StartedAt.Add(time.Hour)
		data, err := json.Marshal(earlier)
		require.NoError(t, err)
		sts.Annotations[healthZoneBaselineAnnotation] = string(data)
	})
	f.syncSets()
	f.setPod(f.sets[1], testLastRevisionHash)
	restarted := &controllerHealthGate{decision: healthcheck.Decision{ShouldPause: true}}
	f.SetHealthCheck(restarted, nil)
	require.NoError(t, f.reconcile(context.Background()))
	require.Len(t, restarted.requests, 1)
	req := restarted.requests[0]
	require.Equal(t, "zone-c", req.TargetName)
	require.Equal(t, zone.StartedAt, req.BaselineTime)
	require.Equal(t, "zone-b-0", req.StablePods[0].Name)
	b = f.statefulSet("zone-b")
	require.Equal(t, saved, b.Annotations[healthZoneBaselineAnnotation], "restart must not rewrite the baseline")
}

func TestStatefulSetHealthCopiedBaselineRejectedOnRecreation(t *testing.T) {
	f := healthControllerFixture(t)
	f.updateSetAndCache("zone-b", func(sts *v1.StatefulSet) {
		withReplicas(2, 2)(sts)
		sts.Annotations[config.RolloutMaxUnavailableAnnotationKey] = "1"
	})
	f.addSecondPod("zone-b", testPrevRevisionHash)
	f.completeFirstZone()
	f.gate.decision.ShouldPause = false
	require.NoError(t, f.reconcile(context.Background()))
	old := f.rollout().Zones[f.sets[1].UID]
	// Recreate B while deliberately copying its annotations. The desired hash
	// and name remain the same; only object identity and its pods change.
	recreated := f.updateSetAndCache("zone-b", func(sts *v1.StatefulSet) { sts.UID = "new-zone-b" })
	f.setPod(recreated, testPrevRevisionHash)
	pod := f.pod("zone-b-0")
	pod.UID = "new-zone-b-pod-0"
	f.writePod(pod)
	require.NoError(t, f.podsInformer.GetIndexer().Update(pod))
	second := f.pod("zone-b-1")
	second.UID = "new-zone-b-pod-1"
	second.OwnerReferences[0].UID = recreated.UID
	f.writePod(second)
	require.NoError(t, f.podsInformer.GetIndexer().Update(second))
	f.syncSets()
	restarted := &controllerHealthGate{decision: healthcheck.Decision{ShouldPause: true}}
	f.SetHealthCheck(restarted, nil)
	require.Empty(t, f.deletedPodsAfterReconcile(), "copied approval must not authorize the recreated workload")
	state := f.rollout()
	require.True(t, state.Zones[recreated.UID].StartedAt.IsZero())
	require.NotContains(t, state.Zones, recreated.UID)
	_, valid := readHealthZone(recreated)
	require.False(t, valid, "copied local baseline must be rejected")
	f.syncSets()
	restarted.decision.ShouldPause = false
	require.NoError(t, f.reconcile(context.Background()))
	fresh := f.rollout().Zones[recreated.UID]
	require.Equal(t, recreated.UID, fresh.WorkloadUID)
	require.True(t, fresh.StartedAt.After(old.StartedAt))
	require.Equal(t, int32(2), fresh.Replicas)
}

func TestStatefulSetHealthMissingOwnedBaselineNeverRecaptured(t *testing.T) {
	f := healthControllerFixture(t)
	f.updateSetAndCache("zone-a", func(sts *v1.StatefulSet) {
		withReplicas(2, 2)(sts)
		sts.Annotations[config.RolloutMaxUnavailableAnnotationKey] = "1"
	})
	f.addSecondPod("zone-a", testPrevRevisionHash)
	f.completeFirstZone()
	f.updateSetAndCache("zone-a", func(sts *v1.StatefulSet) { delete(sts.Annotations, healthZoneBaselineAnnotation) })
	f.SetHealthCheck(&controllerHealthGate{decision: f.gate.decision}, nil)
	f.client.ClearActions()
	require.NoError(t, f.reconcile(context.Background()))
	require.Empty(t, f.deletedPods())
	require.Empty(t, f.rollout().Zones)
}

func TestStatefulSetHealthRefreshUsesWorkloadSelectors(t *testing.T) {
	f := healthControllerFixture(t)
	f.client.PrependReactor("list", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
		selector := action.(ktesting.ListAction).GetListRestrictions().Labels
		require.False(t, selector.Empty(), "health refresh must not list the entire namespace")
		return false, nil, nil
	})
	baseline, err := f.prepareHealthRollout(context.Background(), f.sets[0].Labels[config.RolloutGroupLabelKey], f.sets)
	require.NoError(t, err)
	require.NotNil(t, baseline)
	var pods []*corev1.Pod
	for _, sts := range f.sets {
		population, err := f.healthPods(sts)
		require.NoError(t, err)
		pods = append(pods, population...)
	}
	fresh, err := f.healthInputsUnchanged(context.Background(), f.sets, pods)
	require.NoError(t, err)
	require.True(t, fresh)
}

func TestStatefulSetFirstZoneValidatesBindingBeforeDeletion(t *testing.T) {
	f := healthControllerFixture(t)
	provider := &healthProvider{ready: true}
	q := &healthQuerier{}
	f.gate.delegate = healthcheck.NewGate(provider, healthcheck.NewEvaluator(func(string) (healthcheck.Querier, error) { return q, nil }, nil, log.NewNopLogger()), nil, nil, log.NewNopLogger())
	require.Empty(t, f.deletedPodsAfterReconcile(), "a missing explicit policy blocks even the first zone")
	f.syncSets()
	provider.cfg = &healthcheck.Config{Name: "health", Namespace: testNamespace, Selector: labels.Everything(), Checks: []healthcheck.Check{{Name: "errors"}}}
	require.Equal(t, []string{"zone-a-0"}, f.deletedPodsAfterReconcile())
	require.Zero(t, q.calls, "first zone validates the binding without a historical query")
}

func TestStatefulSetPausedDecisionDoesNotRefreshLivePods(t *testing.T) {
	f := blockedHealthTransition(t)
	f.syncSets()
	f.client.PrependReactor("list", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("unexpected live refresh on a paused decision")
	})
	require.Empty(t, f.deletedPodsAfterReconcile())
}

func TestStatefulSetUnrelatedMetadataDoesNotDiscardApproval(t *testing.T) {
	f := blockedHealthTransition(t)
	f.syncSets()
	f.gate.decision.ShouldPause = false
	f.gate.onEvaluate = func() {
		sts := f.statefulSet("zone-b")
		sts.Annotations["example.com/note"] = "changed while querying"
		f.writeSet(sts)
	}
	require.Equal(t, []string{"zone-b-0"}, f.deletedPodsAfterReconcile())
}
