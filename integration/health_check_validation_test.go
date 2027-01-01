//go:build requires_docker

package integration

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	"github.com/grafana/rollout-operator/pkg/healthcheck"
)

// The test installs only the CRD. The API server validates each policy with the CRD schema and its CEL rules.
func TestHealthCheckCRDValidation(t *testing.T) {
	ctx := context.Background()
	cluster := createKindCluster(t)
	crd := loadCustomResourceDefinitionFromDisk(t, "../operations/rollout-operator/crds/rollout-health-check.yaml")
	_, err := cluster.ExtAPI().ApiextensionsV1().CustomResourceDefinitions().Create(ctx, crd, metav1.CreateOptions{})
	require.NoError(t, err)
	resource := cluster.DynK().Resource(schema.GroupVersionResource{Group: healthcheck.RolloutHealthChecksSpecGroup, Version: healthcheck.RolloutHealthChecksVersion, Resource: healthcheck.RolloutHealthChecksPlural}).Namespace("default")
	valid := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": healthcheck.RolloutHealthChecksSpecGroup + "/" + healthcheck.RolloutHealthChecksVersion, "kind": healthcheck.RolloutHealthCheckKind,
		"metadata": map[string]interface{}{"name": "health"},
		"spec": map[string]interface{}{
			"selector":      map[string]interface{}{"matchLabels": map[string]interface{}{"example.com/app": "test"}},
			"prometheusURL": "http://prometheus:9090",
			"checks":        []interface{}{map[string]interface{}{"name": "errors", "query": "sum(rate(errors{${targetMatchers}}[${range}]))", "successQuery": "${current} <= bool ${baseline}"}},
		},
	}}
	var saved *unstructured.Unstructured
	require.Eventually(t, func() bool { saved, err = resource.Create(ctx, valid, metav1.CreateOptions{}); return err == nil }, time.Minute, time.Second)
	_, err = healthcheck.Parse(saved)
	require.NoError(t, err)
	savedCheck := saved.Object["spec"].(map[string]interface{})["checks"].([]interface{})[0].(map[string]interface{})
	require.Equal(t, "5m", savedCheck["currentRange"], "the API server must apply the schema default")
	require.Equal(t, "10m", savedCheck["baselineRange"], "the API server must apply the schema default")
	t.Run("documented example", func(t *testing.T) {
		data, err := os.ReadFile("../development/rollout-health-check-example.yaml")
		require.NoError(t, err)
		example := &unstructured.Unstructured{}
		require.NoError(t, yaml.Unmarshal(data, &example.Object))
		example.SetNamespace("default")
		created, err := resource.Create(ctx, example, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		require.NoError(t, err, "the API server must admit the documented example")
		_, err = healthcheck.Parse(created)
		require.NoError(t, err)
	})
	checksOfSize := func(n int) []interface{} {
		checks := make([]interface{}, n)
		for i := range checks {
			check := valid.DeepCopy().Object["spec"].(map[string]interface{})["checks"].([]interface{})[0].(map[string]interface{})
			check["name"] = fmt.Sprintf("check-%d", i)
			checks[i] = check
		}
		return checks
	}
	labelsOfSize := func(n int) map[string]interface{} {
		labels := map[string]interface{}{}
		for i := 0; i < n; i++ {
			labels[fmt.Sprintf("label-%d", i)] = "value"
		}
		return labels
	}
	query := "${targetMatchers}${range}"
	success := "${current}${baseline}"
	url := "https://prometheus/"
	for _, tc := range []struct {
		name, field string
		value       interface{}
		allowed     bool
	}{
		{"query at limit", "query", query + strings.Repeat("x", 16384-len(query)), true},
		{"query over limit", "query", query + strings.Repeat("x", 16385-len(query)), false},
		{"unicode query byte limit", "query", query + strings.Repeat("é", 8192), false},
		{"success query at limit", "successQuery", success + strings.Repeat("x", 16384-len(success)), true},
		{"success query over limit", "successQuery", success + strings.Repeat("x", 16385-len(success)), false},
		{"name at limit", "name", strings.Repeat("é", 256), true},
		{"name over limit", "name", strings.Repeat("x", 257), false},
		{"URL at limit", "spec.prometheusURL", url + strings.Repeat("x", 8192-len(url)), true},
		{"URL over limit", "spec.prometheusURL", url + strings.Repeat("x", 8193-len(url)), false},
		{"checks at limit", "spec.checks", checksOfSize(64), true},
		{"checks over limit", "spec.checks", checksOfSize(65), false},
		{"labels at limit", "spec.selector.matchLabels", labelsOfSize(128), true},
		{"labels over limit", "spec.selector.matchLabels", labelsOfSize(129), false},
		{"missing URL", "spec.prometheusURL", nil, false},
		{"missing selector", "spec.selector", nil, false},
		{"missing checks", "spec.checks", nil, false},
		{"missing query", "query", nil, false},
		{"missing name", "name", nil, false},
		{"IPv6 URL", "spec.prometheusURL", " https://[::1]:9090/path?q=x ", true},
		{"at sign in path", "spec.prometheusURL", "http://prometheus:9090/a@b", true},
		{"user and password in URL", "spec.prometheusURL", "https://user:pass@[::1]:9090/path", false},
		{"user in URL", "spec.prometheusURL", "http://user@prometheus:9090", false},
		{"bad scheme", "spec.prometheusURL", "file:///tmp/data", false},
		{"missing host", "spec.prometheusURL", "http://:9090", false},
		{"invalid URL", "spec.prometheusURL", "http://host/%zz", false},
		{"empty selector", "spec.selector.matchLabels", map[string]interface{}{}, false},
		{"bad label key", "spec.selector.matchLabels", map[string]interface{}{"bad key": "ok"}, false},
		{"bad label value", "spec.selector.matchLabels", map[string]interface{}{"app": "bad value"}, false},
		{"long label key", "spec.selector.matchLabels", map[string]interface{}{strings.Repeat("x", 64): "ok"}, false},
		{"empty label value", "spec.selector.matchLabels", map[string]interface{}{"app": ""}, true},
		{"empty checks", "spec.checks", []interface{}{}, false},
		{"blank name", "name", " \t\n", false},
		{"trimmed name", "name", " errors ", true},
		{"missing target", "query", "sum(up[${range}])", false},
		{"missing range", "query", "up{${targetMatchers}}", false},
		{"unknown query token", "query", "${typo} + up{${targetMatchers}}[${range}]", false},
		{"missing current", "successQuery", "1 < bool ${baseline}", false},
		{"missing baseline", "successQuery", "${current} < bool 1", false},
		{"nested token without outer close", "query", "${range${targetMatchers} [${range}]", false},
		{"nested success token", "successQuery", "${baseline${current}} ${baseline}", false},
		{"incomplete placeholder", "query", "${unclosed up{${targetMatchers}}[${range}]", false},
		{"trailing incomplete placeholder", "query", "up{${targetMatchers}}[${range}] ${unclosed", true},
		{"nested query token", "query", "${outer${range}} up{${targetMatchers}}[${range}]", false},
		{"unknown success token", "successQuery", "${current} < bool (${baseline} + ${typo})", false},
		{"zero duration", "currentRange", "0s", false},
		{"negative duration", "baselineRange", "-1m", false},
		{"invalid duration", "interval", "tomorrow", false},
		{"duration overflow", "timeout", "999999999999999h", false},
		{"fractional duration", "interval", "1.5s", true},
		{"compound duration", "baselineRange", "1h2m3s", true},
		{"millisecond range", "currentRange", "1500ms", true},
		{"fractional range", "currentRange", "1.5m", false},
		{"microsecond range", "baselineRange", "1µs", false},
		{"zero millisecond range", "currentRange", "0ms", false},
		{"range at limit", "currentRange", strings.Repeat("1s", 30) + "10ms", true},
		{"range over limit", "currentRange", strings.Repeat("1s", 30) + "100ms", false},
		{"microseconds", "timeout", "1µs", true},
		{"zero successes", "requiredSuccesses", int64(0), false},
		{"fractional successes", "requiredSuccesses", 1.5, false},
		{"nonboolean disabled", "disabled", "true", false},
		{"disabled", "disabled", true, true},
		{"missing action", "onError", map[string]interface{}{}, false},
		{"unknown action", "onNoData", map[string]interface{}{"action": "Warn"}, false},
		{"pause after", "onError", map[string]interface{}{"action": "Pause", "after": int64(2)}, false},
		{"zero after", "onNoData", map[string]interface{}{"action": "Proceed", "after": int64(0)}, false},
		{"fractional after", "onError", map[string]interface{}{"action": "Proceed", "after": 1.5}, false},
		{"proceed default", "onError", map[string]interface{}{"action": "Proceed"}, true},
		{"proceed threshold", "onNoData", map[string]interface{}{"action": "Proceed", "after": int64(3)}, true},
		{"duplicate names", "duplicate", "errors", false},
		{"trimmed duplicate names", "duplicate", " errors ", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := valid.DeepCopy()
			spec := obj.Object["spec"].(map[string]interface{})
			checks := spec["checks"].([]interface{})
			if strings.HasPrefix(tc.field, "spec.") {
				if tc.value == nil {
					unstructured.RemoveNestedField(obj.Object, strings.Split(tc.field, ".")...)
				} else {
					require.NoError(t, unstructured.SetNestedField(obj.Object, tc.value, strings.Split(tc.field, ".")...))
				}
			} else if tc.field == "duplicate" {
				other := obj.DeepCopy().Object["spec"].(map[string]interface{})["checks"].([]interface{})[0].(map[string]interface{})
				other["name"] = tc.value
				spec["checks"] = append(checks, other)
			} else {
				if tc.value == nil {
					delete(checks[0].(map[string]interface{}), tc.field)
				} else {
					checks[0].(map[string]interface{})[tc.field] = tc.value
				}
			}
			obj.SetName("candidate")
			created, createErr := resource.Create(ctx, obj, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
			obj.SetName(saved.GetName())
			obj.SetResourceVersion(saved.GetResourceVersion())
			_, updateErr := resource.Update(ctx, obj, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}})
			for _, err := range []error{createErr, updateErr} {
				if tc.allowed {
					require.NoError(t, err)
				} else {
					require.True(t, apierrors.IsInvalid(err), "expected validation rejection, got %v", err)
				}
			}
			if tc.allowed {
				_, err := healthcheck.Parse(created)
				require.NoError(t, err, "Parse must accept each object that the API server admits")
			}
		})
	}
}
