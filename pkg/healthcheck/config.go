package healthcheck

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
)

const (
	RolloutHealthCheckKind       = "RolloutHealthCheck"
	RolloutHealthChecksPlural    = "rollouthealthchecks"
	RolloutHealthChecksSpecGroup = "rollout-operator.grafana.com"
	RolloutHealthChecksVersion   = "v1"

	defaultCurrentRange      = 5 * time.Minute
	defaultBaselineRange     = 10 * time.Minute
	defaultTimeout           = 10 * time.Second
	defaultInterval          = 30 * time.Second
	defaultRequiredSuccesses = 1
)

// ResultAction tells the gate what to do when a check has no measurement.
type ResultAction string

const (
	ActionPause   ResultAction = "Pause"
	ActionProceed ResultAction = "Proceed"
)

// ResultPolicy applies only to query errors or to missing data. It never applies
// to a failed check. With Proceed, the gate permits progress after After
// consecutive results of the same kind.
type ResultPolicy struct {
	Action ResultAction
	After  int
}

// Check is a single PromQL health check within a RolloutHealthCheck.
type Check struct {
	Name              string
	CurrentRange      time.Duration
	BaselineRange     time.Duration
	Interval          time.Duration
	RequiredSuccesses int
	Timeout           time.Duration
	OnError           ResultPolicy
	OnNoData          ResultPolicy
	Disabled          bool
	Query             string
	SuccessQuery      string
}

// Config is the parsed RolloutHealthCheck custom resource.
type Config struct {
	Name          string
	Namespace     string
	UID           string
	Generation    int64
	Selector      labels.Selector
	PrometheusURL string
	Checks        []Check
}

// MatchesLabels returns true if this Config's selector matches the given labels.
func (c *Config) MatchesLabels(set labels.Set) bool {
	if c.Selector == nil {
		return false
	}
	return c.Selector.Matches(set)
}

// Parse decodes a policy that the API server admitted and builds its runtime values.
// The CRD schema and its CEL rules validate policies. Parse applies defaults.
// Parse also checks the values that the engine needs to operate safely. These
// checks stop a policy from an old CRD or a stored object that bypassed new rules.
// If Parse returns an error, it returns no configuration.
func Parse(obj *unstructured.Unstructured) (*Config, error) {
	if obj == nil {
		return nil, errors.New("RolloutHealthCheck is required")
	}
	cfg := &Config{
		Name:       obj.GetName(),
		Namespace:  obj.GetNamespace(),
		UID:        string(obj.GetUID()),
		Generation: obj.GetGeneration(),
	}
	var spec *struct {
		PrometheusURL string               `json:"prometheusURL"`
		Selector      metav1.LabelSelector `json:"selector"`
		Checks        []checkSpec          `json:"checks"`
	}
	data, err := json.Marshal(obj.Object["spec"])
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		return nil, fmt.Errorf("decode health-check spec: %w", err)
	}
	if spec == nil {
		return nil, errors.New("health-check spec is unavailable")
	}
	cfg.PrometheusURL = strings.TrimSpace(spec.PrometheusURL)
	cfg.Selector, err = metav1.LabelSelectorAsSelector(&spec.Selector)
	if err != nil {
		return nil, fmt.Errorf("construct health-check selector: %w", err)
	}
	for i, raw := range spec.Checks {
		check, err := raw.parse(i)
		if err != nil {
			return nil, err
		}
		cfg.Checks = append(cfg.Checks, check)
	}
	return cfg, nil
}

// Pointer fields show which settings the policy omits, so Parse can apply defaults.
// The CRD contains the admission rules. These wire-format types contain none.
type resultPolicySpec struct {
	Action ResultAction `json:"action"`
	After  *int         `json:"after"`
}
type checkSpec struct {
	Name              string            `json:"name"`
	Query             string            `json:"query"`
	SuccessQuery      string            `json:"successQuery"`
	Disabled          bool              `json:"disabled"`
	CurrentRange      *string           `json:"currentRange"`
	BaselineRange     *string           `json:"baselineRange"`
	Interval          *string           `json:"interval"`
	RequiredSuccesses *int              `json:"requiredSuccesses"`
	Timeout           *string           `json:"timeout"`
	OnError           *resultPolicySpec `json:"onError"`
	OnNoData          *resultPolicySpec `json:"onNoData"`
}

func parseResultPolicy(field string, s *resultPolicySpec) (ResultPolicy, error) {
	if s == nil {
		return ResultPolicy{Action: ActionPause}, nil
	}
	policy := ResultPolicy{Action: s.Action}
	switch s.Action {
	case ActionPause:
		if s.After != nil {
			return ResultPolicy{}, fmt.Errorf("%s.after: set it only with action %s", field, ActionProceed)
		}
	case ActionProceed:
		policy.After = 1
		if s.After != nil {
			policy.After = *s.After
		}
		if policy.After < 1 {
			return ResultPolicy{}, fmt.Errorf("%s.after: must be 1 or more, got %d", field, policy.After)
		}
	default:
		return ResultPolicy{}, fmt.Errorf("%s.action: must be %s or %s, got %q", field, ActionPause, ActionProceed, s.Action)
	}
	return policy, nil
}

func (s checkSpec) parse(index int) (Check, error) {
	c := Check{
		Name: strings.TrimSpace(s.Name), Query: s.Query, SuccessQuery: s.SuccessQuery, Disabled: s.Disabled,
		CurrentRange: defaultCurrentRange, BaselineRange: defaultBaselineRange,
		Interval: defaultInterval, RequiredSuccesses: defaultRequiredSuccesses, Timeout: defaultTimeout,
	}
	for _, field := range []struct {
		name   string
		value  *string
		target *time.Duration
		// promQLRange is true when the engine writes the value into PromQL.
		// PromQL has no unit smaller than a millisecond.
		promQLRange bool
	}{
		{"currentRange", s.CurrentRange, &c.CurrentRange, true},
		{"baselineRange", s.BaselineRange, &c.BaselineRange, true},
		{"interval", s.Interval, &c.Interval, false},
		{"timeout", s.Timeout, &c.Timeout, false},
	} {
		if field.value == nil {
			continue
		}
		duration, err := time.ParseDuration(*field.value)
		if err != nil {
			return Check{}, fmt.Errorf("checks[%d].%s: %w", index, field.name, err)
		}
		if duration <= 0 {
			return Check{}, fmt.Errorf("checks[%d].%s: must be more than zero, got %s", index, field.name, duration)
		}
		if field.promQLRange && duration%time.Millisecond != 0 {
			return Check{}, fmt.Errorf("checks[%d].%s: must be a whole number of milliseconds, got %s", index, field.name, duration)
		}
		*field.target = duration
	}
	if s.RequiredSuccesses != nil {
		c.RequiredSuccesses = *s.RequiredSuccesses
	}
	if c.RequiredSuccesses < 1 {
		return Check{}, fmt.Errorf("checks[%d].requiredSuccesses: must be 1 or more, got %d", index, c.RequiredSuccesses)
	}
	var err error
	if c.OnError, err = parseResultPolicy(fmt.Sprintf("checks[%d].onError", index), s.OnError); err != nil {
		return Check{}, err
	}
	if c.OnNoData, err = parseResultPolicy(fmt.Sprintf("checks[%d].onNoData", index), s.OnNoData); err != nil {
		return Check{}, err
	}
	return c, nil
}
