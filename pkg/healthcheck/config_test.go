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

// Admission owns policy constraints. The parser must still return no usable
// configuration when decoding or runtime construction fails.
func TestParseUnusableConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		value       interface{}
	}{
		{"decode", "checks", "not an array"},
		{"duration", "checks", []interface{}{map[string]interface{}{"name": "check", "timeout": "tomorrow"}}},
		{"empty selector", "selector", map[string]interface{}{"matchLabels": map[string]interface{}{}}},
		{"zero successes", "checks", []interface{}{map[string]interface{}{"name": "check", "requiredSuccesses": int64(0)}}},
		{"zero timeout", "checks", []interface{}{map[string]interface{}{"name": "check", "timeout": "0s"}}},
		{"proceed after zero", "checks", []interface{}{map[string]interface{}{"name": "check", "onError": map[string]interface{}{"action": "Proceed", "after": int64(0)}}}},
		{"pause with after", "checks", []interface{}{map[string]interface{}{"name": "check", "onNoData": map[string]interface{}{"action": "Pause", "after": int64(2)}}}},
		{"unknown action", "checks", []interface{}{map[string]interface{}{"name": "check", "onError": map[string]interface{}{"action": "Warn"}}}},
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
}
