// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"
	mcsingle "sigs.k8s.io/multicluster-runtime/providers/single"

	computev1alpha "go.datum.net/compute/api/v1alpha"
	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
)

func TestWorkloadDeploymentWatch_FailureBehindAnUnchangedReadyStatus(t *testing.T) {
	cfg := startComputeEnvtest(t)
	scheme := newKarmadaScheme()
	cl, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	deploymentCluster, err := cluster.New(rest.CopyConfig(cfg), func(o *cluster.Options) { o.Scheme = scheme })
	require.NoError(t, err)
	mgr, err := mcmanager.New(rest.CopyConfig(cfg),
		mcsingle.New(multicluster.ClusterName("single"), deploymentCluster),
		ctrl.Options{
			Scheme:                 scheme,
			Metrics:                metricsserver.Options{BindAddress: "0"},
			HealthProbeBindAddress: "0",
			Controller:             ctrlconfig.Controller{SkipNameValidation: new(true)},
		})
	require.NoError(t, err)
	require.NoError(t, (&WorkloadDeploymentReconciler{}).SetupWithManager(mgr))

	ctx, cancel := context.WithCancel(context.Background())
	var running sync.WaitGroup
	running.Go(func() { assert.NoError(t, deploymentCluster.Start(ctx)) })
	running.Go(func() { assert.NoError(t, mgr.Start(ctx)) })
	t.Cleanup(func() {
		cancel()
		running.Wait()
	})

	deployment := wdControllerTestDeployment(1)
	deployment.UID = ""
	deployment.Spec.WorkloadRef.UID = "workload-uid"
	deployment.Spec.Template.Spec.Runtime.Sandbox = &computev1alpha.SandboxRuntime{
		Containers: []computev1alpha.SandboxContainer{{Name: testContainerName, Image: "registry.test/app:1"}},
	}
	deployment.Spec.Template.Spec.NetworkInterfaces = []computev1alpha.InstanceNetworkInterface{{Network: networkingv1alpha.NetworkRef{Name: testDefaultPlacement}}}
	if err := cl.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: deployment.Namespace}}); !apierrors.IsAlreadyExists(err) {
		require.NoError(t, err)
	}
	require.NoError(t, cl.Create(ctx, deployment))

	var instances computev1alpha.InstanceList
	require.Eventually(t, func() bool {
		return cl.List(ctx, &instances, client.InNamespace(deployment.Namespace)) == nil && len(instances.Items) == 1
	}, 30*time.Second, 50*time.Millisecond, "no instance was created")
	key := client.ObjectKeyFromObject(&instances.Items[0])

	report := func(programmed metav1.ConditionStatus, mutate func(*computev1alpha.Instance)) {
		t.Helper()
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			var instance computev1alpha.Instance
			require.NoError(c, cl.Get(ctx, key, &instance))
			apimeta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{Type: computev1alpha.InstanceProgrammed, Status: programmed, Reason: "Test"})
			mutate(&instance)
			for i := range instance.Status.NetworkInterfaces {
				for j := range instance.Status.NetworkInterfaces[i].Conditions {
					instance.Status.NetworkInterfaces[i].Conditions[j].LastTransitionTime = metav1.Now()
				}
			}
			require.NoError(c, cl.Status().Update(ctx, &instance))
		}, 10*time.Second, 50*time.Millisecond)
	}
	reason := func() string {
		var current computev1alpha.WorkloadDeployment
		if cl.Get(ctx, client.ObjectKeyFromObject(deployment), &current) != nil {
			return ""
		}
		if cond := apimeta.FindStatusCondition(current.Status.Conditions, computev1alpha.WorkloadDeploymentAvailable); cond != nil {
			return cond.Reason
		}
		return ""
	}
	becomes := func(want string) {
		t.Helper()
		require.Eventually(t, func() bool { return reason() == want }, 15*time.Second, 50*time.Millisecond, "the deployment never reported %s", want)
	}
	const provisioning = computev1alpha.WorkloadDeploymentReasonInstancesProvisioning
	settlesOnProvisioning := func() {
		t.Helper()
		becomes(provisioning)
		require.Never(t, func() bool { return reason() != provisioning }, 2*time.Second, 100*time.Millisecond)
	}

	report(metav1.ConditionFalse, func(i *computev1alpha.Instance) {
		refuseNetwork(i, networkingv1alpha.NetworkInterfaceClaimReasonNetworkNotAvailableInLocation)
	})
	settlesOnProvisioning()
	report(metav1.ConditionFalse, func(i *computev1alpha.Instance) {
		refuseNetwork(i, networkingv1alpha.NetworkInterfaceClaimReasonAddressFamilyNotCarried)
	})
	becomes(reasonNetworkFailedToCreate)

	report(metav1.ConditionTrue, func(i *computev1alpha.Instance) {
		setNotReady(i, computev1alpha.InstanceReadyReasonProvisioning, msgStarting)
	})
	settlesOnProvisioning()
	report(metav1.ConditionTrue, func(i *computev1alpha.Instance) {
		setNotReady(i, computev1alpha.InstanceReadyReasonInstanceCrashing, "exited with code 1")
	})
	becomes(computev1alpha.InstanceReadyReasonInstanceCrashing)
}
