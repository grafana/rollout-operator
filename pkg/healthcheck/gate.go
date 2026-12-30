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

	// lastingPauseRetry is the retry delay for a pause that the next call cannot
	// fix by itself, for example a broken binding or a missing baseline.
	lastingPauseRetry = 10 * time.Second
)

// ConfigProvider looks up a policy in one namespace. (nil, nil) means absent;
// a validation error means the policy exists but must not be evaluated.
type ConfigProvider interface {
	Lookup(name string) (*Config, error)
}

type checkProgress struct {
	consecutive int // Count of consecutive evaluations with lastResult.
	lastEvalAt  time.Time
	lastOutcome CheckOutcome
	lastMessage string
	lastResult  EvaluationResult
}

// rolloutState owns everything retained for one workload/revision/step identity.
// Its mutex serializes evaluations and Forget without blocking other identities.
type rolloutState struct {
	mutex  sync.Mutex
	policy string
	checks map[string]*checkProgress
	// reported is the reason of the last pause that the gate logged and sent as an event.
	// The gate does not log or send the same pause reason again until the decision changes.
	reported string

	// Gate.mu protects registration and reporting fields, allowing group gauges
	// to aggregate status without acquiring another rollout's evaluation mutex.
	users         int // Includes the current holder and queued callers.
	group         string
	blocked       bool
	misconfigured bool
}

// Caller holds the state mutex. Reporting remains until the decision is updated.
func (s *rolloutState) reset() { s.policy = ""; s.checks = nil }

// expire makes every check due, but keeps the consecutive counts. Thus no cached
// approval continues after an observer outage, and the rollout keeps its progress.
// Caller holds the state mutex.
func (s *rolloutState) expire() {
	for _, p := range s.checks {
		p.lastEvalAt = time.Time{}
	}
}

// Gate decides whether progression to the next rollout step should pause for health checks.
type Gate struct {
	provider  ConfigProvider
	evaluator *Evaluator
	metrics   *Metrics
	recorder  record.EventRecorder
	logger    log.Logger

	mu     sync.Mutex
	states map[string]*rolloutState
}

// NewGate creates a health-check gate.
func NewGate(provider ConfigProvider, evaluator *Evaluator, metrics *Metrics, recorder record.EventRecorder, logger log.Logger) *Gate {
	return &Gate{
		states:    map[string]*rolloutState{},
		provider:  provider,
		evaluator: evaluator,
		metrics:   metrics,
		recorder:  recorder,
		logger:    logger,
	}
}

// ValidateBinding checks whether an explicitly bound policy is usable without
// evaluating metrics. Callers may use it for a proven initial rollout or an
// unchanged recovery population.
func (g *Gate) ValidateBinding(ctx context.Context, req Request) Decision {
	state, unlock := g.acquireState(requestStateKey(req))
	defer unlock()
	state.reset()
	if ctx.Err() != nil {
		return g.interrupted(req, state)
	}
	if _, decision := g.inspectBinding(req, state); decision.ShouldPause {
		return decision
	}
	return g.finalize(req, state, Decision{Reason: "health policy binding is valid; no comparison requested"}, false)
}

// ComparisonRequired validates policy selection before callers require historical
// data. Only a nonempty policy with every check explicitly disabled skips history.
// Inspecting an enabled policy preserves its evaluation counters and deadlines.
func (g *Gate) ComparisonRequired(ctx context.Context, req Request) (bool, Decision) {
	state, unlock := g.acquireState(requestStateKey(req))
	defer unlock()
	if ctx.Err() != nil {
		return true, g.interrupted(req, state)
	}
	cfg, decision := g.inspectBinding(req, state)
	if decision.ShouldPause {
		return true, decision
	}
	if cfg == nil {
		state.reset()
		return false, decision
	}
	if len(cfg.Checks) == 0 {
		return true, Decision{}
	}
	for _, check := range cfg.Checks {
		if !check.Disabled {
			return true, Decision{}
		}
	}
	state.reset()
	return false, g.finalize(req, state, Decision{Reason: "all health checks are explicitly disabled"}, false)
}

// Caller holds the rollout lock.
func (g *Gate) inspectBinding(req Request, state *rolloutState) (*Config, Decision) {
	name := strings.TrimSpace(req.TargetAnnotations[config.RolloutHealthCheckAnnotationKey])
	if name == "" {
		state.reset()
		return nil, g.finalize(req, state, Decision{}, false)
	}
	// Keep the consecutive counts, but query again after the observer is ready.
	// The policy fingerprint detects a policy change during the outage.
	if provider, ok := g.provider.(interface{ Ready() bool }); ok && !provider.Ready() {
		state.expire()
		return nil, g.finalize(req, state, Decision{ShouldPause: true, Reason: "health-check observer is not ready", RequeueAfter: lastingPauseRetry}, true)
	}
	cfg, problem := g.boundPolicy(req, name)
	if problem != "" {
		return nil, g.pauseMisconfigured(req, state, problem)
	}
	if req.Namespace == "" || req.TargetKind == "" || req.TargetName == "" || req.WorkloadUID == "" || req.RolloutRevision == "" || req.RolloutStep == "" {
		return nil, g.finalize(req, state, Decision{ShouldPause: true, Reason: "namespace, kind, name, workload UID, rollout revision, and rollout step are required", RequeueAfter: lastingPauseRetry}, true)
	}
	return cfg, Decision{}
}

// Evaluate resolves the RolloutHealthCheck annotation on the target workload and evaluates checks.
// Without an annotation, health checks are optional. Broken explicit bindings
// pause and emit misconfiguration signals.
func (g *Gate) Evaluate(ctx context.Context, req Request) Decision {
	stateKey := requestStateKey(req)
	state, unlock := g.acquireState(stateKey)
	defer unlock()
	if ctx.Err() != nil {
		return g.interrupted(req, state)
	}
	cfg, decision := g.inspectBinding(req, state)
	if cfg == nil || decision.ShouldPause {
		return decision
	}
	enabled := false
	for _, check := range cfg.Checks {
		enabled = enabled || !check.Disabled
	}
	if len(cfg.Checks) == 0 {
		return g.pauseMisconfigured(req, state, fmt.Sprintf("RolloutHealthCheck %q has no checks", cfg.Name))
	}
	if !enabled {
		state.reset()
		return g.finalize(req, state, Decision{Reason: "all health checks are explicitly disabled"}, false)
	}
	if req.ComparisonProblem != "" {
		state.reset()
		return g.finalize(req, state, Decision{ShouldPause: true, Reason: req.ComparisonProblem, RequeueAfter: lastingPauseRetry}, true)
	}
	switch req.ComparisonException {
	case FirstZone, InitialDeployment, UnchangedRecovery:
		state.reset()
		return g.finalize(req, state, Decision{Reason: "health policy binding is valid; " + string(req.ComparisonException)}, false)
	case "":
	default:
		return g.pauseMisconfigured(req, state, "unknown comparison exception")
	}
	// Missing inputs always pause. An onError or onNoData exception must not let a rollout continue without a measurement.
	if len(targetPodsFromCore(req.CandidatePods).Names) == 0 || len(targetPodsFromCore(req.StablePods).Names) == 0 || req.BaselineTime.IsZero() {
		state.reset()
		return g.finalize(req, state, Decision{ShouldPause: true, Reason: "candidate pods, stable pods, and a baseline time are required", RequeueAfter: lastingPauseRetry}, true)
	}
	fingerprint := policyFingerprint(cfg)
	if state.policy != fingerprint {
		state.reset()
		state.policy = fingerprint
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}

	// Skip Prometheus queries while every check is still inside its retry/reevaluation window.
	if cached, ok := state.cachedDecision(cfg, now); ok && cached.RequeueAfter > 0 {
		return g.finalize(req, state, cached, false)
	}

	// Evaluate only checks whose individual deadline has arrived.
	dueConfig := *cfg
	dueConfig.Checks = nil
	for _, check := range cfg.Checks {
		if check.Disabled {
			delete(state.checks, check.Name)
			continue
		}
		p := state.checks[check.Name]
		if p == nil || !now.Before(p.lastEvalAt.Add(check.Interval)) {
			dueConfig.Checks = append(dueConfig.Checks, check)
		}
	}
	if len(dueConfig.Checks) == 0 {
		return g.finalize(req, state, Decision{ShouldPause: true, Reason: "health-check evaluation state is incomplete", RequeueAfter: time.Second}, false)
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
		return g.interrupted(req, state)
	}
	if provider, ok := g.provider.(interface{ Ready() bool }); ok && !provider.Ready() {
		state.expire()
		return g.finalize(req, state, Decision{ShouldPause: true, Reason: "health-check observer became unavailable during evaluation", RequeueAfter: time.Second}, false)
	}
	current, problem := g.boundPolicy(req, cfg.Name)
	if problem != "" {
		return g.pauseMisconfigured(req, state, problem+" during evaluation")
	}
	if policyFingerprint(current) != fingerprint {
		state.reset()
		return g.finalize(req, state, Decision{ShouldPause: true, Reason: "health-check policy changed during evaluation", RequeueAfter: time.Second}, false)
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
	g.applyPolicies(state, req.RolloutGroup, cfg, resp, policyNow)
	decision, complete := state.cachedDecision(cfg, policyNow)
	if !complete {
		decision = Decision{ShouldPause: true, Reason: "health-check evaluation state is incomplete", RequeueAfter: time.Second}
	}
	return g.finalize(req, state, decision, true)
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

func (g *Gate) pauseMisconfigured(req Request, state *rolloutState, problem string) Decision {
	state.reset()
	g.reportMisconfigured(req, state, problem)
	return Decision{ShouldPause: true, Reason: problem, RequeueAfter: lastingPauseRetry}
}

func policyFingerprint(cfg *Config) string {
	data, _ := json.Marshal(cfg)
	return fmt.Sprintf("%x/%s", sha256.Sum256(data), cfg.Selector.String())
}

func (g *Gate) interrupted(req Request, state *rolloutState) Decision {
	return g.finalize(req, state, Decision{ShouldPause: true, Reason: "health-check evaluation interrupted", RequeueAfter: time.Second}, false)
}

// Caller holds state.mutex.
func (g *Gate) finalize(req Request, state *rolloutState, decision Decision, emitEvent bool) Decision {
	g.setStatus(state, req.RolloutGroup, decision.ShouldPause, false)
	if !decision.ShouldPause {
		state.reported = ""
	}
	if !emitEvent {
		return decision
	}
	action, event := "proceed", ""
	logFn := level.Info
	if decision.ShouldPause {
		action, event, logFn = "pause", eventBlocked, level.Warn
		// A repeated pause reason gets only a debug log. This prevents a log and an event on each retry.
		if state.reported == decision.Reason {
			event, logFn = "", level.Debug
		}
		state.reported = decision.Reason
	} else if decision.Reason != "" {
		event, logFn = eventWarn, level.Warn
	}
	logFn(g.logger).Log(
		"msg", "health check evaluation completed",
		"rollout_group", req.RolloutGroup,
		"policy", strings.TrimSpace(req.TargetAnnotations[config.RolloutHealthCheckAnnotationKey]),
		"workload_kind", req.TargetKind, "workload", req.TargetName,
		"action", action, "requeue_after", decision.RequeueAfter, "detail", decision.Reason,
	)
	if event != "" {
		g.event(req.EventTarget, corev1.EventTypeWarning, event, decision.Reason)
	}
	return decision
}

func (g *Gate) applyPolicies(state *rolloutState, rolloutGroup string, cfg *Config, resp EvaluateResponse, now time.Time) {
	checks := map[string]Check{}
	for _, c := range cfg.Checks {
		checks[c.Name] = c
	}
	for _, ev := range resp.Checks {
		check, ok := checks[ev.Name]
		if !ok {
			continue
		}
		outcome, _ := state.applyCheckPolicy(check, ev, now)
		g.logPolicyOutcome(state, rolloutGroup, cfg.Name, check, ev, outcome)
	}
}

// Every result kind uses the same consecutive-result counter. Switching between
// success, failure, error and no-data resets it, preserving retry policy semantics.
func (s *rolloutState) applyCheckPolicy(check Check, ev CheckEvaluation, now time.Time) (CheckOutcome, string) {
	if ev.Result == ResultSkipped {
		delete(s.checks, check.Name)
		return OutcomeSkipped, ""
	}
	switch ev.Result {
	case ResultPass, ResultFail, ResultError, ResultNoData:
	default:
		return OutcomePause, ev.Message
	}
	p := s.checks[check.Name]
	if p == nil {
		p = &checkProgress{}
		if s.checks == nil {
			s.checks = map[string]*checkProgress{}
		}
		s.checks[check.Name] = p
	}
	if p.lastResult != ev.Result {
		p.consecutive = 0
	}
	p.consecutive++
	p.lastEvalAt, p.lastResult = now, ev.Result
	p.lastOutcome, p.lastMessage = OutcomePause, ev.Message
	switch ev.Result {
	case ResultPass:
		if p.consecutive >= check.RequiredSuccesses {
			p.lastOutcome, p.lastMessage = OutcomePass, ""
		} else {
			p.lastMessage = fmt.Sprintf("check %q needs %d consecutive successes (have %d)", check.Name, check.RequiredSuccesses, p.consecutive)
		}
	case ResultFail:
		if p.lastMessage == "" {
			p.lastMessage = fmt.Sprintf("check %q failed", check.Name)
		}

	case ResultError, ResultNoData:
		policy, kind := check.OnError, "error"
		if ev.Result == ResultNoData {
			policy, kind = check.OnNoData, "no-data"
		}
		if p.lastMessage == "" {
			p.lastMessage = kind + " on health check"
		}
		if policy.Action == ActionProceed && p.consecutive >= policy.After {
			p.lastOutcome = OutcomeProceed
			p.lastMessage = fmt.Sprintf("%s; explicitly proceeding after %d consecutive %s results", p.lastMessage, p.consecutive, kind)
		} else {
			p.lastMessage = fmt.Sprintf("%s (%d consecutive %s results)", p.lastMessage, p.consecutive, kind)
		}
	}
	return p.lastOutcome, p.lastMessage
}

func (s *rolloutState) cachedDecision(cfg *Config, now time.Time) (Decision, bool) {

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
		prog := s.checks[check.Name]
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
		case OutcomeProceed:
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
			RequeueAfter: s.nextEvaluationDelay(cfg, now),
		}, true
	}
	if warnReason != "" {
		return Decision{Reason: warnReason, RequeueAfter: s.nextEvaluationDelay(cfg, now)}, true
	}
	return Decision{RequeueAfter: s.nextEvaluationDelay(cfg, now)}, true
}

func (s *rolloutState) nextEvaluationDelay(cfg *Config, now time.Time) time.Duration {
	var earliest time.Time
	for _, check := range cfg.Checks {
		if check.Disabled {
			continue
		}
		prog := s.checks[check.Name]
		if prog == nil || prog.lastEvalAt.IsZero() {
			continue
		}
		due := prog.lastEvalAt.Add(check.Interval)
		if earliest.IsZero() || due.Before(earliest) {
			earliest = due
		}
	}
	if earliest.IsZero() || !earliest.After(now) {
		return 0
	}
	return earliest.Sub(now)
}

func (g *Gate) logPolicyOutcome(state *rolloutState, rolloutGroup, policy string, check Check, ev CheckEvaluation, outcome CheckOutcome) {
	prog := state.checks[check.Name]
	var snapshot checkProgress
	if prog != nil {
		snapshot = *prog
	}

	logFn := level.Info
	if outcome == OutcomeSkipped || outcome == OutcomePass {
		logFn = level.Debug
	}
	keyvals := []interface{}{
		"msg", "health check policy applied",
		"rollout_group", rolloutGroup,
		"policy", policy,
		"check", check.Name,
		"result", ev.Result,
		"action", outcome,
		"consecutive_results", snapshot.consecutive,
		"required_successes", check.RequiredSuccesses,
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
	logFn(g.logger).Log(keyvals...)
}

// Caller holds state.mutex. The gate logs at error level only when the problem is new or changes.
func (g *Gate) reportMisconfigured(req Request, state *rolloutState, msg string) {
	first := g.setStatus(state, req.RolloutGroup, true, true)
	logFn := level.Debug
	if first || state.reported != msg {
		logFn = level.Error
	}
	state.reported = msg
	logFn(g.logger).Log("msg", "rollout health check misconfigured", "rollout_group", req.RolloutGroup, "workload_kind", req.TargetKind, "workload", req.TargetName, "detail", msg)
	if first {
		g.event(req.EventTarget, corev1.EventTypeWarning, eventMisconfigured, msg)
		if g.metrics != nil {
			g.metrics.MisconfiguredTotal.WithLabelValues(req.RolloutGroup).Inc()
		}
	}
}

// Caller holds state.mutex. Return whether this starts a misconfiguration episode.
func (g *Gate) setStatus(state *rolloutState, group string, blocked, misconfigured bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	first := misconfigured && !state.misconfigured
	oldGroup := state.group
	state.group, state.blocked, state.misconfigured = group, blocked, misconfigured
	g.updateGroupMetrics(group)
	if oldGroup != group && oldGroup != "" {
		g.updateGroupMetrics(oldGroup)
	}
	return first
}

// Caller holds Gate.mu; only reporting fields are read from other records.
func (g *Gate) updateGroupMetrics(group string) {
	if g.metrics == nil {
		return
	}
	blocked, misconfigured := 0.0, 0.0
	for _, state := range g.states {
		if state.group == group {
			if state.blocked {
				blocked = 1
			}
			if state.misconfigured {
				misconfigured = 1
			}
		}
	}
	g.metrics.Blocked.WithLabelValues(group).Set(blocked)
	g.metrics.Misconfigured.WithLabelValues(group).Set(misconfigured)
}

func requestStateKey(req Request) string {
	return fmt.Sprintf("%q/%q/%q/%q/%q/%q", req.Namespace, req.TargetKind, req.TargetName, req.WorkloadUID, req.RolloutRevision, req.RolloutStep)
}

// acquireState registers holders and waiters before waiting on the identity's
// mutex. Forget resets the record under that same mutex. Empty records disappear
// only after the last registered caller leaves, so queued callers cannot split
// into two independently locked records for the same identity.
func (g *Gate) acquireState(key string) (*rolloutState, func()) {
	g.mu.Lock()
	state := g.states[key]
	if state == nil {
		state = &rolloutState{}
		g.states[key] = state
	}
	state.users++
	g.mu.Unlock()
	state.mutex.Lock()
	return state, func() {
		g.mu.Lock()
		state.users--
		if state.users == 0 && state.policy == "" && len(state.checks) == 0 && !state.blocked && !state.misconfigured {
			delete(g.states, key)
		}
		g.mu.Unlock()
		state.mutex.Unlock()
	}
}

func (g *Gate) event(target runtime.Object, eventType, reason, message string) {
	if g.recorder == nil || target == nil {
		return
	}
	g.recorder.Event(target, eventType, reason, message)
}

func targetPodsFromCore(pods []*corev1.Pod) TargetPods {
	names := make([]string, 0, len(pods))
	for _, p := range pods {
		if p == nil || p.Name == "" {
			continue
		}
		names = append(names, p.Name)
	}
	return TargetPods{Names: names}
}

// Forget releases cached progress when a rollout completes or its workload is deleted.
// It serializes with Evaluate for the same explicit workload/revision/step identity.
func (g *Gate) Forget(req Request) {
	state, release := g.acquireState(requestStateKey(req))
	defer release()
	state.reset()
	state.reported = ""
	g.setStatus(state, req.RolloutGroup, false, false)
}
