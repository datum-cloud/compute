// SPDX-License-Identifier: AGPL-3.0-only

package validation

import (
	"context"
	"strings"
	"testing"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	computev1alpha "go.datum.net/compute/api/v1alpha"
	"go.datum.net/compute/internal/features"
	"go.datum.net/compute/pkg/instancetype"
	"go.datum.net/compute/pkg/instancetypecatalog"
	"go.datum.net/compute/pkg/runtimeclass"
)

// The fixtures follow the customer case that motivated per-container limits: a
// video project instance of five containers on a 16 CPU / 32Gi type, where the
// helpers are capped so media keeps the rest.
const (
	testVideoInstanceType = "datumcloud-video-project-cl5ft-16"

	// testClassLimits serves per-container limits, as the general-purpose
	// tier does.
	testClassLimits = "dolomite"

	// testClassNoLimits does not, as the unikernel tier does not.
	testClassNoLimits = "eclogite"
)

const (
	testMedia    = "media"
	testStudio   = "studio"
	testMoqRelay = "moq-relay"
	testSrtRelay = "srt-relay"
	testRouter   = "router"
)

var videoContainerNames = []string{testMedia, testStudio, testMoqRelay, testSrtRelay, testRouter}

func videoInstanceTypes() instancetypecatalog.Catalog {
	return instancetypecatalog.Catalog{{
		ObjectMeta: metav1.ObjectMeta{Name: testVideoInstanceType},
		Spec: computev1alpha.InstanceTypeSpec{
			Resources: computev1alpha.InstanceTypeResources{
				CPU:    resource.MustParse("16"),
				Memory: resource.MustParse("32Gi"),
			},
			Lifecycle: computev1alpha.InstanceTypeLifecycle{Phase: computev1alpha.InstanceTypePhaseActive},
		},
	}}
}

func limitsRuntimeClasses() runtimeclass.Catalog {
	return runtimeclass.Catalog{
		makeRuntimeClass(testClassLimits, withDefault, withFeatures(
			computev1alpha.RuntimeClassFeatureSandboxRuntime,
			computev1alpha.RuntimeClassFeatureContainerResourceLimits,
		)),
		makeRuntimeClass(testClassNoLimits, withFeatures(
			computev1alpha.RuntimeClassFeatureSandboxRuntime,
		)),
	}
}

// limits builds a container's resources from alternating name/quantity pairs.
func limits(pairs ...string) *computev1alpha.ContainerResourceRequirements {
	list := corev1.ResourceList{}
	for i := 0; i < len(pairs); i += 2 {
		list[corev1.ResourceName(pairs[i])] = resource.MustParse(pairs[i+1])
	}
	return &computev1alpha.ContainerResourceRequirements{Limits: list}
}

// videoSpec builds the five-container instance with resources keyed by
// container name. A container missing from the map sets no resources.
func videoSpec(instanceType, class string, resources map[string]*computev1alpha.ContainerResourceRequirements) computev1alpha.InstanceSpec {
	containers := make([]computev1alpha.SandboxContainer, 0, len(videoContainerNames))
	for _, name := range videoContainerNames {
		containers = append(containers, computev1alpha.SandboxContainer{
			Name:      name,
			Image:     "ghcr.io/acme/" + name + ":1.0.0",
			Resources: resources[name],
		})
	}
	return computev1alpha.InstanceSpec{
		Runtime: computev1alpha.InstanceRuntimeSpec{
			Class:     class,
			Resources: computev1alpha.InstanceRuntimeResources{InstanceType: instanceType},
			Sandbox:   &computev1alpha.SandboxRuntime{Containers: containers},
		},
	}
}

// cappedHelpers caps every helper at 500m and 512Mi and leaves media uncapped.
func cappedHelpers() map[string]*computev1alpha.ContainerResourceRequirements {
	return map[string]*computev1alpha.ContainerResourceRequirements{
		testStudio:   limits("cpu", "500m", "memory", "512Mi"),
		testMoqRelay: limits("cpu", "500m", "memory", "512Mi"),
		testSrtRelay: limits("cpu", "500m", "memory", "512Mi"),
		testRouter:   limits("cpu", "500m", "memory", "512Mi"),
	}
}

func containerPath(root *field.Path, index int) *field.Path {
	return root.Child("runtime", "sandbox", "containers").Index(index).Child("resources")
}

// TestValidateContainerResources covers the rules that apply to container
// resources wherever the workload is admitted, with or without a catalog.
func TestValidateContainerResources(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.InstanceTypes, true)
	root := field.NewPath("spec", "template", "spec")

	for name, tc := range map[string]struct {
		resources      map[string]*computev1alpha.ContainerResourceRequirements
		expectedErrors field.ErrorList
	}{
		"no container sets resources": {},
		"helpers capped and media uncapped": {
			resources: cappedHelpers(),
		},
		"memory only on one container": {
			resources: map[string]*computev1alpha.ContainerResourceRequirements{
				testRouter: limits("memory", "256Mi"),
			},
		},
		"the smallest limits a runtime can apply": {
			resources: map[string]*computev1alpha.ContainerResourceRequirements{
				testRouter: limits("cpu", "1m", "memory", "1Mi"),
			},
		},
		"requests are refused": {
			resources: map[string]*computev1alpha.ContainerResourceRequirements{
				testStudio: {Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")}},
			},
			expectedErrors: field.ErrorList{
				field.Forbidden(containerPath(root, 1).Child("requests"), ""),
			},
		},
		"an unsupported resource is refused": {
			resources: map[string]*computev1alpha.ContainerResourceRequirements{
				testMedia: limits("nvidia.com/gpu", "1"),
			},
			expectedErrors: field.ErrorList{
				field.NotSupported(containerPath(root, 0).Child("limits").Key("nvidia.com/gpu"), "", []string{}),
			},
		},
		"zero cpu is refused": {
			resources: map[string]*computev1alpha.ContainerResourceRequirements{
				testRouter: limits("cpu", "0"),
			},
			expectedErrors: field.ErrorList{
				field.Invalid(containerPath(root, 4).Child("limits").Key("cpu"), "", ""),
			},
		},
		"negative memory is refused": {
			resources: map[string]*computev1alpha.ContainerResourceRequirements{
				testRouter: limits("memory", "-512Mi"),
			},
			expectedErrors: field.ErrorList{
				field.Invalid(containerPath(root, 4).Child("limits").Key("memory"), "", ""),
			},
		},
		"memory below 1Mi is refused": {
			resources: map[string]*computev1alpha.ContainerResourceRequirements{
				testRouter: limits("memory", "512Ki"),
			},
			expectedErrors: field.ErrorList{
				field.Invalid(containerPath(root, 4).Child("limits").Key("memory"), "", ""),
			},
		},
		"cpu below 1m is refused": {
			resources: map[string]*computev1alpha.ContainerResourceRequirements{
				testRouter: limits("cpu", "100u"),
			},
			expectedErrors: field.ErrorList{
				field.Invalid(containerPath(root, 4).Child("limits").Key("cpu"), "", ""),
			},
		},
		"memory limits summing past the instance type are refused": {
			resources: map[string]*computev1alpha.ContainerResourceRequirements{
				testMedia:    limits("memory", "24Gi"),
				testStudio:   limits("memory", "4Gi"),
				testMoqRelay: limits("memory", "2Gi"),
				testSrtRelay: limits("memory", "1536Mi"),
				testRouter:   limits("memory", "1Gi"),
			},
			expectedErrors: field.ErrorList{
				field.Invalid(containerPath(root, 4).Child("limits").Key("memory"), "", ""),
			},
		},
		"cpu limits summing past the instance type are refused": {
			resources: map[string]*computev1alpha.ContainerResourceRequirements{
				testMedia:    limits("cpu", "15"),
				testStudio:   limits("cpu", "500m"),
				testMoqRelay: limits("cpu", "500m"),
				testSrtRelay: limits("cpu", "500m"),
			},
			expectedErrors: field.ErrorList{
				field.Invalid(containerPath(root, 3).Child("limits").Key("cpu"), "", ""),
			},
		},
		"limits that use the whole instance type are allowed": {
			resources: map[string]*computev1alpha.ContainerResourceRequirements{
				testMedia:  limits("cpu", "15500m", "memory", "31Gi"),
				testRouter: limits("cpu", "500m", "memory", "1Gi"),
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			spec := videoSpec(testVideoInstanceType, testClassLimits, tc.resources)
			opts := WorkloadValidationOptions{InstanceTypes: videoInstanceTypes()}

			errs := validateInstanceRuntimeSpec(spec.Runtime, nil, root.Child("runtime"))
			errs = append(errs, validateContainerLimitsWithinInstanceType(spec, root, opts)...)
			cmpErrs(t, tc.expectedErrors, errs)
		})
	}
}

// TestContainerLimitOverBudgetMessage pins the customer-facing text: it must
// name the container and say how much of the instance type is left for it.
func TestContainerLimitOverBudgetMessage(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.InstanceTypes, true)
	root := field.NewPath("spec", "template", "spec")

	spec := videoSpec(testVideoInstanceType, testClassLimits, map[string]*computev1alpha.ContainerResourceRequirements{
		testMedia:    limits("memory", "24Gi"),
		testStudio:   limits("memory", "4Gi"),
		testMoqRelay: limits("memory", "2Gi"),
		testSrtRelay: limits("memory", "1536Mi"),
		testRouter:   limits("memory", "1Gi"),
	})
	errs := validateContainerLimitsWithinInstanceType(spec, root, WorkloadValidationOptions{InstanceTypes: videoInstanceTypes()})
	if len(errs) != 1 {
		t.Fatalf("expected one error, got %v", errs)
	}
	for _, want := range []string{`container "router"`, "1Gi of memory", testVideoInstanceType, "32Gi", "only 512Mi"} {
		if !strings.Contains(errs[0].Detail, want) {
			t.Errorf("message %q does not mention %q", errs[0].Detail, want)
		}
	}
}

// TestContainerLimitOverBudgetMessageFirstContainer verifies a single
// container over the type is not told about containers before it.
func TestContainerLimitOverBudgetMessageFirstContainer(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.InstanceTypes, true)
	root := field.NewPath("spec", "template", "spec")

	spec := videoSpec(testVideoInstanceType, testClassLimits, map[string]*computev1alpha.ContainerResourceRequirements{
		testMedia: limits("memory", "33Gi"),
	})
	errs := validateContainerLimitsWithinInstanceType(spec, root, WorkloadValidationOptions{InstanceTypes: videoInstanceTypes()})
	if len(errs) != 1 {
		t.Fatalf("expected one error, got %v", errs)
	}
	if strings.Contains(errs[0].Detail, "before it") || !strings.Contains(errs[0].Detail, "provides only 32Gi") {
		t.Errorf("unexpected message %q", errs[0].Detail)
	}
}

// TestValidateContainerLimitsWithoutCatalog verifies the sum check degrades
// the same way instance type selection does: it uses the hardcoded catalog
// when the published one is absent, and is skipped when neither knows the
// type.
func TestValidateContainerLimitsWithoutCatalog(t *testing.T) {
	root := field.NewPath("spec", "template", "spec")
	oversized := map[string]*computev1alpha.ContainerResourceRequirements{
		testMedia: limits("memory", "33Gi"),
	}

	for name, tc := range map[string]struct {
		gate           bool
		instanceType   string
		catalog        instancetypecatalog.Catalog
		resources      map[string]*computev1alpha.ContainerResourceRequirements
		old            *computev1alpha.Workload
		expectedErrors field.ErrorList
	}{
		"gate off, a type only the published catalog knows is not checked": {
			instanceType: testVideoInstanceType,
			resources:    oversized,
		},
		"gate on, a type the catalog does not publish is not checked": {
			gate:         true,
			instanceType: testVideoInstanceType,
			catalog:      instancetypecatalog.Catalog{},
			resources:    oversized,
		},
		"gate off, the hardcoded type is checked": {
			instanceType: instancetype.D1Standard2,
			resources: map[string]*computev1alpha.ContainerResourceRequirements{
				testMedia: limits("memory", "3Gi"),
			},
			expectedErrors: field.ErrorList{
				field.Invalid(containerPath(root, 0).Child("limits").Key("memory"), "", ""),
			},
		},
		"an empty selection is checked against the fallback type": {
			resources: map[string]*computev1alpha.ContainerResourceRequirements{
				testMedia: limits("cpu", "2"),
			},
			expectedErrors: field.ErrorList{
				field.Invalid(containerPath(root, 0).Child("limits").Key("cpu"), "", ""),
			},
		},
		"unchanged stored limits stay updatable": {
			gate:         true,
			instanceType: testVideoInstanceType,
			catalog:      videoInstanceTypes(),
			resources:    oversized,
			old: &computev1alpha.Workload{Spec: computev1alpha.WorkloadSpec{
				Template: computev1alpha.InstanceTemplateSpec{
					Spec: videoSpec(testVideoInstanceType, testClassLimits, oversized),
				},
			}},
		},
		"lowering one stored limit that is still over the type stays updatable": {
			gate:         true,
			instanceType: testVideoInstanceType,
			catalog:      videoInstanceTypes(),
			resources: map[string]*computev1alpha.ContainerResourceRequirements{
				testMedia:  limits("memory", "30Gi"),
				testStudio: limits("memory", "3Gi"),
			},
			old: &computev1alpha.Workload{Spec: computev1alpha.WorkloadSpec{
				Template: computev1alpha.InstanceTemplateSpec{
					Spec: videoSpec(testVideoInstanceType, testClassLimits, map[string]*computev1alpha.ContainerResourceRequirements{
						testMedia:  limits("memory", "30Gi"),
						testStudio: limits("memory", "4Gi"),
					}),
				},
			}},
		},
		"moving to a smaller type with limits kept is rejected": {
			gate:         true,
			instanceType: instancetype.D1Standard2,
			catalog:      videoInstanceTypes(),
			resources: map[string]*computev1alpha.ContainerResourceRequirements{
				testMedia: limits("cpu", "15", "memory", "31Gi"),
			},
			old: &computev1alpha.Workload{Spec: computev1alpha.WorkloadSpec{
				Template: computev1alpha.InstanceTemplateSpec{
					Spec: videoSpec(testVideoInstanceType, testClassLimits, map[string]*computev1alpha.ContainerResourceRequirements{
						testMedia: limits("cpu", "15", "memory", "31Gi"),
					}),
				},
			}},
			expectedErrors: field.ErrorList{
				field.Invalid(containerPath(root, 0).Child("limits").Key("cpu"), "", ""),
				field.Invalid(containerPath(root, 0).Child("limits").Key("memory"), "", ""),
			},
		},
		"clearing the type with limits kept is checked against the fallback type": {
			gate:         true,
			instanceType: "",
			catalog:      videoInstanceTypes(),
			resources: map[string]*computev1alpha.ContainerResourceRequirements{
				testMedia: limits("cpu", "15", "memory", "31Gi"),
			},
			old: &computev1alpha.Workload{Spec: computev1alpha.WorkloadSpec{
				Template: computev1alpha.InstanceTemplateSpec{
					Spec: videoSpec(testVideoInstanceType, testClassLimits, map[string]*computev1alpha.ContainerResourceRequirements{
						testMedia: limits("cpu", "15", "memory", "31Gi"),
					}),
				},
			}},
			expectedErrors: field.ErrorList{
				field.Invalid(containerPath(root, 0).Child("limits").Key("cpu"), "", ""),
				field.Invalid(containerPath(root, 0).Child("limits").Key("memory"), "", ""),
			},
		},
		"raising the total of stored limits that are over the type is rejected": {
			gate:         true,
			instanceType: testVideoInstanceType,
			catalog:      videoInstanceTypes(),
			resources: map[string]*computev1alpha.ContainerResourceRequirements{
				testMedia:  limits("memory", "30Gi"),
				testStudio: limits("memory", "5Gi"),
			},
			old: &computev1alpha.Workload{Spec: computev1alpha.WorkloadSpec{
				Template: computev1alpha.InstanceTemplateSpec{
					Spec: videoSpec(testVideoInstanceType, testClassLimits, map[string]*computev1alpha.ContainerResourceRequirements{
						testMedia:  limits("memory", "30Gi"),
						testStudio: limits("memory", "4Gi"),
					}),
				},
			}},
			expectedErrors: field.ErrorList{
				field.Invalid(containerPath(root, 1).Child("limits").Key("memory"), "", ""),
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.InstanceTypes, tc.gate)

			spec := videoSpec(tc.instanceType, testClassLimits, tc.resources)
			opts := WorkloadValidationOptions{InstanceTypes: tc.catalog, OldWorkload: tc.old}
			cmpErrs(t, tc.expectedErrors, validateContainerLimitsWithinInstanceType(spec, root, opts))
		})
	}
}

// TestValidateContainerLimitsRuntimeClass verifies that only a class declaring
// per-container limits accepts them. A unikernel sizes its whole virtual
// machine from a container's limits, so accepting a limit there would run the
// instance smaller than the instance type it is billed for.
func TestValidateContainerLimitsRuntimeClass(t *testing.T) {
	root := field.NewPath("spec", "template", "spec")
	capped := map[string]*computev1alpha.ContainerResourceRequirements{
		testRouter: limits("memory", "512Mi"),
	}
	storedCapped := &computev1alpha.Workload{Spec: computev1alpha.WorkloadSpec{
		Template: computev1alpha.InstanceTemplateSpec{Spec: videoSpec("", "", capped)},
	}}

	for name, tc := range map[string]struct {
		gate           bool
		class          string
		old            *computev1alpha.Workload
		expectedErrors field.ErrorList
	}{
		"a class that serves container limits accepts them": {
			gate:  true,
			class: testClassLimits,
		},
		"a class that does not serve container limits refuses them": {
			gate:  true,
			class: testClassNoLimits,
			expectedErrors: field.ErrorList{
				field.Forbidden(containerPath(root, 4).Child("limits"), ""),
			},
		},
		"with no runtime classes new limits are refused": {
			expectedErrors: field.ErrorList{
				field.Forbidden(containerPath(root, 4).Child("limits"), ""),
			},
		},
		"with no runtime classes stored limits stay updatable": {
			old: storedCapped,
		},
	} {
		t.Run(name, func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.RuntimeClasses, tc.gate)

			spec := videoSpec("", tc.class, capped)
			opts := WorkloadValidationOptions{RuntimeClasses: limitsRuntimeClasses(), OldWorkload: tc.old}
			cmpErrs(t, tc.expectedErrors, validateRuntimeClassSelection(spec, root, opts))
		})
	}
}

// TestValidateWorkloadContainerLimits runs the rules through the Workload entry
// point, so the template path reaches them with the catalogs admission reads.
func TestValidateWorkloadContainerLimits(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.InstanceTypes, true)
	featuregatetesting.SetFeatureGateDuringTest(t, features.MutableFeatureGate, features.RuntimeClasses, true)

	scheme := k8sruntime.NewScheme()
	utilruntime.Must(computev1alpha.AddToScheme(scheme))
	utilruntime.Must(networkingv1alpha.AddToScheme(scheme))
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if sar, ok := obj.(*authorizationv1.SubjectAccessReview); ok {
					sar.GenerateName = sarGenerateName
					sar.Status.Allowed = true
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		WithObjects(&networkingv1alpha.Network{
			ObjectMeta: metav1.ObjectMeta{Namespace: testDefaultNamespace, Name: testDefaultNamespace},
		}).
		Build()

	templatePath := field.NewPath("spec", "template", "spec")

	for name, tc := range map[string]struct {
		resources      map[string]*computev1alpha.ContainerResourceRequirements
		expectedErrors field.ErrorList
	}{
		"helpers capped and media uncapped": {
			resources: cappedHelpers(),
		},
		"memory limits summing past the instance type": {
			resources: map[string]*computev1alpha.ContainerResourceRequirements{
				testMedia:  limits("memory", "32Gi"),
				testRouter: limits("memory", "512Mi"),
			},
			expectedErrors: field.ErrorList{
				field.Invalid(containerPath(templatePath, 4).Child("limits").Key("memory"), "", ""),
			},
		},
		"requests": {
			resources: map[string]*computev1alpha.ContainerResourceRequirements{
				testMedia: {Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")}},
			},
			expectedErrors: field.ErrorList{
				field.Forbidden(containerPath(templatePath, 0).Child("requests"), ""),
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			workload := MakeSandboxWorkload("video", func(w *computev1alpha.Workload) {
				w.Spec.Template.Spec.Runtime = videoSpec(testVideoInstanceType, testClassLimits, tc.resources).Runtime
			})
			opts := WorkloadValidationOptions{
				Client:         fakeClient,
				Context:        context.Background(),
				Workload:       workload,
				ValidLocations: []string{testCityCodeDFW},
				RuntimeClasses: limitsRuntimeClasses(),
				InstanceTypes:  videoInstanceTypes(),
			}
			cmpErrs(t, tc.expectedErrors, ValidateWorkloadCreate(workload, opts))
		})
	}
}
