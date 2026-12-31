package healthcheck

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

func TestParseAndValidate(t *testing.T) {
	t.Run("valid defaults", func(t *testing.T) {
		obj := mockHealthCheckUnstructured(map[string]interface{}{
			"selector": map[string]interface{}{
				"matchLabels": map[string]interface{}{"rollout-group": "ingester"},
			},
			"prometheusURL": "http://prometheus:9090",
			"checks": []interface{}{
				map[string]interface{}{
					"name":         "errors",
					"query":        `scalar(sum(rate(errors{${targetMatchers}}[${range}])))`,
					"successQuery": `(${current} < bool 1) + (${current} < bool (2 * ${baseline})) > bool 0`,
				},
			},
		})
		cfg, err := ParseAndValidate(obj)
		require.NoError(t, err)
		require.Equal(t, "ingester-cell-health", cfg.Name)
		require.Equal(t, "http://prometheus:9090", cfg.PrometheusURL)
		require.Len(t, cfg.Checks, 1)
		require.Equal(t, ActionPause, cfg.Checks[0].OnError.Action)
		require.Equal(t, ActionPause, cfg.Checks[0].OnError.Action)
		require.Equal(t, ActionPause, cfg.Checks[0].OnNoData.Action)
		require.Equal(t, defaultCurrentRange, cfg.Checks[0].CurrentRange)
		require.Equal(t, defaultRequiredSuccesses, cfg.Checks[0].RequiredSuccesses)
		require.Equal(t, defaultInterval, cfg.Checks[0].Interval)
		require.Equal(t, defaultTimeout, cfg.Checks[0].Timeout)
	})

	t.Run("explicit policies", func(t *testing.T) {
		obj := mockHealthCheckUnstructured(map[string]interface{}{
			"selector":      map[string]interface{}{"matchLabels": map[string]interface{}{"rollout-group": "ingester"}},
			"prometheusURL": "http://prometheus:9090",
			"checks": []interface{}{map[string]interface{}{
				"name": "errors", "query": `scalar(sum(rate(errors{${targetMatchers}}[${range}])))`, "successQuery": `${current} < bool ${baseline}`,
				"interval": "5s", "requiredSuccesses": int64(2), "timeout": "3s",
				"onError":  map[string]interface{}{"action": "Proceed", "after": int64(3)},
				"onNoData": map[string]interface{}{"action": "Proceed"},
			}},
		})
		cfg, err := ParseAndValidate(obj)
		require.NoError(t, err)
		c := cfg.Checks[0]
		require.Equal(t, 5*time.Second, c.Interval)
		require.Equal(t, 2, c.RequiredSuccesses)
		require.Equal(t, 3*time.Second, c.Timeout)
		require.Equal(t, ResultPolicy{Action: ActionProceed, After: 3}, c.OnError)
		require.Equal(t, ResultPolicy{Action: ActionProceed, After: 1}, c.OnNoData)
	})

	t.Run("missing placeholders", func(t *testing.T) {
		obj := mockHealthCheckUnstructured(map[string]interface{}{
			"selector": map[string]interface{}{
				"matchLabels": map[string]interface{}{"rollout-group": "ingester"},
			},
			"prometheusURL": "http://prometheus:9090",
			"checks": []interface{}{
				map[string]interface{}{
					"name":         "errors",
					"query":        `scalar(1)`,
					"successQuery": `${current} < bool 1`,
				},
			},
		})
		_, err := ParseAndValidate(obj)
		require.Error(t, err)
		require.Contains(t, err.Error(), placeholderTargetMatchers)
	})

	t.Run("duplicate check names", func(t *testing.T) {
		obj := mockHealthCheckUnstructured(map[string]interface{}{
			"selector": map[string]interface{}{
				"matchLabels": map[string]interface{}{"rollout-group": "ingester"},
			},
			"prometheusURL": "http://prometheus:9090",
			"checks": []interface{}{
				map[string]interface{}{
					"name":         "errors",
					"query":        `scalar(sum(rate(errors{${targetMatchers}}[${range}])))`,
					"successQuery": `(${current} < bool (${baseline}))`,
				},
				map[string]interface{}{
					"name":         "errors",
					"query":        `scalar(sum(rate(errors{${targetMatchers}}[${range}])))`,
					"successQuery": `(${current} < bool (${baseline}))`,
				},
			},
		})
		_, err := ParseAndValidate(obj)
		require.Error(t, err)
		require.Contains(t, err.Error(), "duplicate")
	})

	t.Run("invalid onError action", func(t *testing.T) {
		obj := mockHealthCheckUnstructured(map[string]interface{}{
			"selector": map[string]interface{}{
				"matchLabels": map[string]interface{}{"rollout-group": "ingester"},
			},
			"prometheusURL": "http://prometheus:9090",
			"checks": []interface{}{
				map[string]interface{}{
					"name": "errors",
					"onError": map[string]interface{}{
						"action": "Nope",
					},
					"query":        `scalar(sum(rate(errors{${targetMatchers}}[${range}])))`,
					"successQuery": `(${current} < bool (${baseline}))`,
				},
			},
		})
		_, err := ParseAndValidate(obj)
		require.Error(t, err)
	})
}

func mockHealthCheckUnstructured(spec map[string]interface{}) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": RolloutHealthChecksSpecGroup + "/" + RolloutHealthChecksVersion,
		"kind":       RolloutHealthCheckKind,
		"metadata": map[string]interface{}{
			"name":       "ingester-cell-health",
			"generation": int64(1),
		},
		"spec": spec,
	}}
}

func TestRejectInvalidConfiguration(t *testing.T) {
	valid := func() *unstructured.Unstructured {
		return mockHealthCheckUnstructured(map[string]interface{}{
			"selector":      map[string]interface{}{"matchLabels": map[string]interface{}{"rollout-group": "ingester"}},
			"prometheusURL": "http://prometheus:9090",
			"checks":        []interface{}{map[string]interface{}{"name": "errors", "query": `scalar(sum(rate(errors{${targetMatchers}}[${range}])))`, "successQuery": `${current} < bool ${baseline}`}},
		})
	}
	for _, tc := range []struct {
		name  string
		path  []string
		value interface{}
	}{
		{"wrong version", []string{"apiVersion"}, "example.com/v1"},
		{"wrong kind", []string{"kind"}, "ConfigMap"},
		{"invalid selector key", []string{"spec", "selector", "matchLabels"}, map[string]interface{}{"bad key": "value"}},
		{"invalid selector value", []string{"spec", "selector", "matchLabels"}, map[string]interface{}{"app": "bad value"}},
		{"empty selector", []string{"spec", "selector", "matchLabels"}, map[string]interface{}{}},
		{"empty checks", []string{"spec", "checks"}, []interface{}{}},
		{"invalid scheme", []string{"spec", "prometheusURL"}, "file:///tmp/data"},
		{"missing host", []string{"spec", "prometheusURL"}, "http://:9090"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := valid()
			require.NoError(t, unstructured.SetNestedField(obj.Object, tc.value, tc.path...))
			_, err := ParseAndValidate(obj)
			require.Error(t, err)
		})
	}
	for _, tc := range []struct {
		name  string
		field string
		value interface{}
	}{
		{"zero range", "currentRange", "0s"}, {"negative range", "baselineRange", "-1m"},
		{"bad duration", "currentRange", "tomorrow"}, {"nonboolean disabled", "disabled", "true"},
		{"unknown query placeholder", "query", `${typo} + sum(rate(errors{${targetMatchers}}[${range}]))`},
		{"unknown success placeholder", "successQuery", `${current} < bool (${baseline} + ${typo})`},
		{"missing baseline", "successQuery", `${current} < bool 1`},
		{"fractional after", "onError", map[string]interface{}{"action": "Proceed", "after": 1.5}},
		{"zero after", "onNoData", map[string]interface{}{"action": "Proceed", "after": int64(0)}},
		{"pause after", "onError", map[string]interface{}{"action": "Pause", "after": int64(2)}},
		{"missing action", "onNoData", map[string]interface{}{}},
		{"unknown action", "onNoData", map[string]interface{}{"action": "Warn"}},
		{"zero successes", "requiredSuccesses", int64(0)},
		{"fractional successes", "requiredSuccesses", 1.5},
		{"negative interval", "interval", "-1s"},
		{"zero timeout", "timeout", "0s"},
		{"invalid timeout", "timeout", "soon"},
		{"legacy errors", "errorPolicy", map[string]interface{}{"maxAttempts": int64(3)}},
		{"legacy failure", "failurePolicy", map[string]interface{}{"consecutiveSuccesses": int64(1)}},
		{"legacy no data", "noDataPolicy", map[string]interface{}{}},
		{"unknown setting", "onError", map[string]interface{}{"action": "Proceed", "afterr": int64(2)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := valid()
			checks, _, err := unstructured.NestedSlice(obj.Object, "spec", "checks")
			require.NoError(t, err)
			checks[0].(map[string]interface{})[tc.field] = tc.value
			require.NoError(t, unstructured.SetNestedSlice(obj.Object, checks, "spec", "checks"))
			_, err = ParseAndValidate(obj)
			require.Error(t, err)
		})
	}
	_, err := ParseAndValidate(nil)
	require.Error(t, err)
	cfg, err := ParseAndValidate(valid())
	require.NoError(t, err)
	require.True(t, cfg.MatchesLabels(map[string]string{"rollout-group": "ingester"}))
	require.False(t, cfg.MatchesLabels(map[string]string{"rollout-group": "other"}))
}

func TestDocumentedExample(t *testing.T) {
	data, err := os.ReadFile("../../development/rollout-health-check-example.yaml")
	require.NoError(t, err)
	var object map[string]interface{}
	require.NoError(t, yaml.Unmarshal(data, &object))
	cfg, err := ParseAndValidate(&unstructured.Unstructured{Object: object})
	require.NoError(t, err)
	require.Equal(t, "rollout-operator-development", cfg.Namespace)
	require.Equal(t, 10*time.Minute, cfg.Checks[0].BaselineRange)
	require.Equal(t, 30*time.Second, cfg.Checks[0].Interval)
	require.Equal(t, ResultPolicy{Action: ActionPause}, cfg.Checks[0].OnError)
}
