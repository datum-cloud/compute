// SPDX-License-Identifier: AGPL-3.0-only

package validation

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation/field"

	computev1alpha "go.datum.net/compute/api/v1alpha"
	"go.datum.net/compute/internal/features"
	"go.datum.net/compute/pkg/instancetype"
	instancetypecatalog "go.datum.net/compute/pkg/instancetypecatalog"
)

// validateInstanceTypeSelection resolves the instance type a workload selected
// against the catalog the project control plane publishes, and rejects the
// workload when the type cannot serve new instances. It is the instanceType
// analog of validateRuntimeClassSelection.
//
// fieldPath is the path of the instance spec being validated.
func validateInstanceTypeSelection(
	spec computev1alpha.InstanceSpec,
	fieldPath *field.Path,
	opts WorkloadValidationOptions,
) field.ErrorList {
	allErrs := field.ErrorList{}
	typePath := fieldPath.Child("runtime", "resources", "instanceType")
	selected := spec.Runtime.Resources.InstanceType

	// While the gate is off there are no InstanceType objects, but the platform
	// still runs instances on the hardcoded catalog pkg/instancetype publishes,
	// which is also what the quota path resolves sizing from. A type that catalog
	// serves has somewhere to run off-gate, so it is allowed (the renderer stamps
	// the fallback name, and old code accepted it). Every other type would have
	// nowhere to run. A workload stored while the gate was on may carry a type
	// the hardcoded catalog does not serve; refusing that one on the way back out
	// would wedge the workload against every later update, so it is left alone.
	if !features.FeatureGate.Enabled(features.InstanceTypes) {
		if len(selected) == 0 || selected == storedInstanceType(opts.OldWorkload) {
			return allErrs
		}
		if _, ok := instancetype.Lookup(selected); !ok {
			return append(allErrs, field.NotSupported(typePath, selected, instancetype.Names()))
		}
		return allErrs
	}

	catalog := opts.InstanceTypes
	offered := catalog.Names()

	// An empty instanceType selects the platform's hardcoded fallback type, for
	// backwards compatibility with workloads written before the catalog existed.
	// Customers are expected to name a type, so the webhook warns on create; that
	// warning does not reject the workload. A stored type that the catalog no
	// longer serves stays updatable so the workload is not wedged.
	if selected == "" || selected == storedInstanceType(opts.OldWorkload) {
		return allErrs
	}

	selectedType := catalog.Find(selected)
	if selectedType == nil {
		if len(offered) == 0 {
			return append(allErrs, field.Invalid(typePath, selected,
				"this control plane offers no instance types"))
		}
		return append(allErrs, field.NotSupported(typePath, selected, offered))
	}

	switch selectedType.Spec.Lifecycle.Phase {
	case computev1alpha.InstanceTypePhaseDisabled:
		return append(allErrs, field.Forbidden(typePath,
			instancetypecatalog.DisabledMessage(selected, selectedType.Spec.Lifecycle.ReplacementInstanceType)))
	case computev1alpha.InstanceTypePhaseDeprecated:
		// Deprecated types still serve new instances with a warning; the webhook
		// surfaces the migration target as an admission warning.
		return allErrs
	}

	return allErrs
}

// storedInstanceType returns the instance type the stored workload already
// selects, and an empty string on create.
func storedInstanceType(old *computev1alpha.Workload) string {
	if old == nil {
		return ""
	}
	return old.Spec.Template.Spec.Runtime.Resources.InstanceType
}

// validateContainerLimitsWithinInstanceType rejects container limits that, for
// a resource, add up to more than the instance type provides. The instance type
// is the instance's whole budget and what quota charges, so limits can only
// divide it, never extend it.
//
// The budget comes from the same sources the quota claim sizes from: the
// published InstanceType, then the hardcoded catalog. An empty selection runs
// on the hardcoded fallback type. When neither source knows the type, as with
// a gate-on type that validateInstanceTypeSelection already rejects or a
// stored type the catalog stopped serving, only the per-container rules in
// validateContainerResources apply.
//
// fieldPath is the path of the instance spec being validated.
func validateContainerLimitsWithinInstanceType(
	spec computev1alpha.InstanceSpec,
	fieldPath *field.Path,
	opts WorkloadValidationOptions,
) field.ErrorList {
	sandbox := spec.Runtime.Sandbox
	if sandbox == nil {
		return nil
	}

	// Limits stored against the same type were admitted when the workload was
	// written. Checking them again could only wedge a workload whose type was
	// resized since. A change of type is checked in full, because the old
	// admission says nothing about the new type's budget.
	selected := spec.Runtime.Resources.InstanceType
	sameType := opts.OldWorkload != nil && selected == storedInstanceType(opts.OldWorkload)
	if sameType && containerResourcesUnchanged(sandbox.Containers, opts.OldWorkload) {
		return nil
	}

	typeName := selected
	if typeName == "" {
		typeName = instancetype.D1Standard2
	}
	budget, ok := instanceTypeBudget(typeName, opts.InstanceTypes)
	if !ok {
		return nil
	}

	allErrs := field.ErrorList{}
	containersPath := fieldPath.Child("runtime", "sandbox", "containers")
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		total := budget[name]
		requested := sumContainerLimits(sandbox.Containers, name)
		if requested.Cmp(total) <= 0 {
			continue
		}
		// An update that keeps the type and does not raise the total keeps a
		// workload editable after its type shrinks below limits admitted
		// against the old size.
		if sameType && opts.OldWorkload.Spec.Template.Spec.Runtime.Sandbox != nil {
			stored := sumContainerLimits(opts.OldWorkload.Spec.Template.Spec.Runtime.Sandbox.Containers, name)
			if requested.Cmp(stored) <= 0 {
				continue
			}
		}

		used := resource.Quantity{Format: total.Format}
		for i, container := range sandbox.Containers {
			limit, set := positiveLimit(container, name)
			if !set {
				continue
			}

			remaining := total.DeepCopy()
			remaining.Sub(used)
			first := used.IsZero()
			used.Add(limit)
			if used.Cmp(total) <= 0 {
				continue
			}

			// Report once per resource, on the container that crosses the
			// budget, so the customer sees how much is left for it.
			allErrs = append(allErrs, field.Invalid(
				containersPath.Index(i).Child("resources", "limits").Key(string(name)),
				limit.String(),
				containerLimitOverBudgetMessage(name, container.Name, limit, typeName, total, remaining, first),
			))
			break
		}
	}

	return allErrs
}

// positiveLimit returns a container's limit for a resource when it is set and
// above zero. validateContainerResources reports non-positive limits.
func positiveLimit(container computev1alpha.SandboxContainer, name corev1.ResourceName) (resource.Quantity, bool) {
	if container.Resources == nil {
		return resource.Quantity{}, false
	}
	limit, set := container.Resources.Limits[name]
	if !set || limit.Sign() <= 0 {
		return resource.Quantity{}, false
	}
	return limit, true
}

// sumContainerLimits adds up the positive limits containers set for a resource.
func sumContainerLimits(containers []computev1alpha.SandboxContainer, name corev1.ResourceName) resource.Quantity {
	var total resource.Quantity
	for _, container := range containers {
		if limit, set := positiveLimit(container, name); set {
			total.Add(limit)
		}
	}
	return total
}

// containerLimitOverBudgetMessage explains a limit that does not fit in what
// the instance type has left after the containers before it.
func containerLimitOverBudgetMessage(
	name corev1.ResourceName,
	container string,
	limit resource.Quantity,
	typeName string,
	total, remaining resource.Quantity,
	first bool,
) string {
	if first {
		return fmt.Sprintf("container %q asks for %s of %s, but instance type %q provides only %s",
			container, limit.String(), name, typeName, total.String())
	}
	left := "only " + remaining.String()
	if remaining.Sign() <= 0 {
		left = "none"
	}
	return fmt.Sprintf(
		"container %q asks for %s of %s, but instance type %q provides %s and the limits on the containers before it leave %s",
		container, limit.String(), name, typeName, total.String(), left)
}

// instanceTypeBudget returns the CPU and memory an instance type provides.
func instanceTypeBudget(name string, catalog instancetypecatalog.Catalog) (corev1.ResourceList, bool) {
	if published := catalog.Find(name); published != nil {
		cpu, memory := published.Spec.Resources.CPU, published.Spec.Resources.Memory
		// A type published with a zero dimension is invalid; the quota claim
		// skips it the same way.
		if cpu.Sign() > 0 && memory.Sign() > 0 {
			return corev1.ResourceList{
				corev1.ResourceCPU:    cpu.DeepCopy(),
				corev1.ResourceMemory: memory.DeepCopy(),
			}, true
		}
	}

	if sizing, ok := instancetype.Lookup(name); ok {
		return corev1.ResourceList{
			corev1.ResourceCPU:    *resource.NewMilliQuantity(sizing.CPUMillicores, resource.DecimalSI),
			corev1.ResourceMemory: *resource.NewQuantity(sizing.MemoryMiB*1024*1024, resource.BinarySI),
		}, true
	}

	return nil, false
}

// containerResourcesUnchanged reports whether every container carries the
// resources the stored workload holds for it.
func containerResourcesUnchanged(containers []computev1alpha.SandboxContainer, old *computev1alpha.Workload) bool {
	stored := storedContainerResources(old)
	for _, container := range containers {
		if container.Resources == nil {
			continue
		}
		if !unchangedContainerResources(container, stored) {
			return false
		}
	}
	return true
}
