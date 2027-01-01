package healthcheck

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

func validHealthCheck() *unstructured.Unstructured {
	return mockHealthCheckUnstructured(map[string]interface{}{
		"selector":      map[string]interface{}{"matchLabels": map[string]interface{}{"rollout-group": "ingester"}},
		"prometheusURL": "http://prometheus:9090",
		"checks":        []interface{}{map[string]interface{}{"name": "errors", "query": `scalar(sum(rate(errors{${targetMatchers}}[${range}])))`, "successQuery": `${current} < bool ${baseline}`}},
	})
}

func TestParse(t *testing.T) {
	t.Run("valid defaults", func(t *testing.T) {
		obj := validHealthCheck()
		cfg, err := Parse(obj)
		require.NoError(t, err)
		require.Equal(t, "ingester-cell-health", cfg.Name)
		require.Equal(t, "http://prometheus:9090", cfg.PrometheusURL)
		require.Len(t, cfg.Checks, 1)
		require.Equal(t, ActionPause, cfg.Checks[0].OnError.Action)
		require.Equal(t, ActionPause, cfg.Checks[0].OnNoData.Action)
		require.Equal(t, 5*time.Minute, cfg.Checks[0].CurrentRange)
		require.Equal(t, 1, cfg.Checks[0].RequiredSuccesses)
		require.Equal(t, 30*time.Second, cfg.Checks[0].Interval)
		require.Equal(t, 10*time.Second, cfg.Checks[0].Timeout)
	})

	t.Run("explicit policies", func(t *testing.T) {
		obj := validHealthCheck()
		check := obj.Object["spec"].(map[string]interface{})["checks"].([]interface{})[0].(map[string]interface{})
		check["interval"], check["requiredSuccesses"], check["timeout"] = "5s", int64(2), "3s"
		check["onError"] = map[string]interface{}{"action": "Proceed", "after": int64(3)}
		check["onNoData"] = map[string]interface{}{"action": "Proceed"}
		cfg, err := Parse(obj)
		require.NoError(t, err)
		c := cfg.Checks[0]
		require.Equal(t, 5*time.Second, c.Interval)
		require.Equal(t, 2, c.RequiredSuccesses)
		require.Equal(t, 3*time.Second, c.Timeout)
		require.Equal(t, ResultPolicy{Action: ActionProceed, After: 3}, c.OnError)
		require.Equal(t, ResultPolicy{Action: ActionProceed, After: 1}, c.OnNoData)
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

// The CRD validates policies. Parse must still return no configuration when it
// cannot decode a policy or cannot build its runtime values.
func TestParseUnusableConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		value       interface{}
	}{
		{"decode", "checks", "not an array"},
		{"duration", "checks", []interface{}{map[string]interface{}{"name": "check", "timeout": "tomorrow"}}},
		{"selector", "selector", map[string]interface{}{"matchLabels": map[string]interface{}{"bad key": "value"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := validHealthCheck()
			obj.Object["spec"].(map[string]interface{})[tc.field] = tc.value
			cfg, err := Parse(obj)
			require.Error(t, err)
			require.Nil(t, cfg)
		})
	}
}

// Parse rejects values that would make the engine unsafe, for example a policy
// that an old CRD admitted.
func TestParseUnsafeCheckValues(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		value       interface{}
	}{
		{"zero interval", "interval", "0s"},
		{"negative timeout", "timeout", "-1s"},
		{"zero current range", "currentRange", "0s"},
		{"sub-millisecond range", "baselineRange", "1500us"},
		{"zero successes", "requiredSuccesses", int64(0)},
		{"unknown action", "onError", map[string]interface{}{"action": "Warn"}},
		{"after with pause", "onNoData", map[string]interface{}{"action": "Pause", "after": int64(2)}},
		{"zero after", "onError", map[string]interface{}{"action": "Proceed", "after": int64(0)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := validHealthCheck()
			obj.Object["spec"].(map[string]interface{})["checks"].([]interface{})[0].(map[string]interface{})[tc.field] = tc.value
			cfg, err := Parse(obj)
			require.ErrorContains(t, err, "checks[0]."+tc.field)
			require.Nil(t, cfg)
		})
	}
}

func TestParseAcceptsSubSecondInterval(t *testing.T) {
	obj := validHealthCheck()
	check := obj.Object["spec"].(map[string]interface{})["checks"].([]interface{})[0].(map[string]interface{})
	check["interval"], check["timeout"], check["currentRange"] = "1.5s", "1µs", "1500ms"
	cfg, err := Parse(obj)
	require.NoError(t, err)
	require.Equal(t, 1500*time.Millisecond, cfg.Checks[0].Interval)
	require.Equal(t, time.Microsecond, cfg.Checks[0].Timeout)
	require.Equal(t, 1500*time.Millisecond, cfg.Checks[0].CurrentRange)
}

func TestDocumentedExample(t *testing.T) {
	data, err := os.ReadFile("../../development/rollout-health-check-example.yaml")
	require.NoError(t, err)
	var object map[string]interface{}
	require.NoError(t, yaml.Unmarshal(data, &object))
	cfg, err := Parse(&unstructured.Unstructured{Object: object})
	require.NoError(t, err)
	require.Equal(t, "rollout-operator-development", cfg.Namespace)
	require.Equal(t, 10*time.Minute, cfg.Checks[0].BaselineRange)
	require.Equal(t, 30*time.Second, cfg.Checks[0].Interval)
	require.Equal(t, ResultPolicy{Action: ActionPause}, cfg.Checks[0].OnError)
	require.Len(t, cfg.Checks, 4)
	require.Equal(t, "block-upload-failure-rate", cfg.Checks[1].Name)
	require.Equal(t, ResultPolicy{Action: ActionPause}, cfg.Checks[1].OnError)
	require.Equal(t, ResultPolicy{Action: ActionProceed, After: 3}, cfg.Checks[1].OnNoData)
	require.Equal(t, "memory-growth", cfg.Checks[2].Name)
	require.Equal(t, ResultPolicy{Action: ActionProceed, After: 5}, cfg.Checks[2].OnError)
	require.Equal(t, ResultPolicy{Action: ActionPause}, cfg.Checks[2].OnNoData)
	require.Equal(t, "canary-only-metric", cfg.Checks[3].Name)
	require.True(t, cfg.Checks[3].Disabled)
	require.False(t, cfg.Checks[0].Disabled || cfg.Checks[1].Disabled || cfg.Checks[2].Disabled)
}
