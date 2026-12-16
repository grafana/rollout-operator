package healthcheck

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"

	"github.com/grafana/rollout-operator/pkg/config"
)

const (
	eventBlocked       = "RolloutBlockedByHealthCheck"
	eventMisconfigured = "RolloutHealthCheckMisconfigured"
	eventWarn          = "RolloutHealthCheckWarn"
)

// ConfigProvider looks up a policy in one namespace. (nil, nil) means absent;
// a validation error means the policy exists but must not be evaluated.
type ConfigProvider interface {
	Lookup(name string) (*Config, error)
}

type checkProgress struct {
	consecutiveFailures  int
	consecutiveSuccesses int
	errorAttempts        int
	noDataAttempts       int
	lastEvalAt           time.Time
	lastOutcome          CheckOutcome
	lastMessage          string
	lastResult           EvaluationResult
}

// rolloutLock counts both the holder and waiters so a lock is not removed while
// another caller is about to use it. users is protected by Gate.mu.
type rolloutLock struct {
	mutex sync.Mutex
	users int
}

// Gate decides whether progression to the next rollout step should pause for health checks.
type Gate struct {
	provider  ConfigProvider
	evaluator *Evaluator
	metrics   *Metrics
	recorder  record.EventRecorder
	logger    log.Logger

	mu              sync.Mutex
	evaluationLocks map[string]*rolloutLock
	policies        map[string]string
	blocked         map[string]string
	misconfigured   map[string]string
	// progress tracks consecutive pass/fail / retry state per rolloutGroup/config/check.
	progress map[string]*checkProgress

	// Tracks rollout groups currently reported as misconfigured so the counter and
	// events are not re-emitted on every reconcile while the binding stays broken.
	misconfiguredGroups sync.Map
}

// NewGate creates a health-check gate.
func NewGate(provider ConfigProvider, evaluator *Evaluator, metrics *Metrics, recorder record.EventRecorder, logger log.Logger) *Gate {
	return &Gate{
		evaluationLocks: map[string]*rolloutLock{},
		provider:        provider,
		evaluator:       evaluator,
		metrics:         metrics,
		recorder:        recorder,
		logger:          logger,
		progress:        map[string]*checkProgress{},
		policies:        map[string]string{},
		blocked:         map[string]string{},
		misconfigured:   map[string]string{},
	}
}

// Evaluate resolves the RolloutHealthCheck annotation on the target workload and evaluates checks.
// Without an annotation, health checks are optional. Broken explicit bindings
// pause and emit misconfiguration signals.
func (g *Gate) Evaluate(ctx context.Context, req Request) Decision {
	stateKey := requestStateKey(req)
	unlock := g.lockEvaluation(stateKey)
	defer unlock()
	if ctx.Err() != nil {
		return g.interrupted(req)
	}
	checkName := strings.TrimSpace(req.TargetAnnotations[config.RolloutHealthCheckAnnotationKey])
	if checkName == "" {
		g.clearGroupProgress(stateKey)
		g.clearMisconfigured(stateKey, req.RolloutGroup)
		g.setBlocked(requestStateKey(req), req.RolloutGroup, false)
		return Decision{}
	}

	if provider, ok := g.provider.(interface{ Ready() bool }); ok && !provider.Ready() {
		g.clearGroupProgress(stateKey)
		return g.finalize(req, Decision{ShouldPause: true, Reason: "health-check observer is not ready", RequeueAfter: time.Second}, true)
	}
	cfg, problem := g.boundPolicy(req, checkName)
	if problem != "" {
		return g.pauseMisconfigured(req, problem)
	}

	if req.Namespace == "" || req.TargetKind == "" || req.TargetName == "" || req.WorkloadUID == "" || req.RolloutRevision == "" || req.RolloutStep == "" {
		return g.finalize(req, Decision{ShouldPause: true, Reason: "namespace, kind, name, workload UID, rollout revision, and rollout step are required", RequeueAfter: time.Second}, true)
	}
	fingerprint := policyFingerprint(cfg)
	g.mu.Lock()
	oldPolicy := g.policies[stateKey]
	g.mu.Unlock()
	if oldPolicy != fingerprint {
		g.clearGroupProgress(stateKey)
		g.mu.Lock()
		g.policies[stateKey] = fingerprint
		g.mu.Unlock()
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}

	// Skip Prometheus queries while every check is still inside its retry/reevaluation window.
	if cached, ok := g.cachedDecision(stateKey, cfg, now); ok && g.nextEvaluationDelay(stateKey, cfg, now) > 0 {
		return g.finalize(req, cached, false)
	}

	// Evaluate only checks whose individual deadline has arrived.
	dueConfig := *cfg
	dueConfig.Checks = nil
	g.mu.Lock()
	for _, check := range cfg.Checks {
		if check.Disabled {
			delete(g.progress, progressKey(stateKey, cfg.Name, check.Name))
			continue
		}
		p := g.progress[progressKey(stateKey, cfg.Name, check.Name)]
		if p == nil || !now.Before(p.lastEvalAt.Add(holdInterval(check, p.lastResult))) {
			dueConfig.Checks = append(dueConfig.Checks, check)
		}
	}
	g.mu.Unlock()
	if len(dueConfig.Checks) == 0 {
		return g.finalize(req, Decision{}, false)
	}
	resp := g.evaluator.Evaluate(ctx, EvaluateRequest{
		Config:        &dueConfig,
		Namespace:     req.Namespace,
		RolloutGroup:  req.RolloutGroup,
		CandidatePods: targetPodsFromCore(req.CandidatePods),
		StablePods:    targetPodsFromCore(req.StablePods),
		BaselineTime:  req.BaselineTime,
		Now:           now,
	})

	// Queries can outlive the policy snapshot or the caller. Never apply those
	// results to consecutive-success or retry counters.
	if ctx.Err() != nil {
		return g.interrupted(req)
	}
	if provider, ok := g.provider.(interface{ Ready() bool }); ok && !provider.Ready() {
		g.clearGroupProgress(stateKey)
		return g.finalize(req, Decision{ShouldPause: true, Reason: "health-check observer became unavailable during evaluation", RequeueAfter: time.Second}, false)
	}
	current, problem := g.boundPolicy(req, checkName)
	if problem != "" {
		return g.pauseMisconfigured(req, problem+" during evaluation")
	}
	if policyFingerprint(current) != fingerprint {
		g.clearGroupProgress(stateKey)
		return g.finalize(req, Decision{ShouldPause: true, Reason: "health-check policy changed during evaluation", RequeueAfter: time.Second}, false)
	}

	if resp.ClientError != "" {
		for _, check := range dueConfig.Checks {
			resp.Checks = append(resp.Checks, CheckEvaluation{Name: check.Name, Result: ResultError, Message: resp.ClientError})
		}
	}

	policyNow := now
	if req.Now.IsZero() {
		policyNow = time.Now()
	}
	g.applyPolicies(stateKey, req.RolloutGroup, cfg, resp, policyNow)
	decision, complete := g.cachedDecision(stateKey, cfg, policyNow)
	if !complete {
		decision = Decision{ShouldPause: true, Reason: "health-check evaluation state is incomplete", RequeueAfter: time.Second}
	}
	return g.finalize(req, decision, true)
}

// boundPolicy validates the explicit binding both before and after queries.
func (g *Gate) boundPolicy(req Request, name string) (*Config, string) {
	cfg, err := g.provider.Lookup(name)
	if err != nil {
		return nil, fmt.Sprintf("RolloutHealthCheck %q is invalid: %v", name, err)
	}
	if cfg == nil {
		return nil, fmt.Sprintf("RolloutHealthCheck %q referenced by annotation %s was not found", name, config.RolloutHealthCheckAnnotationKey)
	}
	if cfg.Namespace != "" && cfg.Namespace != req.Namespace {
		return nil, fmt.Sprintf("RolloutHealthCheck %q namespace %q does not match workload namespace %q", name, cfg.Namespace, req.Namespace)
	}
	if !cfg.MatchesLabels(labels.Set(req.TargetLabels)) {
		return nil, fmt.Sprintf("RolloutHealthCheck %q selector does not match %s %s", name, req.TargetKind, req.TargetName)
	}
	return cfg, ""
}

func (g *Gate) pauseMisconfigured(req Request, problem string) Decision {
	g.clearGroupProgress(requestStateKey(req))
	g.reportMisconfigured(req, problem)
	return Decision{ShouldPause: true, Reason: problem, RequeueAfter: time.Second}
}

func policyFingerprint(cfg *Config) string {
	data, _ := json.Marshal(cfg)
	return fmt.Sprintf("%x/%s", sha256.Sum256(data), cfg.Selector.String())
}

func (g *Gate) interrupted(req Request) Decision {
	return g.finalize(req, Decision{ShouldPause: true, Reason: "health-check evaluation interrupted", RequeueAfter: time.Second}, false)
}

func (g *Gate) finalize(req Request, decision Decision, emitEvent bool) Decision {
	if !emitEvent {
		g.clearMisconfigured(requestStateKey(req), req.RolloutGroup)
		g.setBlocked(requestStateKey(req), req.RolloutGroup, decision.ShouldPause)
		return decision
	}

	action := "proceed"
	if decision.ShouldPause {
		action = "pause"
		level.Warn(g.logger).Log(
			"msg", "health check evaluation completed",
			"rollout_group", req.RolloutGroup,
			"policy", strings.TrimSpace(req.TargetAnnotations[config.RolloutHealthCheckAnnotationKey]),
			"workload_kind", req.TargetKind,
			"workload", req.TargetName,
			"action", action,
			"requeue_after", decision.RequeueAfter,
			"detail", decision.Reason,
		)
		g.event(req.EventTarget, corev1.EventTypeWarning, eventBlocked, decision.Reason)
		g.clearMisconfigured(requestStateKey(req), req.RolloutGroup)
		g.setBlocked(requestStateKey(req), req.RolloutGroup, true)
		return decision
	}
	if decision.Reason != "" {
		action = "warn"
		level.Warn(g.logger).Log(
			"msg", "health check evaluation completed",
			"rollout_group", req.RolloutGroup,
			"policy", strings.TrimSpace(req.TargetAnnotations[config.RolloutHealthCheckAnnotationKey]),
			"workload_kind", req.TargetKind,
			"workload", req.TargetName,
			"action", action,
			"detail", decision.Reason,
		)
		g.event(req.EventTarget, corev1.EventTypeWarning, eventWarn, decision.Reason)
	} else {
		level.Info(g.logger).Log(
			"msg", "health check evaluation completed",
			"rollout_group", req.RolloutGroup,
			"policy", strings.TrimSpace(req.TargetAnnotations[config.RolloutHealthCheckAnnotationKey]),
			"workload_kind", req.TargetKind,
			"workload", req.TargetName,
			"action", action,
		)
	}
	g.clearMisconfigured(requestStateKey(req), req.RolloutGroup)
	g.setBlocked(requestStateKey(req), req.RolloutGroup, false)
	return decision
}

func (g *Gate) applyPolicies(stateKey, rolloutGroup string, cfg *Config, resp EvaluateResponse, now time.Time) {
	checks := map[string]Check{}
	for _, c := range cfg.Checks {
		checks[c.Name] = c
	}
	for _, ev := range resp.Checks {
		check, ok := checks[ev.Name]
		if !ok {
			continue
		}
		outcome, _ := g.applyCheckPolicy(stateKey, cfg.Name, check, ev, now)
		g.logPolicyOutcome(stateKey, rolloutGroup, cfg.Name, check, ev, outcome)
	}
}

func (g *Gate) applyCheckPolicy(rolloutGroup, configName string, check Check, ev CheckEvaluation, now time.Time) (CheckOutcome, string) {
	key := progressKey(rolloutGroup, configName, check.Name)

	switch ev.Result {
	case ResultSkipped:
		g.clearProgress(key)
		return OutcomeSkipped, ""
	case ResultError:
		return g.applyRetryPolicy(key, check.ErrorPolicy, ResultError, ev.Message, now, "error")
	case ResultNoData:
		return g.applyRetryPolicy(key, check.NoDataPolicy, ResultNoData, ev.Message, now, "no-data")
	case ResultPass, ResultFail:
		return g.applyFailurePolicy(key, check, ev, now)
	default:
		return OutcomePause, ev.Message
	}
}

func (g *Gate) applyRetryPolicy(key string, policy RetryPolicy, result EvaluationResult, message string, now time.Time, kind string) (CheckOutcome, string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	prog := g.progress[key]
	if prog == nil {
		prog = &checkProgress{}
		g.progress[key] = prog
	}

	prog.consecutiveSuccesses = 0
	prog.consecutiveFailures = 0
	if result == ResultError {
		prog.noDataAttempts = 0
	} else {
		prog.errorAttempts = 0
	}
	attempts := &prog.errorAttempts
	if result == ResultNoData {
		attempts = &prog.noDataAttempts
	}
	*attempts++

	prog.lastEvalAt = now
	prog.lastResult = result
	msg := message
	if msg == "" {
		msg = fmt.Sprintf("%s on health check", kind)
	}

	if *attempts < policy.MaxAttempts {
		prog.lastOutcome = OutcomePause
		prog.lastMessage = fmt.Sprintf("%s (attempt %d/%d)", msg, *attempts, policy.MaxAttempts)
		return OutcomePause, prog.lastMessage
	}

	outcome := actionToOutcome(policy.ExhaustedAction)
	prog.lastOutcome = outcome
	prog.lastMessage = fmt.Sprintf("%s after %d attempts", msg, *attempts)
	return outcome, prog.lastMessage
}

func (g *Gate) applyFailurePolicy(key string, check Check, ev CheckEvaluation, now time.Time) (CheckOutcome, string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	prog := g.progress[key]
	if prog == nil {
		prog = &checkProgress{}
		g.progress[key] = prog
	}

	// Fresh query results always update counters. reevaluationInterval only gates whether
	// Evaluate re-queries (via cachedDecision), not whether new results are applied.
	prog.lastEvalAt = now
	prog.lastResult = ev.Result
	prog.errorAttempts = 0
	prog.noDataAttempts = 0
	msg := ev.Message

	if ev.Result == ResultPass {
		prog.consecutiveSuccesses++
		prog.consecutiveFailures = 0
		if prog.consecutiveSuccesses >= check.FailurePolicy.ConsecutiveSuccesses {
			prog.lastOutcome = OutcomePass
			prog.lastMessage = ""
			return OutcomePass, ""
		}
		prog.lastOutcome = OutcomePause
		prog.lastMessage = fmt.Sprintf("check %q needs %d consecutive successes (have %d)", check.Name, check.FailurePolicy.ConsecutiveSuccesses, prog.consecutiveSuccesses)
		return OutcomePause, prog.lastMessage
	}

	prog.consecutiveFailures++
	prog.consecutiveSuccesses = 0
	if msg == "" {
		msg = fmt.Sprintf("check %q failed", check.Name)
	}
	if prog.consecutiveFailures >= check.FailurePolicy.ConsecutiveFailures {
		outcome := actionToOutcome(check.FailurePolicy.ExceededAction)
		prog.lastOutcome = outcome
		prog.lastMessage = msg
		return outcome, msg
	}
	prog.lastOutcome = OutcomePause
	prog.lastMessage = fmt.Sprintf("%s (%d/%d consecutive failures)", msg, prog.consecutiveFailures, check.FailurePolicy.ConsecutiveFailures)
	return OutcomePause, prog.lastMessage
}

func (g *Gate) cachedDecision(rolloutGroup string, cfg *Config, now time.Time) (Decision, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	var (
		sawAny      bool
		shouldPause bool
		warnReason  string
		pauseReason string
	)
	for _, check := range cfg.Checks {
		if check.Disabled {
			continue
		}
		prog := g.progress[progressKey(rolloutGroup, cfg.Name, check.Name)]
		if prog == nil || prog.lastEvalAt.IsZero() {
			return Decision{}, false
		}

		sawAny = true
		switch prog.lastOutcome {
		case OutcomePause:
			shouldPause = true
			if pauseReason == "" {
				pauseReason = prog.lastMessage
			}
		case OutcomeWarn:
			if warnReason == "" {
				warnReason = prog.lastMessage
			}
		}
	}
	if !sawAny {
		return Decision{}, false
	}
	if shouldPause {
		return Decision{
			ShouldPause:  true,
			Reason:       pauseReason,
			RequeueAfter: g.nextEvaluationDelayLocked(rolloutGroup, cfg, now),
		}, true
	}
	if warnReason != "" {
		return Decision{Reason: warnReason, RequeueAfter: g.nextEvaluationDelayLocked(rolloutGroup, cfg, now)}, true
	}
	return Decision{RequeueAfter: g.nextEvaluationDelayLocked(rolloutGroup, cfg, now)}, true
}

func (g *Gate) nextEvaluationDelay(rolloutGroup string, cfg *Config, now time.Time) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.nextEvaluationDelayLocked(rolloutGroup, cfg, now)
}

func (g *Gate) nextEvaluationDelayLocked(rolloutGroup string, cfg *Config, now time.Time) time.Duration {
	var earliest time.Time
	for _, check := range cfg.Checks {
		if check.Disabled {
			continue
		}
		prog := g.progress[progressKey(rolloutGroup, cfg.Name, check.Name)]
		if prog == nil || prog.lastEvalAt.IsZero() {
			continue
		}
		due := prog.lastEvalAt.Add(holdInterval(check, prog.lastResult))
		if earliest.IsZero() || due.Before(earliest) {
			earliest = due
		}
	}
	if earliest.IsZero() || !earliest.After(now) {
		return 0
	}
	return earliest.Sub(now)
}

func (g *Gate) logPolicyOutcome(stateKey, rolloutGroup, policy string, check Check, ev CheckEvaluation, outcome CheckOutcome) {
	key := progressKey(stateKey, policy, check.Name)
	g.mu.Lock()
	prog := g.progress[key]
	var snapshot checkProgress
	if prog != nil {
		snapshot = *prog
	}
	g.mu.Unlock()

	logFn := level.Info
	if outcome == OutcomeSkipped {
		logFn = level.Debug
	}
	keyvals := []interface{}{
		"msg", "health check policy applied",
		"rollout_group", rolloutGroup,
		"policy", policy,
		"check", check.Name,
		"result", ev.Result,
		"action", outcome,
		"consecutive_successes", snapshot.consecutiveSuccesses,
		"required_successes", check.FailurePolicy.ConsecutiveSuccesses,
		"consecutive_failures", snapshot.consecutiveFailures,
		"allowed_failures", check.FailurePolicy.ConsecutiveFailures,
	}
	if ev.CurrentValue != nil {
		keyvals = append(keyvals, "current_value", *ev.CurrentValue)
	}
	if ev.BaselineValue != nil {
		keyvals = append(keyvals, "baseline_value", *ev.BaselineValue)
	}
	if ev.QueryType != "" {
		keyvals = append(keyvals, "query_type", ev.QueryType)
	}
	switch ev.Result {
	case ResultError:
		keyvals = append(keyvals, "attempt", snapshot.errorAttempts, "max_attempts", check.ErrorPolicy.MaxAttempts)
	case ResultNoData:
		keyvals = append(keyvals, "attempt", snapshot.noDataAttempts, "max_attempts", check.NoDataPolicy.MaxAttempts)
	}
	logFn(g.logger).Log(keyvals...)
}

func holdInterval(check Check, last EvaluationResult) time.Duration {
	switch last {
	case ResultError:
		return check.ErrorPolicy.RetryInterval
	case ResultNoData:
		return check.NoDataPolicy.RetryInterval
	default:
		return check.FailurePolicy.ReevaluationInterval
	}
}

func (g *Gate) clearProgress(key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.progress, key)
}

func (g *Gate) clearGroupProgress(rolloutGroup string) {
	prefix := rolloutGroup + "/"
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.policies, rolloutGroup)
	for k := range g.progress {
		if strings.HasPrefix(k, prefix) {
			delete(g.progress, k)
		}
	}
}

func progressKey(rolloutGroup, configName, checkName string) string {
	return rolloutGroup + "/" + configName + "/" + checkName
}

func (g *Gate) reportMisconfigured(req Request, msg string) {
	level.Error(g.logger).Log("msg", "rollout health check misconfigured", "rollout_group", req.RolloutGroup, "workload_kind", req.TargetKind, "workload", req.TargetName, "detail", msg)
	_, already := g.misconfiguredGroups.LoadOrStore(requestStateKey(req), struct{}{})
	if !already {
		g.event(req.EventTarget, corev1.EventTypeWarning, eventMisconfigured, msg)
		if g.metrics != nil {
			g.metrics.MisconfiguredTotal.WithLabelValues(req.RolloutGroup).Inc()
		}
	}
	g.mu.Lock()
	g.misconfigured[requestStateKey(req)] = req.RolloutGroup
	if g.metrics != nil {
		g.metrics.Misconfigured.WithLabelValues(req.RolloutGroup).Set(1)
	}
	g.mu.Unlock()
	g.setBlocked(requestStateKey(req), req.RolloutGroup, true)
}

func (g *Gate) clearMisconfigured(stateKey, rolloutGroup string) {
	g.misconfiguredGroups.Delete(stateKey)
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.misconfigured, stateKey)
	value := 0.0
	for _, group := range g.misconfigured {
		if group == rolloutGroup {
			value = 1
			break
		}
	}
	if g.metrics != nil {
		g.metrics.Misconfigured.WithLabelValues(rolloutGroup).Set(value)
	}
}

func requestStateKey(req Request) string {
	return fmt.Sprintf("%q/%q/%q/%q/%q/%q", req.Namespace, req.TargetKind, req.TargetName, req.WorkloadUID, req.RolloutRevision, req.RolloutStep)
}

// lockEvaluation serializes work for one exact rollout identity. Different
// identities never share an evaluation lock. The returned function releases it.
func (g *Gate) lockEvaluation(key string) func() {
	g.mu.Lock()
	lock := g.evaluationLocks[key]
	if lock == nil {
		lock = &rolloutLock{}
		g.evaluationLocks[key] = lock
	}
	lock.users++
	g.mu.Unlock()

	lock.mutex.Lock()
	return func() {
		lock.mutex.Unlock()
		g.mu.Lock()
		defer g.mu.Unlock()
		lock.users--
		if lock.users == 0 {
			delete(g.evaluationLocks, key)
		}
	}
}

func (g *Gate) setBlocked(stateKey, rolloutGroup string, blocked bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if blocked {
		g.blocked[stateKey] = rolloutGroup
	} else {
		delete(g.blocked, stateKey)
	}
	blocked = false
	for _, group := range g.blocked {
		if group == rolloutGroup {
			blocked = true
			break
		}
	}
	if g.metrics == nil {
		return
	}
	val := 0.0
	if blocked {
		val = 1
	}
	g.metrics.Blocked.WithLabelValues(rolloutGroup).Set(val)
}

func (g *Gate) event(target runtime.Object, eventType, reason, message string) {
	if g.recorder == nil || target == nil {
		return
	}
	g.recorder.Event(target, eventType, reason, message)
}

func targetPodsFromCore(pods []*corev1.Pod) TargetPods {
	names := make([]string, 0, len(pods))
	zones := make([]string, 0, len(pods))
	for _, p := range pods {
		if p == nil || p.Name == "" {
			continue
		}
		names = append(names, p.Name)
		if z := p.Labels["name"]; z != "" {
			zones = append(zones, z)
		}
	}
	return TargetPods{Names: names, Zones: uniqueNonEmpty(zones)}
}

// Forget releases cached progress when a rollout completes or its workload is deleted.
// It serializes with Evaluate for the same explicit workload/revision/step identity.
func (g *Gate) Forget(req Request) {
	key := requestStateKey(req)
	unlock := g.lockEvaluation(key)
	defer unlock()
	g.clearGroupProgress(key)
	g.clearMisconfigured(key, req.RolloutGroup)
	g.setBlocked(key, req.RolloutGroup, false)
}
