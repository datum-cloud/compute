// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"encoding/json"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"
	mcsingle "sigs.k8s.io/multicluster-runtime/providers/single"
)

// The federator and the referenced data controller delete objects that several
// deployments share, so a second worker could remove one that another has just
// started using. Neither may pick up a worker count set for the whole manager.
func TestSharedObjectControllersRunOneWorker(t *testing.T) {
	cfg := startComputeEnvtest(t)
	scheme := newKarmadaScheme()

	deploymentCluster, err := cluster.New(rest.CopyConfig(cfg), func(o *cluster.Options) { o.Scheme = scheme })
	require.NoError(t, err)

	var mu sync.Mutex
	workers := map[string]int{}
	logger := funcr.NewJSON(func(line string) {
		var entry struct {
			Controller  string `json:"controller"`
			WorkerCount int    `json:"worker count"`
		}
		if json.Unmarshal([]byte(line), &entry) != nil || entry.WorkerCount == 0 {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		workers[entry.Controller] = entry.WorkerCount
	}, funcr.Options{})
	started := func() map[string]int {
		mu.Lock()
		defer mu.Unlock()
		return maps.Clone(workers)
	}

	mgr, err := mcmanager.New(rest.CopyConfig(cfg),
		mcsingle.New(multicluster.ClusterName("single"), deploymentCluster),
		ctrl.Options{
			Scheme:                 scheme,
			Logger:                 logger,
			Metrics:                metricsserver.Options{BindAddress: "0"},
			HealthProbeBindAddress: "0",
			Controller:             ctrlconfig.Controller{MaxConcurrentReconciles: 8, SkipNameValidation: new(true)},
		})
	require.NoError(t, err)

	federator := &WorkloadDeploymentFederator{FederationClient: newKarmadaFakeClient()}
	require.NoError(t, federator.SetupWithManager(mgr))
	require.NoError(t, (&ReferencedDataController{}).SetupWithManager(mgr, ReferencedDataControllerOptions{}))

	ctx, cancel := context.WithCancel(context.Background())
	var running sync.WaitGroup
	running.Go(func() { assert.NoError(t, deploymentCluster.Start(ctx)) })
	running.Go(func() { assert.NoError(t, mgr.Start(ctx)) })
	// Registered after the envtest cleanup, so both stop before the server does.
	t.Cleanup(func() {
		cancel()
		running.Wait()
	})

	require.Eventually(t, func() bool { return len(started()) == 2 }, 30*time.Second, 50*time.Millisecond,
		"controllers never started")
	assert.Equal(t, map[string]int{"workload-deployment-federator": 1, "referenced-data": 1}, started())
}
