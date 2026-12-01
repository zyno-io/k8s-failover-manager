package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	ctrl "sigs.k8s.io/controller-runtime"

	failoverv1alpha1 "github.com/zyno-io/k8s-failover-manager/api/v1alpha1"
)

const operationAcceptedCondition = "OperationAccepted"

func (r *FailoverServiceReconciler) reconcileCoordinatedIdle(
	ctx context.Context, fs *failoverv1alpha1.FailoverService,
) (ctrl.Result, error) {
	if fs.Name != fs.Spec.ServiceName {
		return ctrl.Result{}, fmt.Errorf("a coordinated FailoverService must have the same name as its Service")
	}

	// Bootstrap points to the already verified primary. Once initialized,
	// the last completed operation is the authority for idle DNS repair.
	active := fs.Status.LastKnownFailoverActive != nil && *fs.Status.LastKnownFailoverActive
	serviceReady := metav1.Condition{
		Type: failoverv1alpha1.ConditionServiceReady, Status: metav1.ConditionTrue,
		ObservedGeneration: fs.Generation, Reason: "Reconciled",
		Message: "Service points to the last verified active site",
	}
	switch {
	case fs.Spec.ExternalPublication:
		serviceReady.Status = metav1.ConditionUnknown
		serviceReady.Reason = "ExternalPublication"
		serviceReady.Message = "External routing is verified by operation actions, with no idle reconciliation"
	case len(fs.Spec.Aliases) > 0:
		if err := r.reconcileAliases(ctx, fs, active, false); err != nil {
			return r.reportAliasFailure(ctx, fs, err)
		}
	default:
		if err := r.ServiceManager.ReconcileWithDirection(ctx, fs, active); err != nil {
			return ctrl.Result{}, err
		}
	}

	changed := meta.SetStatusCondition(&fs.Status.Conditions, serviceReady)
	if fs.Status.OperationToken == "" || fs.Status.LastKnownFailoverActive == nil {
		fs.Status.LastKnownFailoverActive = &active
		fs.Status.OperationToken = string(uuid.NewUUID())
		changed = true
	}

	request := fs.Spec.Operation
	switch {
	case request == nil:
		changed = meta.RemoveStatusCondition(&fs.Status.Conditions, operationAcceptedCondition) || changed
	case fs.Status.LastCompletedOperation != nil && *request == *fs.Status.LastCompletedOperation:
		changed = setOperationCondition(fs, true, "Completed", "The requested handoff completed") || changed
	case request.Token != fs.Status.OperationToken:
		changed = setOperationCondition(fs, false, "StaleToken", "Read status.operationToken and submit a new request while idle") || changed
	case request.Mode != failoverv1alpha1.OperationModePlanned:
		changed = setOperationCondition(fs, false, "ModeDisabled", "Emergency promotion requires independent fencing and recovery-point acceptance") || changed
	case (request.Target == failoverv1alpha1.OperationTargetFailover) == active:
		changed = setOperationCondition(fs, false, "AlreadyActive", "The requested site is already active") || changed
	default:
		direction := directionFailback
		if request.Target == failoverv1alpha1.OperationTargetFailover {
			direction = directionFailover
		}
		if err := validateOperationHooks(r.getTransitionHooks(fs, direction), fs.Spec.ExternalPublication); err != nil {
			changed = setOperationCondition(fs, false, "InvalidProfile", err.Error()) || changed
		} else {
			return r.beginTransition(ctx, fs, triggerManual)
		}
	}

	if fs.Status.ObservedGeneration != fs.Generation {
		fs.Status.ObservedGeneration = fs.Generation
		changed = true
	}
	if changed {
		if err := r.Status().Update(ctx, fs); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: antiEntropyInterval}, nil
}

func setOperationCondition(fs *failoverv1alpha1.FailoverService, accepted bool, reason, message string) bool {
	status := metav1.ConditionFalse
	if accepted {
		status = metav1.ConditionTrue
	}
	return meta.SetStatusCondition(&fs.Status.Conditions, metav1.Condition{
		Type: operationAcceptedCondition, Status: status, ObservedGeneration: fs.Generation,
		Reason: reason, Message: message,
	})
}

func observeInFlightRequest(fs *failoverv1alpha1.FailoverService) bool {
	if fs.Status.Transition == nil || fs.Status.Transition.Operation == nil {
		return false
	}
	if fs.Spec.Operation != nil && *fs.Spec.Operation != *fs.Status.Transition.Operation {
		return setOperationCondition(fs, false, "OperationInProgress", "The accepted handoff still owns the operation slot")
	}
	return setOperationCondition(fs, true, "Running", "The coordinator accepted the planned handoff")
}

func validateOperationHooks(hooks *failoverv1alpha1.TransitionActions, externalPublication bool) error {
	if hooks == nil || len(hooks.PreActions) == 0 || len(hooks.PostActions) == 0 {
		return fmt.Errorf("a coordinated handoff requires both pre-publication and post-publication checks")
	}
	for _, steps := range [][]failoverv1alpha1.FailoverAction{hooks.PreActions, hooks.PostActions} {
		for _, step := range steps {
			if step.IgnoreFailure || step.WaitRemote != nil {
				return fmt.Errorf("coordinated action %q cannot ignore failures or wait for a peer controller", step.Name)
			}
		}
	}
	if externalPublication {
		publication := hooks.PreActions[len(hooks.PreActions)-1]
		if len(hooks.PreActions) < 2 || publication.Job == nil || !publication.Required {
			return fmt.Errorf("external publication requires a readiness pre-action followed by a required publication Job")
		}
		for _, step := range hooks.PreActions {
			if step.TCPDisconnect != nil {
				return fmt.Errorf("external publication cannot disconnect TCP sessions")
			}
		}
	}
	return nil
}

func operationProfileDigest(spec failoverv1alpha1.FailoverServiceSpec) (string, error) {
	spec.Operation = nil
	data, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func (r *FailoverServiceReconciler) verifyOperationProfile(ctx context.Context, fs *failoverv1alpha1.FailoverService) (bool, error) {
	if fs.Status.Transition == nil || fs.Status.Transition.Operation == nil {
		return true, nil
	}
	digest, err := operationProfileDigest(fs.Spec)
	if err != nil {
		return false, err
	}
	if digest == fs.Status.Transition.OperationProfileDigest {
		condition := meta.FindStatusCondition(fs.Status.Conditions, failoverv1alpha1.ConditionActionFailed)
		if condition != nil && condition.Reason == "OperationProfileChanged" {
			meta.RemoveStatusCondition(&fs.Status.Conditions, failoverv1alpha1.ConditionActionFailed)
			return false, r.Status().Update(ctx, fs)
		}
		return true, nil
	}

	changed := meta.SetStatusCondition(&fs.Status.Conditions, metav1.Condition{
		Type: failoverv1alpha1.ConditionActionFailed, Status: metav1.ConditionTrue,
		ObservedGeneration: fs.Generation, Reason: "OperationProfileChanged",
		Message: "Restore the accepted operation profile to resume the handoff",
	})
	if changed {
		return false, r.Status().Update(ctx, fs)
	}
	return false, nil
}
