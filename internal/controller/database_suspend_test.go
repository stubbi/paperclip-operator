/*
Copyright 2026.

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
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	paperclipv1alpha1 "github.com/paperclipinc/paperclip-operator/api/v1alpha1"
	"github.com/paperclipinc/paperclip-operator/internal/resources"
)

// drainEvents discards the events recorded so far.
func drainEvents(rec *record.FakeRecorder) {
	for {
		select {
		case <-rec.Events:
		default:
			return
		}
	}
}

// noStatusClient returns a client that cannot write any status.
func noStatusClient() client.Client {
	c, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return interceptor.NewClient(c, interceptor.Funcs{
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return fmt.Errorf("injected: status write failed")
		},
	})
}

// stoppingClient returns a client that stands in for an operator that stops
// right after it updated the StatefulSet key: that update goes through, every
// later write fails.
func stoppingClient(key types.NamespacedName) client.Client {
	c, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	stopped := false
	gone := fmt.Errorf("injected: the operator stopped")
	return interceptor.NewClient(c, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if stopped {
				return gone
			}
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if stopped {
				return gone
			}
			if err := c.Update(ctx, obj, opts...); err != nil {
				return err
			}
			_, isSts := obj.(*appsv1.StatefulSet)
			stopped = isSts && client.ObjectKeyFromObject(obj) == key
			return nil
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if stopped {
				return gone
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if stopped {
				return gone
			}
			return c.Delete(ctx, obj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if stopped {
				return gone
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
}

// These specs cover spec.database.managed.suspendPolicy. envtest runs no
// StatefulSet controller, so the specs set the database StatefulSet status by
// hand to stand in for a pod becoming ready.
var _ = Describe("Managed database suspend policy", func() {
	ctx := context.Background()

	cleanup := func(nn types.NamespacedName) {
		resource := &paperclipv1alpha1.Instance{}
		if err := k8sClient.Get(ctx, nn, resource); err == nil {
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
			// Run the finalizer so the object is actually removed.
			r := &InstanceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			_, _ = r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		}
	}

	getInstance := func(nn types.NamespacedName) *paperclipv1alpha1.Instance {
		inst := &paperclipv1alpha1.Instance{}
		ExpectWithOffset(1, k8sClient.Get(ctx, nn, inst)).To(Succeed())
		return inst
	}

	updateInstance := func(nn types.NamespacedName, mutate func(*paperclipv1alpha1.Instance)) {
		inst := getInstance(nn)
		mutate(inst)
		ExpectWithOffset(1, k8sClient.Update(ctx, inst)).To(Succeed())
	}

	dbKey := func(nn types.NamespacedName) types.NamespacedName {
		return types.NamespacedName{Name: nn.Name + "-db", Namespace: nn.Namespace}
	}

	stsReplicas := func(key types.NamespacedName) int32 {
		sts := &appsv1.StatefulSet{}
		ExpectWithOffset(1, k8sClient.Get(ctx, key, sts)).To(Succeed())
		ExpectWithOffset(1, sts.Spec.Replicas).NotTo(BeNil())
		return *sts.Spec.Replicas
	}

	condition := func(nn types.NamespacedName, condType string) *metav1.Condition {
		return meta.FindStatusCondition(getInstance(nn).Status.Conditions, condType)
	}

	// markDatabaseReady stands in for the StatefulSet controller: one ready
	// replica at the current generation.
	markDatabaseReady := func(nn types.NamespacedName) {
		sts := &appsv1.StatefulSet{}
		ExpectWithOffset(1, k8sClient.Get(ctx, dbKey(nn), sts)).To(Succeed())
		sts.Status.ObservedGeneration = sts.Generation
		sts.Status.Replicas = 1
		sts.Status.ReadyReplicas = 1
		sts.Status.AvailableReplicas = 1
		sts.Status.CurrentReplicas = 1
		sts.Status.UpdatedReplicas = 1
		ExpectWithOffset(1, k8sClient.Status().Update(ctx, sts)).To(Succeed())
	}

	// markDatabaseStopped stands in for the StatefulSet controller after the
	// database pod is gone: no replicas at the current generation.
	markDatabaseStopped := func(nn types.NamespacedName) {
		sts := &appsv1.StatefulSet{}
		ExpectWithOffset(1, k8sClient.Get(ctx, dbKey(nn), sts)).To(Succeed())
		sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: sts.Generation}
		ExpectWithOffset(1, k8sClient.Status().Update(ctx, sts)).To(Succeed())
	}

	// markDatabaseTerminating stands in for the StatefulSet controller while the
	// stopped pod still shuts down: it counts as ready but not as updated.
	markDatabaseTerminating := func(nn types.NamespacedName) {
		sts := &appsv1.StatefulSet{}
		ExpectWithOffset(1, k8sClient.Get(ctx, dbKey(nn), sts)).To(Succeed())
		sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: sts.Generation, Replicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
		ExpectWithOffset(1, k8sClient.Status().Update(ctx, sts)).To(Succeed())
	}

	stopRecorded := func(nn types.NamespacedName) bool {
		sts := &appsv1.StatefulSet{}
		ExpectWithOffset(1, k8sClient.Get(ctx, dbKey(nn), sts)).To(Succeed())
		return metav1.HasAnnotation(sts.ObjectMeta, AnnotationDatabaseStopped)
	}

	backupSpec := func() *paperclipv1alpha1.BackupSpec {
		return &paperclipv1alpha1.BackupSpec{
			Schedule: "0 3 * * *",
			S3:       &paperclipv1alpha1.BackupS3Spec{Bucket: "backups"},
		}
	}

	cronJobSuspended := func(nn types.NamespacedName) bool {
		cj := &batchv1.CronJob{}
		key := types.NamespacedName{Name: nn.Name + "-db-backup", Namespace: nn.Namespace}
		ExpectWithOffset(1, k8sClient.Get(ctx, key, cj)).To(Succeed())
		return cj.Spec.Suspend != nil && *cj.Spec.Suspend
	}

	It("stops the database while suspended, holds it across reconciles, and starts it before the workload on resume", func() {
		nn := types.NamespacedName{Name: "dbsuspend-stop", Namespace: "default"}
		defer cleanup(nn)

		By("creating a suspended Instance with mode managed and suspendPolicy scale-to-zero")
		Expect(k8sClient.Create(ctx, &paperclipv1alpha1.Instance{
			ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace},
			Spec: paperclipv1alpha1.InstanceSpec{
				Image:     paperclipv1alpha1.ImageSpec{Tag: "v1.0.0"},
				Suspended: true,
				Database: paperclipv1alpha1.DatabaseSpec{
					Mode:    "managed",
					Managed: paperclipv1alpha1.ManagedDatabaseSpec{SuspendPolicy: "scale-to-zero"},
				},
				Backup: backupSpec(),
			},
		})).To(Succeed())

		rec := record.NewFakeRecorder(256)
		r := &InstanceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: rec}
		reconcileN(ctx, r, nn, 2)

		By("verifying the database and the server are both at zero replicas")
		Expect(stsReplicas(dbKey(nn))).To(Equal(int32(0)))
		Expect(stsReplicas(nn)).To(Equal(int32(0)))

		By("verifying the status describes the stopped database")
		inst := getInstance(nn)
		Expect(inst.Status.Phase).To(Equal(paperclipv1alpha1.PhaseSuspended))
		db := meta.FindStatusCondition(inst.Status.Conditions, ConditionDatabaseReady)
		Expect(db).NotTo(BeNil())
		Expect(db.Status).To(Equal(metav1.ConditionTrue))
		Expect(db.Reason).To(Equal("DatabaseSuspended"))
		suspended := meta.FindStatusCondition(inst.Status.Conditions, ConditionSuspended)
		Expect(suspended).NotTo(BeNil())
		Expect(suspended.Message).To(ContainSubstring("managed database scaled to zero"))

		By("verifying the backup CronJob is suspended while the database is stopped")
		Expect(cronJobSuspended(nn)).To(BeTrue())
		Expect(condition(nn, ConditionBackupReady).Reason).To(Equal("BackupSuspended"))

		By("verifying the database PVC exists and is the claim the StatefulSet mounts")
		pvc := &corev1.PersistentVolumeClaim{}
		pvcKey := types.NamespacedName{Name: nn.Name + "-db-data", Namespace: nn.Namespace}
		Expect(k8sClient.Get(ctx, pvcKey, pvc)).To(Succeed())
		pvcUID := pvc.UID
		dbSts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, dbKey(nn), dbSts)).To(Succeed())
		Expect(dbSts.Spec.VolumeClaimTemplates).To(BeEmpty())
		Expect(dbSts.Spec.Template.Spec.Volumes).To(ContainElement(HaveField("VolumeSource.PersistentVolumeClaim.ClaimName", pvcKey.Name)))

		By("reconciling five more times while suspended")
		drainEvents(rec)
		stoppedRV, stoppedGen := dbSts.ResourceVersion, dbSts.Generation
		cj := &batchv1.CronJob{}
		cjKey := types.NamespacedName{Name: nn.Name + "-db-backup", Namespace: nn.Namespace}
		Expect(k8sClient.Get(ctx, cjKey, cj)).To(Succeed())
		cronRV := cj.ResourceVersion
		reconcileN(ctx, r, nn, 5)

		By("verifying no write, no generation bump and no ReconcileError (no flapping, no perpetual diff)")
		Expect(k8sClient.Get(ctx, dbKey(nn), dbSts)).To(Succeed())
		Expect(*dbSts.Spec.Replicas).To(Equal(int32(0)))
		Expect(dbSts.ResourceVersion).To(Equal(stoppedRV))
		Expect(dbSts.Generation).To(Equal(stoppedGen))
		Expect(k8sClient.Get(ctx, cjKey, cj)).To(Succeed())
		Expect(cj.ResourceVersion).To(Equal(cronRV))
		Expect(recordedEvent(rec, "ReconcileError")).To(BeFalse())

		By("scaling the database StatefulSet to 1 out of band: the next reconcile puts it back to 0")
		dbSts.Spec.Replicas = resources.Ptr(int32(1))
		Expect(k8sClient.Update(ctx, dbSts)).To(Succeed())
		reconcileN(ctx, r, nn, 1)
		Expect(stsReplicas(dbKey(nn))).To(Equal(int32(0)))

		By("resuming the instance")
		updateInstance(nn, func(i *paperclipv1alpha1.Instance) { i.Spec.Suspended = false })
		reconcileN(ctx, r, nn, 1)

		By("verifying the database starts while the server and the backup schedule wait for it")
		Expect(stsReplicas(dbKey(nn))).To(Equal(int32(1)))
		Expect(stsReplicas(nn)).To(Equal(int32(0)))
		inst = getInstance(nn)
		Expect(inst.Status.Phase).To(Equal(paperclipv1alpha1.PhaseProvisioning))
		db = meta.FindStatusCondition(inst.Status.Conditions, ConditionDatabaseReady)
		Expect(db.Status).To(Equal(metav1.ConditionFalse))
		Expect(db.Reason).To(Equal("DatabaseResuming"))
		app := meta.FindStatusCondition(inst.Status.Conditions, ConditionStatefulSetReady)
		Expect(app.Status).To(Equal(metav1.ConditionFalse))
		Expect(app.Reason).To(Equal("StatefulSetWaitingForDatabase"))
		Expect(meta.FindStatusCondition(inst.Status.Conditions, ConditionSuspended)).To(BeNil())
		Expect(cronJobSuspended(nn)).To(BeTrue())

		By("reconciling again before the database is ready: the server stays at zero")
		reconcileN(ctx, r, nn, 2)
		Expect(stsReplicas(nn)).To(Equal(int32(0)))
		Expect(condition(nn, ConditionDatabaseReady).Reason).To(Equal("DatabaseResuming"))

		By("marking the database ready: the server and the backup schedule are released")
		markDatabaseReady(nn)
		reconcileN(ctx, r, nn, 1)
		Expect(stsReplicas(nn)).To(Equal(int32(1)))
		Expect(cronJobSuspended(nn)).To(BeFalse())
		db = condition(nn, ConditionDatabaseReady)
		Expect(db.Status).To(Equal(metav1.ConditionTrue))
		Expect(db.Reason).To(Equal("DatabaseProvisioned"))
		Expect(condition(nn, ConditionBackupReady).Reason).To(Equal("BackupProvisioned"))
		Expect(condition(nn, ConditionStatefulSetReady).Reason).To(Equal("StatefulSetNotReady"))

		By("verifying the database PVC was never replaced")
		Expect(k8sClient.Get(ctx, pvcKey, pvc)).To(Succeed())
		Expect(pvc.UID).To(Equal(pvcUID))
		Expect(pvc.DeletionTimestamp).To(BeNil())
	})

	It("holds a Deployment server workload the same way on resume", func() {
		nn := types.NamespacedName{Name: "dbsuspend-deploy", Namespace: "default"}
		defer cleanup(nn)

		Expect(k8sClient.Create(ctx, &paperclipv1alpha1.Instance{
			ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace},
			Spec: paperclipv1alpha1.InstanceSpec{
				Image:     paperclipv1alpha1.ImageSpec{Tag: "v1.0.0"},
				Suspended: true,
				Workload:  "Deployment",
				Storage: paperclipv1alpha1.StorageSpec{
					Persistence: paperclipv1alpha1.PersistenceSpec{Enabled: resources.Ptr(false)},
				},
				Database: paperclipv1alpha1.DatabaseSpec{
					Mode:    "managed",
					Managed: paperclipv1alpha1.ManagedDatabaseSpec{SuspendPolicy: "scale-to-zero"},
				},
			},
		})).To(Succeed())
		r := &InstanceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		reconcileN(ctx, r, nn, 2)
		Expect(stsReplicas(dbKey(nn))).To(Equal(int32(0)))

		updateInstance(nn, func(i *paperclipv1alpha1.Instance) { i.Spec.Suspended = false })
		reconcileN(ctx, r, nn, 2)

		deploy := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, nn, deploy)).To(Succeed())
		Expect(*deploy.Spec.Replicas).To(Equal(int32(0)))
		Expect(condition(nn, ConditionDeploymentReady).Reason).To(Equal("DeploymentWaitingForDatabase"))

		markDatabaseReady(nn)
		reconcileN(ctx, r, nn, 1)
		Expect(k8sClient.Get(ctx, nn, deploy)).To(Succeed())
		Expect(*deploy.Spec.Replicas).To(Equal(int32(1)))
	})

	// An HPA does not act on a target at zero replicas, so the operator has to
	// bring the server back above zero itself. envtest runs no HPA controller:
	// the count seen here is the one the operator sets.
	DescribeTable("brings an autoscaled server back above zero on resume",
		func(name, workload, policy string) {
			nn := types.NamespacedName{Name: name, Namespace: "default"}
			defer cleanup(nn)
			stopsDatabase := policy == paperclipv1alpha1.ManagedDatabaseSuspendScaleToZero

			serverReplicas := func() int32 {
				if workload == "Deployment" {
					deploy := &appsv1.Deployment{}
					ExpectWithOffset(1, k8sClient.Get(ctx, nn, deploy)).To(Succeed())
					return *deploy.Spec.Replicas
				}
				return stsReplicas(nn)
			}

			By("creating a running Instance with autoscaling enabled")
			Expect(k8sClient.Create(ctx, &paperclipv1alpha1.Instance{
				ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace},
				Spec: paperclipv1alpha1.InstanceSpec{
					Image:    paperclipv1alpha1.ImageSpec{Tag: "v1.0.0"},
					Workload: workload,
					Storage: paperclipv1alpha1.StorageSpec{
						Persistence: paperclipv1alpha1.PersistenceSpec{Enabled: resources.Ptr(false)},
					},
					Availability: paperclipv1alpha1.AvailabilitySpec{
						AutoScaling: &paperclipv1alpha1.AutoScalingSpec{
							Enabled: true, MinReplicas: resources.Ptr(int32(2)), MaxReplicas: 5,
						},
					},
					Database: paperclipv1alpha1.DatabaseSpec{
						Mode:    "managed",
						Managed: paperclipv1alpha1.ManagedDatabaseSpec{SuspendPolicy: policy},
					},
				},
			})).To(Succeed())
			r := &InstanceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			reconcileN(ctx, r, nn, 2)
			markDatabaseReady(nn)
			Expect(serverReplicas()).To(BeNumerically(">", 0))

			By("suspending: the server goes to zero although the HPA is enabled")
			updateInstance(nn, func(i *paperclipv1alpha1.Instance) { i.Spec.Suspended = true })
			reconcileN(ctx, r, nn, 1)
			Expect(serverReplicas()).To(Equal(int32(0)))

			if stopsDatabase {
				By("resuming: the database starts first and the server is held at zero")
				Expect(stsReplicas(dbKey(nn))).To(Equal(int32(0)))
				markDatabaseStopped(nn)
				reconcileN(ctx, r, nn, 1)
				updateInstance(nn, func(i *paperclipv1alpha1.Instance) { i.Spec.Suspended = false })
				reconcileN(ctx, r, nn, 3)
				Expect(stsReplicas(dbKey(nn))).To(Equal(int32(1)))
				Expect(serverReplicas()).To(Equal(int32(0)))
				Expect(condition(nn, ConditionDatabaseReady).Reason).To(Equal("DatabaseResuming"))
				markDatabaseReady(nn)
			} else {
				By("resuming: the database never stopped, so nothing holds the server")
				Expect(stsReplicas(dbKey(nn))).To(Equal(int32(1)))
				updateInstance(nn, func(i *paperclipv1alpha1.Instance) { i.Spec.Suspended = false })
			}

			By("verifying the server starts at minReplicas once it is released")
			reconcileN(ctx, r, nn, 1)
			Expect(serverReplicas()).To(Equal(int32(2)))

			By("verifying the operator still leaves the autoscaler's own count alone")
			if workload == "Deployment" {
				deploy := &appsv1.Deployment{}
				Expect(k8sClient.Get(ctx, nn, deploy)).To(Succeed())
				deploy.Spec.Replicas = resources.Ptr(int32(4))
				Expect(k8sClient.Update(ctx, deploy)).To(Succeed())
			} else {
				sts := &appsv1.StatefulSet{}
				Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
				sts.Spec.Replicas = resources.Ptr(int32(4))
				Expect(k8sClient.Update(ctx, sts)).To(Succeed())
			}
			reconcileN(ctx, r, nn, 2)
			Expect(serverReplicas()).To(Equal(int32(4)))
		},
		Entry("StatefulSet, database stopped", "dbsuspend-hpa-sts", "StatefulSet", "scale-to-zero"),
		Entry("Deployment, database stopped", "dbsuspend-hpa-deploy", "Deployment", "scale-to-zero"),
		Entry("StatefulSet, database kept running", "dbsuspend-hpa-sts-keep", "StatefulSet", "keep-running"),
		Entry("Deployment, database kept running", "dbsuspend-hpa-deploy-keep", "Deployment", "keep-running"),
	)

	// The database is scaled to zero before the instance status is written, so
	// the resume must not depend on that status.
	DescribeTable("starts the database first when the suspend was not saved in the status",
		func(name, workload, cut string) {
			nn := types.NamespacedName{Name: name, Namespace: "default"}
			defer cleanup(nn)

			serverReplicas := func() int32 {
				if workload == "Deployment" {
					deploy := &appsv1.Deployment{}
					ExpectWithOffset(1, k8sClient.Get(ctx, nn, deploy)).To(Succeed())
					return *deploy.Spec.Replicas
				}
				return stsReplicas(nn)
			}
			reconcileCut := func(c client.Client) {
				r := &InstanceReconciler{Client: c, Scheme: k8sClient.Scheme()}
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
				ExpectWithOffset(1, err).To(MatchError(ContainSubstring("injected")))
			}

			instance := &paperclipv1alpha1.Instance{
				ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace},
				Spec: paperclipv1alpha1.InstanceSpec{
					Image:    paperclipv1alpha1.ImageSpec{Tag: "v1.0.0"},
					Workload: workload,
					Storage: paperclipv1alpha1.StorageSpec{
						Persistence: paperclipv1alpha1.PersistenceSpec{Enabled: resources.Ptr(false)},
					},
					Database: paperclipv1alpha1.DatabaseSpec{
						Mode:    "managed",
						Managed: paperclipv1alpha1.ManagedDatabaseSpec{SuspendPolicy: "scale-to-zero"},
					},
					Backup: backupSpec(),
				},
			}
			r := &InstanceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}

			if cut == "no status at all" {
				By("creating a suspended Instance whose status is never written")
				instance.Spec.Suspended = true
				Expect(k8sClient.Create(ctx, instance)).To(Succeed())
				reconcileN(ctx, r, nn, 1) // adds the finalizer
				reconcileCut(noStatusClient())
				Expect(condition(nn, ConditionDatabaseReady)).To(BeNil())
			} else {
				By("running the Instance with a ready database")
				Expect(k8sClient.Create(ctx, instance)).To(Succeed())
				reconcileN(ctx, r, nn, 2)
				markDatabaseReady(nn)
				reconcileN(ctx, r, nn, 1)
				Expect(serverReplicas()).To(Equal(int32(1)))
				Expect(cronJobSuspended(nn)).To(BeFalse())

				By("suspending: the database is scaled to zero, the status is not saved")
				updateInstance(nn, func(i *paperclipv1alpha1.Instance) { i.Spec.Suspended = true })
				if cut == "operator stops" {
					reconcileCut(stoppingClient(dbKey(nn)))
				} else {
					reconcileCut(noStatusClient())
				}
				Expect(condition(nn, ConditionDatabaseReady).Reason).To(Equal("DatabaseProvisioned"))
			}
			Expect(stsReplicas(dbKey(nn))).To(Equal(int32(0)))
			markDatabaseStopped(nn)

			By("resuming, with one more reconcile that cannot save the status")
			updateInstance(nn, func(i *paperclipv1alpha1.Instance) { i.Spec.Suspended = false })
			reconcileCut(noStatusClient())
			Expect(stsReplicas(dbKey(nn))).To(Equal(int32(1)))
			Expect(serverReplicas()).To(Equal(int32(0)))
			Expect(cronJobSuspended(nn)).To(BeTrue())

			By("reconciling normally: the server and the backup schedule still wait")
			reconcileN(ctx, r, nn, 2)
			Expect(serverReplicas()).To(Equal(int32(0)))
			Expect(cronJobSuspended(nn)).To(BeTrue())
			Expect(condition(nn, ConditionDatabaseReady).Status).To(Equal(metav1.ConditionFalse))
			Expect(condition(nn, ConditionDatabaseReady).Reason).To(Equal("DatabaseResuming"))

			By("marking the database ready: both are released and the record is gone")
			markDatabaseReady(nn)
			reconcileN(ctx, r, nn, 1)
			Expect(serverReplicas()).To(Equal(int32(1)))
			Expect(cronJobSuspended(nn)).To(BeFalse())
			Expect(condition(nn, ConditionDatabaseReady).Reason).To(Equal("DatabaseProvisioned"))
			Expect(stopRecorded(nn)).To(BeFalse())
		},
		Entry("StatefulSet, the status write fails", "dbsuspend-lost-sts", "StatefulSet", "status write fails"),
		Entry("Deployment, the status write fails", "dbsuspend-lost-deploy", "Deployment", "status write fails"),
		Entry("StatefulSet, the operator stops after the database update", "dbsuspend-cut-sts", "StatefulSet", "operator stops"),
		Entry("Deployment, the operator stops after the database update", "dbsuspend-cut-deploy", "Deployment", "operator stops"),
		Entry("StatefulSet, no status was ever written", "dbsuspend-none-sts", "StatefulSet", "no status at all"),
		Entry("Deployment, no status was ever written", "dbsuspend-none-deploy", "Deployment", "no status at all"),
	)

	It("does not take a database pod that is still shutting down for a ready one", func() {
		nn := types.NamespacedName{Name: "dbsuspend-quick", Namespace: "default"}
		defer cleanup(nn)

		Expect(k8sClient.Create(ctx, &paperclipv1alpha1.Instance{
			ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace},
			Spec: paperclipv1alpha1.InstanceSpec{
				Image: paperclipv1alpha1.ImageSpec{Tag: "v1.0.0"},
				Database: paperclipv1alpha1.DatabaseSpec{
					Mode:    "managed",
					Managed: paperclipv1alpha1.ManagedDatabaseSpec{SuspendPolicy: "scale-to-zero"},
				},
				Backup: backupSpec(),
			},
		})).To(Succeed())
		r := &InstanceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		reconcileN(ctx, r, nn, 2)
		markDatabaseReady(nn)
		reconcileN(ctx, r, nn, 1)

		By("suspending and resuming while the old pod is still terminating")
		updateInstance(nn, func(i *paperclipv1alpha1.Instance) { i.Spec.Suspended = true })
		reconcileN(ctx, r, nn, 1)
		markDatabaseTerminating(nn)
		updateInstance(nn, func(i *paperclipv1alpha1.Instance) { i.Spec.Suspended = false })
		reconcileN(ctx, r, nn, 1)
		markDatabaseTerminating(nn)
		reconcileN(ctx, r, nn, 2)
		Expect(stsReplicas(dbKey(nn))).To(Equal(int32(1)))
		Expect(stsReplicas(nn)).To(Equal(int32(0)))
		Expect(cronJobSuspended(nn)).To(BeTrue())
		Expect(condition(nn, ConditionDatabaseReady).Reason).To(Equal("DatabaseResuming"))

		By("marking the new pod ready: the server and the backup schedule are released")
		markDatabaseReady(nn)
		reconcileN(ctx, r, nn, 1)
		Expect(stsReplicas(nn)).To(Equal(int32(1)))
		Expect(cronJobSuspended(nn)).To(BeFalse())
	})

	It("starts the database again when the policy goes back to keep-running while suspended", func() {
		nn := types.NamespacedName{Name: "dbsuspend-policy-switch", Namespace: "default"}
		defer cleanup(nn)

		By("creating a suspended Instance with a stopped database and a backup schedule")
		Expect(k8sClient.Create(ctx, &paperclipv1alpha1.Instance{
			ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace},
			Spec: paperclipv1alpha1.InstanceSpec{
				Image:     paperclipv1alpha1.ImageSpec{Tag: "v1.0.0"},
				Suspended: true,
				Database: paperclipv1alpha1.DatabaseSpec{
					Mode:    "managed",
					Managed: paperclipv1alpha1.ManagedDatabaseSpec{SuspendPolicy: "scale-to-zero"},
				},
				Backup: backupSpec(),
			},
		})).To(Succeed())
		r := &InstanceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		reconcileN(ctx, r, nn, 2)
		Expect(stsReplicas(dbKey(nn))).To(Equal(int32(0)))
		Expect(cronJobSuspended(nn)).To(BeTrue())

		By("switching the policy to keep-running without touching spec.suspended")
		updateInstance(nn, func(i *paperclipv1alpha1.Instance) {
			i.Spec.Database.Managed.SuspendPolicy = "keep-running"
		})
		reconcileN(ctx, r, nn, 3)

		By("verifying the database starts, the server stays at zero and the backup schedule waits")
		Expect(stsReplicas(dbKey(nn))).To(Equal(int32(1)))
		Expect(stsReplicas(nn)).To(Equal(int32(0)))
		Expect(condition(nn, ConditionDatabaseReady).Status).To(Equal(metav1.ConditionFalse))
		Expect(condition(nn, ConditionDatabaseReady).Reason).To(Equal("DatabaseResuming"))
		Expect(cronJobSuspended(nn)).To(BeTrue())
		Expect(condition(nn, ConditionBackupReady).Reason).To(Equal("BackupSuspended"))
		Expect(getInstance(nn).Status.Phase).To(Equal(paperclipv1alpha1.PhaseSuspended))

		By("marking the database ready: only the backup schedule is released")
		markDatabaseReady(nn)
		reconcileN(ctx, r, nn, 2)
		Expect(condition(nn, ConditionDatabaseReady).Status).To(Equal(metav1.ConditionTrue))
		Expect(condition(nn, ConditionDatabaseReady).Reason).To(Equal("DatabaseProvisioned"))
		Expect(cronJobSuspended(nn)).To(BeFalse())
		Expect(condition(nn, ConditionBackupReady).Reason).To(Equal("BackupProvisioned"))
		Expect(stsReplicas(nn)).To(Equal(int32(0)))
		Expect(getInstance(nn).Status.Phase).To(Equal(paperclipv1alpha1.PhaseSuspended))
		Expect(condition(nn, ConditionSuspended).Message).NotTo(ContainSubstring("managed database"))
	})

	It("stops the database when spec.database.mode is defaulted by the API server", func() {
		nn := types.NamespacedName{Name: "dbsuspend-defaulted-mode", Namespace: "default"}
		defer cleanup(nn)

		By("creating an Instance that sets the policy but leaves spec.database.mode empty")
		Expect(k8sClient.Create(ctx, &paperclipv1alpha1.Instance{
			ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace},
			Spec: paperclipv1alpha1.InstanceSpec{
				Image:     paperclipv1alpha1.ImageSpec{Tag: "v1.0.0"},
				Suspended: true,
				Database: paperclipv1alpha1.DatabaseSpec{
					Managed: paperclipv1alpha1.ManagedDatabaseSpec{SuspendPolicy: "scale-to-zero"},
				},
			},
		})).To(Succeed())
		Expect(getInstance(nn).Spec.Database.Mode).To(Equal("managed"), "the CRD defaults spec.database.mode")

		r := &InstanceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		reconcileN(ctx, r, nn, 3)
		Expect(stsReplicas(dbKey(nn))).To(Equal(int32(0)))
		Expect(condition(nn, ConditionDatabaseReady).Reason).To(Equal("DatabaseSuspended"))
	})

	It("keeps the database running while suspended when the policy is left at its default", func() {
		nn := types.NamespacedName{Name: "dbsuspend-default-policy", Namespace: "default"}
		defer cleanup(nn)

		Expect(k8sClient.Create(ctx, &paperclipv1alpha1.Instance{
			ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace},
			Spec: paperclipv1alpha1.InstanceSpec{
				Image:     paperclipv1alpha1.ImageSpec{Tag: "v1.0.0"},
				Suspended: true,
				Database:  paperclipv1alpha1.DatabaseSpec{Mode: "managed"},
				Backup:    backupSpec(),
			},
		})).To(Succeed())
		Expect(getInstance(nn).Spec.Database.Managed.SuspendPolicy).To(Equal("keep-running"), "the CRD defaults the policy")

		rec := record.NewFakeRecorder(256)
		r := &InstanceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Recorder: rec}
		reconcileN(ctx, r, nn, 2)
		dbSts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, dbKey(nn), dbSts)).To(Succeed())
		rv := dbSts.ResourceVersion

		reconcileN(ctx, r, nn, 5)
		Expect(k8sClient.Get(ctx, dbKey(nn), dbSts)).To(Succeed())
		Expect(*dbSts.Spec.Replicas).To(Equal(int32(1)))
		Expect(dbSts.ResourceVersion).To(Equal(rv))
		Expect(stsReplicas(nn)).To(Equal(int32(0)))
		Expect(cronJobSuspended(nn)).To(BeFalse())
		Expect(condition(nn, ConditionDatabaseReady).Reason).To(Equal("DatabaseProvisioned"))
		Expect(condition(nn, ConditionSuspended).Message).NotTo(ContainSubstring("managed database"))
		Expect(recordedEvent(rec, "ReconcileError")).To(BeFalse())

		By("resuming: nothing waits for the database, as before")
		updateInstance(nn, func(i *paperclipv1alpha1.Instance) { i.Spec.Suspended = false })
		reconcileN(ctx, r, nn, 1)
		Expect(stsReplicas(nn)).To(Equal(int32(1)))
	})

	It("keeps the database running when spec.database is omitted (empty mode)", func() {
		nn := types.NamespacedName{Name: "dbsuspend-no-database", Namespace: "default"}
		defer cleanup(nn)

		By("creating a suspended Instance without a spec.database block")
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(paperclipv1alpha1.GroupVersion.WithKind("Instance"))
		u.SetName(nn.Name)
		u.SetNamespace(nn.Namespace)
		Expect(unstructured.SetNestedField(u.Object, "v1.0.0", "spec", "image", "tag")).To(Succeed())
		Expect(unstructured.SetNestedField(u.Object, true, "spec", "suspended")).To(Succeed())
		Expect(k8sClient.Create(ctx, u)).To(Succeed())
		Expect(getInstance(nn).Spec.Database.Mode).To(BeEmpty())

		r := &InstanceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		reconcileN(ctx, r, nn, 3)
		Expect(stsReplicas(dbKey(nn))).To(Equal(int32(1)))
		Expect(stsReplicas(nn)).To(Equal(int32(0)))
		Expect(condition(nn, ConditionDatabaseReady).Reason).To(Equal("DatabaseProvisioned"))
	})

	It("does not wait for the database on first provisioning", func() {
		nn := types.NamespacedName{Name: "dbsuspend-running", Namespace: "default"}
		defer cleanup(nn)

		Expect(k8sClient.Create(ctx, &paperclipv1alpha1.Instance{
			ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace},
			Spec: paperclipv1alpha1.InstanceSpec{
				Image: paperclipv1alpha1.ImageSpec{Tag: "v1.0.0"},
				Database: paperclipv1alpha1.DatabaseSpec{
					Mode:    "managed",
					Managed: paperclipv1alpha1.ManagedDatabaseSpec{SuspendPolicy: "scale-to-zero"},
				},
				Backup: backupSpec(),
			},
		})).To(Succeed())
		r := &InstanceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}

		By("the database has no ready replica yet, the server starts anyway (unchanged)")
		reconcileN(ctx, r, nn, 3)
		Expect(stsReplicas(dbKey(nn))).To(Equal(int32(1)))
		Expect(stsReplicas(nn)).To(Equal(int32(1)))
		Expect(cronJobSuspended(nn)).To(BeFalse())
		Expect(condition(nn, ConditionDatabaseReady).Reason).To(Equal("DatabaseProvisioned"))
		Expect(stopRecorded(nn)).To(BeFalse())
	})

	It("does not wait for a database that restarts for another reason", func() {
		nn := types.NamespacedName{Name: "dbsuspend-restart", Namespace: "default"}
		defer cleanup(nn)

		Expect(k8sClient.Create(ctx, &paperclipv1alpha1.Instance{
			ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace},
			Spec: paperclipv1alpha1.InstanceSpec{
				Image: paperclipv1alpha1.ImageSpec{Tag: "v1.0.0"},
				Database: paperclipv1alpha1.DatabaseSpec{
					Mode:    "managed",
					Managed: paperclipv1alpha1.ManagedDatabaseSpec{SuspendPolicy: "scale-to-zero"},
				},
			},
		})).To(Succeed())
		r := &InstanceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		reconcileN(ctx, r, nn, 2)
		markDatabaseReady(nn)
		reconcileN(ctx, r, nn, 1)

		By("losing the database pod: the server keeps running")
		markDatabaseStopped(nn)
		reconcileN(ctx, r, nn, 2)
		Expect(stsReplicas(nn)).To(Equal(int32(1)))
		Expect(condition(nn, ConditionDatabaseReady).Reason).To(Equal("DatabaseProvisioned"))

		By("scaling the database to zero by hand: it is undone and the server keeps running")
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, dbKey(nn), sts)).To(Succeed())
		sts.Spec.Replicas = resources.Ptr(int32(0))
		Expect(k8sClient.Update(ctx, sts)).To(Succeed())
		reconcileN(ctx, r, nn, 2)
		Expect(stsReplicas(dbKey(nn))).To(Equal(int32(1)))
		Expect(stsReplicas(nn)).To(Equal(int32(1)))
		Expect(condition(nn, ConditionDatabaseReady).Reason).To(Equal("DatabaseProvisioned"))
		Expect(stopRecorded(nn)).To(BeFalse())
	})

	It("leaves external and embedded databases alone", func() {
		ext := types.NamespacedName{Name: "dbsuspend-external", Namespace: "default"}
		emb := types.NamespacedName{Name: "dbsuspend-embedded", Namespace: "default"}
		defer cleanup(ext)
		defer cleanup(emb)

		Expect(k8sClient.Create(ctx, &paperclipv1alpha1.Instance{
			ObjectMeta: metav1.ObjectMeta{Name: ext.Name, Namespace: ext.Namespace},
			Spec: paperclipv1alpha1.InstanceSpec{
				Image:     paperclipv1alpha1.ImageSpec{Tag: "v1.0.0"},
				Suspended: true,
				Database: paperclipv1alpha1.DatabaseSpec{
					Mode:        "external",
					ExternalURL: "postgres://user:pass@db.example.com:5432/paperclip",
					Managed:     paperclipv1alpha1.ManagedDatabaseSpec{SuspendPolicy: "scale-to-zero"},
				},
				Backup: backupSpec(),
			},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &paperclipv1alpha1.Instance{
			ObjectMeta: metav1.ObjectMeta{Name: emb.Name, Namespace: emb.Namespace},
			Spec: paperclipv1alpha1.InstanceSpec{
				Image:     paperclipv1alpha1.ImageSpec{Tag: "v1.0.0"},
				Suspended: true,
				Database: paperclipv1alpha1.DatabaseSpec{
					Mode:    "embedded",
					Managed: paperclipv1alpha1.ManagedDatabaseSpec{SuspendPolicy: "scale-to-zero"},
				},
			},
		})).To(Succeed())

		r := &InstanceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		for _, nn := range []types.NamespacedName{ext, emb} {
			reconcileN(ctx, r, nn, 3)
			Expect(errors.IsNotFound(k8sClient.Get(ctx, dbKey(nn), &appsv1.StatefulSet{}))).To(BeTrue(),
				"no managed database StatefulSet for %s", nn.Name)
			Expect(condition(nn, ConditionDatabaseReady)).To(BeNil())
			Expect(stsReplicas(nn)).To(Equal(int32(0)))
			updateInstance(nn, func(i *paperclipv1alpha1.Instance) { i.Spec.Suspended = false })
			reconcileN(ctx, r, nn, 1)
			Expect(stsReplicas(nn)).To(Equal(int32(1)), "%s: nothing holds the server", nn.Name)
		}
		Expect(cronJobSuspended(ext)).To(BeFalse())
	})

	It("drops the suspend reason when the database mode moves away from managed", func() {
		nn := types.NamespacedName{Name: "dbsuspend-mode-switch", Namespace: "default"}
		defer cleanup(nn)

		Expect(k8sClient.Create(ctx, &paperclipv1alpha1.Instance{
			ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace},
			Spec: paperclipv1alpha1.InstanceSpec{
				Image:     paperclipv1alpha1.ImageSpec{Tag: "v1.0.0"},
				Suspended: true,
				Database: paperclipv1alpha1.DatabaseSpec{
					Mode:    "managed",
					Managed: paperclipv1alpha1.ManagedDatabaseSpec{SuspendPolicy: "scale-to-zero"},
				},
			},
		})).To(Succeed())
		r := &InstanceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		reconcileN(ctx, r, nn, 2)
		Expect(condition(nn, ConditionDatabaseReady).Reason).To(Equal("DatabaseSuspended"))

		updateInstance(nn, func(i *paperclipv1alpha1.Instance) {
			i.Spec.Suspended = false
			i.Spec.Database.Mode = "external"
			i.Spec.Database.ExternalURL = "postgres://user:pass@db.example.com:5432/paperclip"
		})
		reconcileN(ctx, r, nn, 1)
		Expect(condition(nn, ConditionDatabaseReady)).To(BeNil())
		Expect(stsReplicas(nn)).To(Equal(int32(1)))
	})
})
