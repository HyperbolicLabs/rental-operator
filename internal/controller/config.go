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
	"fmt"
	"slices"
	"strings"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	hyperbolic "github.com/HyperbolicLabs/hyperbolic-go"
	hypv1alpha1 "github.com/HyperbolicLabs/rental-operator/api/v1alpha1"
	"github.com/HyperbolicLabs/rental-operator/internal/account"
)

// configView adapts a ProviderConfig or ClusterProviderConfig for the
// reconcile logic both share.
type configView struct {
	obj    client.Object
	spec   *hypv1alpha1.ProviderConfigSpec
	status *hypv1alpha1.ProviderConfigStatus
	// ref is how GPURentals refer to this config.
	ref hypv1alpha1.ProviderConfigReference
	// secretNamespace is where the config's credentials Secret lives.
	secretNamespace string
}

// reconcileConfig validates a config's credentials and reports the in-use
// count, and the account's balance and active rentals as the API reports them.
// It holds the config with the in-use finalizer while GPURentals or SSHKeys
// use it.
func reconcileConfig(ctx context.Context, c client.Client, creds account.Resolver, newClient account.ClientFactory, v configView) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if !v.obj.GetDeletionTimestamp().IsZero() {
		return reconcileConfigDelete(ctx, c, v)
	}
	if !controllerutil.ContainsFinalizer(v.obj, hypv1alpha1.FinalizerInUse) {
		controllerutil.AddFinalizer(v.obj, hypv1alpha1.FinalizerInUse)
		if err := c.Update(ctx, v.obj); err != nil {
			return ctrl.Result{}, err
		}
	}
	users, err := rentalsOnConfig(ctx, c, v.obj.GetNamespace(), v.ref)
	if err != nil {
		return ctrl.Result{}, err
	}
	v.status.ManagedRentals = int32(len(users))

	rc, err := creds.FromSpec(ctx, v.spec, v.secretNamespace)
	if err != nil {
		log.Info("credential not resolvable", "error", err.Error())
		reason := "SecretError"
		if errors.Is(err, account.ErrSecretNotLabeled) {
			reason = "SecretNotLabeled"
		}
		return finishConfigNotReady(ctx, c, v, reason, err.Error())
	}

	hc, err := rc.Client(newClient)
	if err != nil {
		log.Info("cannot build an API client", "error", err.Error())
		reason := "InvalidEndpoint"
		if errors.Is(err, account.ErrEndpointNotAllowed) {
			reason = hypv1alpha1.ReasonEndpointNotAllowed
		}
		return finishConfigNotReady(ctx, c, v, reason, err.Error())
	}

	bal, err := account.GetBalance(ctx, hc)
	var active *hyperbolic.ActiveRentalSummary
	if err == nil {
		active, err = hc.Rentals.ActiveSummary(ctx)
	}
	if err != nil {
		reason := hypv1alpha1.ReasonAPIError
		if hyperbolic.IsUnauthorized(err) {
			reason = "Unauthenticated"
		}
		log.Info("reading the account failed", "reason", reason, "error", err.Error())
		return finishConfigNotReady(ctx, c, v, reason, err.Error())
	}

	now := metav1.Now()
	gen := v.obj.GetGeneration()
	v.status.BalanceCents = ptr(bal.BalanceCents)
	v.status.MaxOverdraftCents = ptr(bal.MaxOverdraftCents)
	v.status.ActiveRentals = ptr(int32(active.Count))
	v.status.CostCentsPerHour = ptr(int64(active.CostPerHourCents))
	v.status.LastChecked = &now
	v.status.ObservedGeneration = gen
	apimeta.SetStatusCondition(&v.status.Conditions, metav1.Condition{
		Type: hypv1alpha1.ConditionAuthenticated, Status: metav1.ConditionTrue,
		Reason: "Authenticated", Message: "API key authenticated", ObservedGeneration: gen,
	})
	apimeta.SetStatusCondition(&v.status.Conditions, metav1.Condition{
		Type: hypv1alpha1.ConditionReady, Status: metav1.ConditionTrue,
		Reason: "Ready", Message: "Credential valid", ObservedGeneration: gen,
	})
	apimeta.SetStatusCondition(&v.status.Conditions, metav1.Condition{
		Type: hypv1alpha1.ConditionSynced, Status: metav1.ConditionTrue,
		Reason: hypv1alpha1.ReasonReconcileSuccess, Message: "Last reconcile reached the Hyperbolic API",
		ObservedGeneration: gen,
	})
	if err := c.Status().Update(ctx, v.obj); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: providerConfigRecheck}, nil
}

// finishConfigNotReady records a failed validation and retries later.
func finishConfigNotReady(ctx context.Context, c client.Client, v configView, reason, msg string) (ctrl.Result, error) {
	gen := v.obj.GetGeneration()
	for _, t := range []string{hypv1alpha1.ConditionAuthenticated, hypv1alpha1.ConditionReady, hypv1alpha1.ConditionSynced} {
		apimeta.SetStatusCondition(&v.status.Conditions, metav1.Condition{
			Type: t, Status: metav1.ConditionFalse, Reason: reason, Message: msg, ObservedGeneration: gen,
		})
	}
	v.status.ObservedGeneration = gen
	if err := c.Status().Update(ctx, v.obj); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: providerConfigRetry}, nil
}

// reconcileConfigDelete removes the in-use finalizer once no SSHKey, and no
// GPURental that may still be billing, uses this config.
func reconcileConfigDelete(ctx context.Context, c client.Client, v configView) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(v.obj, hypv1alpha1.FinalizerInUse) {
		return ctrl.Result{}, nil
	}
	users, err := rentalsOnConfig(ctx, c, v.obj.GetNamespace(), v.ref)
	if err != nil {
		return ctrl.Result{}, err
	}
	keys, err := sshKeysOnConfig(ctx, c, v.obj.GetNamespace(), v.ref)
	if err != nil {
		return ctrl.Result{}, err
	}
	if n := len(users) + len(keys); n > 0 {
		shown := userNames(users, keys, v.ref.IsCluster())
		if len(shown) > 5 {
			shown = append(shown[:5:5], fmt.Sprintf("and %d more", n-5))
		}
		msg := fmt.Sprintf("Deletion waits until the %d object(s) using this config are gone: %s",
			n, strings.Join(shown, ", "))
		v.status.ManagedRentals = int32(len(users))
		apimeta.SetStatusCondition(&v.status.Conditions, metav1.Condition{
			Type: hypv1alpha1.ConditionReady, Status: metav1.ConditionFalse,
			Reason: "InUse", Message: msg, ObservedGeneration: v.obj.GetGeneration(),
		})
		if err := c.Status().Update(ctx, v.obj); err != nil {
			return ctrl.Result{}, err
		}
		// GPURental and SSHKey changes requeue this config. The interval is a
		// backstop.
		return ctrl.Result{RequeueAfter: providerConfigRetry}, nil
	}
	controllerutil.RemoveFinalizer(v.obj, hypv1alpha1.FinalizerInUse)
	if err := c.Update(ctx, v.obj); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// rentalsOnConfig returns the GPURentals that use the config ref (in
// namespace, unless it is a cluster config) and may still be billing (or
// start to): every one that is not a terminated record.
func rentalsOnConfig(ctx context.Context, c client.Client, namespace string, ref hypv1alpha1.ProviderConfigReference) ([]hypv1alpha1.GPURental, error) {
	var list hypv1alpha1.GPURentalList
	var opts []client.ListOption
	if !ref.IsCluster() {
		opts = append(opts, client.InNamespace(namespace))
	}
	if err := c.List(ctx, &list, opts...); err != nil {
		return nil, err
	}
	var out []hypv1alpha1.GPURental
	for _, gr := range list.Items {
		if refersTo(gr.Spec.ProviderConfigRef, ref) && gr.Status.TerminatedAt == nil {
			out = append(out, gr)
		}
	}
	return out, nil
}

// sshKeysOnConfig returns the SSHKeys that use the config ref (in
// namespace, unless it is a cluster config).
func sshKeysOnConfig(ctx context.Context, c client.Client, namespace string, ref hypv1alpha1.ProviderConfigReference) ([]hypv1alpha1.SSHKey, error) {
	var list hypv1alpha1.SSHKeyList
	var opts []client.ListOption
	if !ref.IsCluster() {
		opts = append(opts, client.InNamespace(namespace))
	}
	if err := c.List(ctx, &list, opts...); err != nil {
		return nil, err
	}
	var out []hypv1alpha1.SSHKey
	for _, key := range list.Items {
		if refersTo(key.Spec.ProviderConfigRef, ref) {
			out = append(out, key)
		}
	}
	return out, nil
}

// userNames names a config's users for people, kind first and with the
// namespace for a cluster config, sorted.
func userNames(rentals []hypv1alpha1.GPURental, keys []hypv1alpha1.SSHKey, cluster bool) []string {
	names := make([]string, 0, len(rentals)+len(keys))
	name := func(kind string, obj client.Object) string {
		if cluster {
			return kind + " " + obj.GetNamespace() + "/" + obj.GetName()
		}
		return kind + " " + obj.GetName()
	}
	for i := range rentals {
		names = append(names, name("GPURental", &rentals[i]))
	}
	for i := range keys {
		names = append(names, name("SSHKey", &keys[i]))
	}
	slices.Sort(names)
	return names
}

// refersTo reports whether ref names config (an empty kind means ProviderConfig).
func refersTo(ref, config hypv1alpha1.ProviderConfigReference) bool {
	return ref.Name == config.Name && ref.IsCluster() == config.IsCluster()
}

// configOf maps a GPURental or SSHKey to the config it uses, when that
// config is of the kind the calling controller reconciles.
func configOf(cluster bool) handler.MapFunc {
	return func(_ context.Context, obj client.Object) []reconcile.Request {
		var ref hypv1alpha1.ProviderConfigReference
		switch o := obj.(type) {
		case *hypv1alpha1.GPURental:
			ref = o.Spec.ProviderConfigRef
		case *hypv1alpha1.SSHKey:
			ref = o.Spec.ProviderConfigRef
		default:
			return nil
		}
		if ref.Name == "" || ref.IsCluster() != cluster {
			return nil
		}
		key := client.ObjectKey{Name: ref.Name}
		if !cluster {
			key.Namespace = obj.GetNamespace()
		}
		return []reconcile.Request{{NamespacedName: key}}
	}
}

// specChanged passes every event except an update that leaves the spec alone
// and does not start a deletion. The reconcilers write status, annotations and
// finalizers after calling the API. Without this filter those writes would
// trigger another reconcile, and so another call, until two passes landed in
// the same second. A create that keeps failing would be sent about once a
// second.
var specChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() ||
			e.ObjectOld.GetDeletionTimestamp().IsZero() != e.ObjectNew.GetDeletionTimestamp().IsZero()
	},
}

// sshKeyUsageChanged passes SSHKey events that change whether it uses its
// config: created, deleted or being deleted.
var sshKeyUsageChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		return e.ObjectOld.GetDeletionTimestamp().IsZero() != e.ObjectNew.GetDeletionTimestamp().IsZero()
	},
}

// rentalUsageChanged passes GPURental events that change whether it uses its
// config or what the account spends: created, deleted, being deleted, rented
// (a create succeeded) or turned into a terminated record. Each of these also
// re-reads the account's balance and active rentals. Routine status updates
// (every poll) are dropped.
var rentalUsageChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		oldGR, okOld := e.ObjectOld.(*hypv1alpha1.GPURental)
		newGR, okNew := e.ObjectNew.(*hypv1alpha1.GPURental)
		if !okOld || !okNew {
			return false
		}
		return oldGR.DeletionTimestamp.IsZero() != newGR.DeletionTimestamp.IsZero() ||
			(oldGR.Status.TerminatedAt == nil) != (newGR.Status.TerminatedAt == nil) ||
			(oldGR.Status.RentalID == "") != (newGR.Status.RentalID == "")
	},
}
