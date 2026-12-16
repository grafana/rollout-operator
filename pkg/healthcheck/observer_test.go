package healthcheck

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic/fake"
	k8testing "k8s.io/client-go/testing"
	k8cache "k8s.io/client-go/tools/cache"
)

var healthGVR = schema.GroupVersionResource{Group: RolloutHealthChecksSpecGroup, Version: RolloutHealthChecksVersion, Resource: RolloutHealthChecksPlural}

func observedPolicy() *unstructured.Unstructured {
	obj := mockHealthCheckUnstructured(map[string]interface{}{
		"selector":      map[string]interface{}{"matchLabels": map[string]interface{}{"rollout-group": "ingester"}},
		"prometheusURL": "http://prometheus",
		"checks":        []interface{}{map[string]interface{}{"name": "errors", "query": `sum(rate(errors{${targetMatchers}}[${range}]))`, "successQuery": `${current} < bool ${baseline}`}},
	})
	obj.SetUID("policy-1")
	obj.SetNamespace("ns")
	return obj
}
func TestObserverLifecycleAndUpdates(t *testing.T) {
	obj := observedPolicy()
	client := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{healthGVR: RolloutHealthCheckKind + "List"}, obj)
	m := NewMetrics(prometheus.NewRegistry())
	o := NewObserver(client, "ns", log.NewNopLogger(), m)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer o.Stop()
	require.NoError(t, o.Start(ctx))
	require.True(t, o.Ready())
	require.NotNil(t, observedConfig(o, obj.GetName()))
	require.Equal(t, 1.0, testutil.ToFloat64(m.ObserverReady))
	updated := obj.DeepCopy()
	updated.SetGeneration(2)
	require.NoError(t, unstructured.SetNestedField(updated.Object, "https://prometheus", "spec", "prometheusURL"))
	_, err := client.Resource(healthGVR).Namespace("ns").Update(ctx, updated, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { c := observedConfig(o, obj.GetName()); return c != nil && c.Generation == 2 }, time.Second, time.Millisecond)
	invalid := updated.DeepCopy()
	invalid.SetGeneration(3)
	unstructured.RemoveNestedField(invalid.Object, "spec", "prometheusURL")
	_, err = client.Resource(healthGVR).Namespace("ns").Update(ctx, invalid, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return observedConfig(o, obj.GetName()) == nil }, time.Second, time.Millisecond)
	_, validationErr := o.Lookup(obj.GetName())
	require.Error(t, validationErr)
	corrected := updated.DeepCopy()
	corrected.SetGeneration(4)
	_, err = client.Resource(healthGVR).Namespace("ns").Update(ctx, corrected, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		cfg, err := o.Lookup(obj.GetName())
		return err == nil && cfg != nil && cfg.Generation == 4
	}, time.Second, time.Millisecond)
	require.NoError(t, client.Resource(healthGVR).Namespace("ns").Delete(ctx, obj.GetName(), metav1.DeleteOptions{}))
	recreated := obj.DeepCopy()
	recreated.SetUID("policy-2")
	_, err = client.Resource(healthGVR).Namespace("ns").Create(ctx, recreated, metav1.CreateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { c := observedConfig(o, obj.GetName()); return c != nil && c.UID == "policy-2" }, time.Second, time.Millisecond)
	o.onDeleted(k8cache.DeletedFinalStateUnknown{Obj: obj})
	require.Equal(t, "policy-2", observedConfig(o, obj.GetName()).UID)
	o.onDeleted(k8cache.DeletedFinalStateUnknown{Obj: recreated})
	require.Nil(t, observedConfig(o, obj.GetName()))
	o.Stop()
	o.Stop()
	require.False(t, o.Ready())
	require.Zero(t, testutil.ToFloat64(m.ObserverReady))
}
func TestCacheRecreatedPolicyAndOldEvents(t *testing.T) {
	c := newConfigCache()
	old := &Config{Name: "hc", UID: "old", Generation: 10}
	_, _ = c.addOrUpdate(old)
	fresh := &Config{Name: "hc", UID: "new", Generation: 1}
	updated, _ := c.addOrUpdate(fresh)
	require.True(t, updated)
	deleted, _ := c.delete("old", 10, "hc")
	require.False(t, deleted)
	require.Same(t, fresh, cachedPolicy(c, "hc"))
	updated, _ = c.addOrUpdate(&Config{Name: "hc", UID: "new", Generation: 0})
	require.False(t, updated)
}
func TestObserverCancellationAndWatchReadiness(t *testing.T) {
	client := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{healthGVR: RolloutHealthCheckKind + "List"})
	o := NewObserver(client, "ns", log.NewNopLogger(), nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.Error(t, o.Start(ctx))
	require.False(t, o.Ready())
	o.Stop()
	o = NewObserver(client, "ns", log.NewNopLogger(), nil)
	o.initialized.Store(true)
	o.watchHealthy.Store(true)
	o.refreshReady()
	require.True(t, o.Ready())
	o.watchHealthy.Store(false)
	o.refreshReady()
	require.False(t, o.Ready())
	o.Stop()
	o.watchHealthy.Store(true)
	o.refreshReady()
	require.False(t, o.Ready())
}

func observedConfig(o *Observer, name string) *Config  { cfg, _ := o.Lookup(name); return cfg }
func cachedPolicy(c *configCache, name string) *Config { cfg, _ := c.Lookup(name); return cfg }

// Exercise real informer retries and watch events, rather than setting readiness flags.
func TestObserverWatchFailureAndRecovery(t *testing.T) {
	obj := observedPolicy()
	client := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{healthGVR: RolloutHealthCheckKind + "List"}, obj)
	first, recovered := watch.NewRaceFreeFake(), watch.NewRaceFreeFake()
	defer first.Stop()
	defer recovered.Stop()
	var attempts atomic.Int32
	var allowRecovery atomic.Bool
	client.PrependWatchReactor("*", func(k8testing.Action) (bool, watch.Interface, error) {
		n := attempts.Add(1)
		if n == 1 {
			return true, first, nil
		}
		if !allowRecovery.Load() {
			return true, nil, errors.New("watch unavailable")
		}
		return true, recovered, nil
	})
	m := NewMetrics(prometheus.NewRegistry())
	o := NewObserver(client, "ns", log.NewNopLogger(), m)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	defer o.Stop()
	require.NoError(t, o.Start(ctx))
	require.True(t, o.Ready())
	first.Error(&metav1.Status{Status: metav1.StatusFailure, Reason: metav1.StatusReasonInternalError, Code: 500, Message: "watch disconnected"})
	require.Eventually(t, func() bool { return !o.Ready() }, 5*time.Second, time.Millisecond)
	require.Zero(t, testutil.ToFloat64(m.ObserverReady))
	require.Eventually(t, func() bool { return attempts.Load() > 1 }, 5*time.Second, time.Millisecond)
	require.False(t, o.Ready(), "failed reconnection must not restore readiness")
	allowRecovery.Store(true)
	require.Eventually(t, o.Ready, 10*time.Second, time.Millisecond)
	updated := obj.DeepCopy()
	updated.SetGeneration(2)
	recovered.Modify(updated)
	require.Eventually(t, func() bool {
		cfg, err := o.Lookup(obj.GetName())
		return err == nil && cfg != nil && cfg.Generation == 2
	}, time.Second, time.Millisecond)
	recovered.Delete(updated)
	require.Eventually(t, func() bool {
		cfg, err := o.Lookup(obj.GetName())
		return err == nil && cfg == nil
	}, time.Second, time.Millisecond)
	cancel()
	require.Eventually(t, func() bool { return !o.Ready() }, time.Second, time.Millisecond)
	require.Zero(t, testutil.ToFloat64(m.ObserverReady))
}
