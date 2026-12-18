/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package logic

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	vpa_types "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	vpa_api_util "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/vpa"
)

const (
	targetConflictReason   = "MultipleActiveVPATargetsFound"
	noTargetConflictReason = "NoConflictingActiveVPATargets"
)

// targetConflictPatchAttempts bounds how often a TargetConflict patch is retried
// when other writers keep changing the VPA's conditions.
const targetConflictPatchAttempts = 3

// warnedSet holds the VPAs the updater has already emitted a TargetConflict
// Warning for. It lives in memory so that another component rewriting the VPA
// status and dropping the condition does not make the updater warn again.
type warnedSet = sets.Set[types.NamespacedName]

// reconcileTargetConflicts groups the given VPAs by their targetRef. Within
// each group of active VPAs (update mode Auto or Recreate, or Off/Initial with a
// startupBoost) it picks the controlling VPA with vpa_api_util.Stronger, the
// same logic the admission controller and updater use to choose a VPA for a
// pod. Every other VPA in the group gets the TargetConflict condition set to
// True, naming the controlling VPA. The controlling VPA is left untouched.
// VPAs that are not in conflict, or are no longer eligible, have a previously
// set TargetConflict condition cleared.
func (u *updater) reconcileTargetConflicts(vpaList []*vpa_types.VerticalPodAutoscaler) {
	next := sets.New[types.NamespacedName]()
	vpaGroups := make(map[string][]*vpa_types.VerticalPodAutoscaler, len(vpaList))
	var ineligible []*vpa_types.VerticalPodAutoscaler
	for _, vpa := range vpaList {
		if slices.Contains(u.ignoredNamespaces, vpa.Namespace) {
			continue
		}
		if vpa.Spec.TargetRef == nil {
			ineligible = append(ineligible, vpa)
			continue
		}
		// Off and Initial VPAs never evict or resize running pods, so they can't
		// conflict from the updater's point of view (unless a startupBoost makes them act).
		mode := vpa_api_util.GetUpdateMode(vpa)
		if (mode == vpa_types.UpdateModeOff || mode == vpa_types.UpdateModeInitial) &&
			!vpa_api_util.HasStartupBoost(vpa) {
			ineligible = append(ineligible, vpa)
			continue
		}
		key := vpa_api_util.TargetRefIndexKey(vpa.Namespace, vpa.Spec.TargetRef.Kind, vpa.Spec.TargetRef.Name)
		vpaGroups[key] = append(vpaGroups[key], vpa)
	}

	for _, group := range vpaGroups {
		controlling := group[0]
		for _, vpa := range group[1:] {
			if vpa_api_util.Stronger(vpa, controlling) {
				controlling = vpa
			}
		}
		for _, vpa := range group {
			if vpa == controlling {
				// The controlling VPA (or the only VPA) is never in conflict.
				u.updateTargetConflictCondition(vpa, "", next)
				continue
			}
			u.updateTargetConflictCondition(vpa, controlling.Name, next)
		}
	}

	// VPAs that became ineligible (e.g. switched to Off, or dropped their
	// targetRef) may still carry a stale TargetConflict=True condition.
	// updateTargetConflictCondition is a no-op if there never was one.
	for _, vpa := range ineligible {
		u.updateTargetConflictCondition(vpa, "", next)
	}
	u.warnedConflicts = next
}

// updateTargetConflictCondition patches the TargetConflict condition on a
// single VPA if it needs to change, and emits a Warning/Normal event only on
// a state transition (conflict appearing or clearing). controllingVpaName is
// the name of the VPA that controls the target instead of this one; an empty
// string means this VPA is not in conflict.
func (u *updater) updateTargetConflictCondition(vpa *vpa_types.VerticalPodAutoscaler, controllingVpaName string, next warnedSet) {
	conflicting := controllingVpaName != ""
	wasConflicting := false
	if c := getVpaCondition(&vpa.Status, vpa_types.TargetConflict); c != nil {
		wasConflicting = c.Status == corev1.ConditionTrue
	}
	// Nothing to do: no conflict now and none previously recorded.
	if !conflicting && !wasConflicting {
		return
	}

	// transitioned is true only when the conflict appears or clears. While a
	// conflict persists we still rebuild the condition, because the controlling
	// VPA (and so the message) can change without a transition; the patch is
	// skipped when nothing differs.
	key := types.NamespacedName{Namespace: vpa.Namespace, Name: vpa.Name}
	// Reading a nil set is safe, so tests may leave warnedConflicts unset.
	alreadyWarned := u.warnedConflicts.Has(key)
	if conflicting && alreadyWarned {
		next.Insert(key) // keep suppressing repeats on the next loop
	}
	warn := conflicting && !wasConflicting && !alreadyWarned
	cleared := !conflicting && wasConflicting
	transitioned := warn || cleared

	condStatus := corev1.ConditionFalse
	reason := noTargetConflictReason
	message := "No conflicting active VPAs found for this target."
	if conflicting {
		condStatus = corev1.ConditionTrue
		reason = targetConflictReason
		message = fmt.Sprintf("Conflict: multiple active VPAs target the same resource; VPA %q takes precedence and this VPA may not be fully applied", controllingVpaName)
	}

	if err := u.applyTargetConflictCondition(vpa, condStatus, reason, message); err != nil {
		klog.ErrorS(err, "Failed to update VPA TargetConflict condition", "vpa", klog.KObj(vpa))
		return
	}
	if conflicting {
		// Only remember the warning once the condition is written, so a failed
		// patch doesn't suppress the Warning on the next loop.
		next.Insert(key)
	}

	// Only emit an event on a state transition, not on message-only updates.
	if !transitioned {
		return
	}
	eventType := corev1.EventTypeWarning
	if !conflicting {
		eventType = corev1.EventTypeNormal
	}
	u.eventRecorder.Event(vpa, eventType, reason, message)
}

// applyTargetConflictCondition sets the TargetConflict condition on the VPA's
// status, sending a patch only if that changes anything. The patch is guarded
// against concurrent writers (see patchTargetConflictConditions). If the guard
// trips because another writer changed the conditions in the meantime, the VPA
// is refetched, the condition is recomputed on top of the fresh conditions, and
// the patch is retried, up to targetConflictPatchAttempts times.
func (u *updater) applyTargetConflictCondition(vpa *vpa_types.VerticalPodAutoscaler, condStatus corev1.ConditionStatus, reason, message string) error {
	vpaClient := u.vpaClient.AutoscalingV1().VerticalPodAutoscalers(vpa.Namespace)
	current := vpa
	for attempt := 1; ; attempt++ {
		newStatus := current.Status.DeepCopy()
		setVpaCondition(newStatus, vpa_types.TargetConflict, condStatus, reason, message, current.Generation)
		// Nothing changed (same status, reason, message and generation): don't
		// send a status patch every updater loop for an unchanged conflict.
		if apiequality.Semantic.DeepEqual(current.Status.Conditions, newStatus.Conditions) {
			return nil
		}
		err := u.patchTargetConflictConditions(current, newStatus.Conditions)
		if err == nil {
			return nil
		}
		// Only retry if the VPA really changed underneath us (a conflict on the
		// resourceVersion guard, or different conditions); any other
		// failure (RBAC, VPA deleted, ...) won't be fixed by retrying.
		fresh, getErr := vpaClient.Get(context.TODO(), vpa.Name, metav1.GetOptions{})
		if getErr != nil {
			return fmt.Errorf("%w (refetching the VPA also failed: %v)", err, getErr)
		}
		if attempt >= targetConflictPatchAttempts || (!apierrors.IsConflict(err) && apiequality.Semantic.DeepEqual(fresh.Status.Conditions, current.Status.Conditions)) {
			return err
		}
		// The conflict was computed from the VPA as listed. If its spec changed since
		// (generation bumped), don't stamp the new generation on that stale decision;
		// the next loop recomputes it.
		if fresh.Generation != vpa.Generation {
			return fmt.Errorf("%w (VPA generation changed from %d to %d, will recompute on the next loop)", err, vpa.Generation, fresh.Generation)
		}
		current = fresh
	}
}

// jsonPatchOp is a single JSON Patch (RFC 6902) operation.
type jsonPatchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value"`
}

// patchTargetConflictConditions replaces status.conditions only, leaving the
// rest of status (owned by the recommender) untouched.
//
// When the VPA already has conditions, a JSON Patch first tests that
// /status/conditions still equals the snapshot the new list was computed from,
// so it fails instead of overwriting a condition another writer (e.g. the
// recommender) added in the meantime.
//
// When the VPA has no conditions, /status may not exist yet (the updater can run
// before the recommender has populated it), and a JSON Patch "add" fails if the
// parent path is missing. JSON Patch also has no "path does not exist" test, so
// this case uses a JSON merge patch on status.conditions instead: it creates
// /status if needed, leaves the other status fields alone, and is guarded by
// metadata.resourceVersion.
func (u *updater) patchTargetConflictConditions(vpa *vpa_types.VerticalPodAutoscaler, conditions []vpa_types.VerticalPodAutoscalerCondition) error {
	vpaClient := u.vpaClient.AutoscalingV1().VerticalPodAutoscalers(vpa.Namespace)

	if len(vpa.Status.Conditions) == 0 {
		patchBody := map[string]any{
			"status": map[string]any{"conditions": conditions},
		}
		// Optimistic concurrency: the API server rejects the patch with a
		// conflict if the VPA changed since we read it.
		if vpa.ResourceVersion != "" {
			patchBody["metadata"] = map[string]any{"resourceVersion": vpa.ResourceVersion}
		}
		mergePatch, err := json.Marshal(patchBody)
		if err != nil {
			return fmt.Errorf("marshal TargetConflict merge patch: %v", err)
		}
		_, err = vpaClient.Patch(context.TODO(), vpa.Name, types.MergePatchType, mergePatch, metav1.PatchOptions{}, "status")
		return err
	}

	patch := []jsonPatchOp{
		{Op: "test", Path: "/status/conditions", Value: vpa.Status.Conditions},
		{Op: "add", Path: "/status/conditions", Value: conditions},
	}
	patchBytes, err := json.Marshal(patch)
	if err != nil {
		return fmt.Errorf("marshal TargetConflict patch: %v", err)
	}
	_, err = vpaClient.Patch(context.TODO(), vpa.Name, types.JSONPatchType, patchBytes, metav1.PatchOptions{}, "status")
	return err
}

// getVpaCondition returns a pointer to the condition of the given type, or
// nil if it isn't present.
func getVpaCondition(status *vpa_types.VerticalPodAutoscalerStatus, condType vpa_types.VerticalPodAutoscalerConditionType) *vpa_types.VerticalPodAutoscalerCondition {
	for i := range status.Conditions {
		if status.Conditions[i].Type == condType {
			return &status.Conditions[i]
		}
	}
	return nil
}

// setVpaCondition sets or updates a condition on the given status, bumping
// LastTransitionTime only when the status value actually changes.
//
// observedGeneration is the VPA's .metadata.generation at the time this
// condition was computed. It is recorded on the condition itself rather than
// on .status.observedGeneration, which is owned by the recommender.
func setVpaCondition(status *vpa_types.VerticalPodAutoscalerStatus, condType vpa_types.VerticalPodAutoscalerConditionType, condStatus corev1.ConditionStatus, reason, message string, observedGeneration int64) {
	now := metav1.Now()
	for i := range status.Conditions {
		if status.Conditions[i].Type == condType {
			if status.Conditions[i].Status != condStatus {
				status.Conditions[i].LastTransitionTime = now
			}
			status.Conditions[i].Status = condStatus
			status.Conditions[i].Reason = reason
			status.Conditions[i].Message = message
			status.Conditions[i].ObservedGeneration = observedGeneration
			return
		}
	}
	status.Conditions = append(status.Conditions, vpa_types.VerticalPodAutoscalerCondition{
		Type:               condType,
		Status:             condStatus,
		LastTransitionTime: now,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: observedGeneration,
	})
}
