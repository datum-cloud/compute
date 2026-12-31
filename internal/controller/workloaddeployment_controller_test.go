// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	eventsv1 "k8s.io/api/events/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/finalizer"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"

	computev1alpha "go.datum.net/compute/api/v1alpha"
	"go.datum.net/compute/internal/controller/instancecontrol"
	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	locationsv1alpha1 "go.miloapis.com/locations/api/v1alpha1"
)

const (
	// wdControllerTestName / wdControllerTestNS / wdControllerTestUID are shared
	// fixtures for the WorkloadDeployment controller unit tests.
	wdControllerTestName = "test-wd"
	wdControllerTestNS   = "default"
	wdControllerTestUID  = "wd-uid-test"

	// wdControllerTestLocation is the shared canonical Location fixture for
	// WorkloadDeployment controller tests.
	wdControllerTestLocation = "us-east-1"

	// wdControllerTestWorkload is the shared WorkloadRef fixture.
	wdControllerTestWorkload = "test-workload"

	// wdTestReasonProgrammed / wdTestReasonReady are condition Reason fixtures
	// matching what the infra provider writes on Instances.
	wdTestReasonProgrammed = "Programmed"
	wdTestReasonReady      = "Ready"
)

// wdControllerTestDeployment builds a WorkloadDeployment fixture shaped like a
// cell-local deployment after Karmada propagation: city code, placement, and a
// minimal instance template so ComputeHash produces a stable hash.
func wdControllerTestDeployment(minReplicas int32) *computev1alpha.WorkloadDeployment {
	return &computev1alpha.WorkloadDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      wdControllerTestName,
			Namespace: wdControllerTestNS,
			UID:       wdControllerTestUID,
		},
		Spec: computev1alpha.WorkloadDeploymentSpec{
			LocationRef:   locationsv1alpha1.LocationReference{Name: wdControllerTestLocation},
			PlacementName: testDefaultPlacement,
			WorkloadRef:   computev1alpha.WorkloadReference{Name: wdControllerTestWorkload},
			Replicas:      new(minReplicas),
			ScaleSettings: computev1alpha.HorizontalScaleSettings{
				MinReplicas: minReplicas,
				// Always present in production: the API server defaults the policy
				// via kubebuilder, and the instance-control strategy emits no
				// create/wait actions without it.
				InstanceManagementPolicy: computev1alpha.OrderedReadyInstanceManagementPolicyType,
			},
			Template: computev1alpha.InstanceTemplateSpec{
				Spec: computev1alpha.InstanceSpec{
					Runtime: computev1alpha.InstanceRuntimeSpec{
						Resources: computev1alpha.InstanceRuntimeResources{},
					},
				},
			},
		},
	}
}

// wdControllerTestInstance builds an Instance fixture labeled the way the
// instance control strategy creates them (workload-deployment-uid label set).
func wdControllerTestInstance(name string) computev1alpha.Instance {
	return computev1alpha.Instance{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: wdControllerTestNS,
			Labels: map[string]string{
				computev1alpha.WorkloadDeploymentUIDLabel: wdControllerTestUID,
			},
		},
	}
}

// TestReconcileInstanceGates_CountsOnlyQuotaDenials checks that an instance
// whose quota could not be checked is not reported as blocked by quota. Only a
// QuotaGranted=False decision counts.
func TestReconcileInstanceGates_CountsOnlyQuotaDenials(t *testing.T) {
	t.Parallel()

	withQuota := func(name string, status metav1.ConditionStatus, reason string) computev1alpha.Instance {
		instance := wdControllerTestInstance(name)
		instance.Status.Conditions = []metav1.Condition{{
			Type:               computev1alpha.InstanceQuotaGranted,
			Status:             status,
			Reason:             reason,
			LastTransitionTime: metav1.Now(),
		}}
		return instance
	}

	instances := []computev1alpha.Instance{
		withQuota("denied", metav1.ConditionFalse, computev1alpha.InstanceQuotaGrantedReasonQuotaExceeded),
		withQuota("unreachable", metav1.ConditionUnknown, computev1alpha.InstanceQuotaGrantedReasonBackendUnavailable),
		withQuota("unresolvable", metav1.ConditionUnknown, computev1alpha.InstanceQuotaGrantedReasonProjectIDUnresolvable),
	}

	r := &WorkloadDeploymentReconciler{}
	_, _, _, quotaBlockedReplicas, _, err := r.reconcileInstanceGates(
		context.Background(),
		newProjectFakeClient(),
		wdControllerTestDeployment(3),
		instances,
		nil,
	)

	require.NoError(t, err)
	assert.Equal(t, 1, quotaBlockedReplicas, "only the quota denial counts as blocked")
}

// TestReconcileInstanceGates_NilController_DoesNotPanic is a regression test for
// the case where an Instance has Programmed=True but Status.Controller is nil.
//
// Background: Status.Controller is a nilable pointer that the infra provider
// populates independently of setting the Programmed condition. Before the guard
// was added, reconcileInstanceGates would dereference Status.Controller while
// counting currentReplicas, causing a nil pointer panic that aborted the
// reconcile loop and froze WorkloadDeployment status.
//
// This test verifies that:
//  1. The reconcile does not panic when Status.Controller is nil.
//  2. Only instances with a non-nil Status.Controller whose ObservedTemplateHash
//     matches the deployment's current template hash are counted as current.
func TestReconcileInstanceGates_NilController_DoesNotPanic(t *testing.T) {
	t.Parallel()

	deployment := wdControllerTestDeployment(2)
	templateHash := instancecontrol.ComputeHash(deployment.Spec.Template)

	// Instance A: Programmed=True but Status.Controller is nil (the panic case).
	// This instance must NOT be counted as current and must NOT cause a panic.
	instanceNilController := wdControllerTestInstance("instance-nil-controller")
	instanceNilController.Status = computev1alpha.InstanceStatus{
		Conditions: []metav1.Condition{
			{
				Type:               computev1alpha.InstanceProgrammed,
				Status:             metav1.ConditionTrue,
				Reason:             wdTestReasonProgrammed,
				LastTransitionTime: metav1.Now(),
			},
		},
		// Status.Controller intentionally nil — this is the regression scenario.
		Controller: nil,
	}

	// Instance B: Programmed=True with Status.Controller populated and matching
	// hash. This instance MUST be counted as current (currentReplicas == 1).
	instanceWithController := wdControllerTestInstance("instance-with-controller")
	instanceWithController.Status = computev1alpha.InstanceStatus{
		Conditions: []metav1.Condition{
			{
				Type:               computev1alpha.InstanceProgrammed,
				Status:             metav1.ConditionTrue,
				Reason:             wdTestReasonProgrammed,
				LastTransitionTime: metav1.Now(),
			},
		},
		Controller: &computev1alpha.InstanceControllerStatus{
			ObservedTemplateHash: templateHash,
		},
	}

	// Instance C: Ready=True (contributes to readyReplicas).
	instanceReady := wdControllerTestInstance("instance-ready")
	instanceReady.Status = computev1alpha.InstanceStatus{
		Conditions: []metav1.Condition{
			{
				Type:               computev1alpha.InstanceReady,
				Status:             metav1.ConditionTrue,
				Reason:             wdTestReasonReady,
				LastTransitionTime: metav1.Now(),
			},
		},
		Controller: &computev1alpha.InstanceControllerStatus{
			ObservedTemplateHash: templateHash,
		},
	}

	instances := []computev1alpha.Instance{
		instanceNilController,
		instanceWithController,
		instanceReady,
	}

	// Use a fake client. An empty readiness map avoids the gate-patch path that
	// would call CreateOrPatch, so the client is not exercised here.
	cl := newProjectFakeClient()
	r := &WorkloadDeploymentReconciler{}

	// The call must not panic — that is the primary regression assertion.
	currentReplicas, _, readyReplicas, quotaBlockedReplicas, referencedDataBlockedReplicas, err := r.reconcileInstanceGates(
		context.Background(),
		cl,
		deployment,
		instances,
		nil, // no instance holds its addresses: skip gate-patch path
	)

	require.NoError(t, err)

	// Only instanceWithController has Programmed=True AND a non-nil
	// Status.Controller with a matching hash — the nil-Controller instance must
	// not be counted. instanceReady also has a matching hash but no Programmed
	// condition, so it also does not increment currentReplicas.
	assert.Equal(t, 1, currentReplicas,
		"only the instance with a populated, matching Status.Controller counts as current; "+
			"the nil-Controller instance must not be counted (Status.Controller nil regression guard)")

	assert.Equal(t, 1, readyReplicas, "instanceReady must be counted as ready")
	assert.Equal(t, 0, quotaBlockedReplicas)
	assert.Equal(t, 0, referencedDataBlockedReplicas)
}

// TestReconcileInstanceGates_NilSpecController_DoesNotPanic is a regression test
// for a nil-deref in reconcileInstanceGates: Spec.Controller is a nilable
// pointer, and the network gate-clearing path dereferenced
// instance.Spec.Controller.SchedulingGates without a nil guard. When the
// instance's claims are satisfied and it has no controller spec, the unguarded
// deref panicked the reconcile. This must not panic.
func TestReconcileInstanceGates_NilSpecController_DoesNotPanic(t *testing.T) {
	t.Parallel()

	deployment := &computev1alpha.WorkloadDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: wdControllerTestName, Namespace: wdControllerTestNS, UID: wdControllerTestUID},
		Spec: computev1alpha.WorkloadDeploymentSpec{
			LocationRef:   locationsv1alpha1.LocationReference{Name: wdControllerTestLocation},
			PlacementName: testDefaultPlacement,
			WorkloadRef:   computev1alpha.WorkloadReference{Name: wdControllerTestWorkload},
			ScaleSettings: computev1alpha.HorizontalScaleSettings{MinReplicas: 1},
			Template:      computev1alpha.InstanceTemplateSpec{},
		},
	}

	// Spec.Controller intentionally nil — the network gate-clearing path runs
	// (the instance is reported network-ready) and must skip this instance
	// instead of panicking.
	instanceNilSpecController := computev1alpha.Instance{
		ObjectMeta: metav1.ObjectMeta{Name: "instance-nil-spec-controller", Namespace: wdControllerTestNS},
	}

	cl := newProjectFakeClient()
	r := &WorkloadDeploymentReconciler{}

	require.NotPanics(t, func() {
		_, _, _, _, _, err := r.reconcileInstanceGates(
			context.Background(),
			cl,
			deployment,
			[]computev1alpha.Instance{instanceNilSpecController},
			map[string]bool{instanceNilSpecController.Name: true}, // exercises the Spec.Controller deref path
		)
		require.NoError(t, err)
	})
}

// TestReconcileInstanceGates_ReplicaCounting verifies how instances are bucketed
// into the replica counters:
//
//   - updatedReplicas: ObservedTemplateHash matches the desired template hash,
//     regardless of readiness — a stale hash must not count.
//   - currentReplicas: the Programmed=True subset of updated instances.
//   - readyReplicas: Ready=True regardless of revision.
//   - quotaBlockedReplicas: QuotaGranted=False.
//   - firstStartFailure: the first failing instance by name, counting only
//     instances with its reason; Available need only be not True.
func TestReconcileInstanceGates_ReplicaCounting(t *testing.T) {
	t.Parallel()

	deployment := wdControllerTestDeployment(4)
	templateHash := instancecontrol.ComputeHash(deployment.Spec.Template)

	// Updated + Programmed + Ready: counts toward updated, current, and ready.
	instanceUpdatedReady := wdControllerTestInstance("instance-updated-ready")
	instanceUpdatedReady.Status = computev1alpha.InstanceStatus{
		Conditions: []metav1.Condition{
			{Type: computev1alpha.InstanceProgrammed, Status: metav1.ConditionTrue, Reason: wdTestReasonProgrammed, LastTransitionTime: metav1.Now()},
			{Type: computev1alpha.InstanceReady, Status: metav1.ConditionTrue, Reason: wdTestReasonReady, LastTransitionTime: metav1.Now()},
		},
		Controller: &computev1alpha.InstanceControllerStatus{ObservedTemplateHash: templateHash},
	}

	// Stale revision but Programmed and Ready: counts toward ready only — a
	// rolling update must surface UpdatedReplicas < Replicas.
	instanceStale := wdControllerTestInstance("instance-stale")
	instanceStale.Status = computev1alpha.InstanceStatus{
		Conditions: []metav1.Condition{
			{Type: computev1alpha.InstanceProgrammed, Status: metav1.ConditionTrue, Reason: wdTestReasonProgrammed, LastTransitionTime: metav1.Now()},
			{Type: computev1alpha.InstanceReady, Status: metav1.ConditionTrue, Reason: wdTestReasonReady, LastTransitionTime: metav1.Now()},
		},
		Controller: &computev1alpha.InstanceControllerStatus{ObservedTemplateHash: "stale-hash"},
	}

	// Updated but not yet Programmed: counts toward updated only.
	instanceUpdatedPending := wdControllerTestInstance("instance-updated-pending")
	instanceUpdatedPending.Status = computev1alpha.InstanceStatus{
		Controller: &computev1alpha.InstanceControllerStatus{ObservedTemplateHash: templateHash},
	}

	instanceLegacyHash := wdControllerTestInstance("instance-legacy-hash")
	instanceLegacyHash.Status = computev1alpha.InstanceStatus{
		Controller: &computev1alpha.InstanceControllerStatus{ObservedTemplateHash: instancecontrol.LegacyComputeHash(deployment.Spec.Template)},
	}

	// A provider that only echoes the new hash has not applied the new runtime.
	instanceOldRuntime := wdControllerTestInstance("instance-old-runtime")
	instanceOldRuntime.Spec.Controller = &computev1alpha.InstanceController{TemplateHash: templateHash, RuntimeRevision: 1}
	instanceOldRuntime.Status = computev1alpha.InstanceStatus{
		Conditions: []metav1.Condition{{Type: computev1alpha.InstanceProgrammed, Status: metav1.ConditionTrue}},
		Controller: &computev1alpha.InstanceControllerStatus{ObservedTemplateHash: templateHash},
	}

	// Quota-blocked: QuotaGranted=False as the instance quota controller writes it.
	instanceQuotaBlocked := wdControllerTestInstance("instance-quota-blocked")
	instanceQuotaBlocked.Status = computev1alpha.InstanceStatus{
		Conditions: []metav1.Condition{
			{
				Type:               computev1alpha.InstanceQuotaGranted,
				Status:             metav1.ConditionFalse,
				Reason:             computev1alpha.InstanceQuotaGrantedReasonQuotaExceeded,
				Message:            "quota exceeded",
				LastTransitionTime: metav1.Now(),
			},
		},
	}

	instanceImageUnavailable := wdControllerTestInstance("instance-image-unavailable")
	instanceImageUnavailable.Status.Conditions = []metav1.Condition{
		{Type: computev1alpha.InstanceAvailable, Status: metav1.ConditionFalse, Reason: computev1alpha.InstanceReadyReasonImageUnavailable, Message: "image message"},
	}
	instanceCrashing := wdControllerTestInstance("instance-crashing")
	instanceCrashing.Status.Conditions = []metav1.Condition{
		{Type: computev1alpha.InstanceAvailable, Status: metav1.ConditionUnknown, Reason: computev1alpha.InstanceReadyReasonInstanceCrashing, Message: "crash message"},
	}

	cl := newProjectFakeClient()
	r := &WorkloadDeploymentReconciler{}
	instances := []computev1alpha.Instance{instanceUpdatedReady, instanceStale, instanceUpdatedPending, instanceLegacyHash, instanceOldRuntime, instanceQuotaBlocked, instanceImageUnavailable, instanceCrashing}

	currentReplicas, updatedReplicas, readyReplicas, quotaBlockedReplicas, _, err := r.reconcileInstanceGates(
		context.Background(),
		cl,
		deployment,
		instances,
		nil,
	)
	require.NoError(t, err)

	assert.Equal(t, 3, updatedReplicas, "current- and legacy-hash instances count as updated; the stale-hash instance must not")
	assert.Equal(t, 1, currentReplicas, "only updated AND Programmed instances count as current")
	assert.Equal(t, 2, readyReplicas, "Ready=True counts regardless of revision")
	assert.Equal(t, 1, quotaBlockedReplicas, "QuotaGranted=False counts as quota-blocked")
	assert.Equal(t, instanceStartFailure{reason: computev1alpha.InstanceReadyReasonInstanceCrashing, message: "crash message", count: 1}, firstStartFailure(instances))
}

// TestReconcileInstanceGates_ClearsNetworkSchedulingGate verifies the network
// gate-clearing path: once networking is ready, the Network scheduling gate is
// removed from gated instances while unrelated gates are preserved. When
// networking is not ready, gates are left untouched.
func TestReconcileInstanceGates_ClearsNetworkSchedulingGate(t *testing.T) {
	t.Parallel()

	deployment := wdControllerTestDeployment(1)

	newGatedInstance := func() *computev1alpha.Instance {
		instance := wdControllerTestInstance("instance-gated")
		// Gate order matches the stateful instance control strategy: Network
		// prepended ahead of Quota.
		instance.Spec.Controller = &computev1alpha.InstanceController{
			SchedulingGates: []computev1alpha.SchedulingGate{
				{Name: instancecontrol.NetworkSchedulingGate.String()},
				{Name: instancecontrol.QuotaSchedulingGate.String()},
			},
		}
		return &instance
	}

	t.Run("network ready removes only the Network gate", func(t *testing.T) {
		t.Parallel()

		instance := newGatedInstance()
		cl := newProjectFakeClient(instance)
		r := &WorkloadDeploymentReconciler{}

		_, _, _, _, _, err := r.reconcileInstanceGates(
			context.Background(),
			cl,
			deployment,
			[]computev1alpha.Instance{*instance},
			map[string]bool{instance.Name: true},
		)
		require.NoError(t, err)

		var updated computev1alpha.Instance
		require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(instance), &updated))
		require.NotNil(t, updated.Spec.Controller)
		require.Len(t, updated.Spec.Controller.SchedulingGates, 1,
			"the Network gate must be removed and the Quota gate preserved")
		assert.Equal(t, instancecontrol.QuotaSchedulingGate.String(), updated.Spec.Controller.SchedulingGates[0].Name)
	})

	t.Run("network not ready leaves gates untouched", func(t *testing.T) {
		t.Parallel()

		instance := newGatedInstance()
		cl := newProjectFakeClient(instance)
		r := &WorkloadDeploymentReconciler{}

		_, _, _, _, _, err := r.reconcileInstanceGates(
			context.Background(),
			cl,
			deployment,
			[]computev1alpha.Instance{*instance},
			nil,
		)
		require.NoError(t, err)

		var updated computev1alpha.Instance
		require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(instance), &updated))
		require.NotNil(t, updated.Spec.Controller)
		assert.Len(t, updated.Spec.Controller.SchedulingGates, 2,
			"gates must not be cleared while networking is still provisioning")
	})
}

func TestEffectiveDesiredReplicas(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		mutate    func(*computev1alpha.WorkloadDeployment)
		wantCount int32
	}{
		{
			name:      "falls back to minReplicas when unset",
			mutate:    func(deployment *computev1alpha.WorkloadDeployment) { deployment.Spec.Replicas = nil },
			wantCount: 2,
		},
		{
			name: "uses spec replicas when set",
			mutate: func(deployment *computev1alpha.WorkloadDeployment) {
				deployment.Spec.Replicas = new(int32(5))
			},
			wantCount: 5,
		},
		{
			name: "deletion scales to zero",
			mutate: func(deployment *computev1alpha.WorkloadDeployment) {
				deployment.Spec.Replicas = new(int32(5))
				now := metav1.Now()
				deployment.DeletionTimestamp = &now
			},
			wantCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			deployment := wdControllerTestDeployment(2)
			if tt.mutate != nil {
				tt.mutate(deployment)
			}

			assert.Equal(t, tt.wantCount, effectiveDesiredReplicas(deployment))
		})
	}
}

func TestWorkloadDeploymentPodSelector(t *testing.T) {
	t.Parallel()

	deployment := wdControllerTestDeployment(1)

	assert.Equal(t,
		"compute.datumapis.com/workload-deployment-uid=wd-uid-test",
		workloadDeploymentPodSelector(deployment),
	)
}

// newTestWDReconciler builds a WorkloadDeploymentReconciler wired to a fake
// project cluster with the controller finalizer pre-registered, mirroring
// SetupWithManager. Networking is disabled so Reconcile treats the network as
// immediately ready without touching networking CRDs.
func newTestWDReconciler(projectClient client.Client) *WorkloadDeploymentReconciler {
	r := &WorkloadDeploymentReconciler{
		mgr:               newFakeMCManager(testCluster, newFakeCluster(projectClient)),
		NetworkingEnabled: false,
	}
	feds := finalizer.NewFinalizers()
	if err := feds.Register(workloadControllerFinalizer, r); err != nil {
		panic("failed to register test finalizer: " + err.Error())
	}
	r.finalizers = feds
	return r
}

// TestWorkloadDeploymentReconcile_FinalizerAddRequeues verifies the first
// reconcile of a brand-new WorkloadDeployment: the finalizer is added and the
// reconciler requeues explicitly, since the metadata-only finalizer Update may
// be filtered by event predicates or handlers and would otherwise strand the
// deployment unreconciled.
func TestWorkloadDeploymentReconcile_FinalizerAddRequeues(t *testing.T) {
	t.Parallel()

	deployment := wdControllerTestDeployment(1) // no finalizer yet
	cl := newProjectFakeClient(deployment)
	r := newTestWDReconciler(cl)

	req := mcreconcile.Request{
		ClusterName: testCluster,
		Request: ctrl.Request{
			NamespacedName: types.NamespacedName{Name: wdControllerTestName, Namespace: wdControllerTestNS},
		},
	}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{Requeue: true}, result,
		"finalizer-add reconcile must requeue explicitly; the metadata-only update may not re-enqueue via watches")

	var updated computev1alpha.WorkloadDeployment
	require.NoError(t, cl.Get(context.Background(), req.NamespacedName, &updated))
	assert.Contains(t, updated.Finalizers, workloadControllerFinalizer)

	// Second reconcile (post-requeue) proceeds past the finalizer branch and
	// publishes status: ObservedGeneration tracks the deployment generation and
	// DesiredReplicas reflects the effective desired count.
	result, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{}, result)

	require.NoError(t, cl.Get(context.Background(), req.NamespacedName, &updated))
	assert.Equal(t, updated.Generation, updated.Status.ObservedGeneration)
	assert.Equal(t, int32(1), updated.Status.DesiredReplicas)
	assert.Equal(t, workloadDeploymentPodSelector(&updated), updated.Status.Selector)
	assert.True(t, apimeta.IsStatusConditionFalse(updated.Status.Conditions, computev1alpha.WorkloadDeploymentReplicasReady),
		"no replica is ready yet, so ReplicasReady must be false")

	// An instance the provider reports as unable to start surfaces on both
	// conditions.
	var instances computev1alpha.InstanceList
	require.NoError(t, cl.List(context.Background(), &instances))
	require.Len(t, instances.Items, 1)
	instance := instances.Items[0]
	instance.CreationTimestamp = metav1.Now() // The fake client does not stamp it.
	apimeta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
		Type: computev1alpha.InstanceAvailable, Status: metav1.ConditionFalse, Reason: computev1alpha.InstanceReadyReasonImageUnavailable, Message: "image message",
	})
	require.NoError(t, cl.Update(context.Background(), &instance))

	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	require.NoError(t, cl.Get(context.Background(), req.NamespacedName, &updated))
	for condType, want := range map[string]string{
		computev1alpha.WorkloadDeploymentReplicasReady: "1 of 1 desired replicas are failing: image message",
		computev1alpha.WorkloadDeploymentAvailable:     "1 of 1 instances are failing: image message",
	} {
		cond := apimeta.FindStatusCondition(updated.Status.Conditions, condType)
		require.NotNil(t, cond, condType)
		assert.Equal(t, computev1alpha.InstanceReadyReasonImageUnavailable, cond.Reason, condType)
		assert.Equal(t, want, cond.Message, condType)
	}
}

func TestWorkloadDeploymentReconcile_ReportsWhyReplicasAreNotReady(t *testing.T) {
	t.Parallel()

	const (
		crashMessage   = `Container "app" exited with code 1 and has restarted 4242 times`
		networkMessage = `Interface "eth0": AddressFamilyNotCarried: Network "default" does not carry address family IPv4`
	)
	refused := func(name, reason, message string) computev1alpha.InstanceNetworkInterfaceStatus {
		return computev1alpha.InstanceNetworkInterfaceStatus{Name: name, Conditions: []metav1.Condition{
			{Type: networkingv1alpha.NetworkInterfaceClaimAllocated, Status: metav1.ConditionFalse, Reason: reason, Message: message},
		}}
	}
	familyRefused := refused("eth0", networkingv1alpha.NetworkInterfaceClaimReasonAddressFamilyNotCarried, `Network "default" does not carry address family IPv4`)
	const (
		provisioning     = computev1alpha.WorkloadDeploymentReasonInstancesProvisioning
		beingProvisioned = "Instances are being provisioned"
		noneAvailable    = "0/1 replicas available"
	)
	available := metav1.Condition{Type: computev1alpha.InstanceAvailable, Status: metav1.ConditionTrue, Reason: "Available", Message: "Instance is available"}
	ready := metav1.Condition{Type: computev1alpha.InstanceReady, Status: metav1.ConditionTrue, Reason: wdTestReasonReady}
	crashing := metav1.Condition{Type: computev1alpha.InstanceReady, Status: metav1.ConditionFalse, Reason: computev1alpha.InstanceReadyReasonInstanceCrashing, Message: crashMessage}
	networkFailed := metav1.Condition{Type: computev1alpha.InstanceReady, Status: metav1.ConditionFalse, Reason: reasonNetworkFailedToCreate, Message: networkMessage}
	runtimeNotReady := metav1.Condition{Type: computev1alpha.InstanceReady, Status: metav1.ConditionFalse, Reason: computev1alpha.InstanceRuntimeReadyReasonNotReady}

	type want struct {
		status          metav1.ConditionStatus
		reason, message string
	}
	tests := map[string]struct {
		instances                [][]metav1.Condition
		interfaces               []computev1alpha.InstanceNetworkInterfaceStatus
		available, replicasReady want
	}{
		"crash reported on Ready while the provider still says Available": {
			instances:     [][]metav1.Condition{{available, crashing}},
			available:     want{metav1.ConditionFalse, computev1alpha.InstanceReadyReasonInstanceCrashing, "1 of 1 instances are failing: " + crashMessage},
			replicasReady: want{metav1.ConditionFalse, computev1alpha.InstanceReadyReasonInstanceCrashing, "1 of 1 desired replicas are failing: " + crashMessage},
		},
		"network refusal the user must fix": {
			instances:     [][]metav1.Condition{{networkFailed}},
			interfaces:    []computev1alpha.InstanceNetworkInterfaceStatus{familyRefused},
			available:     want{metav1.ConditionFalse, reasonNetworkFailedToCreate, "1 of 1 instances are failing: " + networkMessage},
			replicasReady: want{metav1.ConditionFalse, reasonNetworkFailedToCreate, "1 of 1 desired replicas are failing: " + networkMessage},
		},
		"network refusal the user must fix behind an interface that waits": {
			instances: [][]metav1.Condition{{networkFailed}},
			interfaces: []computev1alpha.InstanceNetworkInterfaceStatus{
				refused("eth1", networkingv1alpha.NetworkInterfaceClaimReasonNetworkNotAvailableInLocation, "not there yet"), familyRefused,
			},
			available:     want{metav1.ConditionFalse, reasonNetworkFailedToCreate, "1 of 1 instances are failing: " + networkMessage},
			replicasReady: want{metav1.ConditionFalse, reasonNetworkFailedToCreate, "1 of 1 desired replicas are failing: " + networkMessage},
		},
		"network that has not reached the location yet": {
			instances:     [][]metav1.Condition{{networkFailed}},
			interfaces:    []computev1alpha.InstanceNetworkInterfaceStatus{refused("eth0", networkingv1alpha.NetworkInterfaceClaimReasonNetworkNotAvailableInLocation, "not there yet")},
			available:     want{metav1.ConditionFalse, provisioning, beingProvisioned},
			replicasReady: want{metav1.ConditionFalse, provisioning, noneAvailable},
		},
		"network being removed from the location": {
			instances:     [][]metav1.Condition{{networkFailed}},
			interfaces:    []computev1alpha.InstanceNetworkInterfaceStatus{refused("eth0", networkingv1alpha.NetworkInterfaceClaimReasonNetworkContextTerminating, "being removed")},
			available:     want{metav1.ConditionFalse, provisioning, beingProvisioned},
			replicasReady: want{metav1.ConditionFalse, provisioning, noneAvailable},
		},
		"address pool the platform must refill": {
			instances:     [][]metav1.Condition{{networkFailed}},
			interfaces:    []computev1alpha.InstanceNetworkInterfaceStatus{refused("eth0", "AddressPoolExhausted", "no addresses left")},
			available:     want{metav1.ConditionFalse, provisioning, beingProvisioned},
			replicasReady: want{metav1.ConditionFalse, provisioning, noneAvailable},
		},
		"one of two crashing keeps the deployment available": {
			instances:     [][]metav1.Condition{{available, ready}, {available, crashing}},
			available:     want{metav1.ConditionTrue, computev1alpha.WorkloadDeploymentReasonStableInstanceFound, "1/2 instances are ready"},
			replicasReady: want{metav1.ConditionFalse, computev1alpha.InstanceReadyReasonInstanceCrashing, "1 of 2 desired replicas are failing: " + crashMessage},
		},
		"not ready for any other reason": {
			instances:     [][]metav1.Condition{{available, runtimeNotReady}},
			available:     want{metav1.ConditionFalse, computev1alpha.WorkloadDeploymentReasonInstancesProvisioning, beingProvisioned},
			replicasReady: want{metav1.ConditionFalse, computev1alpha.WorkloadDeploymentReasonInstancesProvisioning, noneAvailable},
		},
		"all ready": {
			instances:     [][]metav1.Condition{{available, ready}},
			available:     want{metav1.ConditionTrue, computev1alpha.WorkloadDeploymentReasonStableInstanceFound, "1/1 instances are ready"},
			replicasReady: want{metav1.ConditionTrue, reasonReplicasAvailable, "1/1 replicas available"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			replicas := int32(len(tt.instances))
			deployment := wdControllerTestDeployment(replicas)
			deployment.Finalizers = []string{workloadControllerFinalizer}
			cl := newProjectFakeClient(deployment)
			r := newTestWDReconciler(cl)
			req := mcreconcile.Request{
				ClusterName: testCluster,
				Request: ctrl.Request{
					NamespacedName: types.NamespacedName{Name: wdControllerTestName, Namespace: wdControllerTestNS},
				},
			}

			var instances computev1alpha.InstanceList
			for i, conditions := range tt.instances {
				_, err := r.Reconcile(context.Background(), req)
				require.NoError(t, err)
				require.NoError(t, cl.List(context.Background(), &instances))
				require.Greater(t, len(instances.Items), i)
				instance := instances.Items[i]
				instance.CreationTimestamp = metav1.Now()
				for _, condition := range conditions {
					apimeta.SetStatusCondition(&instance.Status.Conditions, condition)
				}
				instance.Status.NetworkInterfaces = tt.interfaces
				require.NoError(t, cl.Update(context.Background(), &instance))
			}

			_, err := r.Reconcile(context.Background(), req)
			require.NoError(t, err)

			var updated computev1alpha.WorkloadDeployment
			require.NoError(t, cl.Get(context.Background(), req.NamespacedName, &updated))
			for conditionType, expected := range map[string]want{
				computev1alpha.WorkloadDeploymentAvailable:     tt.available,
				computev1alpha.WorkloadDeploymentReplicasReady: tt.replicasReady,
			} {
				got := apimeta.FindStatusCondition(updated.Status.Conditions, conditionType)
				require.NotNil(t, got, conditionType)
				assert.Equal(t, expected, want{got.Status, got.Reason, got.Message}, conditionType)
			}
		})
	}
}

func TestWorkloadDeploymentReconcile_UsesSpecReplicas(t *testing.T) {
	t.Parallel()

	deployment := wdControllerTestDeployment(1)
	deployment.Spec.Replicas = new(int32(3))
	cl := newProjectFakeClient(deployment)
	r := newTestWDReconciler(cl)
	req := mcreconcile.Request{
		ClusterName: testCluster,
		Request: ctrl.Request{
			NamespacedName: types.NamespacedName{Name: wdControllerTestName, Namespace: wdControllerTestNS},
		},
	}

	_, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	var updated computev1alpha.WorkloadDeployment
	require.NoError(t, cl.Get(context.Background(), req.NamespacedName, &updated))
	assert.Equal(t, int32(3), updated.Status.DesiredReplicas)
	assert.Equal(t, workloadDeploymentPodSelector(&updated), updated.Status.Selector)
}

func TestWorkloadDeploymentReconcile_InitializesReplicas(t *testing.T) {
	t.Parallel()

	deployment := wdControllerTestDeployment(2)
	deployment.Spec.Replicas = nil
	deployment.Finalizers = []string{workloadControllerFinalizer}
	cl := newProjectFakeClient(deployment)
	r := newTestWDReconciler(cl)
	req := mcreconcile.Request{
		ClusterName: testCluster,
		Request: ctrl.Request{
			NamespacedName: types.NamespacedName{Name: wdControllerTestName, Namespace: wdControllerTestNS},
		},
	}

	result, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, ctrl.Result{Requeue: true}, result)

	var updated computev1alpha.WorkloadDeployment
	require.NoError(t, cl.Get(context.Background(), req.NamespacedName, &updated))
	require.NotNil(t, updated.Spec.Replicas)
	assert.Equal(t, int32(2), *updated.Spec.Replicas)
}

// ─── wdRefDataCondChanged tests ───────────────────────────────────────────────

// TestWdRefDataCondChanged_BothNil verifies that two nil conditions are treated
// as unchanged (no predicate trigger).
func TestWdRefDataCondChanged_BothNil(t *testing.T) {
	assert.False(t, wdRefDataCondChanged(nil, nil),
		"both nil conditions must not be treated as a change")
}

// TestWdRefDataCondChanged_AddedCondition verifies that a nil→non-nil transition
// (condition first appears on the WD) is treated as a change.
func TestWdRefDataCondChanged_AddedCondition(t *testing.T) {
	newCond := &metav1.Condition{
		Type:   computev1alpha.ReferencedDataReady,
		Status: metav1.ConditionFalse,
		Reason: computev1alpha.ReferencedDataReasonSourceNotFound,
	}
	assert.True(t, wdRefDataCondChanged(nil, newCond),
		"nil→non-nil must be treated as a change")
}

// TestWdRefDataCondChanged_RemovedCondition verifies that a non-nil→nil transition
// (condition removed) is treated as a change.
func TestWdRefDataCondChanged_RemovedCondition(t *testing.T) {
	oldCond := &metav1.Condition{
		Type:   computev1alpha.ReferencedDataReady,
		Status: metav1.ConditionTrue,
		Reason: computev1alpha.ReferencedDataReasonReady,
	}
	assert.True(t, wdRefDataCondChanged(oldCond, nil),
		"non-nil→nil must be treated as a change")
}

// TestWdRefDataCondChanged_StatusChange verifies that a change in the condition's
// Status field is detected.
func TestWdRefDataCondChanged_StatusChange(t *testing.T) {
	old := &metav1.Condition{
		Type:   computev1alpha.ReferencedDataReady,
		Status: metav1.ConditionUnknown,
		Reason: computev1alpha.ReferencedDataReasonResolving,
	}
	new := &metav1.Condition{
		Type:   computev1alpha.ReferencedDataReady,
		Status: metav1.ConditionFalse,
		Reason: computev1alpha.ReferencedDataReasonSourceNotFound,
	}
	assert.True(t, wdRefDataCondChanged(old, new),
		"status change must be detected")
}

// TestWdRefDataCondChanged_MessageChange verifies that a change in Message is
// detected, e.g. when the resolver updates the missing-object name.
func TestWdRefDataCondChanged_MessageChange(t *testing.T) {
	old := &metav1.Condition{
		Type:    computev1alpha.ReferencedDataReady,
		Status:  metav1.ConditionFalse,
		Reason:  computev1alpha.ReferencedDataReasonSourceNotFound,
		Message: `ConfigMap "a" not found in namespace "default"`,
	}
	new := &metav1.Condition{
		Type:    computev1alpha.ReferencedDataReady,
		Status:  metav1.ConditionFalse,
		Reason:  computev1alpha.ReferencedDataReasonSourceNotFound,
		Message: `ConfigMap "b" not found in namespace "default"`,
	}
	assert.True(t, wdRefDataCondChanged(old, new),
		"message change must be detected")
}

// TestWdRefDataCondChanged_Identical verifies that an identical condition (same
// Status/Reason/Message, differing only in LastTransitionTime) is NOT treated as
// a change. This is the key no-self-trigger property: the reconciler's own
// Status().Update does not re-enqueue via the For() predicate.
func TestWdRefDataCondChanged_Identical(t *testing.T) {
	t1 := metav1.Now()
	t2 := metav1.Now()
	old := &metav1.Condition{
		Type:               computev1alpha.ReferencedDataReady,
		Status:             metav1.ConditionFalse,
		Reason:             computev1alpha.ReferencedDataReasonSourceNotFound,
		Message:            testMsgConfigMapNotFound,
		LastTransitionTime: t1,
	}
	new := &metav1.Condition{
		Type:               computev1alpha.ReferencedDataReady,
		Status:             metav1.ConditionFalse,
		Reason:             computev1alpha.ReferencedDataReasonSourceNotFound,
		Message:            testMsgConfigMapNotFound,
		LastTransitionTime: t2, // different timestamp, same content
	}
	assert.False(t, wdRefDataCondChanged(old, new),
		"identical conditions with differing LastTransitionTime must not be treated as a change")
}

// ─── wdReferencedDataChangedPredicate tests ───────────────────────────────────

// makeWDPair builds two empty WorkloadDeployment objects (no conditions) for
// predicate Update tests. Callers mutate the returned objects before constructing
// the event.UpdateEvent.
func makeWDPair(gen int64) (old, new *computev1alpha.WorkloadDeployment) {
	old = &computev1alpha.WorkloadDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:       wdControllerTestName,
			Namespace:  wdControllerTestNS,
			Generation: gen,
		},
	}
	new = &computev1alpha.WorkloadDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:       wdControllerTestName,
			Namespace:  wdControllerTestNS,
			Generation: gen,
		},
	}
	return old, new
}

// TestWDPredicate_ReferencedDataReadyAdded verifies that the predicate passes
// when the resolver writes ReferencedDataReady=False for the first time. This is
// the primary gap-closure scenario: the WD had no ReferencedDataReady condition
// (reconciler wrote Available=InstancesProvisioning), the resolver adds
// ReferencedDataReady=False/SourceNotFound, and the predicate must fire so the
// reconciler re-runs and promotes Available to ReferencedDataNotReady.
func TestWDPredicate_ReferencedDataReadyAdded(t *testing.T) {
	pred := wdReferencedDataChangedPredicate()

	oldWD, newWD := makeWDPair(1)
	apimeta.SetStatusCondition(&newWD.Status.Conditions, metav1.Condition{
		Type:               computev1alpha.ReferencedDataReady,
		Status:             metav1.ConditionFalse,
		Reason:             computev1alpha.ReferencedDataReasonSourceNotFound,
		Message:            testMsgConfigMapNotFound,
		LastTransitionTime: metav1.Now(),
	})

	e := event.UpdateEvent{ObjectOld: oldWD, ObjectNew: newWD}
	assert.True(t, pred.Update(e),
		"predicate must pass when ReferencedDataReady is added (nil→False/SourceNotFound)")
}

// TestWDPredicate_ReferencedDataReadyCleared verifies that the predicate passes
// when the resolver sets ReferencedDataReady=True (source ConfigMap was created).
// The WD reconciler must re-run so Available can be promoted from
// ReferencedDataNotReady to StableInstanceFound (or InstancesProvisioning).
func TestWDPredicate_ReferencedDataReadyCleared(t *testing.T) {
	pred := wdReferencedDataChangedPredicate()

	oldWD, newWD := makeWDPair(1)
	apimeta.SetStatusCondition(&oldWD.Status.Conditions, metav1.Condition{
		Type:               computev1alpha.ReferencedDataReady,
		Status:             metav1.ConditionFalse,
		Reason:             computev1alpha.ReferencedDataReasonSourceNotFound,
		Message:            testMsgConfigMapNotFound,
		LastTransitionTime: metav1.Now(),
	})
	apimeta.SetStatusCondition(&newWD.Status.Conditions, metav1.Condition{
		Type:               computev1alpha.ReferencedDataReady,
		Status:             metav1.ConditionTrue,
		Reason:             computev1alpha.ReferencedDataReasonReady,
		Message:            "All companions are ready",
		LastTransitionTime: metav1.Now(),
	})

	e := event.UpdateEvent{ObjectOld: oldWD, ObjectNew: newWD}
	assert.True(t, pred.Update(e),
		"predicate must pass when ReferencedDataReady flips from False to True")
}

// TestWDPredicate_GenerationChanged verifies that the predicate passes when the
// WD's generation changes (spec update), even if the ReferencedDataReady condition
// did not change.
func TestWDPredicate_GenerationChanged(t *testing.T) {
	pred := wdReferencedDataChangedPredicate()

	oldWD, newWD := makeWDPair(1)
	newWD.Generation = 2

	e := event.UpdateEvent{ObjectOld: oldWD, ObjectNew: newWD}
	assert.True(t, pred.Update(e),
		"predicate must pass when metadata.generation increases")
}

// TestWDPredicate_AvailableOnlyChange verifies that the predicate DROPS updates
// where only the Available condition changed. This is the self-trigger prevention:
// after the WD reconciler writes Available=ReferencedDataNotReady, the predicate
// must not re-enqueue the same reconciler via the For() watch.
func TestWDPredicate_AvailableOnlyChange(t *testing.T) {
	pred := wdReferencedDataChangedPredicate()

	// Both old and new have the SAME ReferencedDataReady condition.
	refDataCond := metav1.Condition{
		Type:               computev1alpha.ReferencedDataReady,
		Status:             metav1.ConditionFalse,
		Reason:             computev1alpha.ReferencedDataReasonSourceNotFound,
		Message:            testMsgConfigMapNotFound,
		LastTransitionTime: metav1.Now(),
	}
	oldWD, newWD := makeWDPair(1)
	apimeta.SetStatusCondition(&oldWD.Status.Conditions, refDataCond)
	apimeta.SetStatusCondition(&newWD.Status.Conditions, refDataCond)

	// The WD reconciler wrote Available=InstancesProvisioning (old) and then
	// Available=ReferencedDataNotReady (new). ReferencedDataReady is unchanged.
	// NOTE (split): the named reason constants land in layer E; literals are used
	// here because the predicate only cares that the Available reason changed.
	apimeta.SetStatusCondition(&oldWD.Status.Conditions, metav1.Condition{
		Type:    computev1alpha.WorkloadDeploymentAvailable,
		Status:  metav1.ConditionFalse,
		Reason:  "InstancesProvisioning",
		Message: "Instances are being provisioned",
	})
	apimeta.SetStatusCondition(&newWD.Status.Conditions, metav1.Condition{
		Type:    computev1alpha.WorkloadDeploymentAvailable,
		Status:  metav1.ConditionFalse,
		Reason:  "ReferencedDataNotReady",
		Message: testMsgConfigMapNotFound,
	})

	e := event.UpdateEvent{ObjectOld: oldWD, ObjectNew: newWD}
	assert.False(t, pred.Update(e),
		"predicate must drop update when only Available changed; "+
			"ReferencedDataReady is unchanged so the reconciler's own write must not re-enqueue itself")
}

// TestWDPredicate_ReplicasReadyOnlyChange verifies that the predicate DROPS updates
// where only the ReplicasReady condition changed (also written by this reconciler),
// for the same self-trigger prevention reason as the Available-only case.
func TestWDPredicate_ReplicasReadyOnlyChange(t *testing.T) {
	pred := wdReferencedDataChangedPredicate()

	refDataCond := metav1.Condition{
		Type:               computev1alpha.ReferencedDataReady,
		Status:             metav1.ConditionTrue,
		Reason:             computev1alpha.ReferencedDataReasonReady,
		Message:            "all ready",
		LastTransitionTime: metav1.Now(),
	}
	oldWD, newWD := makeWDPair(2)
	apimeta.SetStatusCondition(&oldWD.Status.Conditions, refDataCond)
	apimeta.SetStatusCondition(&newWD.Status.Conditions, refDataCond)

	// ReplicasReady changed (more instances became ready) but ReferencedDataReady is identical.
	apimeta.SetStatusCondition(&oldWD.Status.Conditions, metav1.Condition{
		Type:    computev1alpha.WorkloadDeploymentReplicasReady,
		Status:  metav1.ConditionFalse,
		Reason:  reasonReplicasAvailable,
		Message: "0/2 replicas available",
	})
	apimeta.SetStatusCondition(&newWD.Status.Conditions, metav1.Condition{
		Type:    computev1alpha.WorkloadDeploymentReplicasReady,
		Status:  metav1.ConditionTrue,
		Reason:  reasonReplicasAvailable,
		Message: "2/2 replicas available",
	})

	e := event.UpdateEvent{ObjectOld: oldWD, ObjectNew: newWD}
	assert.False(t, pred.Update(e),
		"predicate must drop update when only ReplicasReady changed")
}

// TestWDPredicate_SuspendedChanged verifies that the predicate passes when
// Status.Suspended flips. This reconciler is the sole writer of that field
// (derived from SuspendedAnnotation, see Reconcile), and this check lets a
// slow-to-engage cell's own follow-up write still converge.
func TestWDPredicate_SuspendedChanged(t *testing.T) {
	pred := wdReferencedDataChangedPredicate()

	oldWD, newWD := makeWDPair(1)
	newWD.Status.Suspended = true

	e := event.UpdateEvent{ObjectOld: oldWD, ObjectNew: newWD}
	assert.True(t, pred.Update(e),
		"predicate must pass when Status.Suspended changes")
}

// TestWDPredicate_SuspendedAnnotationChanged verifies that the predicate
// passes when SuspendedAnnotation flips. ComputeSuspend/ComputeResume
// (suspend_hooks.go) write this annotation hub-side, which
// WorkloadDeploymentFederator propagates onto this cell's copy via Karmada —
// a metadata-only change (same Generation, Status.Suspended not yet derived
// from it) that would otherwise be invisible to this predicate, leaving
// Reconcile never triggered to translate the request into Status.Suspended.
func TestWDPredicate_SuspendedAnnotationChanged(t *testing.T) {
	pred := wdReferencedDataChangedPredicate()

	oldWD, newWD := makeWDPair(1)
	if newWD.Annotations == nil {
		newWD.Annotations = make(map[string]string)
	}
	newWD.Annotations[computev1alpha.SuspendedAnnotation] = "true"

	e := event.UpdateEvent{ObjectOld: oldWD, ObjectNew: newWD}
	assert.True(t, pred.Update(e),
		"predicate must pass when SuspendedAnnotation changes")
}

// TestWDPredicate_CreateAlwaysPasses verifies that Create events always trigger
// the reconciler regardless of conditions.
func TestWDPredicate_CreateAlwaysPasses(t *testing.T) {
	pred := wdReferencedDataChangedPredicate()
	e := event.CreateEvent{Object: &computev1alpha.WorkloadDeployment{}}
	assert.True(t, pred.Create(e))
}

// TestWDPredicate_DeleteAlwaysPasses verifies that Delete events always trigger
// the reconciler.
func TestWDPredicate_DeleteAlwaysPasses(t *testing.T) {
	pred := wdReferencedDataChangedPredicate()
	e := event.DeleteEvent{Object: &computev1alpha.WorkloadDeployment{}}
	assert.True(t, pred.Delete(e))
}

// TestWDPredicate_GenericAlwaysPasses verifies that Generic events (e.g. from
// external sources) always trigger the reconciler.
func TestWDPredicate_GenericAlwaysPasses(t *testing.T) {
	pred := wdReferencedDataChangedPredicate()
	e := event.GenericEvent{Object: &computev1alpha.WorkloadDeployment{}}
	assert.True(t, pred.Generic(e))
}

// makeWDForAvailTest constructs a WorkloadDeployment for Available-condition
// unit tests, optionally stamping a ReferencedDataReady condition on status.
func makeWDForAvailTest(generation int64, refDataStatus metav1.ConditionStatus, refDataReason, refDataMessage string) *computev1alpha.WorkloadDeployment {
	d := &computev1alpha.WorkloadDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:       wdControllerTestName,
			Namespace:  wdControllerTestNS,
			Generation: generation,
		},
	}
	if refDataReason != "" {
		d.Status.Conditions = []metav1.Condition{
			{
				Type:               computev1alpha.ReferencedDataReady,
				Status:             refDataStatus,
				Reason:             refDataReason,
				Message:            refDataMessage,
				LastTransitionTime: metav1.Now(),
			},
		}
	}
	return d
}

// TestWDAvailableCondition_ReferencedDataSourceNotFound verifies that when the
// WD's ReferencedDataReady condition is False/SourceNotFound, the Available
// condition is set to False/ReferencedDataNotReady with the resolver message
// verbatim and ObservedGeneration equal to the deployment generation.
func TestWDAvailableCondition_ReferencedDataSourceNotFound(t *testing.T) {
	const (
		gen             = int64(5)
		desiredReplicas = int32(2)
		replicas        = 2
	)
	msg := testMsgConfigMapNotFound
	deployment := makeWDForAvailTest(gen, metav1.ConditionFalse,
		computev1alpha.ReferencedDataReasonSourceNotFound, msg)

	cond := selectWDBlockingCondition(deployment, true, resolvedTestLocation(), 0, 1, replicas, desiredReplicas, instanceStartFailure{})

	assert.Equal(t, computev1alpha.WorkloadDeploymentAvailable, cond.Type)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, computev1alpha.WorkloadDeploymentReasonReferencedDataNotReady, cond.Reason)
	assert.Equal(t, msg, cond.Message, "message must be the resolver message verbatim")
	assert.Equal(t, gen, cond.ObservedGeneration, "ObservedGeneration must match deployment generation")
}

// TestWDAvailableCondition_QuotaNotGranted verifies that QuotaNotGranted is
// surfaced when replicas are quota-blocked and there is no resolver error.
func TestWDAvailableCondition_QuotaNotGranted(t *testing.T) {
	const (
		gen             = int64(2)
		desiredReplicas = int32(3)
		replicas        = 3
	)
	deployment := makeWDForAvailTest(gen, metav1.ConditionTrue, computev1alpha.ReferencedDataReasonReady, "all present")

	cond := selectWDBlockingCondition(deployment, true, resolvedTestLocation(), 2, 0, replicas, desiredReplicas, instanceStartFailure{})

	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, computev1alpha.WorkloadDeploymentReasonQuotaNotGranted, cond.Reason)
	assert.Contains(t, cond.Message, "2 of")
	assert.Equal(t, gen, cond.ObservedGeneration)
}

// TestWDAvailableCondition_ReferencedDataWinsOverQuota verifies evaluate-all-then-pick:
// when both ReferencedDataReady=False and quotaBlockedReplicas > 0, referenced-data
// (priority 4) beats quota (priority 3).
func TestWDAvailableCondition_ReferencedDataWinsOverQuota(t *testing.T) {
	const (
		gen             = int64(1)
		desiredReplicas = int32(2)
		replicas        = 2
	)
	deployment := makeWDForAvailTest(gen, metav1.ConditionFalse,
		computev1alpha.ReferencedDataReasonSourceNotFound,
		`ConfigMap "X" not found in namespace "default"`)

	cond := selectWDBlockingCondition(deployment, true, resolvedTestLocation(), 1, 1, replicas, desiredReplicas, instanceStartFailure{})

	assert.Equal(t, computev1alpha.WorkloadDeploymentReasonReferencedDataNotReady, cond.Reason,
		"ReferencedDataNotReady (priority 4) must beat QuotaNotGranted (priority 3)")
}

// TestWDAvailableCondition_NetworkProvisioningVsReferencedData verifies that when
// network is not ready AND the WD has ReferencedDataReady=False/SourceNotFound,
// referenced-data wins because priority 4 > priority 2. This is the key
// evaluate-all-then-pick test: the old code would have short-circuited at
// network-not-ready and returned NetworkProvisioning.
func TestWDAvailableCondition_NetworkProvisioningVsReferencedData(t *testing.T) {
	const (
		gen             = int64(1)
		desiredReplicas = int32(1)
		replicas        = 1
	)
	deployment := makeWDForAvailTest(gen, metav1.ConditionFalse,
		computev1alpha.ReferencedDataReasonSourceNotFound,
		`ConfigMap "X" not found`)

	cond := selectWDBlockingCondition(deployment, false /* !networkReady */, resolvedTestLocation(), 0, 1, replicas, desiredReplicas, instanceStartFailure{})

	assert.Equal(t, computev1alpha.WorkloadDeploymentReasonReferencedDataNotReady, cond.Reason,
		"ReferencedDataNotReady (priority 4) must beat NetworkProvisioning (priority 2)")
}

// TestWDBlockingReasonPriority_WD exhaustively verifies every entry in the
// wdBlockingReasonPriority switch statement.
func TestWDBlockingReasonPriority_WD(t *testing.T) {
	tests := []struct {
		reason   string
		wantPrio int
	}{
		{"", 0},
		{"Unknown", 0},
		{computev1alpha.WorkloadDeploymentReasonInstancesProvisioning, 1},
		{computev1alpha.WorkloadDeploymentReasonNetworkProvisioning, 2},
		{computev1alpha.WorkloadDeploymentReasonQuotaNotGranted, 3},
		{computev1alpha.InstanceProgrammedReasonPendingQuota, 3},
		{computev1alpha.WorkloadDeploymentReasonReferencedDataNotReady, 4},
		{computev1alpha.ReferencedDataReasonAwaitingPropagation, 4},
		{computev1alpha.ReferencedDataReasonResolving, 4},
		{computev1alpha.ReferencedDataReasonSourceNotFound, 5},
		{computev1alpha.ReferencedDataReasonSourceTooLarge, 5},
		{computev1alpha.ReferencedDataReasonSourceUnauthorized, 5},
		{computev1alpha.InstanceReadyReasonImageUnavailable, 5},
		{computev1alpha.InstanceReadyReasonInstanceCrashing, 5},
		{computev1alpha.InstanceReadyReasonConfigurationError, 5},
		{computev1alpha.WorkloadReasonNetworkNotFound, 6},
		{reasonNetworkFailedToCreate, 7},
	}

	for _, tt := range tests {
		t.Run(tt.reason, func(t *testing.T) {
			assert.Equal(t, tt.wantPrio, wdBlockingReasonPriority(tt.reason))
		})
	}
}

// TestWDAvailableCondition_ObservedGeneration verifies that the Available
// condition emitted by selectWDBlockingCondition always carries ObservedGeneration
// equal to the deployment's current generation.
func TestWDAvailableCondition_ObservedGeneration(t *testing.T) {
	const gen = int64(42)
	deployment := makeWDForAvailTest(gen, "", "", "")

	cond := selectWDBlockingCondition(deployment, true, resolvedTestLocation(), 0, 0, 0, 1, instanceStartFailure{})

	assert.Equal(t, gen, cond.ObservedGeneration, "ObservedGeneration must match deployment generation")
	// Verify the condition is also reachable via apimeta.FindStatusCondition (field
	// names match what the API machinery expects).
	conditions := []metav1.Condition{cond}
	found := apimeta.FindStatusCondition(conditions, computev1alpha.WorkloadDeploymentAvailable)
	require.NotNil(t, found)
	assert.Equal(t, gen, found.ObservedGeneration)
}

// makeWDWithAnnotation builds a WorkloadDeployment carrying the given
// ReferencedDataErrorAnnotation value but no status conditions, simulating a
// cell WD copy that received the annotation from the hub via Karmada propagation
// but has no locally-written resolver conditions.
func makeWDWithAnnotation(generation int64, annotValue string) *computev1alpha.WorkloadDeployment {
	d := &computev1alpha.WorkloadDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:       wdControllerTestName,
			Namespace:  wdControllerTestNS,
			Generation: generation,
			Annotations: map[string]string{
				computev1alpha.ReferencedDataErrorAnnotation: annotValue,
			},
		},
	}
	return d
}

// mustEncodeTerminalError encodes a terminal error annotation value for use in
// tests. It panics on encoding failure, which should never happen in tests.
func mustEncodeTerminalError(reason, message string) string {
	v, err := encodeTerminalError(reason, message)
	if err != nil {
		panic(err)
	}
	return v
}

// TestWDAvailableCondition_AnnotationSourceNotFound verifies that a cell WD
// carrying the ReferencedDataErrorAnnotation (set by the hub-side resolver and
// propagated by Karmada) promotes Available to False/SourceNotFound even when no
// ReferencedDataReady status condition is present on the cell WD.
//
// This is the federation bridge introduced by task #40: the annotation is the
// only terminal-error signal visible on the cell WD copy.
func TestWDAvailableCondition_AnnotationSourceNotFound(t *testing.T) {
	const (
		gen             = int64(3)
		desiredReplicas = int32(2)
		replicas        = 2
	)
	annot := mustEncodeTerminalError(
		computev1alpha.ReferencedDataReasonSourceNotFound,
		testMsgConfigMapNotFound,
	)
	deployment := makeWDWithAnnotation(gen, annot)

	cond := selectWDBlockingCondition(deployment, true, resolvedTestLocation(), 0, 1, replicas, desiredReplicas, instanceStartFailure{})

	assert.Equal(t, computev1alpha.WorkloadDeploymentAvailable, cond.Type)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	// The annotation carries the raw terminal reason (SourceNotFound, priority 5),
	// which beats InstancesProvisioning (priority 1) and ReferencedDataNotReady (priority 4).
	assert.Equal(t, computev1alpha.ReferencedDataReasonSourceNotFound, cond.Reason)
	assert.Equal(t, testMsgConfigMapNotFound, cond.Message, "message must be the resolver message verbatim")
	assert.Equal(t, gen, cond.ObservedGeneration)
}

// TestWDAvailableCondition_AnnotationAndConditionBothPresent verifies that when
// both the annotation and the ReferencedDataReady=False status condition are
// present (e.g. single-cluster mode, or a race during federation rollout), the
// annotation path is taken at the same effective priority because both encode the
// same terminal reason.
func TestWDAvailableCondition_AnnotationAndConditionBothPresent(t *testing.T) {
	const (
		gen             = int64(7)
		desiredReplicas = int32(1)
		replicas        = 1
	)
	annot := mustEncodeTerminalError(
		computev1alpha.ReferencedDataReasonSourceNotFound,
		testMsgConfigMapNotFound,
	)
	// Stamp both the annotation and the status condition with matching reason+message.
	deployment := makeWDWithAnnotation(gen, annot)
	deployment.Status.Conditions = []metav1.Condition{
		{
			Type:               computev1alpha.ReferencedDataReady,
			Status:             metav1.ConditionFalse,
			Reason:             computev1alpha.ReferencedDataReasonSourceNotFound,
			Message:            testMsgConfigMapNotFound,
			LastTransitionTime: metav1.Now(),
		},
	}

	cond := selectWDBlockingCondition(deployment, true, resolvedTestLocation(), 0, 1, replicas, desiredReplicas, instanceStartFailure{})

	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	// Both paths arrive at the same terminal reason; the winner is stable regardless
	// of evaluation order since both carry priority 5.
	assert.Equal(t, computev1alpha.ReferencedDataReasonSourceNotFound, cond.Reason)
	assert.Equal(t, testMsgConfigMapNotFound, cond.Message)
}

// TestWDAvailableCondition_AnnotationWinsOverQuota verifies that a terminal
// annotation reason (priority 5) beats quotaBlockedReplicas (priority 3) even
// when quota is also blocking.
func TestWDAvailableCondition_AnnotationWinsOverQuota(t *testing.T) {
	const (
		gen             = int64(2)
		desiredReplicas = int32(2)
		replicas        = 2
	)
	annot := mustEncodeTerminalError(
		computev1alpha.ReferencedDataReasonSourceNotFound,
		testMsgConfigMapNotFound,
	)
	deployment := makeWDWithAnnotation(gen, annot)

	// quotaBlockedReplicas=1 would normally surface QuotaNotGranted (priority 3).
	cond := selectWDBlockingCondition(deployment, true, resolvedTestLocation(), 1, 0, replicas, desiredReplicas, instanceStartFailure{})

	assert.Equal(t, computev1alpha.ReferencedDataReasonSourceNotFound, cond.Reason,
		"SourceNotFound (priority 5) must beat QuotaNotGranted (priority 3)")
}

// TestWDAvailableCondition_NoAnnotationPropagationLag verifies that the existing
// propagation-lag path (referencedDataBlockedReplicas > 0, no annotation, no
// ReferencedDataReady condition) is unaffected by the annotation bridge change.
func TestWDAvailableCondition_NoAnnotationPropagationLag(t *testing.T) {
	const (
		gen             = int64(1)
		desiredReplicas = int32(2)
		replicas        = 2
	)
	// No annotation, no ReferencedDataReady condition: companions still propagating.
	deployment := makeWDForAvailTest(gen, "", "", "")

	cond := selectWDBlockingCondition(deployment, true, resolvedTestLocation(), 0, 1, replicas, desiredReplicas, instanceStartFailure{})

	assert.Equal(t, computev1alpha.WorkloadDeploymentReasonReferencedDataNotReady, cond.Reason,
		"propagation-lag path must still fire when annotation is absent")
	assert.Contains(t, cond.Message, "waiting for companion propagation")
}

// TestWDAvailableCondition_AnnotationEmptyString verifies that an empty annotation
// value is treated as absent and falls through to the existing logic.
func TestWDAvailableCondition_AnnotationEmptyString(t *testing.T) {
	const (
		gen             = int64(1)
		desiredReplicas = int32(1)
		replicas        = 1
	)
	deployment := makeWDWithAnnotation(gen, "")

	cond := selectWDBlockingCondition(deployment, true, resolvedTestLocation(), 0, 0, replicas, desiredReplicas, instanceStartFailure{})

	// No real blockers; falls through to InstancesProvisioning.
	assert.Equal(t, computev1alpha.WorkloadDeploymentReasonInstancesProvisioning, cond.Reason)
}

// TestWDAvailableCondition_AnnotationMalformedJSON verifies that a malformed
// annotation value is silently ignored (no panic) and the function falls through
// to the next applicable blocking reason.
func TestWDAvailableCondition_AnnotationMalformedJSON(t *testing.T) {
	const (
		gen             = int64(1)
		desiredReplicas = int32(1)
		replicas        = 1
	)
	deployment := makeWDWithAnnotation(gen, "not-valid-json{{")

	// Should not panic; malformed annotation is skipped.
	cond := selectWDBlockingCondition(deployment, true, resolvedTestLocation(), 0, 0, replicas, desiredReplicas, instanceStartFailure{})

	assert.Equal(t, computev1alpha.WorkloadDeploymentReasonInstancesProvisioning, cond.Reason,
		"malformed annotation must be silently ignored; fallback to InstancesProvisioning")
}

func TestWorkloadDeploymentReconcile_RecordsScaleDown(t *testing.T) {
	t.Parallel()

	deployment := wdControllerTestDeployment(1)
	deployment.Finalizers = []string{workloadControllerFinalizer}
	deployment.Status.DesiredReplicas = 2
	deployment.Status.ObservedGeneration = 1
	objs := make([]client.Object, 0, 3)
	objs = append(objs, deployment)
	for _, index := range []string{"0", "1"} {
		instance := wdControllerTestInstance(wdControllerTestName + "-" + index)
		instance.Labels[computev1alpha.InstanceIndexLabel] = index
		instance.Labels[computev1alpha.WorkloadNameLabel] = wdControllerTestWorkload
		instance.CreationTimestamp = metav1.Now()
		// A ready, current instance 0 leaves the scale-down as the only action.
		instance.Spec.Controller = &computev1alpha.InstanceController{
			TemplateHash: instancecontrol.ComputeHash(deployment.Spec.Template),
		}
		instance.Status.Conditions = []metav1.Condition{{
			Type: computev1alpha.InstanceReady, Status: metav1.ConditionTrue, Reason: computev1alpha.InstanceReadyReasonAvailable,
		}}
		objs = append(objs, &instance)
	}
	cl := newProjectFakeClient(objs...)
	r := newTestWDReconciler(cl)
	r.events = newTestLifecycleWriter()
	req := mcreconcile.Request{
		ClusterName: testCluster,
		Request: ctrl.Request{
			NamespacedName: types.NamespacedName{Name: wdControllerTestName, Namespace: wdControllerTestNS},
		},
	}

	_, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	byReason := map[string]eventsv1.Event{}
	for _, e := range listLifecycleEvents(t, cl) {
		byReason[e.Reason] = e
	}
	require.Len(t, byReason, 2)
	scaled := byReason[eventReasonDeploymentScaled]
	assert.Equal(t, "Scaled from 2 to 1 replica", scaled.Note)
	assert.Equal(t, wdControllerTestWorkload, scaled.Related.Name)
	terminating := byReason[eventReasonInstanceTerminating]
	assert.Equal(t, wdControllerTestName+"-1", terminating.Regarding.Name)
	assert.Equal(t, "Scaling down to 1 replica", terminating.Note)
	assert.Equal(t, wdControllerTestWorkload, terminating.Related.Name)
}

func TestWorkloadDeploymentReconcile_LegacyTemplateHashPatchFailure(t *testing.T) {
	t.Parallel()

	const failingInstance = wdControllerTestName + "-0"

	tests := []struct {
		name          string
		failHashPatch bool
	}{
		{name: "hash rewrite succeeds", failHashPatch: false},
		{name: "hash rewrite fails for one instance", failHashPatch: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			deployment := wdControllerTestDeployment(3)
			deployment.Finalizers = []string{workloadControllerFinalizer}
			hashes := instancecontrol.HashTemplate(deployment.Spec.Template)

			objs := make([]client.Object, 0, 3)
			objs = append(objs, deployment)
			for _, index := range []string{"0", "1"} {
				instance := wdControllerTestInstance(wdControllerTestName + "-" + index)
				instance.Labels[computev1alpha.InstanceIndexLabel] = index
				instance.CreationTimestamp = metav1.Now()
				instance.Spec.Location = &deployment.Spec.LocationRef
				instance.Spec.Controller = &computev1alpha.InstanceController{TemplateHash: hashes.Legacy}
				instance.Status.Conditions = []metav1.Condition{{
					Type: computev1alpha.InstanceReady, Status: metav1.ConditionTrue, Reason: computev1alpha.InstanceReadyReasonAvailable,
				}}
				objs = append(objs, &instance)
			}

			var hashPatchAttempts []string
			cl := fake.NewClientBuilder().
				WithScheme(newProjectScheme()).
				WithObjects(objs...).
				WithStatusSubresource(objs...).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						data, err := patch.Data(obj)
						if err != nil {
							return err
						}
						if strings.Contains(string(data), "templateHash") {
							hashPatchAttempts = append(hashPatchAttempts, obj.GetName())
							if test.failHashPatch && obj.GetName() == failingInstance {
								return errors.New("injected patch failure")
							}
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()

			r := newTestWDReconciler(cl)
			r.events = newTestLifecycleWriter()
			req := mcreconcile.Request{
				ClusterName: testCluster,
				Request: ctrl.Request{
					NamespacedName: types.NamespacedName{Name: wdControllerTestName, Namespace: wdControllerTestNS},
				},
			}

			_, err := r.Reconcile(context.Background(), req)
			require.NoError(t, err, "a failed hash rewrite must not abort the reconcile")

			assert.ElementsMatch(t, []string{wdControllerTestName + "-0", wdControllerTestName + "-1"}, hashPatchAttempts,
				"a failed hash rewrite must not stop the rewrite of the next instance")

			var created computev1alpha.Instance
			require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: wdControllerTestName + "-2", Namespace: wdControllerTestNS}, &created),
				"the missing instance must still be created")

			for _, index := range []string{"0", "1"} {
				var instance computev1alpha.Instance
				require.NoError(t, cl.Get(context.Background(), types.NamespacedName{Name: wdControllerTestName + "-" + index, Namespace: wdControllerTestNS}, &instance),
					"instance %s must not be deleted", index)
				want := hashes.Current
				if test.failHashPatch && instance.Name == failingInstance {
					want = hashes.Legacy
				}
				assert.Equal(t, want, instance.Spec.Controller.TemplateHash)
			}
		})
	}
}
