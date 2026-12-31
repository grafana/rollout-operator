package healthcheck

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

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

	// Keep these admission cost bounds aligned with the CRD schema.
	maxChecks              = 64
	maxQueryBytes          = 16 * 1024
	maxCheckNameCharacters = 256
	maxURLBytes            = 8 * 1024
	maxSelectorLabels      = 128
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
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&spec); err != nil {
		return nil, fmt.Errorf("invalid health-check spec: %w", err)
	}
	if len(spec.PrometheusURL) > maxURLBytes {
		return nil, errors.New("prometheusURL must not exceed 8 KiB")
	}
	if len(spec.Selector.MatchLabels) > maxSelectorLabels {
		return nil, errors.New("selector.matchLabels must not exceed 128 entries")
	}
	if len(spec.Checks) > maxChecks {
		return nil, errors.New("checks must not exceed 64 entries")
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
// Runtime defaults and validation protect consumers of stored policies, including
// objects created under older CRD schemas. Keep these checks aligned with the CRD.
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
		after := 1
		if s.After != nil {
			after = *s.After
		}
		if after < 1 {
			return ResultPolicy{}, errors.New("after must be >= 1")
		}
		return ResultPolicy{Action: ActionProceed, After: after}, nil
	default:
		return ResultPolicy{}, errors.New("action must be Pause or Proceed")
	}
}

func (s checkSpec) parse(index int) (Check, error) {
	c := Check{
		Name: strings.TrimSpace(s.Name), Query: s.Query, SuccessQuery: s.SuccessQuery, Disabled: s.Disabled,
		CurrentRange: defaultCurrentRange, BaselineRange: defaultBaselineRange,
		Interval: defaultInterval, RequiredSuccesses: defaultRequiredSuccesses, Timeout: defaultTimeout,
	}
	if utf8.RuneCountInString(s.Name) > maxCheckNameCharacters {
		return Check{}, fmt.Errorf("checks[%d].name must not exceed 256 characters", index)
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
		if len(q.text) > maxQueryBytes {
			return Check{}, fmt.Errorf("checks[%d].%s must not exceed 16 KiB", index, q.name)
		}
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
		{"interval", s.Interval, &c.Interval},
		{"timeout", s.Timeout, &c.Timeout},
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
	if s.RequiredSuccesses != nil {
		c.RequiredSuccesses = *s.RequiredSuccesses
	}
	if c.RequiredSuccesses < 1 {
		return Check{}, fmt.Errorf("checks[%d].requiredSuccesses must be >= 1", index)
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
