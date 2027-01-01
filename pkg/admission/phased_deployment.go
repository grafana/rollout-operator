package admission

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-kit/log"
	admissionv1 "k8s.io/api/admission/v1"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/grafana/rollout-operator/pkg/config"
	"github.com/grafana/rollout-operator/pkg/phased"
)

const PhasedDeploymentWebhookPath = "/admission/phased-deployment"

var phasedStateKeys = []string{config.RolloutDependencyGateAnnotationKey, config.RolloutDependencyPhaseAnnotationKey, config.RolloutHadPausedAnnotationKey, phased.HealthBaselineAnnotation, phased.HealthInitialRolloutAnnotation, phased.ResumeGateAnnotation, phased.RecoveryCheckpointAnnotation, phased.RecoveryGateAnnotation}

type phasedPatchOp struct {
	Op    string      `json:"op"`
	Path  string      `json:"path"`
	Value interface{} `json:"value,omitempty"`
}

// NewPhasedDeploymentWebhook builds an admission handler. Runtime wiring
// must supply the authenticated username of the controller's service account;
// only that identity may complete a gate without an active bypass. This does not register
// an HTTP endpoint or a MutatingWebhookConfiguration.
func NewPhasedDeploymentWebhook(controllerUsername string) (AdmitV1Func, error) {
	if strings.TrimSpace(controllerUsername) == "" {
		return nil, fmt.Errorf("phased Deployment controller username is required")
	}
	return func(_ context.Context, _ log.Logger, review admissionv1.AdmissionReview, _ *kubernetes.Clientset) *admissionv1.AdmissionResponse {
		return admitPhasedDeployment(review, controllerUsername, time.Now())
	}, nil
}

func admitPhasedDeployment(review admissionv1.AdmissionReview, controllerUsername string, now time.Time) *admissionv1.AdmissionResponse {
	req := review.Request
	if req == nil {
		return &admissionv1.AdmissionResponse{Allowed: false, Result: &metav1.Status{Code: http.StatusBadRequest, Message: "admission request is required"}}
	}
	response := &admissionv1.AdmissionResponse{Allowed: true, UID: req.UID}
	deny := func(err error) *admissionv1.AdmissionResponse {
		response.Allowed = false
		response.Result = &metav1.Status{Code: http.StatusBadRequest, Message: err.Error()}
		return response
	}
	if req.Resource.Group != "apps" || req.Resource.Version != "v1" || req.Resource.Resource != "deployments" || req.SubResource != "" || (req.Operation != admissionv1.Create && req.Operation != admissionv1.Update) {
		return response
	}
	decode := func(raw []byte) (*appsv1.Deployment, error) {
		obj, _, err := codecs.UniversalDeserializer().Decode(raw, nil, nil)
		if err != nil {
			return nil, err
		}
		dep, ok := obj.(*appsv1.Deployment)
		if !ok {
			return nil, fmt.Errorf("expected apps/v1 Deployment, got %T", obj)
		}
		return dep, nil
	}
	dep, err := decode(req.Object.Raw)
	if err != nil {
		return deny(err)
	}
	var old *appsv1.Deployment
	if req.Operation == admissionv1.Update {
		old, err = decode(req.OldObject.Raw)
		if err != nil {
			return deny(fmt.Errorf("old Deployment is required: %w", err))
		}
	}
	if !phased.IsOptedIn(dep) && !phased.IsOptedIn(old) {
		return response
	}
	if err := phased.ValidateContract(dep); err != nil {
		return deny(err)
	}
	if phased.IsOptedIn(dep) && phased.IsOptedIn(old) && phased.Revision(dep) == phased.Revision(old) && !equality.Semantic.DeepEqual(dep.Spec.Template, old.Spec.Template) {
		return deny(fmt.Errorf("pod template changes require a new %s, including rollback", config.RolloutRevisionAnnotationKey))
	}
	deps, err := phased.Predecessor(dep)
	if err != nil && phased.IsOptedIn(dep) {
		return deny(err)
	}
	desired := map[string]string{}
	paused := dep.Spec.Paused
	oldPhase, oldGate, hadPaused := "", "", false
	if phased.IsOptedIn(old) {
		oldPhase = old.Annotations[config.RolloutDependencyPhaseAnnotationKey]
		oldGate = old.Annotations[config.RolloutDependencyGateAnnotationKey]
		hadPaused = old.Annotations[config.RolloutHadPausedAnnotationKey] == "true"
	}
	oldHeld := phased.IsOptedIn(old) && oldGate != "" && oldPhase == config.RolloutDependencyPhaseWaiting
	if !phased.IsOptedIn(dep) || (deps == "" && !phased.HasHealthBinding(dep)) {
		// Remove state on opt-out or when a Deployment becomes a first zone. Only
		// release a pause actually imposed by our old gate, preserving manual pause.
		if oldHeld {
			paused = hadPaused
		}
	} else {
		gate, err := phased.GateID(dep)
		if err != nil {
			return deny(err)
		}
		if !oldHeld {
			hadPaused = dep.Spec.Paused || (old != nil && old.Spec.Paused && oldGate != gate)
			// Admission can be reinvoked with our previous patch already applied but
			// the same OldObject. Preserve its pause-intent marker for a new waiting
			// gate; never accept caller-supplied completion this way.
			if dep.Spec.Paused && dep.Annotations[config.RolloutDependencyGateAnnotationKey] == gate && dep.Annotations[config.RolloutDependencyPhaseAnnotationKey] == config.RolloutDependencyPhaseWaiting {
				if value := dep.Annotations[config.RolloutHadPausedAnnotationKey]; value == "true" || value == "false" {
					hadPaused = value == "true"
				}
			}
		}
		phase := config.RolloutDependencyPhaseWaiting
		if oldGate == gate && oldPhase == config.RolloutDependencyPhaseComplete {
			phase = config.RolloutDependencyPhaseComplete
		}
		// Controller promotion must refer to the current persisted waiting gate.
		if req.UserInfo.Username == controllerUsername && oldHeld && oldGate == gate && dep.Annotations[config.RolloutDependencyGateAnnotationKey] == gate && dep.Annotations[config.RolloutDependencyPhaseAnnotationKey] == config.RolloutDependencyPhaseComplete {
			phase = config.RolloutDependencyPhaseComplete
		}
		if phased.BypassActive(dep, now) {
			// Expiry stops new bypass approvals; it does not revoke approval
			// already persisted for this rollout identity.
			phase = config.RolloutDependencyPhaseComplete
		}
		if phased.HasHealthBinding(dep) {
			if req.Operation == admissionv1.Create || (phased.IsOptedIn(old) && oldGate == gate && old.Annotations[phased.HealthInitialRolloutAnnotation] == gate) {
				desired[phased.HealthInitialRolloutAnnotation] = gate
			}
		}
		// Historical samples are controller-owned. Never trust incoming history
		// on CREATE, a new identity, or an ordinary user update.
		if phased.HasHealthBinding(dep) && old != nil && oldGate == gate {
			baseline := old.Annotations[phased.HealthBaselineAnnotation]
			if req.UserInfo.Username == controllerUsername && oldHeld {
				baseline = dep.Annotations[phased.HealthBaselineAnnotation]
			}
			if baseline != "" {
				desired[phased.HealthBaselineAnnotation] = baseline
			}
		}
		// spec.paused=false is also routinely sent by declarative clients.
		// Only an explicit request naming the persisted gate withdraws manual intent.
		if oldHeld && oldGate == gate && dep.Annotations[phased.ResumeGateAnnotation] == gate && req.UserInfo.Username != controllerUsername {
			hadPaused = false
			if phase == config.RolloutDependencyPhaseWaiting {
				desired[phased.ResumeGateAnnotation] = gate
			}
		}
		preserveRecoveryState(dep, old, gate, oldGate, oldHeld, req.UserInfo.Username == controllerUsername, desired)
		desired[config.RolloutDependencyGateAnnotationKey] = gate
		desired[config.RolloutDependencyPhaseAnnotationKey] = phase
		desired[config.RolloutHadPausedAnnotationKey] = strconv.FormatBool(hadPaused)
		switch phase {
		case config.RolloutDependencyPhaseWaiting:
			paused = true
		case config.RolloutDependencyPhaseComplete:
			if oldHeld {
				paused = hadPaused
			}
		}
	}
	var ops []phasedPatchOp
	if paused != dep.Spec.Paused {
		ops = append(ops, phasedPatchOp{Op: "add", Path: "/spec/paused", Value: paused})
	}
	if len(desired) > 0 && dep.Annotations == nil {
		ops = append(ops, phasedPatchOp{Op: "add", Path: "/metadata/annotations", Value: map[string]string{}})
	}
	for _, key := range phasedStateKeys {
		current, present := dep.Annotations[key]
		value, wanted := desired[key]
		path := "/metadata/annotations/" + strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")
		if wanted && (!present || current != value) {
			ops = append(ops, phasedPatchOp{Op: "add", Path: path, Value: value})
		}
		if !wanted && present {
			ops = append(ops, phasedPatchOp{Op: "remove", Path: path})
		}
	}
	if len(ops) == 0 {
		return response
	}
	patch, err := json.Marshal(ops)
	if err != nil {
		return deny(err)
	}
	patchType := admissionv1.PatchTypeJSONPatch
	response.PatchType, response.Patch = &patchType, patch
	return response
}

// Recovery metadata is derived from persisted objects, never incoming user
// annotations. CREATE/recreation cannot import a previous workload's checkpoint.
func preserveRecoveryState(dep, old *appsv1.Deployment, gate, oldGate string, oldHeld, controller bool, desired map[string]string) {
	if !phased.HasHealthBinding(dep) || old == nil || old.UID == "" || dep.UID != old.UID {
		return
	}
	oldIdentity, err := phased.GateID(old)
	if err != nil {
		return
	}
	cp, valid := phased.ReadRecoveryCheckpoint(old)
	_, oldRecovery := phased.Recovery(old)
	protected := phased.IsOptedIn(old) && oldGate == oldIdentity && oldGate != ""
	valid = valid && protected && (cp.UpgradeGate == oldGate || oldRecovery)
	if gate == oldGate && protected {
		// Only the controller may fill history while the current gate is held.
		if controller && oldHeld {
			if value := dep.Annotations[phased.RecoveryCheckpointAnnotation]; value != "" {
				desired[phased.RecoveryCheckpointAnnotation] = value
			}
		} else if valid {
			desired[phased.RecoveryCheckpointAnnotation] = old.Annotations[phased.RecoveryCheckpointAnnotation]
		}
		if oldRecovery && valid {
			desired[phased.RecoveryGateAnnotation] = gate
		}
		return
	}
	if gate == oldIdentity {
		return
	}
	if valid && cp.Template == phased.TemplateFingerprint(dep.Spec.Template) &&
		(phased.TemplateFingerprint(old.Spec.Template) != cp.Template || oldRecovery) {
		desired[phased.RecoveryCheckpointAnnotation] = old.Annotations[phased.RecoveryCheckpointAnnotation]
		desired[phased.RecoveryGateAnnotation] = gate
		return
	}
	// A waiting zone has not started its requested version; retain its previous
	// version through another forward request rather than checkpointing that request.
	if valid && (oldHeld || !phased.IsFullyRolledOut(old)) {
		cp.UpgradeGate = gate
	} else if phased.IsFullyRolledOut(old) {
		cp = &phased.RecoveryCheckpoint{WorkloadUID: old.UID, UpgradeGate: gate, Template: phased.TemplateFingerprint(old.Spec.Template)}
	} else {
		return
	}
	data, _ := json.Marshal(cp)
	desired[phased.RecoveryCheckpointAnnotation] = string(data)
}
