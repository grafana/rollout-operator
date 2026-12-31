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

	placeholderTargetMatchers = "${targetMatchers}"
	placeholderRange          = "${range}"
	placeholderCurrent        = "${current}"
	placeholderBaseline       = "${baseline}"

	defaultCurrentRange      = 5 * time.Minute
	defaultBaselineRange     = 10 * time.Minute
	defaultTimeout           = 10 * time.Second
	defaultInterval          = 30 * time.Second
	defaultRequiredSuccesses = 1
)

// ResultAction controls explicitly permitted progression without a measurement.
type ResultAction string

const (
	ActionPause   ResultAction = "Pause"
	ActionProceed ResultAction = "Proceed"
)

// ResultPolicy applies only to query errors or missing data. Proceed requires
// After consecutive occurrences of that result kind; it never permits a failed check.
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

// Parse decodes an API-server-admitted policy and constructs its runtime values.
// The CRD schema and CEL own validation; this function applies defaults and
// returns decoding/conversion errors so the observer never caches a partial config.
func Parse(obj *unstructured.Unstructured) (*Config, error) {
	if obj == nil {
		return nil, errors.New("RolloutHealthCheck is required")
	}
	cfg := &Config{
		Name:       obj.GetName(),
		Namespace:  obj.GetNamespace(),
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
	if len(spec.Selector.MatchLabels) == 0 && len(spec.Selector.MatchExpressions) == 0 {
		return nil, errors.New("health-check selector must not be empty")
	}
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

// Pointer fields distinguish omitted settings when applying runtime defaults.
// All admission constraints live in the CRD, not in these wire-format types.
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

func parseResultPolicy(s *resultPolicySpec) (ResultPolicy, error) {
	if s == nil {
		return ResultPolicy{Action: ActionPause}, nil
	}
	switch s.Action {
	case ActionPause:
		if s.After != nil {
			return ResultPolicy{}, errors.New("after is only valid with Proceed")
		}
		return ResultPolicy{Action: ActionPause}, nil
	case ActionProceed:
		policy := ResultPolicy{Action: ActionProceed, After: 1}
		if s.After != nil {
			policy.After = *s.After
		}
		if policy.After < 1 {
			return ResultPolicy{}, errors.New("after must be at least 1")
		}
		return policy, nil
	}
	return ResultPolicy{}, fmt.Errorf("unknown action %q", s.Action)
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
	}{
		{"currentRange", s.CurrentRange, &c.CurrentRange},
		{"baselineRange", s.BaselineRange, &c.BaselineRange},
		{"interval", s.Interval, &c.Interval},
		{"timeout", s.Timeout, &c.Timeout},
	} {
		if field.value == nil {
			continue
		}
		duration, err := time.ParseDuration(*field.value)
		if err != nil {
			return Check{}, fmt.Errorf("checks[%d].%s: %w", index, field.name, err)
		}
		if duration <= 0 {
			return Check{}, fmt.Errorf("checks[%d].%s: must be positive", index, field.name)
		}
		*field.target = duration
	}
	if s.RequiredSuccesses != nil {
		if *s.RequiredSuccesses < 1 {
			return Check{}, fmt.Errorf("checks[%d].requiredSuccesses: must be at least 1", index)
		}
		c.RequiredSuccesses = *s.RequiredSuccesses
	}
	var err error
	if c.OnError, err = parseResultPolicy(s.OnError); err != nil {
		return Check{}, fmt.Errorf("checks[%d].onError: %w", index, err)
	}
	if c.OnNoData, err = parseResultPolicy(s.OnNoData); err != nil {
		return Check{}, fmt.Errorf("checks[%d].onNoData: %w", index, err)
	}
	return c, nil
}
