// Package phased defines the contract for ordered, opt-in Deployment rollouts.
// It contains no watches, timers, health queries, or workload mutations.
package phased

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/grafana/rollout-operator/pkg/config"
)

func IsOptedIn(d *appsv1.Deployment) bool {
	return d != nil && d.Labels[config.RolloutPhasedLabelKey] == config.RolloutPhasedLabelValue
}

// Dependencies returns sorted, deduplicated names of predecessor Deployments.
// An empty annotation identifies a first zone. Malformed nonempty lists fail
// validation rather than accidentally turning a dependent zone into a first zone.
func Dependencies(d *appsv1.Deployment) ([]string, error) {
	if d == nil {
		return nil, nil
	}
	raw := strings.TrimSpace(d.Annotations[config.RolloutDependenciesAnnotationKey])
	if raw == "" {
		return nil, nil
	}
	seen := map[string]bool{}
	var names []string
	for _, item := range strings.Split(raw, ",") {
		name := strings.TrimSpace(item)
		if problems := validation.IsDNS1123Subdomain(name); len(problems) > 0 {
			return nil, fmt.Errorf("invalid Deployment dependency %q: %s", name, strings.Join(problems, "; "))
		}
		if name == d.Name {
			return nil, fmt.Errorf("deployment %s cannot depend on itself", name)
		}
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names, nil
}

func Revision(d *appsv1.Deployment) string {
	if d == nil {
		return ""
	}
	return strings.TrimSpace(d.Annotations[config.RolloutRevisionAnnotationKey])
}

// ValidateContract is local validation only. Missing predecessors and cycles
// require a namespace snapshot and are checked separately by ValidateDependencies.
func ValidateContract(d *appsv1.Deployment) error {
	if !IsOptedIn(d) {
		return nil
	}
	if Revision(d) == "" {
		return fmt.Errorf("%s is required on every phased Deployment, including the first zone", config.RolloutRevisionAnnotationKey)
	}
	if _, err := Dependencies(d); err != nil {
		return err
	}
	_, _, err := BypassUntil(d)
	return err
}

func BypassUntil(d *appsv1.Deployment) (time.Time, bool, error) {
	if d == nil {
		return time.Time{}, false, nil
	}
	raw := strings.TrimSpace(d.Annotations[config.RolloutBypassUntilAnnotationKey])
	if raw == "" {
		return time.Time{}, false, nil
	}
	until, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("invalid %s: %w", config.RolloutBypassUntilAnnotationKey, err)
	}
	return until, true, nil
}

func BypassActive(d *appsv1.Deployment, now time.Time) bool {
	until, present, err := BypassUntil(d)
	return err == nil && present && now.Before(until)
}

// GateID binds completion to the revision, pod template and dependency set.
// Replicas are intentionally excluded. State belongs to the Deployment object:
// CREATE must never inherit caller-supplied completion from an earlier object.
func GateID(d *appsv1.Deployment) (string, error) {
	if err := ValidateContract(d); err != nil {
		return "", err
	}
	if !IsOptedIn(d) {
		return "", nil
	}
	deps, err := Dependencies(d)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal([]interface{}{Revision(d), d.Spec.Template, deps})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// ValidateDependencies checks all reachable predecessor links, including cycles
// upstream of start. A missing or nonparticipating predecessor is an error, not
// evidence that a gate has passed. The caller supplies one namespace snapshot;
// admission itself does not query the API or require creation order.
func ValidateDependencies(start *appsv1.Deployment, deployments map[string]*appsv1.Deployment) error {
	if start == nil {
		return fmt.Errorf("starting Deployment is required")
	}
	visiting, done := map[string]bool{}, map[string]bool{}
	var walk func(*appsv1.Deployment) error
	walk = func(d *appsv1.Deployment) error {
		if d.Namespace != start.Namespace {
			return fmt.Errorf("dependency %s must be in namespace %s", d.Name, start.Namespace)
		}
		if !IsOptedIn(d) {
			return fmt.Errorf("dependency %s is not opted into phased rollouts", d.Name)
		}
		if visiting[d.Name] {
			return fmt.Errorf("deployment dependency cycle at %s", d.Name)
		}
		if done[d.Name] {
			return nil
		}
		if err := ValidateContract(d); err != nil {
			return fmt.Errorf("deployment %s: %w", d.Name, err)
		}
		visiting[d.Name] = true
		deps, _ := Dependencies(d)
		for _, name := range deps {
			next := deployments[name]
			if name == start.Name {
				next = start
			}
			if next == nil || next.Name != name {
				return fmt.Errorf("missing Deployment dependency %s", name)
			}
			if err := walk(next); err != nil {
				return err
			}
		}
		delete(visiting, d.Name)
		done[d.Name] = true
		return nil
	}
	return walk(start)
}

// IsFullyRolledOut requires observed, updated, ready and available replicas with
// no deletion in progress or old/surplus replicas. It does not evaluate a health policy.
func IsFullyRolledOut(d *appsv1.Deployment) bool {
	if d == nil || d.DeletionTimestamp != nil || d.Spec.Paused || d.Status.ObservedGeneration < d.Generation || (d.Status.TerminatingReplicas != nil && *d.Status.TerminatingReplicas > 0) {
		return false
	}
	desired := int32(1)
	if d.Spec.Replicas != nil {
		desired = *d.Spec.Replicas
	}
	return d.Status.Replicas == desired && d.Status.UpdatedReplicas == desired && d.Status.ReadyReplicas == desired && d.Status.AvailableReplicas == desired
}

// DependencyReady rejects a ready predecessor that still runs an older release.
func DependencyReady(d *appsv1.Deployment, revision string) bool {
	return revision != "" && IsOptedIn(d) && Revision(d) == revision && IsFullyRolledOut(d)
}
