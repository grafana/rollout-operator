package admission

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/require"
	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	admissionv1 "k8s.io/api/admission/v1"
	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/grafana/rollout-operator/pkg/config"
	"github.com/grafana/rollout-operator/pkg/phased"
)

const phasedControllerUser = "system:serviceaccount:test:rollout-operator"

var phasedTestNow = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func phasedZone(name, deps string) *appsv1.Deployment {
	return &appsv1.Deployment{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}, ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test", Labels: map[string]string{config.RolloutPhasedLabelKey: "true"}, Annotations: map[string]string{config.RolloutDependenciesAnnotationKey: deps, config.RolloutRevisionAnnotationKey: "release-2", "unrelated": "keep"}}}
}
func phasedReview(t *testing.T, next, old *appsv1.Deployment, user string) admissionv1.AdmissionReview {
	t.Helper()
	data, err := json.Marshal(next)
	require.NoError(t, err)
	request := &admissionv1.AdmissionRequest{UID: "request", Namespace: "test", Name: next.Name, Resource: metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}, Kind: metav1.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, Operation: admissionv1.Create, Object: runtime.RawExtension{Raw: data}, UserInfo: authenticationv1.UserInfo{Username: user}}
	if old != nil {
		request.Operation = admissionv1.Update
		request.OldObject.Raw, err = json.Marshal(old)
		require.NoError(t, err)
	}
	return admissionv1.AdmissionReview{Request: request}
}
func applyPhased(t *testing.T, next, old *appsv1.Deployment, user string, now time.Time) *appsv1.Deployment {
	t.Helper()
	review := phasedReview(t, next, old, user)
	response := admitPhasedDeployment(review, phasedControllerUser, now)
	require.True(t, response.Allowed, "%v", response.Result)
	require.Equal(t, review.Request.UID, response.UID)
	data := review.Request.Object.Raw
	if len(response.Patch) > 0 {
		require.Equal(t, admissionv1.PatchTypeJSONPatch, *response.PatchType)
		patch, err := jsonpatch.DecodePatch(response.Patch)
		require.NoError(t, err)
		data, err = patch.Apply(data)
		require.NoError(t, err)
	}
	var result appsv1.Deployment
	require.NoError(t, json.Unmarshal(data, &result))
	require.Equal(t, "keep", result.Annotations["unrelated"])
	return &result
}
func completePhased(t *testing.T, old *appsv1.Deployment) *appsv1.Deployment {
	t.Helper()
	next := old.DeepCopy()
	next.Spec.Paused = false
	next.Annotations[config.RolloutDependencyPhaseAnnotationKey] = config.RolloutDependencyPhaseComplete
	return applyPhased(t, next, old, phasedControllerUser, phasedTestNow)
}

func TestPhasedAdmissionZoneChain(t *testing.T) {
	for _, tc := range []struct {
		name, deps string
		paused     bool
	}{{"zone-a", "", false}, {"zone-b", "zone-a", true}, {"zone-c", "zone-b", true}} {
		t.Run(tc.name, func(t *testing.T) {
			result := applyPhased(t, phasedZone(tc.name, tc.deps), nil, "gitops", phasedTestNow)
			require.Equal(t, tc.paused, result.Spec.Paused)
			if tc.paused {
				require.Equal(t, "waiting", result.Annotations[config.RolloutDependencyPhaseAnnotationKey])
				require.Equal(t, "false", result.Annotations[config.RolloutHadPausedAnnotationKey])
			} else {
				require.Empty(t, result.Annotations[config.RolloutDependencyGateAnnotationKey])
			}
		})
	}
}

func TestPhasedAdmissionReapplicationAndCompletion(t *testing.T) {
	initial := phasedZone("zone-b", "zone-a")
	waiting := applyPhased(t, initial, nil, "gitops", phasedTestNow)
	// Reinvocation on CREATE must not reinterpret our pause as a manual pause.
	reinvoked := admitPhasedDeployment(phasedReview(t, waiting, nil, "gitops"), phasedControllerUser, phasedTestNow)
	require.Empty(t, reinvoked.Patch)
	// Declarative clients can omit operator-owned annotations and set paused=false.
	reapplied := applyPhased(t, initial, waiting, "gitops", phasedTestNow)
	require.True(t, reapplied.Spec.Paused)
	require.Equal(t, waiting.Annotations, reapplied.Annotations)
	forged := waiting.DeepCopy()
	forged.Spec.Paused = false
	forged.Annotations[config.RolloutDependencyPhaseAnnotationKey] = config.RolloutDependencyPhaseComplete
	blocked := applyPhased(t, forged, waiting, "gitops", phasedTestNow)
	require.True(t, blocked.Spec.Paused)
	require.Equal(t, "waiting", blocked.Annotations[config.RolloutDependencyPhaseAnnotationKey])
	complete := completePhased(t, waiting)
	require.False(t, complete.Spec.Paused)
	require.Equal(t, "complete", complete.Annotations[config.RolloutDependencyPhaseAnnotationKey])
	reapplied = applyPhased(t, initial, complete, "gitops", phasedTestNow)
	require.False(t, reapplied.Spec.Paused)
	require.Equal(t, "complete", reapplied.Annotations[config.RolloutDependencyPhaseAnnotationKey])
	// CREATE cannot import completion from a deleted object, even with identical spec.
	recreated := applyPhased(t, complete, nil, "gitops", phasedTestNow)
	require.True(t, recreated.Spec.Paused)
	require.Equal(t, "waiting", recreated.Annotations[config.RolloutDependencyPhaseAnnotationKey])
}

func TestPhasedAdmissionNewRevisionAndDependencyChanges(t *testing.T) {
	complete := completePhased(t, applyPhased(t, phasedZone("zone-b", "zone-a"), nil, "gitops", phasedTestNow))
	for _, change := range []string{"new revision", "rollback", "dependencies", "scale", "whitespace"} {
		t.Run(change, func(t *testing.T) {
			next := complete.DeepCopy()
			switch change {
			case "new revision":
				next.Annotations[config.RolloutRevisionAnnotationKey] = "release-3"
				next.Spec.Template.Annotations = map[string]string{"version": "3"}
			case "rollback":
				next.Annotations[config.RolloutRevisionAnnotationKey] = "rollback-attempt-4"
			case "dependencies":
				next.Annotations[config.RolloutDependenciesAnnotationKey] = "zone-d"
			case "scale":
				n := int32(10)
				next.Spec.Replicas = &n
			case "whitespace":
				next.Annotations[config.RolloutDependenciesAnnotationKey] = " zone-a "
			}
			result := applyPhased(t, next, complete, "gitops", phasedTestNow)
			newGate := change != "scale" && change != "whitespace"
			require.Equal(t, newGate, result.Spec.Paused)
			if newGate {
				require.NotEqual(t, complete.Annotations[config.RolloutDependencyGateAnnotationKey], result.Annotations[config.RolloutDependencyGateAnnotationKey])
				response := admitPhasedDeployment(phasedReview(t, result, complete, "gitops"), phasedControllerUser, phasedTestNow)
				require.Empty(t, response.Patch, "UPDATE reinvocation must be idempotent")
			}
		})
	}
	// A controller completion for the old revision cannot release a new revision.
	next := complete.DeepCopy()
	next.Annotations[config.RolloutRevisionAnnotationKey] = "release-3"
	result := applyPhased(t, next, complete, phasedControllerUser, phasedTestNow)
	require.True(t, result.Spec.Paused)
}

func TestPhasedAdmissionManualPauseAndOptOut(t *testing.T) {
	for _, manual := range []bool{false, true} {
		d := phasedZone("zone-b", "zone-a")
		d.Spec.Paused = manual
		waiting := applyPhased(t, d, nil, "gitops", phasedTestNow)
		complete := completePhased(t, waiting)
		require.Equal(t, manual, complete.Spec.Paused, "promotion must preserve pre-existing manual pause")
		for _, change := range []string{"remove dependencies", "remove opt-in", "bypass"} {
			t.Run(change+"/"+waiting.Annotations[config.RolloutHadPausedAnnotationKey], func(t *testing.T) {
				next := waiting.DeepCopy()
				switch change {
				case "remove dependencies":
					delete(next.Annotations, config.RolloutDependenciesAnnotationKey)
				case "remove opt-in":
					delete(next.Labels, config.RolloutPhasedLabelKey)
				case "bypass":
					next.Annotations[config.RolloutBypassUntilAnnotationKey] = phasedTestNow.Add(time.Minute).Format(time.RFC3339)
				}
				result := applyPhased(t, next, waiting, "gitops", phasedTestNow)
				require.Equal(t, manual, result.Spec.Paused)
				if change != "bypass" {
					require.Empty(t, result.Annotations[config.RolloutDependencyPhaseAnnotationKey])
				}
			})
		}
		// The pause imposed by an old gate is not a new manual pause on revision change.
		next := waiting.DeepCopy()
		next.Annotations[config.RolloutRevisionAnnotationKey] = "release-3"
		advanced := applyPhased(t, next, waiting, "gitops", phasedTestNow)
		require.Equal(t, manual, completePhased(t, advanced).Spec.Paused)
	}
}

func TestPhasedAdmissionBypassExpiryPreservesApprovedIdentity(t *testing.T) {
	waiting := applyPhased(t, phasedZone("zone-b", "zone-a"), nil, "gitops", phasedTestNow)
	next := waiting.DeepCopy()
	next.Annotations[config.RolloutBypassUntilAnnotationKey] = phasedTestNow.Add(time.Minute).Format(time.RFC3339)
	approved := applyPhased(t, next, waiting, "gitops", phasedTestNow)
	require.False(t, approved.Spec.Paused)
	require.Equal(t, "complete", approved.Annotations[config.RolloutDependencyPhaseAnnotationKey])
	for _, change := range []string{"same identity", "remove bypass", "new revision", "new dependencies", "new revision before expiry", "recreated object", "forged approval"} {
		t.Run(change, func(t *testing.T) {
			candidate, old := approved.DeepCopy(), approved
			now := phasedTestNow.Add(time.Minute)
			switch change {
			case "remove bypass":
				delete(candidate.Annotations, config.RolloutBypassUntilAnnotationKey)
			case "new revision":
				candidate.Annotations[config.RolloutRevisionAnnotationKey] = "release-3"
			case "new dependencies":
				candidate.Annotations[config.RolloutDependenciesAnnotationKey] = "zone-d"
			case "new revision before expiry":
				candidate.Annotations[config.RolloutRevisionAnnotationKey] = "release-3"
				now = phasedTestNow.Add(30 * time.Second)
			case "recreated object":
				old = nil
			case "forged approval":
				old = waiting
			}
			result := applyPhased(t, candidate, old, "gitops", now)
			allowed := change == "same identity" || change == "remove bypass" || change == "new revision before expiry"
			require.Equal(t, !allowed, result.Spec.Paused)
			if allowed {
				require.Equal(t, "complete", result.Annotations[config.RolloutDependencyPhaseAnnotationKey])
			} else {
				require.Equal(t, "waiting", result.Annotations[config.RolloutDependencyPhaseAnnotationKey])
			}
		})
	}
}

func TestPhasedAdmissionValidationAndScope(t *testing.T) {
	_, err := NewPhasedDeploymentWebhook("")
	require.Error(t, err)
	handler, err := NewPhasedDeploymentWebhook(phasedControllerUser)
	require.NoError(t, err)
	require.False(t, handler(context.Background(), log.NewNopLogger(), admissionv1.AdmissionReview{}, nil).Allowed)
	for _, scenario := range []string{"missing revision", "bad dependency", "bad bypass", "template without revision", "bad new object", "bad old object", "status", "scale", "delete", "unrelated resource", "not opted in", "dry run"} {
		t.Run(scenario, func(t *testing.T) {
			old := phasedZone("zone-b", "zone-a")
			next := old.DeepCopy()
			switch scenario {
			case "missing revision":
				delete(next.Annotations, config.RolloutRevisionAnnotationKey)
			case "bad dependency":
				next.Annotations[config.RolloutDependenciesAnnotationKey] = "zone-a,"
			case "bad bypass":
				next.Annotations[config.RolloutBypassUntilAnnotationKey] = "tomorrow"
			case "template without revision":
				next.Spec.Template.Annotations = map[string]string{"version": "new"}
			case "not opted in":
				next.Labels = nil
				old.Labels = nil
			}
			review := phasedReview(t, next, old, "gitops")
			switch scenario {
			case "bad new object":
				review.Request.Object.Raw = []byte("{")
			case "bad old object":
				review.Request.OldObject.Raw = nil
			case "status", "scale":
				review.Request.SubResource = scenario
			case "delete":
				review.Request.Operation = admissionv1.Delete
			case "unrelated resource":
				review.Request.Resource.Resource = "statefulsets"
			case "dry run":
				yes := true
				review.Request.DryRun = &yes
			}
			response := handler(context.Background(), log.NewNopLogger(), review, nil)
			switch scenario {
			case "status", "scale", "delete", "unrelated resource", "not opted in":
				require.True(t, response.Allowed)
				require.Empty(t, response.Patch)
			case "dry run":
				require.True(t, response.Allowed)
				require.NotEmpty(t, response.Patch)
			default:
				require.False(t, response.Allowed)
				require.Empty(t, response.Patch)
			}
		})
	}
}

func TestPhasedAdmissionOptInCannotImportCompletion(t *testing.T) {
	completed := completePhased(t, applyPhased(t, phasedZone("zone-b", "zone-a"), nil, "gitops", phasedTestNow))
	old := completed.DeepCopy()
	old.Labels = nil
	result := applyPhased(t, completed, old, "gitops", phasedTestNow)
	require.True(t, result.Spec.Paused)
	require.Equal(t, "waiting", result.Annotations[config.RolloutDependencyPhaseAnnotationKey])
}

func TestPhasedAdmissionBypassPreservesManualPauseAfterExpiry(t *testing.T) {
	for _, preexisting := range []bool{true, false} {
		d := phasedZone("zone-b", "zone-a")
		d.Spec.Paused = preexisting
		waiting := applyPhased(t, d, nil, "gitops", phasedTestNow)
		next := waiting.DeepCopy()
		next.Annotations[config.RolloutBypassUntilAnnotationKey] = phasedTestNow.Add(time.Minute).Format(time.RFC3339)
		approved := applyPhased(t, next, waiting, "gitops", phasedTestNow)
		require.Equal(t, preexisting, approved.Spec.Paused)
		// Also cover a user adding a manual pause after bypass released the gate.
		if !preexisting {
			next = approved.DeepCopy()
			next.Spec.Paused = true
			approved = applyPhased(t, next, approved, "gitops", phasedTestNow)
		}
		expired := applyPhased(t, approved, approved, "gitops", phasedTestNow.Add(time.Minute))
		require.True(t, expired.Spec.Paused)
		require.Equal(t, "complete", expired.Annotations[config.RolloutDependencyPhaseAnnotationKey])
		require.Equal(t, "true", expired.Annotations[config.RolloutHadPausedAnnotationKey])
		next = expired.DeepCopy()
		delete(next.Annotations, config.RolloutBypassUntilAnnotationKey)
		removed := applyPhased(t, next, expired, "gitops", phasedTestNow.Add(time.Minute))
		require.True(t, removed.Spec.Paused)
	}
}

func TestPhasedHealthAdmissionHoldsFirstZoneAndProtectsHistory(t *testing.T) {
	d := phasedZone("a", "")
	d.Annotations[config.RolloutHealthCheckAnnotationKey] = "health"
	d.Annotations[phased.HealthBaselineAnnotation] = "forged"
	waiting := applyPhased(t, d, nil, "gitops", phasedTestNow)
	require.True(t, waiting.Spec.Paused)
	require.Empty(t, waiting.Annotations[phased.HealthBaselineAnnotation])
	next := waiting.DeepCopy()
	next.Annotations[phased.HealthBaselineAnnotation] = "captured"
	denied := applyPhased(t, next, waiting, "gitops", phasedTestNow)
	require.Empty(t, denied.Annotations[phased.HealthBaselineAnnotation])
	saved := applyPhased(t, next, waiting, phasedControllerUser, phasedTestNow)
	require.Equal(t, "captured", saved.Annotations[phased.HealthBaselineAnnotation])
	released := completePhased(t, saved)
	require.False(t, released.Spec.Paused)
	edited := released.DeepCopy()
	edited.Annotations[phased.HealthBaselineAnnotation] = "forged"
	require.Equal(t, "captured", applyPhased(t, edited, released, "gitops", phasedTestNow).Annotations[phased.HealthBaselineAnnotation])
	// A policy correction preserves the historical identity; a new rollout does not.
	edited = released.DeepCopy()
	edited.Annotations[config.RolloutHealthCheckAnnotationKey] = "corrected"
	require.Equal(t, "captured", applyPhased(t, edited, released, "gitops", phasedTestNow).Annotations[phased.HealthBaselineAnnotation])
	edited.Annotations[config.RolloutRevisionAnnotationKey] = "release-3"
	updated := applyPhased(t, edited, released, "gitops", phasedTestNow)
	require.True(t, updated.Spec.Paused)
	require.Empty(t, updated.Annotations[phased.HealthBaselineAnnotation])
	recreated := applyPhased(t, released, nil, "gitops", phasedTestNow)
	require.True(t, recreated.Spec.Paused)
	require.Empty(t, recreated.Annotations[phased.HealthBaselineAnnotation])
}

func TestPhasedHealthManualPauseCanBeWithdrawnWhileHeld(t *testing.T) {
	d := phasedZone("a", "")
	d.Spec.Paused = true
	d.Annotations[config.RolloutHealthCheckAnnotationKey] = "health"
	waiting := applyPhased(t, d, nil, "gitops", phasedTestNow)
	require.Equal(t, "true", waiting.Annotations[config.RolloutHadPausedAnnotationKey])
	reapply := waiting.DeepCopy()
	reapply.Spec.Paused = false
	reapplied := applyPhased(t, reapply, waiting, "gitops", phasedTestNow)
	require.True(t, reapplied.Spec.Paused)
	require.Equal(t, "true", reapplied.Annotations[config.RolloutHadPausedAnnotationKey])
	require.True(t, completePhased(t, reapplied).Spec.Paused, "routine reconciliation must preserve manual pause on release")
	resume := reapplied.DeepCopy()
	resume.Annotations[phased.ResumeGateAnnotation] = reapplied.Annotations[config.RolloutDependencyGateAnnotationKey]
	resumed := applyPhased(t, resume, reapplied, "operator-user", phasedTestNow)
	require.True(t, resumed.Spec.Paused, "resume withdraws manual intent but not the health gate")
	require.Equal(t, "false", resumed.Annotations[config.RolloutHadPausedAnnotationKey])
	reinvoked := applyPhased(t, resumed, reapplied, "operator-user", phasedTestNow)
	require.Equal(t, "false", reinvoked.Annotations[config.RolloutHadPausedAnnotationKey])
	completed := completePhased(t, reinvoked)
	require.False(t, completed.Spec.Paused)
	require.Empty(t, completed.Annotations[phased.ResumeGateAnnotation])
	stale := reapplied.DeepCopy()
	stale.Annotations[phased.ResumeGateAnnotation] = "old-gate"
	require.Equal(t, "true", applyPhased(t, stale, reapplied, "operator-user", phasedTestNow).Annotations[config.RolloutHadPausedAnnotationKey])
}

func TestPhasedHealthInitialMarkerCannotBeForgedOrReused(t *testing.T) {
	d := phasedZone("a", "")
	d.Annotations[config.RolloutHealthCheckAnnotationKey] = "health"
	created := applyPhased(t, d, nil, "gitops", phasedTestNow)
	initial := created.Annotations[phased.HealthInitialRolloutAnnotation]
	require.NotEmpty(t, initial)
	// First opt-in of an existing object is not first-ever deployment.
	existing := d.DeepCopy()
	existing.Labels = nil
	forged := d.DeepCopy()
	forged.Annotations[phased.HealthInitialRolloutAnnotation] = initial
	require.Empty(t, applyPhased(t, forged, existing, "gitops", phasedTestNow).Annotations[phased.HealthInitialRolloutAnnotation])
	// A legitimate marker survives ordinary updates, but not a new revision.
	changed := created.DeepCopy()
	delete(changed.Annotations, phased.HealthInitialRolloutAnnotation)
	require.Equal(t, initial, applyPhased(t, changed, created, "gitops", phasedTestNow).Annotations[phased.HealthInitialRolloutAnnotation])
	changed.Annotations[config.RolloutRevisionAnnotationKey] = "release-3"
	updated := applyPhased(t, changed, created, "gitops", phasedTestNow)
	require.Empty(t, updated.Annotations[phased.HealthInitialRolloutAnnotation])
	newGate := updated.Annotations[config.RolloutDependencyGateAnnotationKey]
	forged = updated.DeepCopy()
	forged.Annotations[phased.HealthInitialRolloutAnnotation] = newGate
	require.Empty(t, applyPhased(t, forged, updated, "gitops", phasedTestNow).Annotations[phased.HealthInitialRolloutAnnotation])
}

func TestPhasedInitialOptInRejectsMarkerOnOldUnprotectedObject(t *testing.T) {
	d := phasedZone("a", "")
	d.Annotations[config.RolloutHealthCheckAnnotationKey] = "health"
	gate, err := phased.GateID(d)
	require.NoError(t, err)
	zero := int32(0)
	d.Spec.Replicas = &zero
	old := d.DeepCopy()
	old.Labels = nil
	old.Annotations[phased.HealthInitialRolloutAnnotation] = gate
	old.Annotations[config.RolloutDependencyGateAnnotationKey] = gate
	old.Annotations[config.RolloutDependencyPhaseAnnotationKey] = config.RolloutDependencyPhaseComplete
	incoming := old.DeepCopy()
	incoming.Labels = d.Labels
	opted := applyPhased(t, incoming, old, "gitops", phasedTestNow)
	require.True(t, opted.Spec.Paused)
	require.Empty(t, opted.Annotations[phased.HealthInitialRolloutAnnotation])
	one := int32(1)
	scaled := opted.DeepCopy()
	scaled.Spec.Replicas = &one
	scaled = applyPhased(t, scaled, opted, "gitops", phasedTestNow)
	require.Empty(t, scaled.Annotations[phased.HealthInitialRolloutAnnotation], "scale-up on the same revision must not restore an untrusted marker")
	require.Equal(t, gate, scaled.Annotations[config.RolloutDependencyGateAnnotationKey])
}
