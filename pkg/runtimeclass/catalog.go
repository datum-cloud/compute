// SPDX-License-Identifier: AGPL-3.0-only

package runtimeclass

import (
	"slices"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	computev1alpha "go.datum.net/compute/api/v1alpha"
)

// Catalog is the set of execution tiers a control plane offers. A Catalog is a
// slice of objects the caller already read, so no method here needs a client.
// The compute webhook builds one from the project control plane it admits into,
// and a provider builds one from the cluster it watches. Both then get the same
// answers from the same methods.
type Catalog []computev1alpha.RuntimeClass

// Find returns the class published under the given name, or nil when the
// catalog does not offer that name.
func (c Catalog) Find(name string) *computev1alpha.RuntimeClass {
	for i := range c {
		if c[i].Name == name {
			return &c[i]
		}
	}
	return nil
}

// Resolve returns the class an instance naming this class runs in: the default
// when the name is empty, otherwise the class with that name.
func (c Catalog) Resolve(name string) *computev1alpha.RuntimeClass {
	if name == "" {
		return c.Default()
	}
	return c.Find(name)
}

// Default returns the class an instance runs in when it selects none. It
// returns nil when the catalog does not mark exactly one class as the default.
//
// The default marker on a class is the only source of the answer. A catalog
// with zero or several marked classes has not stated a default, and any
// fallback name compiled in here would override the catalog. A wrong guess
// would place new workloads in a tier with different isolation, startup time,
// and cost, so Default returns nil and the caller asks the customer to choose
// from the published names.
//
// A superseded class is never the default, even when it's marked as one.
func (c Catalog) Default() *computev1alpha.RuntimeClass {
	var marked *computev1alpha.RuntimeClass
	for i := range c {
		if !c[i].Spec.Default || SupersededBy(&c[i]) != "" {
			continue
		}
		if marked != nil {
			return nil
		}
		marked = &c[i]
	}
	return marked
}

// Names returns the published class names in sorted order. Callers show the
// list as the supported values when a customer names a class the catalog does
// not offer.
func (c Catalog) Names() []string {
	names := make([]string, 0, len(c))
	for i := range c {
		names = append(names, c[i].Name)
	}
	slices.Sort(names)
	return names
}

// Offered returns the names a customer should choose from, in sorted order.
// Superseded classes still work but aren't offered.
func (c Catalog) Offered() []string {
	var names []string
	for i := range c {
		if SupersededBy(&c[i]) == "" {
			names = append(names, c[i].Name)
		}
	}
	slices.Sort(names)
	return names
}

// SupersededBy returns the name of the class that replaces this one, or ""
// when nothing does.
func SupersededBy(class *computev1alpha.RuntimeClass) string {
	if class == nil {
		return ""
	}
	return class.Annotations[computev1alpha.RuntimeClassSupersededByAnnotation]
}

// ClaimedBy returns the classes a controller implements. A provider calls
// ClaimedBy to find the classes it must report on, so changing which classes a
// provider serves is a catalog edit rather than a rebuild.
func (c Catalog) ClaimedBy(controllerName computev1alpha.RuntimeClassControllerName) Catalog {
	var claimed Catalog
	for i := range c {
		if c[i].Spec.ControllerName == controllerName {
			claimed = append(claimed, c[i])
		}
	}
	return claimed
}

// Availability is the controller's report on whether it can serve a class.
// Availability is independent of whether any cell has capacity for the class.
type Availability int

const (
	// AvailabilityPending means no controller has reported on the class yet. A
	// class stays pending between publication and the first reconcile by its
	// provider, including during a provider rollout, so pending does not
	// indicate a broken class.
	AvailabilityPending Availability = iota

	// AvailabilityAvailable means the class's controller claimed the class and
	// can serve everything the class declares.
	AvailabilityAvailable

	// AvailabilityUnavailable means the class's controller claimed the class
	// and reported that it cannot serve what the class declares. Instances in
	// the class do not run until the catalog or the provider changes.
	AvailabilityUnavailable
)

// AvailabilityOf returns the controller's report on a class and the
// customer-facing message the controller supplied.
func AvailabilityOf(class *computev1alpha.RuntimeClass) (Availability, string) {
	if class == nil {
		return AvailabilityPending, ""
	}
	condition := meta.FindStatusCondition(class.Status.Conditions, computev1alpha.RuntimeClassConditionAvailable)
	if condition == nil {
		return AvailabilityPending, ""
	}
	switch condition.Status {
	case metav1.ConditionTrue:
		return AvailabilityAvailable, condition.Message
	case metav1.ConditionFalse:
		return AvailabilityUnavailable, condition.Message
	default:
		return AvailabilityPending, condition.Message
	}
}
