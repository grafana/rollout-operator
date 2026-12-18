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
	g.forgotten = append(g.forgotten, req)
	if g.delegate != nil {
		g.delegate.Forget(req)
	}
}

func healthControllerFixture(t *testing.T) (*RolloutController, *fake.Clientset, *controllerHealthGate, []*v1.StatefulSet) {
	t.Helper()
	client := fake.NewClientset()
	c := NewRolloutController(client, nil, nil, nil, nil, testClusterDomain, testNamespace, NewPodInformerFactory(client, testNamespace), nil, time.Hour, prometheus.NewRegistry(), log.NewNopLogger(), &mockEvictionController{})
	t.Cleanup(c.Stop)
	gate := &controllerHealthGate{decision: healthcheck.Decision{ShouldPause: true, RequeueAfter: time.Second}}
	c.SetHealthCheck(gate, nil)
	var sets []*v1.StatefulSet
	for _, name := range []string{"zone-a", "zone-b", "zone-c"} {
		sts := mockStatefulSet(name, withReplicas(1, 1), withPrevRevision(), withAnnotations(map[string]string{config.RolloutHealthCheckAnnotationKey: "health"}))
		sts.UID = types.UID(name)
		sts.Generation, sts.Status.ObservedGeneration = 2, 2
		sts.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"name": name}}
		require.NoError(t, client.Tracker().Add(sts.DeepCopy()))
		require.NoError(t, c.statefulSetsInformer.GetIndexer().Add(sts.DeepCopy()))
		sets = append(sets, sts)
		setHealthPod(t, c, client, sts, testPrevRevisionHash)
	}
	return c, client, gate, sets
}
func setHealthPod(t *testing.T, c *RolloutController, client *fake.Clientset, sts *v1.StatefulSet, revision string) {
	t.Helper()
	pod := mockStatefulSetPod(sts.Name+"-0", revision)
	pod.UID = types.UID(pod.Name + "/" + revision)
	controller := true
	pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: sts.Name, UID: sts.UID, Controller: &controller}}
	require.NoError(t, c.podsInformer.GetIndexer().Update(pod))
	resource := corev1.SchemeGroupVersion.WithResource("pods")
	_ = client.Tracker().Delete(resource, pod.Namespace, pod.Name)
	require.NoError(t, client.Tracker().Add(pod.DeepCopy()))
}
func syncHealthSets(t *testing.T, c *RolloutController, client *fake.Clientset) {
	t.Helper()
	sets, err := client.AppsV1().StatefulSets(testNamespace).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	for i := range sets.Items {
		require.NoError(t, c.statefulSetsInformer.GetIndexer().Update(sets.Items[i].DeepCopy()))
	}
}
func deletedHealthPods(client *fake.Clientset) []string {
	var names []string
	for _, action := range client.Actions() {
		if action.GetVerb() == "delete" && action.GetResource().Resource == "pods" {
			names = append(names, action.(ktesting.DeleteAction).GetName())
		}
	}
	return names
}
func TestStatefulSetHealthZoneProgression(t *testing.T) {
	c, client, gate, sets := healthControllerFixture(t)
	require.NoError(t, c.reconcile(context.Background()))
	require.Equal(t, []string{"zone-a-0"}, deletedHealthPods(client))
	require.Empty(t, gate.requests, "first zone needs no candidate health evaluation")
	persisted, err := client.AppsV1().StatefulSets(testNamespace).Get(context.Background(), sets[0].Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, persisted.Annotations[healthRolloutAnnotation])
	// Baseline is persisted before deletion and never written to informer objects.
	cached, err := c.statefulSetLister.StatefulSets(testNamespace).Get(sets[0].Name)
	require.NoError(t, err)
	require.Empty(t, cached.Annotations[healthRolloutAnnotation])
	syncHealthSets(t, c, client)
	setHealthPod(t, c, client, sets[0], testLastRevisionHash)
	client.ClearActions()
	require.NoError(t, c.reconcile(context.Background()))
	require.Empty(t, deletedHealthPods(client))
	require.Len(t, gate.requests, 1)
	req := gate.requests[0]
	require.Equal(t, "zone-b", req.TargetName)
	require.Len(t, req.CandidatePods, 1)
	require.Len(t, req.StablePods, 2)
	require.Equal(t, "zone-a-0", req.CandidatePods[0].Name)
	require.False(t, req.BaselineTime.IsZero())
	require.WithinDuration(t, time.Now().Add(time.Second), c.healthRequeueAt, time.Second)
	syncHealthSets(t, c, client)
	gate.decision.ShouldPause = false
	require.NoError(t, c.reconcile(context.Background()))
	require.Equal(t, []string{"zone-b-0"}, deletedHealthPods(client))
	require.Equal(t, req.RolloutRevision, gate.requests[1].RolloutRevision)
	require.Equal(t, req.RolloutStep, gate.requests[1].RolloutStep)
	// Next zone has a distinct step and the preceding cached state is released.
	setHealthPod(t, c, client, sets[1], testLastRevisionHash)
	syncHealthSets(t, c, client)
	client.ClearActions()
	require.NoError(t, c.reconcile(context.Background()))
	require.Equal(t, []string{"zone-c-0"}, deletedHealthPods(client))
	require.NotEqual(t, req.RolloutStep, gate.requests[2].RolloutStep)
	require.NotEmpty(t, gate.forgotten)
	setHealthPod(t, c, client, sets[2], testLastRevisionHash)
	syncHealthSets(t, c, client)
	require.NoError(t, c.reconcile(context.Background()))
	require.Empty(t, c.healthRequests)
	persisted, err = client.AppsV1().StatefulSets(testNamespace).Get(context.Background(), sets[0].Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Empty(t, persisted.Annotations[healthRolloutAnnotation])
}

func TestStatefulSetHealthUnchangedZoneDoesNotGateFirstZone(t *testing.T) {
	c, client, gate, sets := healthControllerFixture(t)
	setHealthPod(t, c, client, sets[0], testLastRevisionHash)
	require.NoError(t, c.reconcile(context.Background()))
	require.Equal(t, []string{"zone-b-0"}, deletedHealthPods(client))
	require.Empty(t, gate.requests)
	syncHealthSets(t, c, client)
	setHealthPod(t, c, client, sets[1], testLastRevisionHash)
	require.NoError(t, c.reconcile(context.Background()))
	require.Len(t, gate.requests, 1)
	require.Len(t, gate.requests[0].CandidatePods, 1)
	require.Equal(t, "zone-b-0", gate.requests[0].CandidatePods[0].Name)
	require.Len(t, gate.requests[0].StablePods, 2, "unchanged zone belongs to the stable population")
}

func TestStatefulSetHealthBaselinePersistenceAndRollback(t *testing.T) {
	c, client, gate, sets := healthControllerFixture(t)
	require.NoError(t, c.reconcile(context.Background()))
	syncHealthSets(t, c, client)
	setHealthPod(t, c, client, sets[0], testLastRevisionHash)
	require.NoError(t, c.reconcile(context.Background()))
	original := gate.requests[0]
	syncHealthSets(t, c, client)
	// Simulate loss of all in-memory gate state on restart.
	restarted := &controllerHealthGate{decision: gate.decision}
	c.SetHealthCheck(restarted, nil)
	require.NoError(t, c.reconcile(context.Background()))
	require.Equal(t, original.BaselineTime, restarted.requests[0].BaselineTime)
	require.Equal(t, original.RolloutRevision, restarted.requests[0].RolloutRevision)
	// Roll back to an old hash with a new generation, without observing completion.
	for _, sts := range sets {
		current, err := client.AppsV1().StatefulSets(testNamespace).Get(context.Background(), sts.Name, metav1.GetOptions{})
		require.NoError(t, err)
		current.Generation++
		current.Status.ObservedGeneration = current.Generation
		current.Status.UpdateRevision = testPrevRevisionHash
		_, err = client.AppsV1().StatefulSets(testNamespace).Update(context.Background(), current, metav1.UpdateOptions{})
		require.NoError(t, err)
		setHealthPod(t, c, client, sts, testLastRevisionHash)
	}
	syncHealthSets(t, c, client)
	require.NoError(t, c.reconcile(context.Background()))
	syncHealthSets(t, c, client)
	setHealthPod(t, c, client, sets[0], testPrevRevisionHash)
	require.NoError(t, c.reconcile(context.Background()))
	require.NotEqual(t, original.RolloutRevision, restarted.requests[len(restarted.requests)-1].RolloutRevision)
	require.NotEmpty(t, restarted.forgotten)
}

func TestStatefulSetHealthBaselinePatchFailureStopsDeletion(t *testing.T) {
	c, client, _, _ := healthControllerFixture(t)
	client.PrependReactor("patch", "statefulsets", func(action ktesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("conflict") })
	require.ErrorContains(t, c.reconcile(context.Background()), "conflict")
	require.Empty(t, deletedHealthPods(client))
}

func TestStatefulSetHealthCleanup(t *testing.T) {
	for _, change := range []string{"binding removed", "workload recreated", "group removed"} {
		t.Run(change, func(t *testing.T) {
			c, client, gate, sets := healthControllerFixture(t)
			require.NoError(t, c.reconcile(context.Background()))
			syncHealthSets(t, c, client)
			setHealthPod(t, c, client, sets[0], testLastRevisionHash)
			require.NoError(t, c.reconcile(context.Background()))
			require.Len(t, c.healthRequests, 1)
			syncHealthSets(t, c, client)
			switch change {
			case "binding removed":
				sts, err := c.statefulSetLister.StatefulSets(testNamespace).Get("zone-b")
				require.NoError(t, err)
				copy := sts.DeepCopy()
				delete(copy.Annotations, config.RolloutHealthCheckAnnotationKey)
				require.NoError(t, c.statefulSetsInformer.GetIndexer().Update(copy))
			case "workload recreated":
				sts, err := c.statefulSetLister.StatefulSets(testNamespace).Get("zone-b")
				require.NoError(t, err)
				copy := sts.DeepCopy()
				copy.UID = "replacement"
				require.NoError(t, c.statefulSetsInformer.GetIndexer().Update(copy))
			case "group removed":
				for _, sts := range sets {
					require.NoError(t, c.statefulSetsInformer.GetIndexer().Delete(sts))
				}
			}
			require.NoError(t, c.reconcile(context.Background()))
			require.NotEmpty(t, gate.forgotten)
			require.Empty(t, c.healthRequests)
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
	for _, scenario := range []string{"pass", "failure then recovery", "missing policy", "invalid then recovery", "observer recovery", "selector mismatch", "unannotated", "disabled"} {
		t.Run(scenario, func(t *testing.T) {
			c, client, recording, sets := healthControllerFixture(t)
			q := &healthQuerier{pass: true}
			provider := &healthProvider{ready: true, cfg: &healthcheck.Config{
				Name: "health", Namespace: testNamespace, UID: "policy", Generation: 1, Selector: labels.SelectorFromSet(labels.Set{config.RolloutGroupLabelKey: "ingester"}), PrometheusURL: "http://prometheus",
				Checks: []healthcheck.Check{{Name: "availability", CurrentRange: time.Minute, BaselineRange: time.Minute, QueryTimeout: time.Second, Query: "sum(up{${targetMatchers}}[${range}])", SuccessQuery: "${current} > bool ${baseline}",
					FailurePolicy: healthcheck.FailurePolicy{ConsecutiveFailures: 1, ConsecutiveSuccesses: 1, ReevaluationInterval: time.Nanosecond, ExceededAction: healthcheck.ActionPause},
				}},
			}}
			recording.delegate = healthcheck.NewGate(provider, healthcheck.NewEvaluator(func(string) (healthcheck.Querier, error) { return q, nil }, nil, log.NewNopLogger()), nil, nil, log.NewNopLogger())
			if scenario == "disabled" {
				c.healthGate = nil
			}
			if scenario == "unannotated" {
				for _, sts := range sets {
					copy := sts.DeepCopy()
					delete(copy.Annotations, config.RolloutHealthCheckAnnotationKey)
					require.NoError(t, c.statefulSetsInformer.GetIndexer().Update(copy))
					_, err := client.AppsV1().StatefulSets(testNamespace).Update(context.Background(), copy, metav1.UpdateOptions{})
					require.NoError(t, err)
				}
			}
			require.NoError(t, c.reconcile(context.Background()))
			syncHealthSets(t, c, client)
			setHealthPod(t, c, client, sets[0], testLastRevisionHash)
			switch scenario {
			case "failure then recovery":
				q.pass = false
			case "missing policy":
				provider.cfg = nil
			case "invalid then recovery":
				provider.err = errors.New("invalid policy")
			case "observer recovery":
				provider.ready = false
			case "selector mismatch":
				provider.cfg.Selector = labels.Nothing()
			}
			client.ClearActions()
			require.NoError(t, c.reconcile(context.Background()))
			pauses := strings.Contains(scenario, "recovery")
			if pauses {
				require.Empty(t, deletedHealthPods(client))
				q.pass, provider.ready, provider.err = true, true, nil
				syncHealthSets(t, c, client)
				require.NoError(t, c.reconcile(context.Background()))
			}
			require.Equal(t, []string{"zone-b-0"}, deletedHealthPods(client), fmt.Sprint(scenario))
			if scenario == "missing policy" || scenario == "selector mismatch" || scenario == "unannotated" || scenario == "disabled" {
				require.Zero(t, q.calls)
			}
		})
	}
}

func TestStatefulSetHealthDeadlineWakesRun(t *testing.T) {
	c, client, gate, sets := healthControllerFixture(t)
	require.NoError(t, c.reconcile(context.Background()))
	syncHealthSets(t, c, client)
	setHealthPod(t, c, client, sets[0], testLastRevisionHash)
	gate.decision.RequeueAfter = 20 * time.Millisecond
	calls := make(chan struct{}, 10)
	gate.onEvaluate = func() { calls <- struct{}{} }
	c.enqueueReconcile()
	done := make(chan struct{})
	go func() { c.Run(); close(done) }()
	// Cancel through the controller context and close the stop channel only once,
	// via fixture cleanup, after assertions have completed.
	defer func() { c.cancelObserver(); c.enqueueReconcile(); <-done }()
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
	for _, scenario := range []string{"candidate not ready", "manual pause", "incidental replacement"} {
		t.Run(scenario, func(t *testing.T) {
			c, client, gate, sets := healthControllerFixture(t)
			require.NoError(t, c.reconcile(context.Background()))
			syncHealthSets(t, c, client)
			setHealthPod(t, c, client, sets[0], testLastRevisionHash)
			switch scenario {
			case "candidate not ready":
				pod, err := c.podLister.Pods(testNamespace).Get("zone-a-0")
				require.NoError(t, err)
				copy := pod.DeepCopy()
				withNotReady()(copy)
				require.NoError(t, c.podsInformer.GetIndexer().Update(copy))
			case "manual pause":
				// Both remaining zones are paused so neither can start or evaluate.
				for _, name := range []string{"zone-b", "zone-c"} {
					sts, err := c.statefulSetLister.StatefulSets(testNamespace).Get(name)
					require.NoError(t, err)
					copy := sts.DeepCopy()
					copy.Annotations[config.RolloutPausedAnnotationKey] = config.RolloutPausedAnnotationValue
					require.NoError(t, c.statefulSetsInformer.GetIndexer().Update(copy))
				}
			case "incidental replacement":
				// An incidental replacement must not approve the rest of the zone.
				sts, err := client.AppsV1().StatefulSets(testNamespace).Get(context.Background(), "zone-b", metav1.GetOptions{})
				require.NoError(t, err)
				withReplicas(2, 2)(sts)
				_, err = client.AppsV1().StatefulSets(testNamespace).Update(context.Background(), sts, metav1.UpdateOptions{})
				require.NoError(t, err)
				require.NoError(t, c.statefulSetsInformer.GetIndexer().Update(sts))
				pod, err := c.podLister.Pods(testNamespace).Get("zone-b-0")
				require.NoError(t, err)
				copy := pod.DeepCopy()
				copy.Name = "zone-b-1"
				copy.UID = "second-pod"
				copy.Labels[v1.ControllerRevisionHashLabelKey] = testLastRevisionHash
				require.NoError(t, c.podsInformer.GetIndexer().Add(copy))
				require.NoError(t, client.Tracker().Add(copy.DeepCopy()))
			}
			client.ClearActions()
			require.NoError(t, c.reconcile(context.Background()))
			if scenario == "incidental replacement" {
				require.Len(t, gate.requests, 1)
			} else {
				require.Empty(t, gate.requests)
			}
			require.Empty(t, deletedHealthPods(client))
		})
	}
}

func TestStatefulSetHealthPodsRequireControllerOwnership(t *testing.T) {
	c, client, _, sets := healthControllerFixture(t)
	setHealthPod(t, c, client, sets[0], testLastRevisionHash)
	pod, err := c.podLister.Pods(testNamespace).Get("zone-a-0")
	require.NoError(t, err)
	foreign := pod.DeepCopy()
	foreign.Name = "unrelated"
	foreign.OwnerReferences[0].UID = "different-workload"
	require.NoError(t, c.podsInformer.GetIndexer().Add(foreign))
	pods, err := c.healthPods(sets[0])
	require.NoError(t, err)
	require.Len(t, pods, 1)
	require.Equal(t, "zone-a-0", pods[0].Name)
}

func TestStatefulSetHealthIncrementalDesiredVersions(t *testing.T) {
	c, client, gate, sets := healthControllerFixture(t)
	// Initially only zone-a has received its new desired spec.
	for _, sts := range sets[1:] {
		copy := sts.DeepCopy()
		copy.Status.UpdateRevision = testPrevRevisionHash
		_, err := client.AppsV1().StatefulSets(testNamespace).Update(context.Background(), copy, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	syncHealthSets(t, c, client)
	require.NoError(t, c.reconcile(context.Background()))
	persisted, err := client.AppsV1().StatefulSets(testNamespace).Get(context.Background(), "zone-a", metav1.GetOptions{})
	require.NoError(t, err)
	var original healthRollout
	require.NoError(t, json.Unmarshal([]byte(persisted.Annotations[healthRolloutAnnotation]), &original))
	// The first zone finishes as the other desired versions become visible.
	setHealthPod(t, c, client, sets[0], testLastRevisionHash)
	for _, sts := range sets[1:] {
		_, err := client.AppsV1().StatefulSets(testNamespace).Update(context.Background(), sts, metav1.UpdateOptions{})
		require.NoError(t, err)
	}
	syncHealthSets(t, c, client)
	client.ClearActions()
	require.NoError(t, c.reconcile(context.Background()))
	require.Empty(t, deletedHealthPods(client))
	require.Len(t, gate.requests, 1)
	require.Equal(t, "zone-b", gate.requests[0].TargetName)
	require.Equal(t, original.StartedAt, gate.requests[0].BaselineTime)
	require.Equal(t, "zone-a-0", gate.requests[0].CandidatePods[0].Name)
}

func updateHealthSet(t *testing.T, c *RolloutController, client *fake.Clientset, name string, change func(*v1.StatefulSet)) *v1.StatefulSet {
	t.Helper()
	sts, err := client.AppsV1().StatefulSets(testNamespace).Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	change(sts)
	sts, err = client.AppsV1().StatefulSets(testNamespace).Update(context.Background(), sts, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.statefulSetsInformer.GetIndexer().Update(sts))
	return sts
}

func addSecondHealthPod(t *testing.T, c *RolloutController, client *fake.Clientset, zone, revision string) {
	t.Helper()
	original, err := c.podLister.Pods(testNamespace).Get(zone + "-0")
	require.NoError(t, err)
	pod := original.DeepCopy()
	pod.Name = zone + "-1"
	pod.UID = types.UID(pod.Name + "/" + revision)
	pod.Labels[v1.ControllerRevisionHashLabelKey] = revision
	require.NoError(t, c.podsInformer.GetIndexer().Add(pod))
	require.NoError(t, client.Tracker().Add(pod.DeepCopy()))
}

func TestStatefulSetHealthScalePreservesBlockedTransition(t *testing.T) {
	c, client, gate, sets := healthControllerFixture(t)
	require.NoError(t, c.reconcile(context.Background()))
	syncHealthSets(t, c, client)
	setHealthPod(t, c, client, sets[0], testLastRevisionHash)
	require.NoError(t, c.reconcile(context.Background()))
	require.Len(t, gate.requests, 1)
	baseline := gate.requests[0].BaselineTime
	syncHealthSets(t, c, client)
	updateHealthSet(t, c, client, "zone-a", func(sts *v1.StatefulSet) {
		withReplicas(2, 2)(sts)
		sts.Generation++
		sts.Status.ObservedGeneration = sts.Generation
	})
	addSecondHealthPod(t, c, client, "zone-a", testLastRevisionHash)
	client.ClearActions()
	require.NoError(t, c.reconcile(context.Background()))
	require.Empty(t, deletedHealthPods(client))
	require.Len(t, gate.requests, 2, "the successor still requires evaluation after scaling its candidate zone")
	require.Equal(t, "zone-b", gate.requests[1].TargetName)
	require.Len(t, gate.requests[1].CandidatePods, 2)
	require.Equal(t, baseline, gate.requests[1].BaselineTime)
}

func TestStatefulSetHealthApprovedZoneFinishesAfterRestart(t *testing.T) {
	c, client, gate, sets := healthControllerFixture(t)
	updateHealthSet(t, c, client, "zone-b", func(sts *v1.StatefulSet) {
		withReplicas(2, 2)(sts)
		sts.Annotations[config.RolloutMaxUnavailableAnnotationKey] = "1"
	})
	addSecondHealthPod(t, c, client, "zone-b", testPrevRevisionHash)
	require.NoError(t, c.reconcile(context.Background()))
	syncHealthSets(t, c, client)
	setHealthPod(t, c, client, sets[0], testLastRevisionHash)
	require.NoError(t, c.reconcile(context.Background()))
	require.Len(t, gate.requests, 1)
	require.True(t, gate.decision.ShouldPause)
	syncHealthSets(t, c, client)
	gate.decision.ShouldPause = false
	client.ClearActions()
	require.NoError(t, c.reconcile(context.Background()))
	require.Equal(t, []string{"zone-b-0"}, deletedHealthPods(client))
	syncHealthSets(t, c, client)
	setHealthPod(t, c, client, sets[1], testLastRevisionHash)
	// Lose all in-memory state. Approval must come from the persisted record.
	restarted := &controllerHealthGate{decision: healthcheck.Decision{ShouldPause: true}}
	c.SetHealthCheck(restarted, nil)
	client.ClearActions()
	require.NoError(t, c.reconcile(context.Background()))
	require.Empty(t, restarted.requests)
	require.Equal(t, []string{"zone-b-1"}, deletedHealthPods(client))
}

func TestStatefulSetHealthReplacementDoesNotAuthorizeBlockedZone(t *testing.T) {
	c, client, gate, sets := healthControllerFixture(t)
	updateHealthSet(t, c, client, "zone-b", func(sts *v1.StatefulSet) { withReplicas(2, 2)(sts) })
	addSecondHealthPod(t, c, client, "zone-b", testPrevRevisionHash)
	require.NoError(t, c.reconcile(context.Background()))
	syncHealthSets(t, c, client)
	setHealthPod(t, c, client, sets[0], testLastRevisionHash)
	require.NoError(t, c.reconcile(context.Background()))
	require.Len(t, gate.requests, 1)
	syncHealthSets(t, c, client)
	// A ready replacement at the desired revision appears while approval is denied.
	setHealthPod(t, c, client, sets[1], testLastRevisionHash)
	client.ClearActions()
	require.NoError(t, c.reconcile(context.Background()))
	require.Empty(t, deletedHealthPods(client))
	require.Len(t, gate.requests, 2)
	// Only an explicit successful evaluation may release the remaining outdated pod.
	syncHealthSets(t, c, client)
	gate.decision.ShouldPause = false
	require.NoError(t, c.reconcile(context.Background()))
	require.Equal(t, []string{"zone-b-1"}, deletedHealthPods(client))
}

func TestStatefulSetHealthDiscardsResultsWhenInputsChangeDuringQuery(t *testing.T) {
	for _, change := range []string{"binding", "pause", "revision", "candidate replacement", "candidate readiness", "group membership"} {
		t.Run(change, func(t *testing.T) {
			c, client, gate, sets := healthControllerFixture(t)
			require.NoError(t, c.reconcile(context.Background()))
			syncHealthSets(t, c, client)
			setHealthPod(t, c, client, sets[0], testLastRevisionHash)
			started, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			q := &healthQuerier{pass: true, onQuery: func() { once.Do(func() { close(started); <-release }) }}
			provider := &healthProvider{ready: true, cfg: &healthcheck.Config{
				Name: "health", Namespace: testNamespace, UID: "policy", Generation: 1, Selector: labels.SelectorFromSet(labels.Set{config.RolloutGroupLabelKey: "ingester"}), PrometheusURL: "http://prometheus",
				Checks: []healthcheck.Check{{Name: "availability", CurrentRange: time.Minute, BaselineRange: time.Minute, QueryTimeout: time.Second, Query: "sum(up{${targetMatchers}}[${range}])", SuccessQuery: "${current} > bool ${baseline}",
					FailurePolicy: healthcheck.FailurePolicy{ConsecutiveFailures: 1, ConsecutiveSuccesses: 1, ReevaluationInterval: time.Second, ExceededAction: healthcheck.ActionPause},
				}},
			}}
			gate.delegate = healthcheck.NewGate(provider, healthcheck.NewEvaluator(func(string) (healthcheck.Querier, error) { return q, nil }, nil, log.NewNopLogger()), nil, nil, log.NewNopLogger())
			client.ClearActions()
			done := make(chan error, 1)
			go func() { done <- c.reconcile(context.Background()) }()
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
				sts, err := client.AppsV1().StatefulSets(testNamespace).Get(context.Background(), "zone-b", metav1.GetOptions{})
				require.NoError(t, err)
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
				_, err = client.AppsV1().StatefulSets(testNamespace).Update(context.Background(), sts, metav1.UpdateOptions{})
				require.NoError(t, err)
			case "candidate replacement", "candidate readiness":
				pod, err := client.CoreV1().Pods(testNamespace).Get(context.Background(), "zone-a-0", metav1.GetOptions{})
				require.NoError(t, err)
				if change == "candidate replacement" {
					pod.UID = "replacement"
				} else {
					withNotReady()(pod)
				}
				_, err = client.CoreV1().Pods(testNamespace).Update(context.Background(), pod, metav1.UpdateOptions{})
				require.NoError(t, err)
			case "group membership":
				sts := sets[2].DeepCopy()
				sts.Name = "zone-d"
				sts.UID = "zone-d"
				require.NoError(t, client.Tracker().Add(sts))
			}
			close(release)
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("evaluation did not return")
			}
			require.Equal(t, 3, q.calls, "the old inputs would have passed all queries")
			require.Empty(t, deletedHealthPods(client))
			require.Empty(t, c.healthRequests, "discard stale consecutive-result state")
			require.Len(t, gate.forgotten, 1)
			require.False(t, c.healthRequeueAt.IsZero())
			anchor, err := client.AppsV1().StatefulSets(testNamespace).Get(context.Background(), "zone-a", metav1.GetOptions{})
			require.NoError(t, err)
			var baseline healthRollout
			require.NoError(t, json.Unmarshal([]byte(anchor.Annotations[healthRolloutAnnotation]), &baseline))
			require.Empty(t, baseline.Authorized[sets[1].UID], "stale result must not persist authorization")
		})
	}
}

func TestStatefulSetHealthAuthorizationInvalidatedByRollbacksAndRecreation(t *testing.T) {
	for _, change := range []string{"rollback", "recreation"} {
		t.Run(change, func(t *testing.T) {
			c, client, gate, sets := healthControllerFixture(t)
			updateHealthSet(t, c, client, "zone-b", func(sts *v1.StatefulSet) {
				withReplicas(2, 2)(sts)
				sts.Annotations[config.RolloutMaxUnavailableAnnotationKey] = "1"
			})
			addSecondHealthPod(t, c, client, "zone-b", testPrevRevisionHash)
			require.NoError(t, c.reconcile(context.Background()))
			syncHealthSets(t, c, client)
			setHealthPod(t, c, client, sets[0], testLastRevisionHash)
			gate.decision.ShouldPause = false
			require.NoError(t, c.reconcile(context.Background()))
			setHealthPod(t, c, client, sets[1], testLastRevisionHash)
			syncHealthSets(t, c, client)
			updated := updateHealthSet(t, c, client, "zone-b", func(sts *v1.StatefulSet) {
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
					pod, err := client.CoreV1().Pods(testNamespace).Get(context.Background(), name, metav1.GetOptions{})
					require.NoError(t, err)
					pod.OwnerReferences[0].UID = updated.UID
					_, err = client.CoreV1().Pods(testNamespace).Update(context.Background(), pod, metav1.UpdateOptions{})
					require.NoError(t, err)
					require.NoError(t, c.podsInformer.GetIndexer().Update(pod))
				}
			}
			gate.decision.ShouldPause = true
			priorCalls := len(gate.requests)
			client.ClearActions()
			require.NoError(t, c.reconcile(context.Background()))
			require.Empty(t, deletedHealthPods(client))
			require.Len(t, gate.requests, priorCalls+1, "a different desired version or UID needs new approval")
		})
	}
}

func TestStatefulSetHealthAuthorizationMustPersistBeforeDeletion(t *testing.T) {
	c, client, gate, sets := healthControllerFixture(t)
	require.NoError(t, c.reconcile(context.Background()))
	syncHealthSets(t, c, client)
	setHealthPod(t, c, client, sets[0], testLastRevisionHash)
	gate.decision.ShouldPause = false
	client.PrependReactor("patch", "statefulsets", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("authorization conflict")
	})
	client.ClearActions()
	require.ErrorContains(t, c.reconcile(context.Background()), "authorization conflict")
	require.Empty(t, deletedHealthPods(client))
}
