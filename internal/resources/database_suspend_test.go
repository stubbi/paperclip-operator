package resources

import (
	"testing"

	"k8s.io/apimachinery/pkg/api/equality"

	paperclipv1alpha1 "github.com/paperclipinc/paperclip-operator/api/v1alpha1"
)

// TestDatabaseReplicasSuspendPolicy covers every combination of database mode
// (explicit "managed" and the unset mode the controller also treats as
// managed), suspend policy (unset, keep-running, scale-to-zero) and
// spec.suspended. Only scale-to-zero while suspended stops the database.
func TestDatabaseReplicasSuspendPolicy(t *testing.T) {
	for _, mode := range []string{"managed", ""} {
		for _, policy := range []string{"", "keep-running", "scale-to-zero"} {
			for _, suspended := range []bool{false, true} {
				instance := newTestInstance("dbsuspend")
				instance.Spec.Database.Mode = mode
				instance.Spec.Database.Managed.SuspendPolicy = policy
				instance.Spec.Suspended = suspended

				want := int32(1)
				if suspended && policy == "scale-to-zero" {
					want = 0
				}
				if got := DatabaseReplicas(instance); got != want {
					t.Errorf("mode=%q policy=%q suspended=%v: DatabaseReplicas=%d, want %d", mode, policy, suspended, got, want)
				}
				sts := BuildDatabaseStatefulSet(instance)
				if sts.Spec.Replicas == nil || *sts.Spec.Replicas != want {
					t.Errorf("mode=%q policy=%q suspended=%v: database StatefulSet replicas=%v, want %d",
						mode, policy, suspended, sts.Spec.Replicas, want)
				}
				if got := ManagedDatabaseStopped(instance); got != (want == 0) {
					t.Errorf("mode=%q policy=%q suspended=%v: ManagedDatabaseStopped=%v", mode, policy, suspended, got)
				}
			}
		}
	}
}

// TestManagedDatabaseStoppedIgnoresOtherModes: the policy lives under
// spec.database.managed and has no effect for embedded or external databases.
func TestManagedDatabaseStoppedIgnoresOtherModes(t *testing.T) {
	for _, mode := range []string{"embedded", "external"} {
		instance := newTestInstance("dbsuspend-" + mode)
		instance.Spec.Database.Mode = mode
		instance.Spec.Database.Managed.SuspendPolicy = "scale-to-zero"
		instance.Spec.Suspended = true
		if ManagedDatabaseStopped(instance) {
			t.Errorf("mode=%q: ManagedDatabaseStopped=true, want false", mode)
		}
		if IsManagedDatabase(instance) {
			t.Errorf("mode=%q: IsManagedDatabase=true, want false", mode)
		}
	}
}

// TestDatabaseStatefulSetSuspendPolicyOnlyChangesReplicas: the default policy
// renders exactly the object an instance without the field renders, and
// scale-to-zero changes nothing but spec.replicas.
func TestDatabaseStatefulSetSuspendPolicyOnlyChangesReplicas(t *testing.T) {
	base := newTestInstance("dbsuspend")
	base.Spec.Suspended = true
	unset := BuildDatabaseStatefulSet(base)

	keep := base.DeepCopy()
	keep.Spec.Database.Managed.SuspendPolicy = "keep-running"
	if got := BuildDatabaseStatefulSet(keep); !equality.Semantic.DeepEqual(got, unset) {
		t.Errorf("suspendPolicy keep-running changed the database StatefulSet")
	}

	stop := base.DeepCopy()
	stop.Spec.Database.Managed.SuspendPolicy = "scale-to-zero"
	stopped := BuildDatabaseStatefulSet(stop)
	if *stopped.Spec.Replicas != 0 {
		t.Fatalf("expected 0 replicas, got %d", *stopped.Spec.Replicas)
	}
	stopped.Spec.Replicas = Ptr(int32(1))
	if !equality.Semantic.DeepEqual(stopped, unset) {
		t.Errorf("suspendPolicy scale-to-zero changed more than spec.replicas")
	}
}

// TestDatabaseStatefulSetUsesStandalonePVC documents why scaling the database
// to zero keeps its data: the StatefulSet has no volumeClaimTemplates (so its
// persistentVolumeClaimRetentionPolicy never applies) and mounts the PVC the
// controller creates once and never deletes.
func TestDatabaseStatefulSetUsesStandalonePVC(t *testing.T) {
	instance := newTestInstance("dbsuspend")
	instance.Spec.Suspended = true
	instance.Spec.Database.Managed.SuspendPolicy = "scale-to-zero"
	sts := BuildDatabaseStatefulSet(instance)

	if n := len(sts.Spec.VolumeClaimTemplates); n != 0 {
		t.Fatalf("expected no volumeClaimTemplates, got %d", n)
	}
	var claim string
	for _, v := range sts.Spec.Template.Spec.Volumes {
		if v.Name == DatabaseVolumeName && v.PersistentVolumeClaim != nil {
			claim = v.PersistentVolumeClaim.ClaimName
		}
	}
	if claim != DatabasePVCName(instance) {
		t.Errorf("expected the %q volume to mount PVC %q, got %q", DatabaseVolumeName, DatabasePVCName(instance), claim)
	}
}

// TestSuspendPolicyLeavesOtherObjectsUnchanged: the policy only feeds the
// database StatefulSet replica count. For embedded, external and managed
// databases every other builder renders the same object with or without it.
func TestSuspendPolicyLeavesOtherObjectsUnchanged(t *testing.T) {
	for _, mode := range []string{"managed", "", "embedded", "external"} {
		for _, suspended := range []bool{false, true} {
			base := newTestInstance("dbsuspend")
			base.Spec.Database.Mode = mode
			if mode == "external" {
				base.Spec.Database.ExternalURL = "postgres://user:pass@db.example.com:5432/paperclip"
			}
			base.Spec.Suspended = suspended
			base.Spec.Backup = &paperclipv1alpha1.BackupSpec{
				Schedule: "0 3 * * *",
				S3:       &paperclipv1alpha1.BackupS3Spec{Bucket: "backups"},
			}
			withPolicy := base.DeepCopy()
			withPolicy.Spec.Database.Managed.SuspendPolicy = "scale-to-zero"

			pairs := map[string][2]any{
				"StatefulSet":            {BuildStatefulSet(base, nil), BuildStatefulSet(withPolicy, nil)},
				"Deployment":             {BuildDeployment(base, nil), BuildDeployment(withPolicy, nil)},
				"backup CronJob":         {BuildBackupCronJob(base), BuildBackupCronJob(withPolicy)},
				"NetworkPolicy":          {BuildNetworkPolicy(base), BuildNetworkPolicy(withPolicy)},
				"database NetworkPolicy": {BuildDatabaseNetworkPolicy(base), BuildDatabaseNetworkPolicy(withPolicy)},
				"database Service":       {BuildDatabaseService(base), BuildDatabaseService(withPolicy)},
				"database PVC":           {BuildDatabasePVC(base), BuildDatabasePVC(withPolicy)},
				"data PVC":               {BuildPersistentVolumeClaim(base), BuildPersistentVolumeClaim(withPolicy)},
			}
			// The database StatefulSet differs only where the policy applies
			// (managed database, suspended); see the test above.
			if !suspended || (mode != "managed" && mode != "") {
				pairs["database StatefulSet"] = [2]any{BuildDatabaseStatefulSet(base), BuildDatabaseStatefulSet(withPolicy)}
			}
			for name, p := range pairs {
				if !equality.Semantic.DeepEqual(p[0], p[1]) {
					t.Errorf("mode=%q suspended=%v: %s differs with suspendPolicy scale-to-zero", mode, suspended, name)
				}
			}
		}
	}
}

// TestAutoscaledReplicas covers the count the controller applies to a server
// workload with an HPA: the autoscaler's count is kept, and the zero left by
// a suspend becomes minReplicas, because an HPA does not scale from zero.
func TestAutoscaledReplicas(t *testing.T) {
	for _, tc := range []struct {
		name        string
		minReplicas *int32
		current     int32
		want        int32
	}{
		{"keeps the autoscaler's count", Ptr(int32(2)), 5, 5},
		{"keeps a count below minReplicas for the HPA to raise", Ptr(int32(3)), 1, 1},
		{"starts at minReplicas from zero", Ptr(int32(3)), 0, 3},
		{"starts at one from zero when minReplicas is unset", nil, 0, 1},
		{"starts at one from zero when minReplicas is zero", Ptr(int32(0)), 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			instance := &paperclipv1alpha1.Instance{}
			instance.Spec.Availability.AutoScaling = &paperclipv1alpha1.AutoScalingSpec{
				Enabled:     true,
				MinReplicas: tc.minReplicas,
			}
			if got := AutoscaledReplicas(instance, tc.current); got != tc.want {
				t.Errorf("AutoscaledReplicas(current=%d) = %d, want %d", tc.current, got, tc.want)
			}
		})
	}
}
