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

import (
	"context"
	"errors"
	"net/http"
	"time"

	hyperbolic "github.com/HyperbolicLabs/hyperbolic-go"
	"github.com/HyperbolicLabs/hyperbolic-go/hyperbolictest"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	hypv1alpha1 "github.com/HyperbolicLabs/rental-operator/api/v1alpha1"
)

var _ = Describe("A rental belongs to the GPURental that created it", func() {
	ctx := context.Background()
	const displayName = "sweep"
	var (
		acct *clusterAccount
		r    *GPURentalReconciler
		rec  *events.FakeRecorder
	)

	BeforeEach(func() {
		acct = newClusterAccount(ctx, true, nil)
		r = acct.rentalReconciler()
		rec = events.NewFakeRecorder(100)
		r.Recorder = rec
	})

	posts := func() int { return acct.api.Requests(http.MethodPost, hyperbolictest.PathRentals) }
	terminates := func() int { return acct.api.Requests(http.MethodPost, hyperbolictest.PathTerminate) }
	get := func(key client.ObjectKey) *hypv1alpha1.GPURental {
		GinkgoHelper()
		gr := &hypv1alpha1.GPURental{}
		Expect(k8sClient.Get(ctx, key, gr)).To(Succeed())
		return gr
	}
	gone := func(key client.ObjectKey) bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, key, &hypv1alpha1.GPURental{}))
	}
	// add creates a GPURental in namespace and reconciles it once, which adds
	// the finalizer.
	add := func(namespace, name, displayName string) client.ObjectKey {
		GinkgoHelper()
		gr := &hypv1alpha1.GPURental{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: hypv1alpha1.GPURentalSpec{
				ProviderConfigRef: acct.config, GPUType: "h100", GPUCount: 1, DisplayName: displayName,
			},
		}
		Expect(k8sClient.Create(ctx, gr)).To(Succeed())
		key := client.ObjectKeyFromObject(gr)
		reconcileOnce(ctx, r, key)
		return key
	}
	annotate := func(key client.ObjectKey, annotations map[string]string) {
		GinkgoHelper()
		gr := get(key)
		gr.Annotations = annotations
		Expect(k8sClient.Update(ctx, gr)).To(Succeed())
	}
	otherNamespace := func() string {
		GinkgoHelper()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "other-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		return ns.Name
	}
	expectNotAdopted := func(key client.ObjectKey, rentalID string) {
		GinkgoHelper()
		gr := get(key)
		Expect(gr.Status.RentalID).To(BeEmpty())
		Expect(gr.Status.Instances).To(BeEmpty())
		ready := conditionOf(gr.Status.Conditions, hypv1alpha1.ConditionReady)
		Expect(ready.Reason).To(Equal(hypv1alpha1.ReasonRentalNotAdopted))
		Expect(gr.Status.Phase).To(Equal(hypv1alpha1.PhaseBlocked))
		Expect(acct.api.ActiveRentals()).To(HaveLen(1))
		Expect(acct.api.ActiveRentals()[0].RentalID).To(Equal(rentalID))
		Expect(posts()).To(Equal(1), "only the create that made the rental")
	}

	// What an object may claim about a rental it did not create.
	recorded := func(id string) map[string]string {
		return map[string]string{hypv1alpha1.AnnotationRentalID: id}
	}
	pending := func(string) map[string]string {
		return map[string]string{hypv1alpha1.AnnotationCreatePending: time.Now().UTC().Format(time.RFC3339)}
	}
	none := func(string) map[string]string { return nil }

	DescribeTable("not to one in another namespace that shares the account",
		func(name string, claims func(id string) map[string]string) {
			owner := add(acct.tenantNS, "owner", displayName)
			reconcileOnce(ctx, r, owner)
			id := get(owner).Status.RentalID
			Expect(id).NotTo(BeEmpty())
			Expect(acct.api.SetRentalStatus(id, hyperbolic.RentalStatusRunning)).To(BeTrue())
			ns := otherNamespace()

			By("not renting with a claim to it")
			key := add(ns, "claims", name)
			annotate(key, claims(id))
			reconcileOnce(ctx, r, key)
			if claims("")[hypv1alpha1.AnnotationCreatePending] == "" {
				expectNotAdopted(key, id)
			}
			Expect(get(key).Status.RentalID).To(BeEmpty())

			By("not terminating it for spec.terminated")
			gr := get(key)
			gr.Spec.Terminated = true
			Expect(k8sClient.Update(ctx, gr)).To(Succeed())
			reconcileOnce(ctx, r, key)

			By("not terminating it when an object is deleted")
			for _, key := range []client.ObjectKey{key, add(ns, "deleted", name)} {
				annotate(key, claims(id))
				Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
				reconcileOnce(ctx, r, key)
			}

			Expect(terminates()).To(BeZero())
			reconcileOnce(ctx, r, owner)
			Expect(get(owner).Status.Phase).To(Equal(hypv1alpha1.PhaseRunning))
		},
		Entry("with the same display name", displayName, none),
		Entry("with its id in the annotation", "", recorded),
		Entry("with the same display name and its id in the annotation", displayName, recorded),
		Entry("with the same display name and a pending create in the annotation", displayName, pending),
	)

	DescribeTable("not to one that names a rental started outside the operator",
		func(name string, claims func(id string) map[string]string) {
			vm, err := acct.api.Client(GinkgoTB()).Rentals.Create(ctx, h100x1(displayName))
			Expect(err).NotTo(HaveOccurred())
			key := add(acct.tenantNS, "claims", name)
			annotate(key, claims(vm.RentalID))
			reconcileOnce(ctx, r, key)
			expectNotAdopted(key, vm.RentalID)
			Expect(conditionOf(get(key).Status.Conditions, hypv1alpha1.ConditionReady).Message).To(ContainSubstring("hand"))

			By("saying why it cannot tell whether it may finish deleting")
			held := claims("") != nil
			Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
			reconcileOnce(ctx, r, key)
			Expect(terminates()).To(BeZero())
			Expect(gone(key)).To(Equal(!held))
			if held {
				Expect(rec.Events).To(Receive(And(ContainSubstring(eventTerminationBlocked), ContainSubstring("Orphan"))))
				acct.api.TerminateExternally(vm.RentalID)
				r.Clock = clocktesting.NewFakePassiveClock(time.Now().Add(createRequestTimeout + createSettleGrace + time.Second))
				reconcileOnce(ctx, r, key)
				Expect(gone(key)).To(BeTrue())
			}
		},
		Entry("with its display name", displayName, none),
		Entry("with its id in the annotation", "", recorded),
		Entry("with its display name and a pending create in the annotation", displayName, pending),
	)

	It("rents once the display name is free", func() {
		vm, err := acct.api.Client(GinkgoTB()).Rentals.Create(ctx, h100x1(displayName))
		Expect(err).NotTo(HaveOccurred())
		key := add(acct.tenantNS, "waits", displayName)
		reconcileOnce(ctx, r, key)
		expectNotAdopted(key, vm.RentalID)

		acct.api.TerminateExternally(vm.RentalID)
		reconcileOnce(ctx, r, key)
		Expect(get(key).Status.RentalID).NotTo(BeElementOf("", vm.RentalID))
	})

	It("takes over a rental that someone who may write its status hands over", func() {
		vm, err := acct.api.Client(GinkgoTB()).Rentals.Create(ctx, h100x1(displayName))
		Expect(err).NotTo(HaveOccurred())
		Expect(acct.api.SetRentalStatus(vm.RentalID, hyperbolic.RentalStatusRunning)).To(BeTrue())
		key := add(acct.tenantNS, "receives", displayName)
		reconcileOnce(ctx, r, key)
		expectNotAdopted(key, vm.RentalID)

		// What docs/operations.md tells people to run.
		Expect(k8sClient.Status().Patch(ctx, get(key), client.RawPatch(types.MergePatchType,
			[]byte(`{"status":{"rentalId":"`+vm.RentalID+`"}}`)))).To(Succeed())
		reconcileOnce(ctx, r, key)
		Expect(get(key).Status.Phase).To(Equal(hypv1alpha1.PhaseRunning))
	})

	Context("when a create with a display name was not recorded", func() {
		expectRecovered := func(key client.ObjectKey) {
			GinkgoHelper()
			Expect(posts()).To(Equal(1))
			Expect(acct.api.ActiveRentals()).To(HaveLen(1))
			gr := get(key)
			Expect(gr.Status.RentalID).To(Equal(acct.api.ActiveRentals()[0].RentalID))
			Expect(apimeta.FindStatusCondition(gr.Status.Conditions, hypv1alpha1.ConditionCreatePending)).To(BeNil())
		}

		It("finds its rental when the outcome was unknown", func() {
			acct.api.InjectFault(hyperbolictest.Fault{Method: http.MethodPost, Path: hyperbolictest.PathRentals, Status: http.StatusBadGateway, AfterCommit: true})
			key := add(acct.tenantNS, "unknown", displayName)
			reconcileOnce(ctx, r, key)
			Expect(get(key).Status.RentalID).To(BeEmpty())
			reconcileOnce(ctx, r, key)
			expectRecovered(key)
		})

		It("still knows it sent the create if the annotation is removed", func() {
			acct.api.InjectFault(hyperbolictest.Fault{Method: http.MethodPost, Path: hyperbolictest.PathRentals, Status: http.StatusBadGateway, AfterCommit: true})
			key := add(acct.tenantNS, "stripped", displayName)
			reconcileOnce(ctx, r, key)
			annotate(key, nil)
			reconcileOnce(ctx, r, key)
			expectRecovered(key)
		})

		It("finds its rental when the operator stopped before the id reached status", func() {
			cl := r.Client
			r.Client = interceptedClient(interceptor.Funcs{
				SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
					return errors.New("injected: status write lost")
				},
			})
			key := add(acct.tenantNS, "crashed", displayName)
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).To(HaveOccurred())
			Expect(get(key).Status.RentalID).To(BeEmpty())
			Expect(get(key).Annotations).To(HaveKey(hypv1alpha1.AnnotationRentalID))

			r.Client = cl
			reconcileOnce(ctx, r, key)
			expectRecovered(key)
		})

		It("terminates its rental when it is deleted first", func() {
			acct.api.InjectFault(hyperbolictest.Fault{Method: http.MethodPost, Path: hyperbolictest.PathRentals, Status: http.StatusBadGateway, AfterCommit: true})
			key := add(acct.tenantNS, "deleted", displayName)
			reconcileOnce(ctx, r, key)
			Expect(acct.api.ActiveRentals()).To(HaveLen(1))
			Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
			reconcileOnce(ctx, r, key)
			Expect(acct.api.ActiveRentals()).To(BeEmpty())
			Expect(gone(key)).To(BeTrue())
		})

		It("does not take a rental that appeared long after the create it sent", func() {
			acct.api.InjectFault(hyperbolictest.Fault{Method: http.MethodPost, Path: hyperbolictest.PathRentals, Status: http.StatusBadGateway})
			key := add(acct.tenantNS, "paused", displayName)
			r.Clock = clocktesting.NewFakePassiveClock(time.Now().Add(-time.Hour))
			reconcileOnce(ctx, r, key) // outcome unknown, nothing was created
			r.Clock = clocktesting.NewFakePassiveClock(time.Now())

			// The operator could not look for an hour, and someone rented meanwhile.
			vm, err := acct.api.Client(GinkgoTB()).Rentals.Create(ctx, h100x1(displayName))
			Expect(err).NotTo(HaveOccurred())
			reconcileOnce(ctx, r, key)
			gr := get(key)
			Expect(gr.Status.RentalID).To(BeEmpty())
			Expect(conditionOf(gr.Status.Conditions, hypv1alpha1.ConditionReady).Reason).To(Equal(hypv1alpha1.ReasonRentalNotAdopted))

			Expect(k8sClient.Delete(ctx, gr)).To(Succeed())
			reconcileOnce(ctx, r, key)
			Expect(terminates()).To(BeZero())
			Expect(acct.api.ActiveRentals()).To(ConsistOf(HaveField("RentalID", vm.RentalID)))
		})

		It("does not take the rental another object created with the same name meanwhile", func() {
			acct.api.InjectFault(hyperbolictest.Fault{Method: http.MethodPost, Path: hyperbolictest.PathRentals, Status: http.StatusBadGateway})
			first := add(acct.tenantNS, "first", displayName)
			reconcileOnce(ctx, r, first) // outcome unknown, nothing was created
			second := add(otherNamespace(), "second", displayName)
			reconcileOnce(ctx, r, second)
			Expect(get(second).Status.RentalID).NotTo(BeEmpty())

			reconcileOnce(ctx, r, first)
			Expect(get(first).Status.RentalID).To(BeEmpty())

			By("not renting under the taken name once the create can no longer land")
			r.Clock = clocktesting.NewFakePassiveClock(time.Now().Add(createRequestTimeout + createSettleGrace + time.Second))
			reconcileOnce(ctx, r, first)
			Expect(conditionOf(get(first).Status.Conditions, hypv1alpha1.ConditionReady).Reason).To(Equal(hypv1alpha1.ReasonRentalNotAdopted))
			Expect(apimeta.FindStatusCondition(get(first).Status.Conditions, hypv1alpha1.ConditionCreatePending)).To(BeNil())
			Expect(acct.api.ActiveRentals()).To(HaveLen(1))
		})
	})
})

var _ = Describe("createdBy", func() {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	rental := func(displayName string) *hypv1alpha1.GPURental {
		return &hypv1alpha1.GPURental{
			ObjectMeta: metav1.ObjectMeta{Name: "train", UID: "0f4d2a9c-aaaa", CreationTimestamp: metav1.NewTime(now)},
			Spec:       hypv1alpha1.GPURentalSpec{GPUType: "h100", GPUCount: 8, Region: "us-central-1", DisplayName: displayName},
		}
	}
	sent := func(gr *hypv1alpha1.GPURental, at time.Time) *hypv1alpha1.GPURental {
		gr.Status.Conditions = []metav1.Condition{{
			Type: hypv1alpha1.ConditionCreatePending, Status: metav1.ConditionTrue, LastTransitionTime: metav1.NewTime(at),
		}}
		return gr
	}
	vm := func(label string, at time.Time) *hyperbolic.RentalWithStatus {
		out := &hyperbolic.RentalWithStatus{GPUType: "h100", GPUCount: 8, Region: "us-central-1", CreatedAt: at}
		out.Label.Set(label)
		return out
	}
	other := func(change func(*hyperbolic.RentalWithStatus)) *hyperbolic.RentalWithStatus {
		out := vm("train-0f4d2a", now)
		change(out)
		return out
	}

	DescribeTable("tells an object's rental from others",
		func(gr *hypv1alpha1.GPURental, vm *hyperbolic.RentalWithStatus, want bool) {
			Expect(createdBy(gr, vm)).To(Equal(want))
		},
		Entry("a generated label", rental(""), vm("train-0f4d2a", now.Add(time.Second)), true),
		Entry("a generated label, with clocks slightly apart", rental(""), vm("train-0f4d2a", now.Add(-time.Minute)), true),
		Entry("a generated label on a rental older than the object", rental(""), vm("train-0f4d2a", now.Add(-time.Hour)), false),
		Entry("another object's generated label", rental(""), vm("train-ffffff", now), false),
		Entry("another GPU type", rental(""), other(func(vm *hyperbolic.RentalWithStatus) { vm.GPUType = "h200" }), false),
		Entry("another GPU count", rental(""), other(func(vm *hyperbolic.RentalWithStatus) { vm.GPUCount = 1 }), false),
		Entry("another region", rental(""), other(func(vm *hyperbolic.RentalWithStatus) { vm.Region = "eu-north-1" }), false),
		Entry("no label", rental(""), other(func(vm *hyperbolic.RentalWithStatus) { vm.Label.SetNull() }), false),
		Entry("a display name alone", rental("sweep"), vm("sweep", now), false),
		Entry("a display name after this object sent a create", sent(rental("sweep"), now), vm("sweep", now.Add(time.Second)), true),
		Entry("a display name on a rental that appeared as late as the create could land", sent(rental("sweep"), now), vm("sweep", now.Add(createRequestTimeout+createSettleGrace)), true),
		Entry("a display name long after this object sent a create", sent(rental("sweep"), now), vm("sweep", now.Add(time.Hour)), false),
		Entry("a generated label long after the object was created", rental(""), vm("train-0f4d2a", now.Add(time.Hour)), true),
		Entry("a display name long before this object sent a create", sent(rental("sweep"), now), vm("sweep", now.Add(-time.Hour)), false),
	)
})
