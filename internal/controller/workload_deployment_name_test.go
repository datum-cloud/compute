// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	computev1alpha "go.datum.net/compute/api/v1alpha"
	locationsv1alpha1 "go.miloapis.com/locations/api/v1alpha1"
)

// nameTestPlacement is the placement name the tests share.
const nameTestPlacement = "ingress"

// nameTestWorkload builds a workload with one placement per entry in
// placements, each running at the given locations.
func nameTestWorkload(name, uid string, placements map[string][]string) *computev1alpha.Workload {
	workload := &computev1alpha.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testDefaultNamespace,
			UID:       types.UID(uid),
		},
	}
	for placementName, locationNames := range placements {
		placement := computev1alpha.WorkloadPlacement{
			Name:          placementName,
			ScaleSettings: computev1alpha.HorizontalScaleSettings{MinReplicas: 1},
		}
		for _, locationName := range locationNames {
			placement.Locations = append(placement.Locations, locationsv1alpha1.LocationReference{Name: locationName})
		}
		workload.Spec.Placements = append(workload.Spec.Placements, placement)
	}
	return workload
}

// ownedDeployment is a deployment named name that workload controls.
func ownedDeployment(name string, workload *computev1alpha.Workload) *computev1alpha.WorkloadDeployment {
	isController := true
	return &computev1alpha.WorkloadDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: workload.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: computev1alpha.GroupVersion.String(),
				Kind:       "Workload",
				Name:       workload.Name,
				UID:        workload.UID,
				Controller: &isController,
			}},
		},
	}
}

func nameTestClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	s := newNetworkingScheme()
	require.NoError(t, locationsv1alpha1.AddToScheme(s))
	return fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(
			newLocationsServiceLocation(testLocationName, "DFW"),
			newTestComputeAvailability(testLocationName),
		).
		WithObjects(objs...).
		WithStatusSubresource(&computev1alpha.Workload{}).
		WithIndex(&computev1alpha.WorkloadDeployment{}, deploymentWorkloadUIDIndex, deploymentWorkloadUIDIndexFunc).
		Build()
}

// TestDeploymentNameConflicts_OtherWorkloadHoldsName is the case from the
// issue: workload "a-b" with placement "c" and workload "a" with placement
// "b-c" both resolve to the deployment "a-b-c-dfw". The first one to create
// it owns it, and the second must not write its spec into it.
func TestDeploymentNameConflicts_OtherWorkloadHoldsName(t *testing.T) {
	t.Parallel()

	first := nameTestWorkload("a-b", "uid-first", map[string][]string{"c": {testLocationName}})
	second := nameTestWorkload("a", "uid-second", map[string][]string{"b-c": {testLocationName}})
	cl := nameTestClient(t, ownedDeployment("a-b-c-"+testLocationName, first))
	r := &WorkloadReconciler{}

	desired, _, err := r.getDeploymentsForWorkload(context.Background(), cl, second)
	require.NoError(t, err)
	require.Len(t, desired, 1)
	require.Equal(t, "a-b-c-"+testLocationName, desired[0].Name,
		"the two workloads must really collide for this test to mean anything")

	conflicts, err := deploymentNameConflicts(context.Background(), cl, second, desired)
	require.NoError(t, err)
	require.Len(t, conflicts, 1)
	assert.Contains(t, conflicts[0], "a-b-c-"+testLocationName)
	assert.Contains(t, conflicts[0], `"b-c"`, "the message names the placement that cannot be created")

	// The workload that owns the name is not in conflict with itself.
	desired, _, err = r.getDeploymentsForWorkload(context.Background(), cl, first)
	require.NoError(t, err)
	conflicts, err = deploymentNameConflicts(context.Background(), cl, first, desired)
	require.NoError(t, err)
	assert.Empty(t, conflicts)
}

// TestDeploymentNameConflicts_SameWorkloadTwoPlacements covers the collision
// inside one workload: placement "ingress" at location "us-east" and placement
// "ingress-us" at location "east" both resolve to "app-ingress-us-east".
func TestDeploymentNameConflicts_SameWorkloadTwoPlacements(t *testing.T) {
	t.Parallel()

	workload := nameTestWorkload("app", "uid-app", nil)
	desired := []computev1alpha.WorkloadDeployment{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "app-ingress-us-east", Namespace: workload.Namespace},
			Spec:       computev1alpha.WorkloadDeploymentSpec{PlacementName: nameTestPlacement},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "app-ingress-us-east", Namespace: workload.Namespace},
			Spec:       computev1alpha.WorkloadDeploymentSpec{PlacementName: "ingress-us"},
		},
	}

	conflicts, err := deploymentNameConflicts(context.Background(), nameTestClient(t), workload, desired)
	require.NoError(t, err)
	require.Len(t, conflicts, 1)
	assert.Contains(t, conflicts[0], "app-ingress-us-east")
	assert.Contains(t, conflicts[0], `"ingress"`)
	assert.Contains(t, conflicts[0], `"ingress-us"`)
}

// TestDeploymentNameConflicts_NoConflict checks the ordinary cases are left
// alone: a name nothing holds yet, and a deployment this workload already owns.
func TestDeploymentNameConflicts_NoConflict(t *testing.T) {
	t.Parallel()

	workload := nameTestWorkload("app", "uid-app", map[string][]string{nameTestPlacement: {testLocationName}})
	r := &WorkloadReconciler{}

	t.Run("name is free", func(t *testing.T) {
		t.Parallel()
		cl := nameTestClient(t)
		desired, _, err := r.getDeploymentsForWorkload(context.Background(), cl, workload)
		require.NoError(t, err)
		conflicts, err := deploymentNameConflicts(context.Background(), cl, workload, desired)
		require.NoError(t, err)
		assert.Empty(t, conflicts)
	})

	t.Run("workload already owns it", func(t *testing.T) {
		t.Parallel()
		cl := nameTestClient(t, ownedDeployment("app-ingress-"+testLocationName, workload))
		desired, _, err := r.getDeploymentsForWorkload(context.Background(), cl, workload)
		require.NoError(t, err)
		conflicts, err := deploymentNameConflicts(context.Background(), cl, workload, desired)
		require.NoError(t, err)
		assert.Empty(t, conflicts)
	})
}

// TestDeploymentNameConflicts_RecreatedWorkload covers a workload deleted and
// created again under the same name while the old deployment is still being
// removed. The old deployment belongs to the old UID, so the new workload
// waits for it to go rather than adopting or overwriting it.
func TestDeploymentNameConflicts_RecreatedWorkload(t *testing.T) {
	t.Parallel()

	old := nameTestWorkload("app", "uid-old", map[string][]string{nameTestPlacement: {testLocationName}})
	recreated := nameTestWorkload("app", "uid-new", map[string][]string{nameTestPlacement: {testLocationName}})
	cl := nameTestClient(t, ownedDeployment("app-ingress-"+testLocationName, old))
	r := &WorkloadReconciler{}

	desired, _, err := r.getDeploymentsForWorkload(context.Background(), cl, recreated)
	require.NoError(t, err)
	conflicts, err := deploymentNameConflicts(context.Background(), cl, recreated, desired)
	require.NoError(t, err)
	assert.Len(t, conflicts, 1)
}

// TestHoldForDeploymentNameConflicts_ReportsOnWorkloadStatus checks what the
// reconciler does with a conflict: it tells the workload's owner on the
// Available condition, leaves the other workload's deployment exactly as it
// was, and says the same thing again on the next pass without another write.
func TestHoldForDeploymentNameConflicts_ReportsOnWorkloadStatus(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	first := nameTestWorkload("a-b", "uid-first", map[string][]string{"c": {testLocationName}})
	second := nameTestWorkload("a", "uid-second", map[string][]string{"b-c": {testLocationName}})
	holder := ownedDeployment("a-b-c-"+testLocationName, first)
	cl := nameTestClient(t, first, second, holder)
	require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(second), second))

	desired, _, err := (&WorkloadReconciler{}).getDeploymentsForWorkload(ctx, cl, second)
	require.NoError(t, err)

	held, err := holdForDeploymentNameConflicts(ctx, cl, second, desired)
	require.NoError(t, err)
	assert.True(t, held, "the reconciler must stop before writing deployments")

	var stored computev1alpha.Workload
	require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(second), &stored))
	cond := apimeta.FindStatusCondition(stored.Status.Conditions, workloadConditionTypeAvailable)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, computev1alpha.WorkloadReasonDeploymentNameConflict, cond.Reason)
	assert.Contains(t, cond.Message, "a-b-c-"+testLocationName)

	var untouched computev1alpha.WorkloadDeployment
	require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(holder), &untouched))
	assert.Equal(t, holder.ResourceVersion, untouched.ResourceVersion, "the holder's deployment must not be written")
	assert.Empty(t, untouched.Spec.WorkloadRef.Name)

	// Same answer next pass, and the stored workload is not written again.
	before := stored.ResourceVersion
	held, err = holdForDeploymentNameConflicts(ctx, cl, &stored, desired)
	require.NoError(t, err)
	assert.True(t, held)
	require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(second), &stored))
	assert.Equal(t, before, stored.ResourceVersion)
}

// TestHoldForDeploymentNameConflicts_FreeNamesProceed checks that a workload
// with no clash is left alone: not held, no condition written.
func TestHoldForDeploymentNameConflicts_FreeNamesProceed(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	workload := nameTestWorkload("app", "uid-app", map[string][]string{nameTestPlacement: {testLocationName}})
	cl := nameTestClient(t, workload)
	require.NoError(t, cl.Get(ctx, client.ObjectKeyFromObject(workload), workload))

	desired, _, err := (&WorkloadReconciler{}).getDeploymentsForWorkload(ctx, cl, workload)
	require.NoError(t, err)

	held, err := holdForDeploymentNameConflicts(ctx, cl, workload, desired)
	require.NoError(t, err)
	assert.False(t, held)
	assert.Nil(t, apimeta.FindStatusCondition(workload.Status.Conditions, workloadConditionTypeAvailable))
}
