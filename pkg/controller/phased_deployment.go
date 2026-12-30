package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/prometheus/client_golang/prometheus"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"

	"github.com/grafana/rollout-operator/pkg/config"
	"github.com/grafana/rollout-operator/pkg/healthcheck"
	"github.com/grafana/rollout-operator/pkg/phased"
)

// PhasedDeploymentController releases whole Deployment zones in dependency order.
// Admission holds new revisions before the native Deployment controller sees them.
// Health-bound zones also capture history and gate successors through the shared engine.
type PhasedDeploymentController struct {
	client         kubernetes.Interface
	namespace      string
	interval       time.Duration
	logger         log.Logger
	recorder       record.EventRecorder
	now            func() time.Time
	factory        informers.SharedInformerFactory
	informer       cache.SharedIndexInformer
	wake           chan struct{}
	phase          *prometheus.GaugeVec
	bypass         *prometheus.GaugeVec
	transitions    *prometheus.CounterVec
	reg            prometheus.Registerer
	reported       map[string]string
	healthGate     HealthGate
	healthRequests map[string]healthcheck.Request
	healthDeadline time.Time
}

func NewPhasedDeploymentController(client kubernetes.Interface, namespace string, interval time.Duration, reg prometheus.Registerer, recorder record.EventRecorder, logger log.Logger) *PhasedDeploymentController {
	factory := informers.NewSharedInformerFactoryWithOptions(client, 0, informers.WithNamespace(namespace), informers.WithTweakListOptions(func(options *metav1.ListOptions) {
		options.LabelSelector = config.RolloutPhasedLabelKey + "=" + config.RolloutPhasedLabelValue
	}))
	c := &PhasedDeploymentController{
		client: client, namespace: namespace, interval: interval, reg: reg, recorder: recorder, logger: logger, now: time.Now,
		factory: factory, informer: factory.Apps().V1().Deployments().Informer(), wake: make(chan struct{}, 1), reported: map[string]string{}, healthRequests: map[string]healthcheck.Request{},
		phase:       prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "rollout_operator_phased_deployment_phase", Help: "Current Deployment rollout phase (1 for the active phase)."}, []string{"deployment", "phase"}),
		bypass:      prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "rollout_operator_phased_deployment_bypass_active", Help: "Whether new revisions can currently bypass predecessor readiness."}, []string{"deployment"}),
		transitions: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "rollout_operator_phased_deployment_transitions_total", Help: "Observed rollout phase transitions, including observations after controller restart."}, []string{"phase"}),
	}
	reg.MustRegister(c.phase, c.bypass, c.transitions)
	return c
}

// Start waits for the watch's initial sync. All API calls and watches are bound
// to the leader's context. The returned stop function waits for shutdown.
func (c *PhasedDeploymentController) Start(ctx context.Context) (func(), error) {
	ctx, cancel := context.WithCancel(ctx)
	_, err := c.informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(interface{}) { c.enqueue() }, UpdateFunc: func(interface{}, interface{}) { c.enqueue() }, DeleteFunc: func(interface{}) { c.enqueue() },
	})
	if err != nil {
		cancel()
		c.unregister()
		return nil, err
	}
	c.factory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), c.informer.HasSynced) {
		cancel()
		c.factory.Shutdown()
		c.unregister()
		return nil, fmt.Errorf("deployment watch failed to sync: %w", ctx.Err())
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		timer := time.NewTimer(0)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-c.wake:
			case <-timer.C:
			}
			if err := c.reconcile(ctx); err != nil && ctx.Err() == nil {
				level.Warn(c.logger).Log("msg", "phased Deployment reconciliation failed", "err", err)
			}
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(c.nextReconcileDelay())
		}
	}()
	return func() { cancel(); <-done; c.factory.Shutdown(); c.unregister() }, nil
}

func (c *PhasedDeploymentController) unregister() {
	for name := range c.healthRequests {
		c.forgetHealth(name)
	}
	c.reg.Unregister(c.phase)
	c.reg.Unregister(c.bypass)
	c.reg.Unregister(c.transitions)
}
func (c *PhasedDeploymentController) enqueue() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *PhasedDeploymentController) reconcile(ctx context.Context) error {
	c.healthDeadline = time.Time{}
	list, err := c.client.AppsV1().Deployments(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: config.RolloutPhasedLabelKey + "=" + config.RolloutPhasedLabelValue})
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	var errs []error
	for i := range list.Items {
		d := &list.Items[i]
		if !phased.IsOptedIn(d) || d.DeletionTimestamp != nil {
			continue
		}
		seen[d.Name] = true
		if _, ok := c.reported[d.Name]; !ok {
			c.reported[d.Name] = ""
		}
		// Use a fresh namespace snapshot for each candidate; never promote from an
		// informer cache or from an earlier candidate's pre-patch snapshot.
		if err := c.reconcileDeployment(ctx, d.Name); err != nil {
			errs = append(errs, fmt.Errorf("deployment %s: %w", d.Name, err))
		}
	}
	for name := range c.reported {
		if !seen[name] {
			c.forgetHealth(name)
			delete(c.reported, name)
			c.phase.DeletePartialMatch(prometheus.Labels{"deployment": name})
			c.bypass.DeleteLabelValues(name)
		}
	}
	return errors.Join(errs...)
}

func (c *PhasedDeploymentController) reconcileDeployment(ctx context.Context, name string) error {
	list, err := c.client.AppsV1().Deployments(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: config.RolloutPhasedLabelKey + "=" + config.RolloutPhasedLabelValue})
	if err != nil {
		return err
	}
	byName := map[string]*appsv1.Deployment{}
	for i := range list.Items {
		d := &list.Items[i]
		byName[d.Name] = d
	}
	d := byName[name]
	if !phased.IsOptedIn(d) || d.DeletionTimestamp != nil {
		c.forgetHealth(name)
		return nil
	}
	active := phased.BypassActive(d, c.now())
	c.bypass.WithLabelValues(name).Set(0)
	if active {
		c.bypass.WithLabelValues(name).Set(1)
	}
	gate, err := phased.GateID(d)
	if err != nil {
		c.forgetHealth(name)
		c.report(d, "invalid", err.Error())
		return nil
	}
	deps, _ := phased.Predecessor(d)
	if deps == "" && !phased.HasHealthBinding(d) {
		c.forgetHealth(name)
		c.reportProgress(d)
		return nil
	}
	phase := d.Annotations[config.RolloutDependencyPhaseAnnotationKey]
	current := d.Annotations[config.RolloutDependencyGateAnnotationKey] == gate
	// Completion authorizes this identity to finish, even after bypass expiry or
	// subsequent predecessor degradation. A new identity must pass a new gate.
	if current && phase == config.RolloutDependencyPhaseComplete {
		c.forgetHealth(name)
		if active {
			c.report(d, "bypassed", "Current revision is authorized while the rollout bypass is active")
		} else {
			c.reportProgress(d)
		}
		return nil
	}
	if !current || phase != config.RolloutDependencyPhaseWaiting || !d.Spec.Paused {
		c.forgetHealth(name)
		hadPaused := d.Spec.Paused
		if phase == config.RolloutDependencyPhaseWaiting && d.Annotations[config.RolloutDependencyGateAnnotationKey] != "" {
			hadPaused = d.Annotations[config.RolloutHadPausedAnnotationKey] == "true"
		}
		_, err := c.patch(ctx, d, gate, config.RolloutDependencyPhaseWaiting, true, hadPaused)
		return err
	}
	if !active {
		if err := phased.ValidateChain(d, byName); err != nil {
			c.forgetHealth(name)
			c.report(d, "invalid", err.Error())
			return nil
		}
		if deps != "" && !phased.DependencyReady(byName[deps], phased.Revision(d)) {
			c.forgetHealth(name)
			c.report(d, "waiting", "Waiting for predecessor "+deps+" to finish the shared revision")
			return nil
		}
	}
	if !active {
		// Evaluate only the predecessor against its own history.
		ok, err := c.checkDeploymentHealth(ctx, d, deps, byName)
		if err != nil || !ok {
			return err
		}
		if phased.HasHealthBinding(d) {
			// Capture only at actual release, after predecessor approval. A
			// manually paused zone must wait until its pause intent is cleared.
			if d.Annotations[config.RolloutHadPausedAnnotationKey] == "true" {
				c.report(d, "paused", "Deployment remains manually paused")
				return nil
			}
			captured, err := c.captureDeploymentBaseline(ctx, d, gate)
			if err != nil {
				return err
			}
			if !captured {
				return nil
			}
		}
	}
	if err := c.revalidateDeployments(ctx, byName, []string{d.Name, deps}); err != nil {
		c.forgetHealth(name)
		return err
	}
	// The API snapshot is consistent, but this is not a transaction with the
	// predecessors. The target resourceVersion/UID prevents authorizing a changed
	// target, including concurrent manual pauses, new revisions and recreation.
	result, err := c.patch(ctx, d, gate, config.RolloutDependencyPhaseComplete, d.Annotations[config.RolloutHadPausedAnnotationKey] == "true", d.Annotations[config.RolloutHadPausedAnnotationKey] == "true")
	if err != nil {
		c.forgetHealth(name)
		return err
	}
	if result.Annotations[config.RolloutDependencyGateAnnotationKey] != gate || result.Annotations[config.RolloutDependencyPhaseAnnotationKey] != config.RolloutDependencyPhaseComplete {
		c.forgetHealth(name)
		return fmt.Errorf("admission did not persist gate completion")
	}
	c.forgetHealth(name)
	if active {
		c.report(result, "bypassed", "Current revision is authorized while the rollout bypass is active")
	} else {
		c.report(result, "released", "Predecessors finished the shared revision; zone authorized to roll")
	}
	return nil
}

func (c *PhasedDeploymentController) patch(ctx context.Context, d *appsv1.Deployment, gate, phase string, paused, hadPaused bool) (*appsv1.Deployment, error) {
	patch, err := json.Marshal(map[string]interface{}{
		"metadata": map[string]interface{}{"uid": d.UID, "resourceVersion": d.ResourceVersion, "annotations": map[string]string{
			config.RolloutDependencyGateAnnotationKey: gate, config.RolloutDependencyPhaseAnnotationKey: phase, config.RolloutHadPausedAnnotationKey: strconv.FormatBool(hadPaused),
		}}, "spec": map[string]bool{"paused": paused},
	})
	if err != nil {
		return nil, err
	}
	return c.client.AppsV1().Deployments(c.namespace).Patch(ctx, d.Name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: "rollout-operator"})
}

func (c *PhasedDeploymentController) reportProgress(d *appsv1.Deployment) {
	switch {
	case d.Spec.Paused:
		c.report(d, "paused", "Deployment remains manually paused")
	case phased.IsFullyRolledOut(d):
		c.report(d, "ready", "Deployment has finished the shared revision")
	default:
		c.report(d, "rolling", "Deployment is rolling out the shared revision")
	}
}
func (c *PhasedDeploymentController) report(d *appsv1.Deployment, phase, message string) {
	gate, _ := phased.GateID(d)
	key := string(d.UID) + "/" + gate + "/" + phase + "/" + message
	if c.reported[d.Name] == key {
		return
	}
	c.reported[d.Name] = key
	c.phase.DeletePartialMatch(prometheus.Labels{"deployment": d.Name})
	c.phase.WithLabelValues(d.Name, phase).Set(1)
	c.transitions.WithLabelValues(phase).Inc()
	if c.recorder != nil {
		kind := corev1.EventTypeNormal
		if phase == "invalid" || phase == "bypassed" {
			kind = corev1.EventTypeWarning
		}
		c.recorder.Event(d, kind, "RolloutPhase", message)
	}
	level.Info(c.logger).Log("msg", message, "deployment", d.Name, "phase", phase)
}
