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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hypv1alpha1 "github.com/HyperbolicLabs/rental-operator/api/v1alpha1"
	"github.com/HyperbolicLabs/rental-operator/internal/account"
)

var _ = Describe("A config whose endpoint is not allowed", func() {
	ctx := context.Background()
	const elsewhere = "https://gateway.example.com"
	var requests []string // hosts other than the fake API that were sent a request

	// newClient builds clients the way the manager does, except that requests
	// to hosts other than the fake API are recorded instead of sent.
	newClient := func(allowed string) account.ClientFactory {
		GinkgoHelper()
		policy, err := account.NewEndpointPolicy(allowed)
		Expect(err).NotTo(HaveOccurred())
		return account.NewClientFactory("rental-operator/test", transportFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Hostname() == "127.0.0.1" {
				return http.DefaultTransport.RoundTrip(req)
			}
			requests = append(requests, req.URL.Host)
			return nil, errors.New("no network in tests")
		}), policy)
	}

	BeforeEach(func() { requests = nil })

	It("reports it on every kind of config and on what uses it, and sends nothing", func() {
		acct := newClusterAccount(ctx, true, nil)
		cpc := &hypv1alpha1.ClusterProviderConfig{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: acct.config.Name}, cpc)).To(Succeed())
		cpc.Spec.Endpoint = elsewhere
		Expect(k8sClient.Update(ctx, cpc)).To(Succeed())

		cr := acct.configReconciler()
		cr.NewClient = newClient("")
		reconcileOnce(ctx, cr, client.ObjectKeyFromObject(cpc))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cpc), cpc)).To(Succeed())
		ready := conditionOf(cpc.Status.Conditions, hypv1alpha1.ConditionReady)
		Expect(ready.Reason).To(Equal(hypv1alpha1.ReasonEndpointNotAllowed))
		Expect(ready.Message).To(And(ContainSubstring("gateway.example.com"), ContainSubstring("allowedEndpointHosts")))

		r := acct.rentalReconciler()
		r.NewClient = newClient("")
		gr := acct.rentIn(ctx, r, acct.tenantNS, "train")
		Expect(gr.Status.Phase).To(Equal(hypv1alpha1.PhaseBlocked))
		Expect(conditionOf(gr.Status.Conditions, hypv1alpha1.ConditionReady).Reason).To(Equal(hypv1alpha1.ReasonEndpointNotAllowed))

		key := &hypv1alpha1.SSHKey{
			ObjectMeta: metav1.ObjectMeta{Name: "alice", Namespace: acct.tenantNS},
			Spec:       hypv1alpha1.SSHKeySpec{ProviderConfigRef: acct.config, PublicKey: testPublicKey("alice")},
		}
		Expect(k8sClient.Create(ctx, key)).To(Succeed())
		kr := newSSHKeyReconciler()
		kr.ClusterResourceNamespace, kr.NewClient = acct.operatorNS, newClient("")
		reconcileOnce(ctx, kr, client.ObjectKeyFromObject(key))
		reconcileOnce(ctx, kr, client.ObjectKeyFromObject(key))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(key), key)).To(Succeed())
		Expect(conditionOf(key.Status.Conditions, hypv1alpha1.ConditionReady).Reason).To(Equal(hypv1alpha1.ReasonEndpointNotAllowed))

		ga := &hypv1alpha1.GPUAvailability{
			ObjectMeta: metav1.ObjectMeta{Name: "catalog", Namespace: acct.tenantNS},
			Spec:       hypv1alpha1.GPUAvailabilitySpec{ProviderConfigRef: acct.config},
		}
		Expect(k8sClient.Create(ctx, ga)).To(Succeed())
		ar := newAvailabilityReconciler(0)
		ar.ClusterResourceNamespace, ar.NewClient = acct.operatorNS, newClient("")
		reconcileOnce(ctx, ar, client.ObjectKeyFromObject(ga))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ga), ga)).To(Succeed())
		Expect(conditionOf(ga.Status.Conditions, hypv1alpha1.ConditionReady).Reason).To(Equal(hypv1alpha1.ReasonEndpointNotAllowed))

		Expect(requests).To(BeEmpty())

		By("using it once the operator allows the host")
		cr.NewClient = newClient("gateway.example.com")
		reconcileOnce(ctx, cr, client.ObjectKeyFromObject(cpc))
		Expect(requests).To(ConsistOf("gateway.example.com"))
	})

	It("never forgets a running rental", func() {
		acct := newFakeAccount(ctx)
		r := newRentalReconciler()
		r.NewClient = newClient("")
		key, id := acct.createRental(ctx, r, acct.rental("train"))

		pc := &hypv1alpha1.ProviderConfig{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: acct.namespace, Name: acct.config.Name}, pc)).To(Succeed())
		pc.Spec.Endpoint = elsewhere
		Expect(k8sClient.Update(ctx, pc)).To(Succeed())
		reconcileOnce(ctx, r, key)

		gr := &hypv1alpha1.GPURental{}
		Expect(k8sClient.Get(ctx, key, gr)).To(Succeed())
		Expect(gr.Status.RentalID).To(Equal(id))
		Expect(gr.Status.TerminatedAt).To(BeNil())
		Expect(conditionOf(gr.Status.Conditions, hypv1alpha1.ConditionSynced).Reason).To(Equal(hypv1alpha1.ReasonEndpointNotAllowed))

		By("holding a deleted GPURental while the operator has no endpoint to terminate it with")
		Expect(k8sClient.Delete(ctx, gr)).To(Succeed())
		restarted := newRentalReconciler() // has never seen the endpoint that worked
		restarted.NewClient = newClient("")
		reconcileOnce(ctx, restarted, key)
		Expect(k8sClient.Get(ctx, key, gr)).To(Succeed())
		Expect(acct.api.ActiveRentals()).To(HaveLen(1))

		By("terminating it with the last endpoint and key that were allowed")
		reconcileOnce(ctx, r, key)
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, gr))).To(BeTrue())
		Expect(acct.api.ActiveRentals()).To(BeEmpty())
		Expect(requests).To(BeEmpty())
	})
})

// transportFunc is an http.RoundTripper made of a function.
type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
