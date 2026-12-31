package healthcheck

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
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

	defaultCurrentRange         = 5 * time.Minute
	defaultBaselineRange        = 10 * time.Minute
	defaultQueryTimeout         = 10 * time.Second
	defaultErrorRetryInterval   = 10 * time.Second
	defaultErrorMaxAttempts     = 3
	defaultNoDataRetryInterval  = 30 * time.Second
	defaultNoDataMaxAttempts    = 3
	defaultReevaluationInterval = 2*time.Minute + 30*time.Second
	defaultConsecutiveFailures  = 3
	defaultConsecutiveSuccesses = 1
)

// FailureAction controls how a failed, no-data, or exhausted check affects the rollout.
type FailureAction string

const (
	ActionPause    FailureAction = "Pause"
	ActionWarn     FailureAction = "Warn"
	ActionDisabled FailureAction = "Disabled"
)

// RetryPolicy controls retries for query errors or no-data responses.
type RetryPolicy struct {
	RetryInterval   time.Duration
	MaxAttempts     int
	ExhaustedAction FailureAction
}

// FailurePolicy controls how consecutive success/failure evaluations accumulate.
type FailurePolicy struct {
	ReevaluationInterval time.Duration
	ConsecutiveFailures  int
	ConsecutiveSuccesses int
	ExceededAction       FailureAction
}

// Check is a single PromQL health check within a RolloutHealthCheck.
type Check struct {
	Name          string
	CurrentRange  time.Duration
	BaselineRange time.Duration
	QueryTimeout  time.Duration
	ErrorPolicy   RetryPolicy
	FailurePolicy FailurePolicy
	NoDataPolicy  RetryPolicy
	Disabled      bool
	Query         string
	SuccessQuery  string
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

// ParseAndValidate parses an unstructured RolloutHealthCheck into a Config.
func ParseAndValidate(obj *unstructured.Unstructured) (*Config, error) {
	if obj == nil {
		return nil, errors.New("RolloutHealthCheck is required")
	}
	if obj.GetAPIVersion() != RolloutHealthChecksSpecGroup+"/"+RolloutHealthChecksVersion {
		return nil, errors.New("unsupported RolloutHealthCheck apiVersion")
	}
	if obj.GetKind() != RolloutHealthCheckKind {
		return nil, fmt.Errorf("unexpected object kind - expecting %s", RolloutHealthCheckKind)
	}

	cfg := &Config{
		Name:       obj.GetName(),
		Namespace:  obj.GetNamespace(),
		Generation: obj.GetGeneration(),
	}

	// Decode the wire format once. Typed numeric fields reject fractional counts.
	var spec struct {
		PrometheusURL string               `json:"prometheusURL"`
		Selector      metav1.LabelSelector `json:"selector"`
		Checks        []checkSpec          `json:"checks"`
	}
	data, err := json.Marshal(obj.Object["spec"])
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		return nil, fmt.Errorf("invalid health-check spec: %w", err)
	}
	cfg.PrometheusURL = strings.TrimSpace(spec.PrometheusURL)
	if cfg.PrometheusURL == "" {
		return nil, errors.New("invalid value: prometheusURL is required")
	}
	parsedURL, err := url.Parse(cfg.PrometheusURL)
	if err != nil {
		return nil, fmt.Errorf("invalid value: prometheusURL is not a valid URL: %w", err)
	}
	if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
		return nil, errors.New("invalid value: prometheusURL scheme must be http or https")
	}
	if parsedURL.Hostname() == "" {
		return nil, errors.New("invalid value: prometheusURL must include a host")
	}

	if len(spec.Selector.MatchLabels) == 0 {
		return nil, errors.New("invalid value: selector.matchLabels is required")
	}
	// The CRD supports matchLabels only.
	cfg.Selector, err = metav1.LabelSelectorAsSelector(&metav1.LabelSelector{MatchLabels: spec.Selector.MatchLabels})
	if err != nil {
		return nil, fmt.Errorf("invalid selector.matchLabels: %w", err)
	}
	if len(spec.Checks) == 0 {
		return nil, errors.New("invalid value: checks must contain at least one entry")
	}

	seenNames := map[string]struct{}{}
	for i, raw := range spec.Checks {
		check, err := raw.parse(i)
		if err != nil {
			return nil, err
		}
		if _, exists := seenNames[check.Name]; exists {
			return nil, fmt.Errorf("invalid value: duplicate check name %q", check.Name)
		}
		seenNames[check.Name] = struct{}{}
		cfg.Checks = append(cfg.Checks, check)
	}

	return cfg, nil
}

// Pointer fields distinguish omitted settings from invalid explicit zero values.
// Defaults and validation live here for both admission and informer parsing.
type retrySpec struct {
	RetryInterval   *string        `json:"retryInterval"`
	MaxAttempts     *int           `json:"maxAttempts"`
	ExhaustedAction *FailureAction `json:"exhaustedAction"`
}
type failureSpec struct {
	ReevaluationInterval *string        `json:"reevaluationInterval"`
	ConsecutiveFailures  *int           `json:"consecutiveFailures"`
	ConsecutiveSuccesses *int           `json:"consecutiveSuccesses"`
	ExceededAction       *FailureAction `json:"exceededAction"`
}
type checkSpec struct {
	Name          string      `json:"name"`
	Query         string      `json:"query"`
	SuccessQuery  string      `json:"successQuery"`
	Disabled      bool        `json:"disabled"`
	CurrentRange  *string     `json:"currentRange"`
	BaselineRange *string     `json:"baselineRange"`
	ErrorPolicy   retrySpec   `json:"errorPolicy"`
	NoDataPolicy  retrySpec   `json:"noDataPolicy"`
	FailurePolicy failureSpec `json:"failurePolicy"`
}

func (s checkSpec) parse(index int) (Check, error) {
	c := Check{
		Name: strings.TrimSpace(s.Name), Query: s.Query, SuccessQuery: s.SuccessQuery, Disabled: s.Disabled,
		CurrentRange: defaultCurrentRange, BaselineRange: defaultBaselineRange, QueryTimeout: defaultQueryTimeout,
		ErrorPolicy:   RetryPolicy{defaultErrorRetryInterval, defaultErrorMaxAttempts, ActionPause},
		NoDataPolicy:  RetryPolicy{defaultNoDataRetryInterval, defaultNoDataMaxAttempts, ActionPause},
		FailurePolicy: FailurePolicy{defaultReevaluationInterval, defaultConsecutiveFailures, defaultConsecutiveSuccesses, ActionPause},
	}
	if c.Name == "" {
		return Check{}, fmt.Errorf("checks[%d].name is required", index)
	}
	for _, q := range []struct {
		name, text   string
		placeholders []string
	}{
		{"query", c.Query, []string{placeholderTargetMatchers, placeholderRange}},
		{"successQuery", c.SuccessQuery, []string{placeholderCurrent, placeholderBaseline}},
	} {
		for _, placeholder := range q.placeholders {
			if !strings.Contains(q.text, placeholder) {
				return Check{}, fmt.Errorf("checks[%d].%s must contain %s", index, q.name, placeholder)
			}
		}
		if err := validatePlaceholders(q.text, q.placeholders...); err != nil {
			return Check{}, fmt.Errorf("checks[%d].%s: %w", index, q.name, err)
		}
	}
	for _, field := range []struct {
		name   string
		value  *string
		target *time.Duration
	}{
		{"currentRange", s.CurrentRange, &c.CurrentRange},
		{"baselineRange", s.BaselineRange, &c.BaselineRange},
		{"errorPolicy.retryInterval", s.ErrorPolicy.RetryInterval, &c.ErrorPolicy.RetryInterval},
		{"noDataPolicy.retryInterval", s.NoDataPolicy.RetryInterval, &c.NoDataPolicy.RetryInterval},
		{"failurePolicy.reevaluationInterval", s.FailurePolicy.ReevaluationInterval, &c.FailurePolicy.ReevaluationInterval},
	} {
		if field.value == nil {
			continue
		}
		duration, err := time.ParseDuration(*field.value)
		if err != nil || duration <= 0 {
			return Check{}, fmt.Errorf("checks[%d].%s must be a positive duration", index, field.name)
		}
		*field.target = duration
	}
	for _, field := range []struct {
		name   string
		value  *int
		target *int
	}{
		{"errorPolicy.maxAttempts", s.ErrorPolicy.MaxAttempts, &c.ErrorPolicy.MaxAttempts},
		{"noDataPolicy.maxAttempts", s.NoDataPolicy.MaxAttempts, &c.NoDataPolicy.MaxAttempts},
		{"failurePolicy.consecutiveFailures", s.FailurePolicy.ConsecutiveFailures, &c.FailurePolicy.ConsecutiveFailures},
		{"failurePolicy.consecutiveSuccesses", s.FailurePolicy.ConsecutiveSuccesses, &c.FailurePolicy.ConsecutiveSuccesses},
	} {
		if field.value == nil {
			continue
		}
		if *field.value < 1 {
			return Check{}, fmt.Errorf("checks[%d].%s must be >= 1", index, field.name)
		}
		*field.target = *field.value
	}
	for _, field := range []struct {
		name   string
		value  *FailureAction
		target *FailureAction
	}{
		{"errorPolicy.exhaustedAction", s.ErrorPolicy.ExhaustedAction, &c.ErrorPolicy.ExhaustedAction},
		{"noDataPolicy.exhaustedAction", s.NoDataPolicy.ExhaustedAction, &c.NoDataPolicy.ExhaustedAction},
		{"failurePolicy.exceededAction", s.FailurePolicy.ExceededAction, &c.FailurePolicy.ExceededAction},
	} {
		if field.value == nil {
			continue
		}
		switch *field.value {
		case ActionPause, ActionWarn, ActionDisabled:
			*field.target = *field.value
		default:
			return Check{}, fmt.Errorf("checks[%d].%s must be Pause, Warn, or Disabled", index, field.name)
		}
	}
	return c, nil
}

var placeholderPattern = regexp.MustCompile(`\$\{[^}]*\}`)

func validatePlaceholders(query string, allowed ...string) error {
	for _, token := range placeholderPattern.FindAllString(query, -1) {
		known := false
		for _, value := range allowed {
			if token == value {
				known = true
				break
			}
		}
		if !known {
			return fmt.Errorf("unknown placeholder %s", token)
		}
	}
	return nil
}
