package healthcheck

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	k8cache "k8s.io/client-go/tools/cache"
)

const informerSyncInterval = 5 * time.Minute

// Observer watches RolloutHealthCheck objects and keeps an in-memory cache.
type Observer struct {
	namespace    string
	informer     k8cache.SharedIndexInformer
	cache        *configCache
	metrics      *Metrics
	logger       log.Logger
	stopCh       chan struct{}
	stopOnce     sync.Once
	ready        atomic.Bool
	initialized  atomic.Bool
	watchHealthy atomic.Bool
	stopped      atomic.Bool
	readinessMu  sync.Mutex
}

// NewObserver creates a namespace-scoped observer for RolloutHealthCheck resources.
func NewObserver(dyn dynamic.Interface, namespace string, logger log.Logger, metrics *Metrics) *Observer {
	gvr := schema.GroupVersionResource{
		Group:    RolloutHealthChecksSpecGroup,
		Version:  RolloutHealthChecksVersion,
		Resource: RolloutHealthChecksPlural,
	}
	o := &Observer{namespace: namespace, cache: newConfigCache(), metrics: metrics, logger: logger, stopCh: make(chan struct{})}
	resource := dyn.Resource(gvr).Namespace(namespace)
	o.informer = k8cache.NewSharedIndexInformer(k8cache.ToListWatcherWithWatchListSemantics(&k8cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, opts metav1.ListOptions) (runtime.Object, error) {
			return resource.List(ctx, opts)
		},
		WatchFuncWithContext: func(ctx context.Context, opts metav1.ListOptions) (watch.Interface, error) {
			w, err := resource.Watch(ctx, opts)
			o.watchHealthy.Store(err == nil)
			o.refreshReady()
			return w, err
		},
	}, dyn), &unstructured.Unstructured{}, informerSyncInterval, k8cache.Indexers{k8cache.NamespaceIndex: k8cache.MetaNamespaceIndexFunc})
	return o
}

// Start begins watching and blocks until the informer cache has synced.
func (o *Observer) Start(ctx context.Context) error {
	if o.namespace == "" {
		return errors.New("health-check observer requires a namespace")
	}
	go func() {
		select {
		case <-ctx.Done():
			o.Stop()
		case <-o.stopCh:
		}
	}()
	handler, err := o.informer.AddEventHandler(k8cache.ResourceEventHandlerFuncs{
		AddFunc:    o.onAdded,
		UpdateFunc: o.onUpdated,
		DeleteFunc: o.onDeleted,
	})
	if err != nil {
		o.Stop()
		return err
	}

	if err := o.informer.SetWatchErrorHandler(func(_ *k8cache.Reflector, err error) {
		o.watchHealthy.Store(false)
		o.refreshReady()
		level.Warn(o.logger).Log("msg", "health-check watch failed", "err", err)
	}); err != nil {
		o.Stop()
		return err
	}
	go o.informer.Run(o.stopCh)

	level.Info(o.logger).Log("msg", "rollout health check informer caches are syncing")
	if ok := k8cache.WaitForCacheSync(o.stopCh, handler.HasSynced); !ok {
		return errors.New("rollout health check informer caches failed to sync")
	}
	o.initialized.Store(true)
	o.refreshReady()
	select {
	case <-o.stopCh:
		return errors.New("health-check observer stopped during synchronization")
	default:
	}
	level.Info(o.logger).Log("msg", "rollout health check informer caches have synced")
	return nil
}

// Stop stops the informer.
func (o *Observer) Stop() {
	o.stopOnce.Do(func() { close(o.stopCh) })
	o.stopped.Store(true)
	o.refreshReady()
}

// Lookup distinguishes absent policies from invalid policies. Returned configs
// are immutable and scoped to this observer's namespace.
func (o *Observer) Lookup(name string) (*Config, error) {
	return o.cache.Lookup(name)
}

func (o *Observer) addOrUpdate(obj *unstructured.Unstructured) {
	updated, generation, err := o.cache.addOrUpdateRaw(obj)
	if !updated && generation == obj.GetGeneration() {
		// An informer resync sends the same generation again. This is not a change.
		level.Debug(o.logger).Log("msg", "rollout health check configuration unchanged", "name", obj.GetName(), "generation", generation)
		return
	}
	if err != nil && updated {
		level.Error(o.logger).Log("msg", "rollout health check configuration error", "name", obj.GetName(), "err", err)
		// The cache retains the validation error; consumers must pause, not use stale rules.
		if o.metrics != nil {
			o.metrics.ConfigurationsObserved.WithLabelValues("invalid").Inc()
		}
		return
	}
	if updated {
		level.Info(o.logger).Log("msg", "rollout health check configuration updated", "name", obj.GetName(), "generation", generation)
		if o.metrics != nil {
			o.metrics.ConfigurationsObserved.WithLabelValues("updated").Inc()
		}
		return
	}
	level.Info(o.logger).Log("msg", "rollout health check configuration update ignored", "name", obj.GetName(), "generation", generation, "ignored-generation", obj.GetGeneration())
	if o.metrics != nil {
		o.metrics.ConfigurationsObserved.WithLabelValues("ignored").Inc()
	}
}

func (o *Observer) onAdded(obj interface{}) {
	unstructuredObj, ok := obj.(*unstructured.Unstructured)
	if !ok {
		if o.metrics != nil {
			o.metrics.ConfigurationsObserved.WithLabelValues("ignored").Inc()
		}
		level.Warn(o.logger).Log("msg", "unexpected object passed through health check informer", "type", reflect.TypeOf(obj))
		return
	}
	o.addOrUpdate(unstructuredObj)
}

func (o *Observer) onUpdated(old, new interface{}) {
	_, oldOK := old.(*unstructured.Unstructured)
	newCfg, newOK := new.(*unstructured.Unstructured)
	if !oldOK || !newOK {
		if o.metrics != nil {
			o.metrics.ConfigurationsObserved.WithLabelValues("ignored").Inc()
		}
		level.Warn(o.logger).Log("msg", "unexpected object passed through health check informer", "old_type", reflect.TypeOf(old), "new_type", reflect.TypeOf(new))
		return
	}
	o.addOrUpdate(newCfg)
}

func (o *Observer) onDeleted(obj interface{}) {
	if tombstone, ok := obj.(k8cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	oldCfg, ok := obj.(*unstructured.Unstructured)
	if !ok {
		if o.metrics != nil {
			o.metrics.ConfigurationsObserved.WithLabelValues("ignored").Inc()
		}
		level.Warn(o.logger).Log("msg", "unexpected object passed through health check informer", "type", reflect.TypeOf(obj))
		return
	}
	success, generation := o.cache.delete(string(oldCfg.GetUID()), oldCfg.GetGeneration(), oldCfg.GetName())
	if success {
		if o.metrics != nil {
			o.metrics.ConfigurationsObserved.WithLabelValues("deleted").Inc()
		}
		level.Info(o.logger).Log("msg", "rollout health check configuration deleted", "name", oldCfg.GetName(), "generation", generation)
		return
	}
	if o.metrics != nil {
		o.metrics.ConfigurationsObserved.WithLabelValues("delete-ignored").Inc()
	}
	level.Info(o.logger).Log("msg", "rollout health check configuration delete ignored", "name", oldCfg.GetName(), "generation", generation, "ignored-generation", oldCfg.GetGeneration())
}

// Ready reports whether initial handlers have synchronized and the resource watch is healthy.
func (o *Observer) Ready() bool { return o.ready.Load() }

func (o *Observer) refreshReady() {
	o.readinessMu.Lock()
	defer o.readinessMu.Unlock()
	ready := o.initialized.Load() && o.watchHealthy.Load() && !o.stopped.Load()
	o.ready.Store(ready)
	if o.metrics != nil {
		value := 0.0
		if ready {
			value = 1
		}
		o.metrics.ObserverReady.Set(value)
	}
}
