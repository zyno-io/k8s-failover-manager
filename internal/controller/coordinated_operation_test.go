package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	failoverv1alpha1 "github.com/zyno-io/k8s-failover-manager/api/v1alpha1"
)

var _ = Describe("Coordinated operations", func() {
	It("publishes external routing only after readiness and avoids Kubernetes Services", func() {
		ctx := context.Background()
		hooks := &failoverv1alpha1.TransitionActions{
			PreActions: []failoverv1alpha1.FailoverAction{
				{Name: "ready", Job: &failoverv1alpha1.JobAction{Image: "ready:1"}},
				{Name: "publish", Required: true, Job: &failoverv1alpha1.JobAction{Image: "publish:1"}},
			},
			PostActions: []failoverv1alpha1.FailoverAction{
				{Name: "verify", Job: &failoverv1alpha1.JobAction{Image: "verify:1"}},
			},
		}
		target := failoverv1alpha1.ClusterTarget{
			PrimaryModeAddress: "192.0.2.1", FailoverModeAddress: "192.0.2.2",
			OnFailover: hooks, OnFailback: hooks.DeepCopy(),
		}
		fs := &failoverv1alpha1.FailoverService{
			ObjectMeta: metav1.ObjectMeta{Name: "public-sip", Namespace: "default"},
			Spec: failoverv1alpha1.FailoverServiceSpec{
				ServiceName: "public-sip", CoordinatorClusterID: "test-cluster", ExternalPublication: true,
				Ports:          []failoverv1alpha1.Port{{Name: "sip-tls", Port: 5061}},
				PrimaryCluster: target, FailoverCluster: target,
			},
		}
		Expect(k8sClient.Create(ctx, fs)).To(Succeed())
		key := client.ObjectKeyFromObject(fs)
		reconciler := newTestReconciler()
		reconcile := func() {
			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key, fs)).To(Succeed())
			Expect(k8sClient.Get(ctx, key, &corev1.Service{})).To(Satisfy(apierrors.IsNotFound))
		}
		runningJob := func() *batchv1.Job {
			jobs := &batchv1.JobList{}
			Expect(k8sClient.List(ctx, jobs, client.InNamespace(key.Namespace))).To(Succeed())
			var running []batchv1.Job
			for _, job := range jobs.Items {
				if metav1.IsControlledBy(&job, fs) && len(job.Status.Conditions) == 0 {
					running = append(running, job)
				}
			}
			Expect(running).To(HaveLen(1))
			return &running[0]
		}

		reconcile()
		ready := meta.FindStatusCondition(fs.Status.Conditions, failoverv1alpha1.ConditionServiceReady)
		Expect(ready.Status).To(Equal(metav1.ConditionUnknown))
		invalid := fs.DeepCopy()
		invalid.Spec.ExternalPublication = false
		Expect(k8sClient.Update(ctx, invalid)).To(MatchError(ContainSubstring("external publication mode is immutable")))

		fs.Spec.Operation = &failoverv1alpha1.OperationRequest{
			Mode: "Planned", Target: "Failover", Token: fs.Status.OperationToken,
		}
		fs.Spec.PrimaryCluster.OnFailover.PreActions[1].Required = false
		Expect(k8sClient.Update(ctx, fs)).To(Succeed())
		reconcile()
		Expect(fs.Status.Transition).To(BeNil())
		rejection := meta.FindStatusCondition(fs.Status.Conditions, operationAcceptedCondition)
		Expect(rejection.Reason).To(Equal("InvalidProfile"))
		fs.Spec.PrimaryCluster.OnFailover.PreActions[1].Required = true
		Expect(k8sClient.Update(ctx, fs)).To(Succeed())

		reconcile()
		reconcile()
		reconcile()
		for _, image := range []string{"ready:1", "publish:1", "verify:1"} {
			job := runningJob()
			Expect(job.Spec.Template.Spec.Containers[0].Image).To(Equal(image))
			Expect(fs.Status.LastCompletedOperation).To(BeNil())
			Expect(fs.Status.Transition.ConnectionKill).To(BeNil())
			now := metav1.Now()
			job.Status.StartTime = &now
			job.Status.CompletionTime = &now
			job.Status.Succeeded = 1
			job.Status.Conditions = []batchv1.JobCondition{
				{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue},
				{Type: batchv1.JobComplete, Status: corev1.ConditionTrue},
			}
			Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
			for range 8 {
				reconcile()
			}
		}
		Expect(fs.Status.Transition).To(BeNil())
		Expect(fs.Status.LastCompletedOperation.Target).To(Equal("Failover"))
	})

	It("keeps one durable handoff and rejects bypasses, then allows failback with a fresh token", func() {
		ctx := context.Background()
		hooks := &failoverv1alpha1.TransitionActions{
			PreActions: []failoverv1alpha1.FailoverAction{
				{Name: "fence", Job: &failoverv1alpha1.JobAction{Image: "fence:1"}},
			},
			PostActions: []failoverv1alpha1.FailoverAction{
				{Name: "verify", Job: &failoverv1alpha1.JobAction{Image: "verify:1"}},
			},
		}
		target := failoverv1alpha1.ClusterTarget{
			PrimaryModeAddress: "pri.example.test", FailoverModeAddress: "fo.example.test",
			OnFailover: hooks, OnFailback: hooks.DeepCopy(),
		}
		fs := &failoverv1alpha1.FailoverService{
			ObjectMeta: metav1.ObjectMeta{Name: "redis-active", Namespace: "default"},
			Spec: failoverv1alpha1.FailoverServiceSpec{
				ServiceName: "redis-active", CoordinatorClusterID: "test-cluster",
				Ports:          []failoverv1alpha1.Port{{Name: "sentinel", Port: 26379}},
				PrimaryCluster: target, FailoverCluster: target,
			},
		}
		Expect(k8sClient.Create(ctx, fs)).To(Succeed())
		key := client.ObjectKeyFromObject(fs)
		read := func() {
			Expect(k8sClient.Get(ctx, key, fs)).To(Succeed())
		}
		reconciler := newTestReconciler()
		reconcile := func() {
			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			read()
		}
		address := func() string {
			svc := &corev1.Service{}
			Expect(k8sClient.Get(ctx, key, svc)).To(Succeed())
			return svc.Spec.ExternalName
		}
		request := func(mode, target, token string) {
			fs.Spec.Operation = &failoverv1alpha1.OperationRequest{Mode: mode, Target: target, Token: token}
			Expect(k8sClient.Update(ctx, fs)).To(Succeed())
		}
		runs := func() []batchv1.Job {
			jobs := &batchv1.JobList{}
			Expect(k8sClient.List(ctx, jobs, client.InNamespace(key.Namespace))).To(Succeed())
			var owned []batchv1.Job
			for _, job := range jobs.Items {
				if metav1.IsControlledBy(&job, fs) {
					owned = append(owned, job)
				}
			}
			return owned
		}
		succeed := func(job *batchv1.Job) {
			now := metav1.Now()
			job.Status.StartTime = &now
			job.Status.CompletionTime = &now
			job.Status.Succeeded = 1
			job.Status.Conditions = []batchv1.JobCondition{
				{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue},
				{Type: batchv1.JobComplete, Status: corev1.ConditionTrue},
			}
			Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
		}

		reconciler.ClusterID = "wrong-cluster"
		reconcile()
		Expect(fs.Status.OperationToken).To(BeEmpty())
		reconciler = newTestReconciler()
		reconcile()
		token := fs.Status.OperationToken
		Expect(token).NotTo(BeEmpty())
		Expect(address()).To(Equal(target.PrimaryModeAddress))

		request("Emergency", "Failover", token)
		reconcile()
		rejection := meta.FindStatusCondition(fs.Status.Conditions, operationAcceptedCondition)
		Expect(rejection).NotTo(BeNil())
		Expect(rejection.Reason).To(Equal("ModeDisabled"))
		Expect(fs.Status.Transition).To(BeNil())
		Expect(runs()).To(BeEmpty())

		invalid := fs.DeepCopy()
		invalid.Spec.FailoverActive = true
		Expect(k8sClient.Update(ctx, invalid)).To(MatchError(ContainSubstring("use operation")))
		invalid = fs.DeepCopy()
		invalid.Spec.CoordinatorClusterID = ""
		invalid.Spec.Operation = nil
		Expect(k8sClient.Update(ctx, invalid)).To(MatchError(ContainSubstring("coordination mode is immutable")))
		invalid = fs.DeepCopy()
		invalid.Spec.PrimaryCluster.PrimaryModeAddress = "unsafe.example.test"
		Expect(k8sClient.Update(ctx, invalid)).To(MatchError(ContainSubstring("addresses are immutable")))

		request("Planned", "Failover", token)
		reconcile()
		Expect(fs.Status.OperationToken).To(BeEmpty())
		Expect(fs.Status.Transition.Operation.Target).To(Equal("Failover"))
		reconcile()
		reconcile()
		jobs := runs()
		Expect(jobs).To(HaveLen(1))
		fence := jobs[0]
		Expect(address()).To(Equal(target.PrimaryModeAddress))

		request("Planned", "Primary", token)
		fs.Annotations[forceAdvanceAnnotation] = "true"
		Expect(k8sClient.Update(ctx, fs)).To(Succeed())
		reconciler = newTestReconciler()
		reconcile()
		Expect(fs.Status.Transition.Operation.Target).To(Equal("Failover"))
		Expect(address()).To(Equal(target.PrimaryModeAddress))
		reconcile()
		conflict := meta.FindStatusCondition(fs.Status.Conditions, operationAcceptedCondition)
		Expect(conflict).NotTo(BeNil())
		Expect(conflict.Reason).To(Equal("OperationInProgress"))

		fs.Spec.PrimaryCluster.OnFailover.PostActions[0].Job.Image = "changed:1"
		Expect(k8sClient.Update(ctx, fs)).To(Succeed())
		succeed(&fence)
		reconcile()
		Expect(address()).To(Equal(target.PrimaryModeAddress))
		Expect(fs.Status.Transition.CurrentActionIndex).To(BeZero())
		failure := meta.FindStatusCondition(fs.Status.Conditions, failoverv1alpha1.ConditionActionFailed)
		Expect(failure).NotTo(BeNil())
		Expect(failure.Reason).To(Equal("OperationProfileChanged"))
		fs.Spec.PrimaryCluster.OnFailover.PostActions[0].Job.Image = "verify:1"
		Expect(k8sClient.Update(ctx, fs)).To(Succeed())

		for range 8 {
			reconcile()
		}
		Expect(address()).To(Equal(target.FailoverModeAddress))
		Expect(fs.Status.OperationToken).To(BeEmpty())
		jobs = runs()
		Expect(jobs).To(HaveLen(2))
		for i := range jobs {
			if jobs[i].Name != fence.Name {
				Expect(jobs[i].Spec.Template.Spec.Containers[0].Image).To(Equal("verify:1"))
				succeed(&jobs[i])
			}
		}
		reconcile()
		reconcile()
		reconcile()
		Expect(fs.Status.Transition).To(BeNil())
		Expect(fs.Status.ActiveGeneration).To(Equal(int64(1)))
		Expect(fs.Status.LastCompletedOperation.Target).To(Equal("Failover"))
		Expect(fs.Status.OperationToken).NotTo(Equal(token))
		rejection = meta.FindStatusCondition(fs.Status.Conditions, operationAcceptedCondition)
		Expect(rejection).NotTo(BeNil())
		Expect(rejection.Reason).To(Equal("StaleToken"))
		Expect(address()).To(Equal(target.FailoverModeAddress))
		Expect(runs()).To(BeEmpty())

		request("Planned", "Primary", fs.Status.OperationToken)
		reconcile()
		Expect(fs.Status.Transition.Operation.Target).To(Equal("Primary"))
		reconcile()
		reconcile()
		jobs = runs()
		Expect(jobs).To(HaveLen(1))
		succeed(&jobs[0])
		for range 6 {
			reconcile()
		}
		Expect(address()).To(Equal(target.PrimaryModeAddress))
		jobs = runs()
		Expect(jobs).To(HaveLen(2))
		for i := range jobs {
			if jobs[i].Spec.Template.Spec.Containers[0].Image == "verify:1" {
				succeed(&jobs[i])
			}
		}
		reconcile()
		reconcile()
		Expect(fs.Status.Transition).To(BeNil())
		Expect(fs.Status.ActiveGeneration).To(Equal(int64(2)))
		Expect(fs.Status.LastCompletedOperation.Target).To(Equal("Primary"))
	})
})
