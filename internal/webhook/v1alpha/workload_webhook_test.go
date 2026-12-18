// SPDX-License-Identifier: AGPL-3.0-only

package webhook

import (
	"context"
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"
	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	computev1alpha "go.datum.net/compute/api/v1alpha"
	"go.datum.net/compute/internal/features"
	computewebhook "go.datum.net/compute/internal/webhook"
	"go.datum.net/compute/pkg/instancetype"
	"go.datum.net/compute/pkg/instancetypecatalog"
	"go.datum.net/compute/pkg/runtimeclass"
)

// These class names are invented rather than the ones the platform ships. A
// test using the shipped names could not distinguish a catalog lookup from a
// compiled-in fallback.
const (
	testClassAzurite = "azurite"
	testClassBasalt  = "basalt"
	testClassCitrine = "citrine"

	// Instance type names follow the same rule as the class names above: they
	// are invented so a test cannot pass by tripping over a compiled-in
	// fallback.
	testTypeAzurite = "azurite"
	testTypeBasalt  = "basalt"

	// The capabilities these tests default and grant with.
	testCapChown          = "CHOWN"
	testCapNetBindService = "NET_BIND_SERVICE"
	testCapSetgid         = "SETGID"
)

// testDefaultPlacement is the placement name the Workload controller writes
// when a customer names none.
const testDefaultPlacement = "default"

func runtimeClass(name string, isDefault bool) computev1alpha.RuntimeClass {
	return computev1alpha.RuntimeClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       computev1alpha.RuntimeClassSpec{Default: isDefault},
	}
}

// instanceType builds a catalog entry for the named type at the given lifecycle
// phase, optionally naming a replacement the phase points at.
func instanceType(name string, phase computev1alpha.InstanceTypeLifecyclePhase, replacement string) computev1alpha.InstanceType {
	return computev1alpha.InstanceType{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: computev1alpha.InstanceTypeSpec{
			Resources: computev1alpha.InstanceTypeResources{
				CPU:    resource.MustParse("1000m"),
				Memory: resource.MustParse("1Gi"),
			},
			Lifecycle: computev1alpha.InstanceTypeLifecycle{
				Phase:                   phase,
				ReplacementInstanceType: replacement,
			},
		},
	}
}

// TestWorkloadWebhookDefaultGateOff checks that defaulting leaves the class
// field as the customer wrote it and never reads the catalog. The webhook has
// no manager here, so a catalog read would panic.
func TestWorkloadWebhookDefaultGateOff(t *testing.T) {
	cases := map[string]struct {
		class string
	}{
		"unset stays unset":              {},
		"an explicit class is untouched": {class: testClassAzurite},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.RuntimeClasses, false)

			workload := &computev1alpha.Workload{}
			workload.Spec.Template.Spec.Runtime.Class = tc.class

			if err := (&workloadWebhook{}).Default(context.Background(), workload); err != nil {
				t.Fatalf("Default: %v", err)
			}

			if got := workload.Spec.Template.Spec.Runtime.Class; got != tc.class {
				t.Errorf("runtime class = %q, want %q", got, tc.class)
			}
		})
	}
}

// TestWorkloadWebhookDefaultMigratesCityCodes covers the shim for manifests
// and stored objects written before placement moved to locations: a placement
// that only names city codes is stored as the equivalent selector.
func TestWorkloadWebhookDefaultMigratesCityCodes(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.RuntimeClasses, false)

	workload := &computev1alpha.Workload{}
	workload.Spec.Placements = []computev1alpha.WorkloadPlacement{{Name: testDefaultPlacement, CityCodes: []string{"DFW"}}}

	if err := (&workloadWebhook{}).Default(context.Background(), workload); err != nil {
		t.Fatalf("Default: %v", err)
	}

	placement := workload.Spec.Placements[0]
	if placement.CityCodes != nil {
		t.Errorf("cityCodes = %v, want cleared", placement.CityCodes)
	}
	if placement.LocationSelector == nil || placement.LocationSelector.MatchLabels["topology.datum.net/city-code"] != "DFW" {
		t.Errorf("locationSelector = %v, want a city-code selector for DFW", placement.LocationSelector)
	}
}

// TestDefaultRuntimeClass covers which class a workload that selected none
// records. The catalog's default marker decides it, and a catalog with no
// default leaves the field empty for validation to reject.
func TestDefaultRuntimeClass(t *testing.T) {
	cases := map[string]struct {
		class   string
		catalog runtimeclass.Catalog
		want    string
	}{
		"the class the catalog marks default is stamped": {
			catalog: runtimeclass.Catalog{
				runtimeClass(testClassAzurite, false),
				runtimeClass(testClassBasalt, true),
			},
			want: testClassBasalt,
		},
		"an explicit selection is never overwritten": {
			class: testClassBasalt,
			catalog: runtimeclass.Catalog{
				runtimeClass(testClassAzurite, true),
			},
			want: testClassBasalt,
		},
		"a catalog marking no default stamps nothing": {
			catalog: runtimeclass.Catalog{
				runtimeClass(testClassAzurite, false),
				runtimeClass(testClassBasalt, false),
			},
			want: "",
		},
		"an ambiguous default is not guessed at": {
			catalog: runtimeclass.Catalog{
				runtimeClass(testClassCitrine, true),
				runtimeClass(testClassBasalt, true),
			},
			want: "",
		},
		"a catalog with nothing to offer stamps nothing": {
			want: "",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			workload := &computev1alpha.Workload{}
			workload.Spec.Template.Spec.Runtime.Class = tc.class

			defaultRuntimeClass(workload, tc.catalog)

			if got := workload.Spec.Template.Spec.Runtime.Class; got != tc.want {
				t.Errorf("runtime class = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestRuntimeClassCatalogUnreachable checks that a catalog the webhook cannot
// read rejects the request. Admitting the workload instead would store a class
// selection no provider has agreed to run.
func TestRuntimeClassCatalogUnreachable(t *testing.T) {
	scheme := k8sruntime.NewScheme()
	if err := computev1alpha.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	unreachable := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return errors.New("catalog unavailable")
			},
		}).
		Build()

	if _, err := runtimeClassCatalog(context.Background(), unreachable); err == nil {
		t.Fatal("expected an unreadable catalog to fail the request")
	}

	empty := fake.NewClientBuilder().WithScheme(scheme).Build()
	catalog, err := runtimeClassCatalog(context.Background(), empty)
	if err != nil {
		t.Fatalf("reading an empty catalog: %v", err)
	}
	if len(catalog) != 0 {
		t.Errorf("catalog = %v, want nothing published", catalog.Names())
	}
}

// securityClass builds a catalog entry publishing a default security context,
// so a test can state the class contract a container is defaulted from. The
// entry is always the basalt fixture, so the class need not be named.
func securityClass(defaults *computev1alpha.RuntimeClassSecurityContext) computev1alpha.RuntimeClass {
	class := runtimeClass(testClassBasalt, true)
	class.Spec.Capabilities.Features = []computev1alpha.RuntimeClassFeature{
		computev1alpha.RuntimeClassFeatureSandboxRuntime,
		computev1alpha.RuntimeClassFeatureContainerCapabilities,
	}
	class.Spec.Capabilities.GrantableCapabilities = []computev1alpha.Capability{testCapChown, testCapNetBindService, testCapSetgid}
	class.Spec.DefaultSecurityContext = defaults
	return class
}

// sandboxWorkload builds a workload with one sandbox container carrying the
// security context a customer stated.
func sandboxWorkload(class string, stated *computev1alpha.SandboxSecurityContext) *computev1alpha.Workload {
	workload := &computev1alpha.Workload{}
	workload.Spec.Template.Spec.Runtime.Class = class
	workload.Spec.Template.Spec.Runtime.Sandbox = &computev1alpha.SandboxRuntime{
		Containers: []computev1alpha.SandboxContainer{{
			Name:            "api",
			Image:           "ghcr.io/acme/api:1.4.2",
			SecurityContext: stated,
		}},
	}
	return workload
}

func boolPtr(value bool) *bool { return &value }

// TestDefaultSecurityContext covers what a customer reads back on their own
// workload. A container that states nothing records the class's published
// default, and a container that states something keeps exactly what it stated,
// because merging a class default into a customer's statement would put back
// the invisible configuration this replaces.
func TestDefaultSecurityContext(t *testing.T) {
	classDefaults := &computev1alpha.RuntimeClassSecurityContext{
		Capabilities: &computev1alpha.RuntimeClassDefaultCapabilities{
			Add: []computev1alpha.Capability{testCapSetgid, testCapChown},
		},
		AllowPrivilegeEscalation: boolPtr(true),
		SeccompProfile: &computev1alpha.SandboxSeccompProfile{
			Type: computev1alpha.SeccompProfileTypeRuntimeDefault,
		},
	}

	cases := map[string]struct {
		catalog runtimeclass.Catalog
		class   string
		stated  *computev1alpha.SandboxSecurityContext
		want    *computev1alpha.SandboxSecurityContext
	}{
		"a container stating nothing records the published default": {
			catalog: runtimeclass.Catalog{securityClass(classDefaults)},
			class:   testClassBasalt,
			want: &computev1alpha.SandboxSecurityContext{
				Capabilities: &computev1alpha.SandboxCapabilities{
					Drop: []computev1alpha.Capability{computev1alpha.CapabilityAll},
					Add:  []computev1alpha.Capability{testCapChown, testCapSetgid},
				},
				AllowPrivilegeEscalation: boolPtr(true),
				SeccompProfile: &computev1alpha.SandboxSeccompProfile{
					Type: computev1alpha.SeccompProfileTypeRuntimeDefault,
				},
			},
		},
		"stated capabilities are kept, never merged, and still record the floor": {
			catalog: runtimeclass.Catalog{securityClass(classDefaults)},
			class:   testClassBasalt,
			stated: &computev1alpha.SandboxSecurityContext{
				Capabilities: &computev1alpha.SandboxCapabilities{
					Add: []computev1alpha.Capability{testCapNetBindService},
				},
			},
			want: &computev1alpha.SandboxSecurityContext{
				Capabilities: &computev1alpha.SandboxCapabilities{
					Add:  []computev1alpha.Capability{testCapNetBindService},
					Drop: []computev1alpha.Capability{computev1alpha.CapabilityAll},
				},
				AllowPrivilegeEscalation: boolPtr(true),
				SeccompProfile: &computev1alpha.SandboxSeccompProfile{
					Type: computev1alpha.SeccompProfileTypeRuntimeDefault,
				},
			},
		},
		"an empty capability set states nothing and takes the default": {
			catalog: runtimeclass.Catalog{securityClass(classDefaults)},
			class:   testClassBasalt,
			stated: &computev1alpha.SandboxSecurityContext{
				Capabilities: &computev1alpha.SandboxCapabilities{},
			},
			want: &computev1alpha.SandboxSecurityContext{
				Capabilities: &computev1alpha.SandboxCapabilities{
					Drop: []computev1alpha.Capability{computev1alpha.CapabilityAll},
					Add:  []computev1alpha.Capability{testCapChown, testCapSetgid},
				},
				AllowPrivilegeEscalation: boolPtr(true),
				SeccompProfile: &computev1alpha.SandboxSeccompProfile{
					Type: computev1alpha.SeccompProfileTypeRuntimeDefault,
				},
			},
		},
		"dropping ALL is a statement and receives no default grant": {
			catalog: runtimeclass.Catalog{securityClass(classDefaults)},
			class:   testClassBasalt,
			stated: &computev1alpha.SandboxSecurityContext{
				Capabilities: &computev1alpha.SandboxCapabilities{
					Drop: []computev1alpha.Capability{computev1alpha.CapabilityAll},
				},
			},
			want: &computev1alpha.SandboxSecurityContext{
				Capabilities: &computev1alpha.SandboxCapabilities{
					Drop: []computev1alpha.Capability{computev1alpha.CapabilityAll},
				},
				AllowPrivilegeEscalation: boolPtr(true),
				SeccompProfile: &computev1alpha.SandboxSeccompProfile{
					Type: computev1alpha.SeccompProfileTypeRuntimeDefault,
				},
			},
		},
		"a stated seccomp profile and escalation survive defaulting": {
			catalog: runtimeclass.Catalog{securityClass(classDefaults)},
			class:   testClassBasalt,
			stated: &computev1alpha.SandboxSecurityContext{
				AllowPrivilegeEscalation: boolPtr(false),
				SeccompProfile: &computev1alpha.SandboxSeccompProfile{
					Type: computev1alpha.SeccompProfileTypeUnconfined,
				},
			},
			want: &computev1alpha.SandboxSecurityContext{
				Capabilities: &computev1alpha.SandboxCapabilities{
					Drop: []computev1alpha.Capability{computev1alpha.CapabilityAll},
					Add:  []computev1alpha.Capability{testCapChown, testCapSetgid},
				},
				AllowPrivilegeEscalation: boolPtr(false),
				SeccompProfile: &computev1alpha.SandboxSeccompProfile{
					Type: computev1alpha.SeccompProfileTypeUnconfined,
				},
			},
		},
		"a class publishing no default still records the capability floor": {
			catalog: runtimeclass.Catalog{securityClass(nil)},
			class:   testClassBasalt,
			want: &computev1alpha.SandboxSecurityContext{
				Capabilities: &computev1alpha.SandboxCapabilities{
					Drop: []computev1alpha.Capability{computev1alpha.CapabilityAll},
				},
			},
		},
		"a class the catalog does not offer changes nothing": {
			catalog: runtimeclass.Catalog{securityClass(classDefaults)},
			class:   testClassCitrine,
			want:    nil,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			workload := sandboxWorkload(tc.class, tc.stated)

			defaultSecurityContext(workload, tc.catalog)

			got := workload.Spec.Template.Spec.Runtime.Sandbox.Containers[0].SecurityContext
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("security context mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestDefaultSecurityContextIsIdempotent checks that re-admitting an unchanged
// workload stores an unchanged object. Defaulting runs on every update, and the
// stored security context takes part in the instance template hash, so a value
// that drifted on each pass would roll instances that nothing changed.
func TestDefaultSecurityContextIsIdempotent(t *testing.T) {
	catalog := runtimeclass.Catalog{securityClass(&computev1alpha.RuntimeClassSecurityContext{
		Capabilities: &computev1alpha.RuntimeClassDefaultCapabilities{
			Add: []computev1alpha.Capability{testCapSetgid, testCapChown},
		},
		AllowPrivilegeEscalation: boolPtr(false),
		SeccompProfile: &computev1alpha.SandboxSeccompProfile{
			Type: computev1alpha.SeccompProfileTypeRuntimeDefault,
		},
	})}

	workload := sandboxWorkload(testClassBasalt, nil)

	defaultSecurityContext(workload, catalog)
	once := workload.DeepCopy()

	defaultSecurityContext(workload, catalog)

	if diff := cmp.Diff(once, workload); diff != "" {
		t.Errorf("second defaulting changed the workload (-first +second):\n%s", diff)
	}
}

// TestDefaultStampsSecurityContextOnCreateOnly checks which admission
// operations write the class default. Defaulting runs on every update, so
// filling empty fields from the catalog on the way past would let an unrelated
// edit move a running container onto whatever the class publishes today, and
// would recreate its instances through the template hash.
func TestDefaultStampsSecurityContextOnCreateOnly(t *testing.T) {
	cases := map[string]struct {
		operation admissionv1.Operation
		inContext bool
		wantStamp bool
	}{
		"create stamps the published default":   {operation: admissionv1.Create, inContext: true, wantStamp: true},
		"update leaves a stored workload alone": {operation: admissionv1.Update, inContext: true},
		"an unknown operation stamps nothing":   {inContext: false},
		"a delete admission stamps nothing":     {operation: admissionv1.Delete, inContext: true},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.RuntimeClasses, true)

			class := securityClass(&computev1alpha.RuntimeClassSecurityContext{
				AllowPrivilegeEscalation: boolPtr(true),
			})
			ctx := context.Background()
			if tc.inContext {
				ctx = admission.NewContextWithRequest(ctx, admission.Request{
					AdmissionRequest: admissionv1.AdmissionRequest{Operation: tc.operation},
				})
			}

			// The catalog is supplied directly so the test exercises the
			// operation check rather than the cluster plumbing.
			workload := sandboxWorkload(testClassBasalt, nil)
			defaultFromCatalog(ctx, workload, runtimeclass.Catalog{class})

			got := workload.Spec.Template.Spec.Runtime.Sandbox.Containers[0].SecurityContext
			if tc.wantStamp {
				if got == nil || got.AllowPrivilegeEscalation == nil || !*got.AllowPrivilegeEscalation {
					t.Errorf("security context = %+v, want the class default stamped", got)
				}
				return
			}
			if got != nil {
				t.Errorf("security context = %+v, want nothing stamped", got)
			}
		})
	}
}

// TestDefaultInstanceTypeSelection covers the operator-configured instance
// type default, mirroring TestDefaultStampsSecurityContextOnCreateOnly's
// operation-guard table: the value is stamped only on a genuine Create, never
// overwrites an explicit choice, and a webhook configured with no default is
// a no-op.
func TestDefaultInstanceTypeSelection(t *testing.T) {
	cases := map[string]struct {
		operation    admissionv1.Operation
		inContext    bool
		configured   string
		selected     string
		wantSelected string
	}{
		"create stamps the configured default": {
			operation: admissionv1.Create, inContext: true,
			configured: instancetype.D1Standard2, wantSelected: instancetype.D1Standard2,
		},
		"update leaves a stored workload alone": {
			operation: admissionv1.Update, inContext: true,
			configured: instancetype.D1Standard2, wantSelected: "",
		},
		"an unknown operation stamps nothing": {
			inContext: false, configured: instancetype.D1Standard2, wantSelected: "",
		},
		"a delete admission stamps nothing": {
			operation: admissionv1.Delete, inContext: true,
			configured: instancetype.D1Standard2, wantSelected: "",
		},
		"an explicit selection is never overwritten": {
			operation: admissionv1.Create, inContext: true,
			configured: instancetype.D1Standard2, selected: "datumcloud-d2-standard-2",
			wantSelected: "datumcloud-d2-standard-2",
		},
		"no configured default is a no-op": {
			operation: admissionv1.Create, inContext: true,
			configured: "", wantSelected: "",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			if tc.inContext {
				ctx = admission.NewContextWithRequest(ctx, admission.Request{
					AdmissionRequest: admissionv1.AdmissionRequest{Operation: tc.operation},
				})
			}

			webhook := &workloadWebhook{instanceTypeDefault: tc.configured}
			workload := &computev1alpha.Workload{}
			workload.Spec.Template.Spec.Runtime.Resources.InstanceType = tc.selected

			webhook.defaultInstanceTypeSelection(ctx, workload)

			if got := workload.Spec.Template.Spec.Runtime.Resources.InstanceType; got != tc.wantSelected {
				t.Errorf("instanceType = %q, want %q", got, tc.wantSelected)
			}
		})
	}
}

// TestWorkloadInstanceTypeWarnings covers the admission warnings that accompany
// an accepted workload. Validation rejects before warnings are collected, so
// this table only exercises workloads that would be stored.
func TestWorkloadInstanceTypeWarnings(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.InstanceTypes, true)

	cases := map[string]struct {
		isCreate bool
		selected string
		catalog  instancetypecatalog.Catalog
		want     admission.Warnings
	}{
		"no catalog publishes nothing for a named type": {
			selected: testTypeAzurite,
			want:     nil,
		},
		"an empty selection warns on create before any catalog is published": {
			selected: "",
			isCreate: true,
			want: []string{
				warningNoInstanceTypeSelected,
			},
		},
		"a retired name finds the deprecated type that replaced it": {
			selected: instancetype.LegacyD1Standard2,
			catalog: instancetypecatalog.Catalog{
				instanceType(instancetype.D1Standard2, computev1alpha.InstanceTypePhaseDeprecated, testTypeAzurite),
			},
			want: []string{
				"InstanceType 'datumcloud/d1-standard-2' is deprecated; please migrate to 'azurite'.",
			},
		},
		"an active type publishes nothing": {
			selected: testTypeAzurite,
			catalog: instancetypecatalog.Catalog{
				instanceType(testTypeAzurite, computev1alpha.InstanceTypePhaseActive, ""),
			},
			want: nil,
		},
		"an unlisted type publishes nothing": {
			selected: "not-in-catalog",
			catalog: instancetypecatalog.Catalog{
				instanceType(testTypeAzurite, computev1alpha.InstanceTypePhaseActive, ""),
			},
			want: nil,
		},
		"a deprecated type warns with its replacement": {
			selected: testTypeBasalt,
			catalog: instancetypecatalog.Catalog{
				instanceType(testTypeBasalt, computev1alpha.InstanceTypePhaseDeprecated, testTypeAzurite),
			},
			want: []string{
				"InstanceType 'basalt' is deprecated; please migrate to 'azurite'.",
			},
		},
		"a deprecated type warns without a replacement": {
			selected: testTypeBasalt,
			catalog: instancetypecatalog.Catalog{
				instanceType(testTypeBasalt, computev1alpha.InstanceTypePhaseDeprecated, ""),
			},
			want: []string{
				"InstanceType 'basalt' is deprecated.",
			},
		},
		"an empty selection warns only on create": {
			selected: "",
			isCreate: true,
			catalog: instancetypecatalog.Catalog{
				instanceType(testTypeAzurite, computev1alpha.InstanceTypePhaseActive, ""),
			},
			want: []string{
				warningNoInstanceTypeSelected,
			},
		},
		"an empty selection is silent on update": {
			selected: "",
			catalog: instancetypecatalog.Catalog{
				instanceType(testTypeAzurite, computev1alpha.InstanceTypePhaseActive, ""),
			},
			want: nil,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			workload := &computev1alpha.Workload{}
			workload.Spec.Template.Spec.Runtime.Resources.InstanceType = tc.selected

			got := workloadInstanceTypeWarnings(tc.isCreate, workload, tc.catalog)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("warnings diff (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSupersededRuntimeClassWarnings(t *testing.T) {
	superseded := runtimeClass(testClassAzurite, false)
	superseded.Annotations = map[string]string{computev1alpha.RuntimeClassSupersededByAnnotation: testClassBasalt}
	catalog := runtimeclass.Catalog{superseded, runtimeClass(testClassBasalt, false)}

	cases := map[string]struct {
		class string
		want  admission.Warnings
	}{
		"a superseded class":         {class: testClassAzurite, want: admission.Warnings{`runtime class "azurite" is superseded by "basalt"; use "basalt" for new workloads`}},
		"a current class":            {class: testClassBasalt},
		"a class not in the catalog": {class: testClassCitrine},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			workload := &computev1alpha.Workload{}
			workload.Spec.Template.Spec.Runtime.Class = tc.class

			got := supersededRuntimeClassWarnings(workload, catalog)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("warnings diff (-want +got):\n%s", diff)
			}
		})
	}
}

// TestWorkloadInstanceTypeWarnings_GateOff verifies that nothing is announced
// while instance type selection is disabled, even for an omitted type on create
// or a type some stale catalog would call deprecated.
func TestWorkloadInstanceTypeWarnings_GateOff(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.InstanceTypes, false)

	catalog := instancetypecatalog.Catalog{
		instanceType(testTypeBasalt, computev1alpha.InstanceTypePhaseDeprecated, testTypeAzurite),
	}
	for _, selected := range []string{"", testTypeBasalt} {
		workload := &computev1alpha.Workload{}
		workload.Spec.Template.Spec.Runtime.Resources.InstanceType = selected
		if got := workloadInstanceTypeWarnings(true, workload, catalog); got != nil {
			t.Errorf("selected %q: want no warnings with the gate off, got %v", selected, got)
		}
	}
}

// TestInstanceTypeCatalogUnreachable covers the catalog read that feeds
// selection validation: an unreadable catalog fails the request, and an empty
// control plane publishes nothing.
func TestInstanceTypeCatalogUnreachable(t *testing.T) {
	scheme := k8sruntime.NewScheme()
	if err := computev1alpha.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	unreachable := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return errors.New("catalog unavailable")
			},
		}).
		Build()

	if _, err := instanceTypeCatalog(context.Background(), unreachable); err == nil {
		t.Fatal("expected an unreadable catalog to fail the request")
	}

	empty := fake.NewClientBuilder().WithScheme(scheme).Build()
	catalog, err := instanceTypeCatalog(context.Background(), empty)
	if err != nil {
		t.Fatalf("reading an empty catalog: %v", err)
	}
	if len(catalog) != 0 {
		t.Errorf("catalog = %v, want nothing published", catalog.Names())
	}
}

type unengagedManager struct {
	mcmanager.Manager
}

func (unengagedManager) GetCluster(context.Context, multicluster.ClusterName) (cluster.Cluster, error) {
	return nil, errors.New(`consumer project "project-a" not engaged: cluster not found`)
}

func TestWorkloadClusterClientBeforeProjectEngagement(t *testing.T) {
	scheme := k8sruntime.NewScheme()
	if err := computev1alpha.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	readers, err := computewebhook.NewProjectReaders(&rest.Config{Host: "https://milo.example"}, "provider", scheme)
	if err != nil {
		t.Fatalf("NewProjectReaders: %v", err)
	}

	hook := &workloadWebhook{mgr: unengagedManager{}, readers: readers}
	ctx := computewebhook.WithClusterName(context.Background(), "project-a")
	projectClient, err := hook.clusterClient(ctx)
	if err != nil {
		t.Fatalf("clusterClient before project engagement: %v", err)
	}
	if projectClient == nil {
		t.Fatal("clusterClient returned no client")
	}
}
