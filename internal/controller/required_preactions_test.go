package controller

import (
	"testing"

	failoverv1alpha1 "github.com/zyno-io/k8s-failover-manager/api/v1alpha1"
)

func TestRequiredPreActionsDetectRemovalAndDestinationChange(t *testing.T) {
	hooks := &failoverv1alpha1.TransitionActions{PreActions: []failoverv1alpha1.FailoverAction{
		{Name: "fence", Required: true},
		{Name: "disconnect", TCPDisconnect: &failoverv1alpha1.TCPDisconnectAction{
			Address: "192.0.2.5", Port: 5432, Nodes: []string{"client-node"},
		}},
	}}
	digest, err := digestActions(hooks.PreActions)
	if err != nil {
		t.Fatal(err)
	}
	transition := &failoverv1alpha1.TransitionStatus{
		RequiredPreActionsDigest: digest,
		PreActionResults:         makeActionResults(hooks.PreActions),
	}
	if err := verifyRequiredPreActions(transition, hooks); err != nil {
		t.Fatalf("original actions changed: %v", err)
	}
	edited := hooks.DeepCopy()
	edited.PreActions[1].TCPDisconnect.Port = 3306
	if err := verifyRequiredPreActions(transition, edited); err == nil {
		t.Fatal("changed destination could bypass original disconnect")
	}
	edited.PreActions = edited.PreActions[1:]
	if err := verifyRequiredPreActions(transition, edited); err == nil {
		t.Fatal("removed action could bypass source fence")
	}
}
