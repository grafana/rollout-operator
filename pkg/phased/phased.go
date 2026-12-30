// Package phased defines the contract for ordered, opt-in Deployment rollouts.
// It contains no watches, timers, health queries, or workload mutations.
package phased

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/grafana/rollout-operator/pkg/config"
)

func IsOptedIn(d *appsv1.Deployment) bool {
	return d != nil && d.Labels[config.RolloutPhasedLabelKey] == config.RolloutPhasedLabelValue
}

// Predecessor returns the single preceding Deployment in the same namespace.
// An empty annotation identifies the first zone; lists and self-links are invalid.
func Predecessor(d *appsv1.Deployment) (string, error) {
	if d == nil {
		return "", nil
	}
	name := strings.TrimSpace(d.Annotations[config.RolloutDependenciesAnnotationKey])
	if name == "" {
		return "", nil
	}
	if problems := validation.IsDNS1123Subdomain(name); len(problems) > 0 {
		return "", fmt.Errorf("invalid Deployment predecessor %q: %s", name, strings.Join(problems, "; "))
	}
	if name == d.Name {
		return "", fmt.Errorf("deployment %s cannot depend on itself", name)
	}
	return name, nil
}

// HasHealthBinding means this zone must capture history before starting and
// have its own health evaluated before a successor can start.
func HasHealthBinding(d *appsv1.Deployment) bool {
	return d != nil && strings.TrimSpace(d.Annotations[config.RolloutHealthCheckAnnotationKey]) != ""
}

// ResumeGateAnnotation explicitly withdraws a saved manual pause for one gate.
// Admission retains it while waiting for reinvocation and removes it on completion.
const ResumeGateAnnotation = "grafana.com/rollout-resume-gate"

const HealthBaselineAnnotation = "grafana.com/rollout-deployment-health-baseline"

// HealthInitialRolloutAnnotation is assigned by admission only on CREATE. An
// empty pod list alone is never evidence that a workload has no prior version.
const HealthInitialRolloutAnnotation = "grafana.com/rollout-deployment-health-initial"

func Revision(d *appsv1.Deployment) string {
	if d == nil {
		return ""
	}
	return strings.TrimSpace(d.Annotations[config.RolloutRevisionAnnotationKey])
}

// ValidateContract is local validation only. Missing predecessors and cycles
// require a namespace snapshot and are checked separately by ValidateChain.
func ValidateContract(d *appsv1.Deployment) error {
	if !IsOptedIn(d) {
		return nil
	}
	if Revision(d) == "" {
		return fmt.Errorf("%s is required on every phased Deployment, including the first zone", config.RolloutRevisionAnnotationKey)
	}
	if _, err := Predecessor(d); err != nil {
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

// GateID binds completion to the revision, pod template and predecessor.
// Replicas are intentionally excluded. State belongs to the Deployment object:
// CREATE must never inherit caller-supplied completion from an earlier object.
func GateID(d *appsv1.Deployment) (string, error) {
	if err := ValidateContract(d); err != nil {
		return "", err
	}
	if !IsOptedIn(d) {
		return "", nil
	}
	deps, err := Predecessor(d)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal([]interface{}{Revision(d), d.Spec.Template, deps})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// ValidateChain walks the single predecessor chain. Missing workloads, cycles,
// namespace changes and nonparticipating predecessors fail closed.
func ValidateChain(start *appsv1.Deployment, deployments map[string]*appsv1.Deployment) error {
	if start == nil {
		return fmt.Errorf("starting Deployment is required")
	}
	seen := map[string]bool{}
	for d := start; ; {
		if d.Namespace != start.Namespace || !IsOptedIn(d) {
			return fmt.Errorf("dependency %s must participate in namespace %s", d.Name, start.Namespace)
		}
		if seen[d.Name] {
			return fmt.Errorf("deployment dependency cycle at %s", d.Name)
		}
		seen[d.Name] = true
		successor := ""
		for _, other := range deployments {
			if !IsOptedIn(other) || other.Namespace != start.Namespace {
				continue
			}
			previous, err := Predecessor(other)
			if err == nil && previous == d.Name {
				if successor != "" && successor != other.Name {
					return fmt.Errorf("deployment chain forks after %s", d.Name)
				}
				successor = other.Name
			}
		}
		if err := ValidateContract(d); err != nil {
			return fmt.Errorf("deployment %s: %w", d.Name, err)
		}
		name, _ := Predecessor(d)
		if name == "" {
			return nil
		}
		d = deployments[name]
		if name == start.Name {
			d = start
		}
		if d == nil || d.Name != name {
			return fmt.Errorf("missing Deployment dependency %s", name)
		}
	}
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
