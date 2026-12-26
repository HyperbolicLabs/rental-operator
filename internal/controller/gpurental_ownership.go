/*
Copyright 2026 Hyperbolic Labs, Inc.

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

package controller

// Whose rental is it? Several GPURentals, in several namespaces, can share an
// account, and the API does not say which object created a rental. So before
// the operator shows, reboots or terminates a rental that status does not
// record yet, it has to know that this object created it.
//
// Anyone who can edit a GPURental can write its annotations and choose its
// displayName, so neither shows that. What does:
//
//   - status.rentalId and the CreatePending condition. Writing status takes a
//     separate permission, which the editor and admin roles do not include.
//   - A generated label, which ends in the object's UID. Kubernetes chooses it.
//
// The annotations are still written. They say what to look for when a status
// write was lost, and an earlier release reads them after a rollback.

import (
	"context"
	"fmt"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyperbolic "github.com/HyperbolicLabs/hyperbolic-go"
	hypv1alpha1 "github.com/HyperbolicLabs/rental-operator/api/v1alpha1"
)

// clockSkew is how far the clocks of the cluster and of Hyperbolic may differ
// when their timestamps are compared.
const clockSkew = 5 * time.Minute

// recordCreatePending records, before a create is sent, that its outcome is
// not known yet: on status, which shows this object sent it, and on an
// annotation. If either write fails, nothing may be sent.
func (r *GPURentalReconciler) recordCreatePending(ctx context.Context, gr *hypv1alpha1.GPURental) error {
	now := r.Clock.Now().UTC()
	base := gr.DeepCopy()
	apimeta.RemoveStatusCondition(&gr.Status.Conditions, hypv1alpha1.ConditionCreatePending)
	apimeta.SetStatusCondition(&gr.Status.Conditions, metav1.Condition{
		Type: hypv1alpha1.ConditionCreatePending, Status: metav1.ConditionTrue, Reason: hypv1alpha1.ReasonCreateSent,
		Message:            "A create request was sent and its outcome is not recorded yet",
		LastTransitionTime: metav1.NewTime(now), ObservedGeneration: gr.Generation,
	})
	if err := r.Status().Patch(ctx, gr, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("record create-pending on status: %w", err)
	}
	pending := map[string]string{hypv1alpha1.AnnotationCreatePending: now.Format(time.RFC3339)}
	if err := patchAnnotations(ctx, r.Client, gr, pending); err != nil {
		return fmt.Errorf("record create-pending: %w", err)
	}
	return nil
}

// clearCreatePending records that no create of this object is in flight. The
// condition is only removed from gr, for the caller's status write to store.
func (r *GPURentalReconciler) clearCreatePending(ctx context.Context, gr *hypv1alpha1.GPURental) error {
	if err := patchAnnotations(ctx, r.Client, gr, nil, hypv1alpha1.AnnotationCreatePending); err != nil {
		return fmt.Errorf("clear create-pending: %w", err)
	}
	apimeta.RemoveStatusCondition(&gr.Status.Conditions, hypv1alpha1.ConditionCreatePending)
	return nil
}

// createSentAt reports when status says this object's last create was sent, if
// its outcome has not been recorded yet.
func createSentAt(gr *hypv1alpha1.GPURental) (time.Time, bool) {
	c := apimeta.FindStatusCondition(gr.Status.Conditions, hypv1alpha1.ConditionCreatePending)
	if c == nil || c.Status != metav1.ConditionTrue {
		return time.Time{}, false
	}
	return c.LastTransitionTime.Time, true
}

// rentalPendingSince reports when a create whose outcome is unknown may have
// been sent: as status records it, or else as the annotation claims, which is
// all that an earlier release wrote.
func rentalPendingSince(gr *hypv1alpha1.GPURental) (time.Time, bool) {
	if t, ok := createSentAt(gr); ok {
		return t, true
	}
	return createPendingSince(gr)
}

// matchesSpec reports whether vm has the shape gr asks for.
func matchesSpec(gr *hypv1alpha1.GPURental, vm *hyperbolic.RentalWithStatus) bool {
	return vm.GPUType == gr.Spec.GPUType && vm.GPUCount == int(gr.Spec.GPUCount) &&
		(gr.Spec.Region == "" || vm.Region == gr.Spec.Region)
}

// createdBy reports whether gr can be shown to have created vm: vm is what gr
// would create, and it appeared while a create gr sent could still land, or it
// carries gr's UID in its label. The UID part is short, so vm must also not be
// older than gr.
func createdBy(gr *hypv1alpha1.GPURental, vm *hyperbolic.RentalWithStatus) bool {
	if label, err := vm.Label.Get(); err != nil || label != rentalLabel(gr) || !matchesSpec(gr, vm) {
		return false
	}
	createdSince := func(t time.Time) bool { return !vm.CreatedAt.Before(t.Add(-clockSkew)) }
	if sent, ok := createSentAt(gr); ok && createdSince(sent) &&
		!vm.CreatedAt.After(sent.Add(createRequestTimeout+createSettleGrace+clockSkew)) {
		return true
	}
	return gr.Spec.DisplayName == "" && createdSince(gr.CreationTimestamp.Time)
}

// rentalsOfOthers returns the ids of the rentals that other GPURentals have on
// their status.
func (r *GPURentalReconciler) rentalsOfOthers(ctx context.Context, gr *hypv1alpha1.GPURental) (map[string]bool, error) {
	var list hypv1alpha1.GPURentalList
	if err := r.List(ctx, &list); err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for i := range list.Items {
		other := &list.Items[i]
		if other.UID != gr.UID && other.Status.RentalID != "" && other.Status.TerminatedAt == nil {
			ids[other.Status.RentalID] = true
		}
	}
	return ids, nil
}

// findUnrecorded looks for the rental of an object that has none on status:
// the one its annotation names, or else those that carry its label. mine are
// the ones it created. unproven reports that there is another one, which no
// other GPURental has either, so it may or may not be this object's.
func (r *GPURentalReconciler) findUnrecorded(ctx context.Context, hc *hyperbolic.Client, gr *hypv1alpha1.GPURental) (mine []hyperbolic.RentalWithStatus, unproven bool, err error) {
	var found []hyperbolic.RentalWithStatus
	if id := gr.Annotations[hypv1alpha1.AnnotationRentalID]; id != "" {
		vm, err := r.findByRentalID(ctx, hc, id)
		if err != nil {
			return nil, false, err
		}
		if vm != nil {
			found = append(found, *vm)
		}
	} else if found, err = r.findByLabel(ctx, hc, gr); err != nil {
		return nil, false, err
	}
	if len(found) == 0 {
		return nil, false, nil
	}
	others, err := r.rentalsOfOthers(ctx, gr)
	if err != nil {
		return nil, false, err
	}
	for i := range found {
		switch {
		case others[found[i].RentalID]:
		case createdBy(gr, &found[i]):
			mine = append(mine, found[i])
		default:
			unproven = true
		}
	}
	return mine, unproven, nil
}

// refuseAdoption reports a rental that this object may not take over. Nothing
// is created either: the rental could still be this object's, and renting
// twice is worse than waiting for a person.
func (r *GPURentalReconciler) refuseAdoption(ctx context.Context, gr *hypv1alpha1.GPURental, msg string) (ctrl.Result, error) {
	r.setSynced(gr, metav1.ConditionTrue, hypv1alpha1.ReasonReconcileSuccess, "")
	r.setBlocked(gr, hypv1alpha1.ReasonRentalNotAdopted, msg)
	return r.finish(ctx, gr, blockedRetry)
}
