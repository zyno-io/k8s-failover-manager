package controller

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	failover "github.com/zyno-io/k8s-failover-manager/api/v1alpha1"
)

type aliasPeerStub struct{ client.Client }

func (p aliasPeerStub) GetClient(context.Context) (client.Client, error) { return p.Client, nil }

type failingAliasPatch struct {
	client.Client
	fail bool
}

func (p *failingAliasPatch) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if p.fail {
		return errors.New("peer API temporarily unavailable")
	}
	return p.Client.Patch(ctx, obj, patch, opts...)
}

func TestAliasGroupRequiresAllDelegationsAndCanResumePublication(t *testing.T) {
	ctx := context.Background()
	const name = "postgres-writer"
	const direct = "postgres-direct-writer"
	const primary = "pool-pri.db.svc.clusterset.local"
	const standby = "pool-fo.db.svc.clusterset.local"
	const directPrimary = "direct-pri.db.svc.clusterset.local"
	const directStandby = "direct-fo.db.svc.clusterset.local"

	newAlias := func(service, address, owner string) *corev1.Service {
		return &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: service, Namespace: "db", Annotations: map[string]string{
				aliasOwnerAnnotation: owner, "helm.toolkit.fluxcd.io/name": "datastore",
			}},
			Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeExternalName, ExternalName: address},
		}
	}
	local := fake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(newAlias(name, primary, name), newAlias(direct, directPrimary, name)).Build()
	peer := &failingAliasPatch{Client: fake.NewClientBuilder().WithScheme(testScheme()).
		WithObjects(newAlias(name, primary, "")).Build()}
	r := &FailoverServiceReconciler{Client: local, AliasPeer: aliasPeerStub{peer}}
	fs := &failover.FailoverService{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "db"},
		Spec: failover.FailoverServiceSpec{Aliases: []failover.ExternalNameAlias{
			{Name: name, Cluster: "Local", PrimaryAddress: primary, FailoverAddress: standby},
			{Name: direct, Cluster: "Local", PrimaryAddress: directPrimary, FailoverAddress: directStandby},
			{Name: name, Cluster: failover.AliasPeer, PrimaryAddress: primary, FailoverAddress: standby},
		}},
	}
	read := func(kube client.Client, service string) *corev1.Service {
		t.Helper()
		result := &corev1.Service{}
		if err := kube.Get(ctx, client.ObjectKey{Namespace: fs.Namespace, Name: service}, result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if err := r.reconcileAliases(ctx, fs, true, true); err == nil {
		t.Fatal("published without peer delegation")
	}
	if actual := read(local, name).Spec.ExternalName; actual != primary {
		t.Fatalf("local alias moved before peer validation: %s", actual)
	}

	delegated := read(peer, name)
	delegated.Annotations[aliasOwnerAnnotation] = name
	if err := peer.Update(ctx, delegated); err != nil {
		t.Fatal(err)
	}
	if err := r.reconcileAliases(ctx, fs, false, false); err != nil {
		t.Fatal(err)
	}
	peer.fail = true
	if err := r.reconcileAliases(ctx, fs, true, true); err == nil {
		t.Fatal("accepted a partial publication")
	}
	if err := r.reconcileAliases(ctx, fs, false, false); err == nil {
		t.Fatal("idle accepted drift from the recorded site")
	}
	if actual := read(local, name).Spec.ExternalName; actual != standby {
		t.Fatalf("idle silently reverted a partial publication: %s", actual)
	}
	peer.fail = false
	if err := r.reconcileAliases(ctx, fs, true, true); err != nil {
		t.Fatal(err)
	}
	if err := r.reconcileAliases(ctx, fs, true, false); err != nil {
		t.Fatal(err)
	}
	if err := r.reconcileAliases(ctx, fs, false, true); err != nil {
		t.Fatal(err)
	}
	if result := read(local, direct); result.Spec.ExternalName != directPrimary ||
		result.Annotations["helm.toolkit.fluxcd.io/name"] != "datastore" {
		t.Fatalf("failback lost the direct alias or its ownership: %+v", result)
	}
}
