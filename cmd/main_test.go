// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/yaml"

	locationsv1alpha1 "go.miloapis.com/locations/api/v1alpha1"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
	multiclusterproviders "go.miloapis.com/milo/pkg/multicluster-runtime"

	"go.datum.net/compute/internal/config"
	"go.datum.net/compute/internal/locations"
)

func TestInternalDNSProjectLookupScheme(t *testing.T) {
	gvk, err := apiutil.GVKForObject(&resourcemanagerv1alpha1.Project{}, scheme)
	require.NoError(t, err)
	assert.Equal(t, resourcemanagerv1alpha1.GroupVersion.WithKind("Project"), gvk)
}

func TestInternalDNSObservationSourcesRequireExplicitCredentials(t *testing.T) {
	_, err := internalDNSObservationSources(config.InternalDNSConfig{})
	require.Error(t, err)
	_, err = internalDNSObservationSources(config.InternalDNSConfig{
		ObservationSources: []config.InternalDNSObservationSource{{Location: "dfw"}},
	})
	require.Error(t, err)
	path := filepath.Join(t.TempDir(), "edge.kubeconfig")
	require.NoError(t, os.WriteFile(path, []byte(`apiVersion: v1
kind: Config
clusters:
  - name: edge
    cluster:
      server: https://127.0.0.1:6443
contexts:
  - name: edge
    context:
      cluster: edge
current-context: edge
`), 0o600))
	source := config.InternalDNSObservationSource{Location: "dfw", KubeconfigPath: path}
	sources, err := internalDNSObservationSources(config.InternalDNSConfig{
		ObservationSources: []config.InternalDNSObservationSource{source},
	})
	require.NoError(t, err)
	require.NotNil(t, sources["dfw"].Reader)
	_, err = internalDNSObservationSources(config.InternalDNSConfig{
		ObservationSources: []config.InternalDNSObservationSource{source, source},
	})
	require.Error(t, err)
}

// TestComputeWatchProviderClaims is the #171 guard: quota enforcement (and thus
// the ResourceClaim watch) is wired only in Milo mode. Single/cluster mode must
// stay false, so the manager never engages a ResourceClaim watch against a cell
// that has no quota CRD.
func TestComputeWatchProviderClaims(t *testing.T) {
	assert.True(t, computeWatchProviderClaims(multiclusterproviders.ProviderMilo),
		"milo mode wires the ResourceClaim watch")
	assert.False(t, computeWatchProviderClaims(multiclusterproviders.ProviderSingle),
		"single mode must not wire the watch (#171)")
	assert.False(t, computeWatchProviderClaims(multiclusterproviders.ProviderKind),
		"non-milo modes disable quota")
}

// TestLoadServerConfig_LocationSource covers the startup guard: a config that
// names an unknown location source fails to load rather than surfacing later
// on every reconcile.
func TestLoadServerConfig_LocationSource(t *testing.T) {
	write := func(t *testing.T, body string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.yaml")
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		return path
	}

	const header = `apiVersion: apiserver.config.datumapis.com/v1alpha1
kind: WorkloadOperator
metricsServer:
  bindAddress: "0"
`

	cfg, err := loadServerConfig(write(t, header))
	require.NoError(t, err)
	assert.Equal(t, locations.SourceLocations, cfg.LocationSource)

	cfg, err = loadServerConfig(write(t, header+"locationSource: Locations\n"))
	require.NoError(t, err)
	assert.Equal(t, locations.SourceLocations, cfg.LocationSource)

	_, err = loadServerConfig(write(t, header+"locationSource: Nonsense\n"))
	require.Error(t, err)

	_, err = loadServerConfig(write(t, header+"locationSource: NetworkServices\n"))
	require.Error(t, err, "network-services-operator no longer serves ServingLocations")
}

// TestSchemeResolvesLocationKinds is the runtime half of the typed locations
// dependency: compiling against the types says nothing about whether a client
// can resolve them. A kind missing here fails every list at runtime with "no
// kind is registered", not at build time.
func TestSchemeResolvesLocationKinds(t *testing.T) {
	for _, object := range []client.Object{
		&locationsv1alpha1.Location{},
		&locationsv1alpha1.ServingLocation{},
	} {
		gvk, err := apiutil.GVKForObject(object, scheme)
		require.NoErrorf(t, err, "%T must be registered on the manager scheme", object)
		assert.NotEmpty(t, gvk.Kind)
	}
}

// TestServingLocationObjectIsRegistered pins the watch the deployment
// reconciler installs: the object it watches has to be resolvable on the
// manager scheme.
func TestServingLocationObjectIsRegistered(t *testing.T) {
	for _, source := range []locations.Source{"", locations.SourceLocations} {
		object, err := locations.ServingLocationObject(source)
		require.NoError(t, err)

		_, err = apiutil.GVKForObject(object, scheme)
		require.NoErrorf(t, err, "the watch object for source %q must be registered", source)
	}
}

// TestControllerRoleGrantsPlacementLocationWatches is the RBAC half of the
// locations dependency, and the regression guard for the watch the workload
// reconciler installs on a project's placement locations.
//
// A watch the shipped ClusterRole does not permit is worse than a missing
// feature. The informer retries the rejected list forever, that control plane's
// cache never syncs, and controller-runtime blocks every controller on the
// manager from starting — the workload reconciler, the referenced-data
// reconciler and the deployment federator all stall, so nothing is federated,
// no finalizer is written, and the pod stays Ready while reconciling nothing
// until cluster engagement times out and it restarts into the same state.
func TestControllerRoleGrantsPlacementLocationWatches(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "config", "components", "controller_rbac", "role.yaml"))
	require.NoError(t, err)

	var role rbacv1.ClusterRole
	require.NoError(t, yaml.Unmarshal(body, &role))

	// granted reports whether the role permits the verb on the resource, taking
	// the wildcards RBAC honours into account.
	granted := func(group, resource, verb string) bool {
		matches := func(values []string, want string) bool {
			return slices.Contains(values, want) || slices.Contains(values, rbacv1.ResourceAll)
		}
		for _, rule := range role.Rules {
			if len(rule.ResourceNames) > 0 {
				continue
			}
			if matches(rule.APIGroups, group) && matches(rule.Resources, resource) && matches(rule.Verbs, verb) {
				return true
			}
		}
		return false
	}

	// The kinds compute watches or lists, named as the API server names them
	// in an RBAC rule.
	for _, resource := range []struct{ group, name string }{
		{"locations.miloapis.com", "locations"},
		{"locations.miloapis.com", "servinglocations"},
		{"services.miloapis.com", "serviceavailabilities"},
	} {
		for _, verb := range []string{"get", "list", "watch"} {
			assert.Truef(t, granted(resource.group, resource.name, verb),
				"the controller ClusterRole must grant %q on %s.%s: a watch it cannot list wedges the manager",
				verb, resource.name, resource.group)
		}
	}
}

// A kubeconfig cannot carry a request limit, so the hub client would otherwise
// run at client-go's 5 requests a second for each resource type.
func TestLoadFederationRestConfigSetsTheRequestLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.kubeconfig")
	require.NoError(t, os.WriteFile(path, []byte(`apiVersion: v1
kind: Config
current-context: first
clusters:
- name: first
  cluster: {server: https://first.example.test}
- name: second
  cluster: {server: https://second.example.test}
contexts:
- name: first
  context: {cluster: first, user: hub}
- name: second
  context: {cluster: second, user: hub}
users:
- name: hub
  user: {token: test}
`), 0o600))

	cfg, err := loadFederationRestConfig(path, "second", 50, 100)

	require.NoError(t, err)
	assert.Equal(t, "https://second.example.test", cfg.Host)
	assert.InDelta(t, 50, cfg.QPS, 0.001)
	assert.Equal(t, 100, cfg.Burst)
}

// Cells are many and share one hub, so each asks for less than the single
// elected management process does.
func TestFederationRequestLimitDependsOnTheRole(t *testing.T) {
	for _, tc := range []struct {
		name       string
		qps        float64
		burst      int
		management bool
		wantQPS    float64
		wantBurst  int
	}{
		{name: "management", management: true, wantQPS: 50, wantBurst: 100},
		{name: "cell", wantQPS: 20, wantBurst: 40},
		{name: "explicit", qps: 7, burst: 9, management: true, wantQPS: 7, wantBurst: 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			qps, burst := federationRequestLimit(tc.qps, tc.burst, tc.management)

			assert.InDelta(t, tc.wantQPS, qps, 0.001)
			assert.Equal(t, tc.wantBurst, burst)
		})
	}
}
