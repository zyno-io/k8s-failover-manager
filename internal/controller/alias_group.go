package controller

import (
	"context"
	"fmt"
	"net/netip"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	failover "github.com/zyno-io/k8s-failover-manager/api/v1alpha1"
)

// aliasOwnerAnnotation delegates the ExternalName value only. The Service
// remains in its original ownership and is never recreated by this controller.
const aliasOwnerAnnotation = "k8s-failover.zyno.io/alias-owner"

type aliasUpdate struct {
	kube    client.Client
	service *corev1.Service
	address string
}

func (r *FailoverServiceReconciler) reconcileAliases(ctx context.Context, fs *failover.FailoverService, failoverActive, publish bool) error {
	// Validate every alias before updating any. During a partial publication
	// the datastore profile still has both client gates closed. In idle we
	// only detect drift since repairing DNS could bypass those gates.
	var peer client.Client
	updates := make([]aliasUpdate, 0, len(fs.Spec.Aliases))
	keys := make(map[[2]string]bool, len(fs.Spec.Aliases))
	for _, alias := range fs.Spec.Aliases {
		key := [2]string{alias.Cluster, alias.Name}
		if keys[key] {
			return fmt.Errorf("duplicate %s alias %s", alias.Cluster, alias.Name)
		}
		keys[key] = true
		kube := r.Client
		switch alias.Cluster {
		case "Local":
		case failover.AliasPeer:
			if r.AliasPeer == nil {
				return fmt.Errorf("peer credentials required for alias %s", alias.Name)
			}
			if peer == nil {
				var err error
				peer, err = r.AliasPeer.GetClient(ctx)
				if err != nil {
					return fmt.Errorf("connecting to alias peer: %w", err)
				}
			}
			kube = peer
		default:
			return fmt.Errorf("unknown alias cluster %q", alias.Cluster)
		}
		source, target := alias.PrimaryAddress, alias.FailoverAddress
		if err := validateAliasAddresses(source, target); err != nil {
			return fmt.Errorf("invalid destinations for alias %s: %w", alias.Name, err)
		}
		if !failoverActive {
			source, target = target, source
		}

		svc := &corev1.Service{}
		if err := kube.Get(ctx, client.ObjectKey{Namespace: fs.Namespace, Name: alias.Name}, svc); err != nil {
			return fmt.Errorf("read %s alias %s: %w", alias.Cluster, alias.Name, err)
		}
		if !svc.DeletionTimestamp.IsZero() || svc.Spec.Type != corev1.ServiceTypeExternalName ||
			svc.Annotations[aliasOwnerAnnotation] != fs.Name {
			return fmt.Errorf("%s alias %s is not a live ExternalName delegated to %s", alias.Cluster, alias.Name, fs.Name)
		}
		switch {
		case svc.Spec.ExternalName == target:
		case publish && svc.Spec.ExternalName == source:
			updates = append(updates, aliasUpdate{kube: kube, service: svc, address: target})
		default:
			return fmt.Errorf("%s alias %s has unexpected target %q", alias.Cluster, alias.Name, svc.Spec.ExternalName)
		}
	}
	for _, update := range updates {
		base := update.service.DeepCopy()
		update.service.Spec.ExternalName = update.address
		if err := update.kube.Patch(ctx, update.service, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return fmt.Errorf("publish alias %s: %w", update.service.Name, err)
		}
	}
	return nil
}

func validateAliasAddresses(primary, standby string) error {
	if primary == standby {
		return fmt.Errorf("the two DNS targets must differ")
	}
	for _, name := range []string{primary, standby} {
		_, ipErr := netip.ParseAddr(name)
		if ipErr == nil || !strings.Contains(name, ".") || len(validation.IsDNS1123Subdomain(name)) != 0 {
			return fmt.Errorf("%q must be a fully qualified DNS name", name)
		}
	}
	return nil
}

func (r *FailoverServiceReconciler) reportAliasFailure(ctx context.Context, fs *failover.FailoverService, failure error) (ctrl.Result, error) {
	changed := meta.SetStatusCondition(&fs.Status.Conditions, metav1.Condition{
		Type: failover.ConditionServiceReady, Status: metav1.ConditionFalse,
		ObservedGeneration: fs.Generation, Reason: "AliasCheckFailed", Message: failure.Error(),
	})
	if changed {
		if err := r.Status().Update(ctx, fs); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: defaultBackoffMin}, nil
}
