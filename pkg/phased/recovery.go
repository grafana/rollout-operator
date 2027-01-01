package phased

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

const RecoveryCheckpointAnnotation = "grafana.com/rollout-recovery-checkpoint"
const RecoveryGateAnnotation = "grafana.com/rollout-recovery-gate"

// RecoveryCheckpoint is a single bounded record, never a release history.
// Admission records the previous template; the controller fills historical pods
// and time immediately before replacing them. An unstarted zone has no timestamp.
type RecoveryCheckpoint struct {
	WorkloadUID types.UID     `json:"workloadUID"`
	UpgradeGate string        `json:"upgradeGate"`
	Template    string        `json:"template"`
	StartedAt   time.Time     `json:"startedAt,omitempty"`
	Pods        []RecoveryPod `json:"pods,omitempty"`
}

type RecoveryPod struct {
	Name string    `json:"name"`
	UID  types.UID `json:"uid"`
	Zone string    `json:"zone,omitempty"`
}

// TemplateFingerprint includes the entire requested pod template. The hash label
// is a ReplicaSet implementation detail, not part of the desired version.
func TemplateFingerprint(template corev1.PodTemplateSpec) string {
	copy := template.DeepCopy()
	delete(copy.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
	data, _ := json.Marshal(copy)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func ReadRecoveryCheckpoint(d *appsv1.Deployment) (*RecoveryCheckpoint, bool) {
	if d == nil {
		return nil, false
	}
	var cp RecoveryCheckpoint
	if json.Unmarshal([]byte(d.Annotations[RecoveryCheckpointAnnotation]), &cp) != nil || cp.WorkloadUID != d.UID || cp.WorkloadUID == "" || cp.Template == "" || cp.UpgradeGate == "" {
		return nil, false
	}
	return &cp, true
}

// Recovery is authorized only by admission for a new desired identity that
// returns to the exact recorded previous template. It never changes spec.template.
func Recovery(d *appsv1.Deployment) (*RecoveryCheckpoint, bool) {
	if !IsOptedIn(d) {
		return nil, false
	}
	gate, err := GateID(d)
	if err != nil || d.Annotations[RecoveryGateAnnotation] != gate {
		return nil, false
	}
	cp, ok := ReadRecoveryCheckpoint(d)
	if !ok || cp.UpgradeGate == gate || cp.Template != TemplateFingerprint(d.Spec.Template) {
		return nil, false
	}
	return cp, true
}
