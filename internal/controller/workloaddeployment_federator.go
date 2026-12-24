// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/finalizer"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	mcbuilder "sigs.k8s.io/multicluster-runtime/pkg/builder"
	mccontext "sigs.k8s.io/multicluster-runtime/pkg/context"
	mccontroller "sigs.k8s.io/multicluster-runtime/pkg/controller"
	mchandler "sigs.k8s.io/multicluster-runtime/pkg/handler"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"

	karmadaclusterv1alpha1 "github.com/karmada-io/api/cluster/v1alpha1"
	karmadapolicyv1alpha1 "github.com/karmada-io/api/policy/v1alpha1"
	computev1alpha "go.datum.net/compute/api/v1alpha"
	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	locationsv1alpha1 "go.miloapis.com/locations/api/v1alpha1"
	"go.miloapis.com/milo/pkg/downstreamclient"
	milosource "go.miloapis.com/milo/pkg/multicluster-runtime/source"
)

const (
	// federatorFinalizer is added to project-namespace WorkloadDeployments that
	// have been federated to the downstream control plane. It ensures we clean up
	// the downstream object and any orphaned PropagationPolicies before the project
	// object is permanently deleted.
	federatorFinalizer = "compute.datumapis.com/federator"

	// locationLabel is applied to downstream WorkloadDeployments and is used by
	// PropagationPolicy selectors to route them to the exact Location-serving cell.
	locationLabel = locationsv1alpha1.ServingLocationTopologyLabel

	kindWorkloadDeployment     = "WorkloadDeployment"
	kindInstanceConsoleSession = "InstanceConsoleSession"
)

// WorkloadDeploymentFederator replicates WorkloadDeployments from project
// namespaces into the downstream control plane so it can propagate them to the
// appropriate POP-cell clusters.
//
// For each WorkloadDeployment the controller:
//  1. Determines the downstream namespace via the ns-<project-namespace-uid>
//     convention (matching the MappedNamespaceResourceStrategy used by
//     go.datum.net/network-services-operator).
//  2. Upserts a corresponding WorkloadDeployment in that downstream namespace,
//     stamped with label topology.datum.net/location=<location-name>.
//  3. Lazily creates a PropagationPolicy per location (per runtime class, when
//     the gate is on) per downstream namespace that selects WorkloadDeployments
//     by those labels and targets clusters carrying the same labels. A policy
//     is deleted once no deployment in the namespace is keyed by it.
//  4. Reads the aggregated status from the downstream control plane and writes
//     it back to the project-namespace object.
//  5. On deletion: removes the downstream WorkloadDeployment and cleans up
//     unused PropagationPolicies.
type WorkloadDeploymentFederator struct {
	mgr mcmanager.Manager
	// FederationClient is a client pointed at the Karmada federation control
	// plane (the federation hub that the management controllers read and write
	// through). The caller (cmd/main.go) constructs it from --federation-kubeconfig.
	FederationClient client.Client
	// FederationCluster is a watchable cluster handle for the same Karmada
	// federation control plane that FederationClient talks to. It is used to set
	// up an informer-backed watch on the downstream WorkloadDeployment objects so
	// that status aggregated by Karmada onto the downstream WD is mirrored back to
	// the project-namespace WD immediately, rather than waiting for the next
	// informer resync. When nil (e.g. in unit tests), the downstream watch is
	// skipped and the controller falls back to watching only the VCP WD.
	FederationCluster cluster.Cluster
	// RuntimeClassesEnabled mirrors the RuntimeClasses feature gate. When it is
	// off, propagation ignores runtime classes: no class label on the hub copy,
	// city-only policy names, and cluster selectors that every registered cell
	// satisfies. A cell is a point-of-presence cluster registered with the
	// federation hub.
	RuntimeClassesEnabled bool
	// ConsoleSessionsEnabled mirrors the InstanceConsoleSessions feature gate.
	// When it is on, each policy also propagates the shell sessions whose hub
	// copies carry the same placement labels as the deployments it selects, so
	// a session reaches exactly the cells that run its instance.
	ConsoleSessionsEnabled bool
	finalizers             finalizer.Finalizers
}

// +kubebuilder:rbac:groups=compute.datumapis.com,resources=workloaddeployments,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=compute.datumapis.com,resources=workloaddeployments/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=compute.datumapis.com,resources=workloaddeployments/finalizers,verbs=update
// +kubebuilder:rbac:groups=core,resources=namespaces,verbs=get;list;watch

func (r *WorkloadDeploymentFederator) Reconcile(ctx context.Context, req mcreconcile.Request) (out ctrl.Result, err error) {
	defer func(ctx context.Context) {
		out, err = settleRoutineErrors(ctx, "workload-deployment-federator", out, err)
	}(ctx)
	logger := log.FromContext(ctx)

	// An empty cluster name resolves to the local host management cluster, which
	// has no compute CRDs — any Get would fail with "no matches for kind" and
	// requeue in a hot loop. The For watch (EngageWithLocalCluster=false) and the
	// preservation-wrapped downstream watch both set a real project cluster name,
	// so an empty name here is never legitimate. Drop it without erroring.
	if req.ClusterName == "" {
		logger.V(1).Info("dropping reconcile with empty cluster name")
		return ctrl.Result{}, nil
	}

	cl, err := r.mgr.GetCluster(ctx, req.ClusterName)
	if err != nil {
		return ctrl.Result{}, err
	}
	ctx = mccontext.WithCluster(ctx, req.ClusterName)

	var deployment computev1alpha.WorkloadDeployment
	if err := cl.GetClient().Get(ctx, req.NamespacedName, &deployment); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	finalizationResult, err := r.finalizers.Finalize(ctx, &deployment)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to finalize: %w", err)
	}
	if finalizationResult.Updated {
		if err = cl.GetClient().Update(ctx, &deployment); client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update based on finalization result: %w", err)
		}
		return ctrl.Result{}, nil
	}

	if !deployment.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	logger.Info("federating deployment to downstream control plane")

	// Determine the downstream namespace for this project namespace using the
	// ns-<namespace-uid> convention (MappedNamespaceResourceStrategy).
	strategy := downstreamclient.NewMappedNamespaceResourceStrategy(string(req.ClusterName), cl.GetClient(), r.FederationClient)
	downstreamNS, err := strategy.GetDownstreamNamespaceNameForUpstreamNamespace(ctx, deployment.Namespace)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to determine downstream namespace: %w", err)
	}

	if err := r.ensureDownstreamNamespace(ctx, downstreamNS, deployment.Namespace, string(req.ClusterName)); err != nil {
		return ctrl.Result{}, err
	}

	// Record the hub namespace on the project object before writing anything into
	// that namespace, so finalization can always find what to remove. Stamping it
	// afterwards risks a restart between the two writes, which would leave a hub
	// copy that finalization cannot locate.
	if err := r.recordFederationNamespace(ctx, cl.GetClient(), &deployment, downstreamNS); err != nil {
		return ctrl.Result{}, err
	}

	// Upsert the WorkloadDeployment in the downstream control plane via the
	// strategy client so any future Create calls also go through
	// ensureDownstreamNamespace automatically.
	runtimeClass := r.propagationRuntimeClass(&deployment)

	hubDeployment, err := r.upsertDownstreamDeployment(ctx, strategy.GetClient(), &deployment, downstreamNS, runtimeClass)
	if err != nil {
		return ctrl.Result{}, err
	}

	if err := r.ensurePropagationPolicy(ctx, downstreamNS, deployment.Spec.LocationRef.Name, runtimeClass); err != nil {
		return ctrl.Result{}, err
	}

	if err := r.pruneStaleClasslessPropagationPolicy(ctx, downstreamNS, deployment.Spec.LocationRef.Name, runtimeClass); err != nil {
		return ctrl.Result{}, err
	}

	classRefusal, err := r.runtimeClassPlacementRefusal(ctx, deployment.Spec.LocationRef.Name, runtimeClass)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Ask for the deployment's network to be present where it runs. This follows
	// the hub deployment because the location it is placed in is only known from
	// the status the cell aggregates back onto it.
	binding, err := r.ensureNetworkBinding(ctx, hubDeployment)
	if err != nil {
		return ctrl.Result{}, err
	}

	if err := r.syncStatusFromDownstream(ctx, cl.GetClient(), &deployment, downstreamNS, binding, classRefusal); err != nil {
		return ctrl.Result{}, err
	}

	logger.Info("federation complete")
	return ctrl.Result{}, nil
}

// Finalize removes the downstream WorkloadDeployment and, if no other
// deployments with the same location and runtime class remain in the downstream
// namespace, deletes the PropagationPolicy as well.
func (r *WorkloadDeploymentFederator) Finalize(ctx context.Context, obj client.Object) (finalizer.Result, error) {
	deployment := obj.(*computev1alpha.WorkloadDeployment)

	clusterName, ok := mccontext.ClusterFrom(ctx)
	if !ok {
		return finalizer.Result{}, fmt.Errorf("cluster name not found in context")
	}

	cl, err := r.mgr.GetCluster(ctx, clusterName)
	if err != nil {
		return finalizer.Result{}, err
	}

	// Find the hub namespaces by the owner labels the federator writes, not by
	// the namespace recorded on the deployment: project users can write that
	// record, so it could name another project's namespace, or one that does
	// not exist and so would skip cleanup. The labels also work once the
	// project namespace is gone. Every match is cleaned up, which covers one
	// left behind by an earlier project namespace of the same name.
	hubNamespaces, err := ownedHubNamespaces(ctx, r.FederationClient, string(clusterName), deployment.Namespace)
	if err != nil {
		return finalizer.Result{}, err
	}
	if len(hubNamespaces) == 0 {
		// No labelled hub namespace, so fall back to live resolution, which
		// fails while the project namespace cannot be read.
		strategy := downstreamclient.NewMappedNamespaceResourceStrategy(string(clusterName), cl.GetClient(), r.FederationClient)
		downstreamNS, err := strategy.GetDownstreamNamespaceNameForUpstreamNamespace(ctx, deployment.Namespace)
		if err != nil {
			return finalizer.Result{}, fmt.Errorf("failed to determine downstream namespace during finalization: %w", err)
		}
		hubNamespaces = []string{downstreamNS}
	}
	var pending error
	for _, downstreamNS := range hubNamespaces {
		err := r.finalizeInHubNamespace(ctx, deployment, downstreamNS)
		if errors.Is(err, errRemovalPending) {
			pending = err
			continue
		}
		if err != nil {
			return finalizer.Result{}, err
		}
	}
	return finalizer.Result{}, pending
}

// finalizeInHubNamespace removes the deployment's hub copy from downstreamNS
// and waits for it and its write-backs to go.
func (r *WorkloadDeploymentFederator) finalizeInHubNamespace(ctx context.Context, deployment *computev1alpha.WorkloadDeployment, downstreamNS string) error {
	logger := log.FromContext(ctx).WithValues("deployment", deployment.Name, "namespace", deployment.Namespace)
	kd := &computev1alpha.WorkloadDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      deployment.Name,
			Namespace: downstreamNS,
		},
	}

	// A deployment from before placement moved to locations has no location
	// to key its PropagationPolicy by; the city it was routed by survives only
	// as a label on its hub copy, so it is read before that copy goes.
	legacyCity := ""
	if deployment.Spec.LocationRef.Name == "" {
		if err := r.FederationClient.Get(ctx, client.ObjectKeyFromObject(kd), kd); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("failed to read downstream deployment %s/%s: %w", downstreamNS, deployment.Name, err)
		}
		legacyCity = kd.Labels[locationsv1alpha1.TopologyCityCodeKey]
	}

	if err := r.FederationClient.Delete(ctx, kd); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed to delete downstream deployment %s/%s: %w", downstreamNS, deployment.Name, err)
	}
	logger.Info("deleted downstream WorkloadDeployment", "downstreamNamespace", downstreamNS)

	if deployment.Spec.LocationRef.Name == "" {
		if err := r.cleanupLegacyPropagationPolicies(ctx, downstreamNS, legacyCity); err != nil {
			return err
		}
		return r.waitForDownstreamRemoval(ctx, downstreamNS, deployment.Name)
	}

	// An unused policy is only recognisable once the hub deployment is gone.
	if err := r.waitForDownstreamRemoval(ctx, downstreamNS, deployment.Name); err != nil {
		return err
	}
	if err := r.cleanupPropagationPolicyIfUnused(ctx, downstreamNS, deployment.Spec.LocationRef.Name, r.propagationRuntimeClass(deployment)); err != nil {
		return err
	}

	return nil
}

// waitForDownstreamRemoval holds the project deployment until its hub copy and
// the Instances written back for it are gone. The project control plane is
// only reclaimed once nothing is left in it, so holding the deployment keeps
// the project, and the project API the Instance projector removes projections
// from, alive until the hub is clean. The write-backs are deleted here rather
// than left to garbage collection, which never reaches copies written before
// the hub deployment owned them.
func (r *WorkloadDeploymentFederator) waitForDownstreamRemoval(ctx context.Context, downstreamNS, name string) error {
	var hub computev1alpha.WorkloadDeployment
	err := r.FederationClient.Get(ctx, client.ObjectKey{Namespace: downstreamNS, Name: name}, &hub)
	if err == nil {
		return fmt.Errorf("%w: downstream deployment %s/%s still exists", errRemovalPending, downstreamNS, name)
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to check downstream deployment %s/%s removal: %w", downstreamNS, name, err)
	}
	selector := client.MatchingLabels{computev1alpha.WorkloadDeploymentNameLabel: name}
	var instances computev1alpha.InstanceList
	if err := r.FederationClient.List(ctx, &instances, client.InNamespace(downstreamNS), selector); err != nil {
		return fmt.Errorf("failed to list downstream instances of %s/%s: %w", downstreamNS, name, err)
	}
	if len(instances.Items) == 0 {
		return nil
	}
	for i := range instances.Items {
		instance := &instances.Items[i]
		if !instance.DeletionTimestamp.IsZero() {
			continue
		}
		if err := r.FederationClient.Delete(ctx, instance); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("failed to delete downstream instance %s/%s: %w", downstreamNS, instance.Name, err)
		}
	}
	return fmt.Errorf("%w: %d downstream instances of %s/%s still exist", errRemovalPending, len(instances.Items), downstreamNS, name)
}

// cleanupLegacyPropagationPolicies removes the PropagationPolicies a
// pre-location federator keyed by city, once no hub deployment routed by that
// city remains. Those policies were named city-<code> and
// city-<code>-class-<class>, and selected on the topology.datum.net/city-code
// label, which is how the remaining users are counted. A deployment whose hub
// copy is already gone leaves no city to clean up by, and is logged.
func (r *WorkloadDeploymentFederator) cleanupLegacyPropagationPolicies(ctx context.Context, downstreamNS, city string) error {
	logger := log.FromContext(ctx)
	if city == "" {
		logger.Info("legacy deployment carries no city on its hub copy; leaving its PropagationPolicy for a later cleanup", "downstreamNamespace", downstreamNS)
		return nil
	}

	var remaining computev1alpha.WorkloadDeploymentList
	if err := r.FederationClient.List(ctx, &remaining,
		client.InNamespace(downstreamNS),
		client.MatchingLabels{locationsv1alpha1.TopologyCityCodeKey: city},
	); err != nil {
		return fmt.Errorf("failed to list remaining legacy downstream deployments for city %q: %w", city, err)
	}
	if len(remaining.Items) > 0 {
		return nil
	}

	var policies karmadapolicyv1alpha1.PropagationPolicyList
	if err := r.FederationClient.List(ctx, &policies, client.InNamespace(downstreamNS)); err != nil {
		return fmt.Errorf("failed to list PropagationPolicies in %s: %w", downstreamNS, err)
	}

	prefix := "city-" + sanitizePolicyNameSegment(city)
	for i := range policies.Items {
		policy := &policies.Items[i]
		if policy.Name != prefix && !strings.HasPrefix(policy.Name, prefix+"-class-") {
			continue
		}
		if err := r.FederationClient.Delete(ctx, policy); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("failed to delete legacy PropagationPolicy %s/%s: %w", downstreamNS, policy.Name, err)
		}
		logger.Info("deleted legacy PropagationPolicy (no more deployments for city)", "policy", policy.Name, "city", city, "downstreamNamespace", downstreamNS)
	}
	return nil
}

// recordFederationNamespace stamps the resolved hub namespace onto the project
// WorkloadDeployment. It patches only when the value changes, so it adds no
// write traffic in the steady state.
func (r *WorkloadDeploymentFederator) recordFederationNamespace(
	ctx context.Context,
	projectClient client.Client,
	deployment *computev1alpha.WorkloadDeployment,
	downstreamNS string,
) error {
	if deployment.Annotations[computev1alpha.FederationNamespaceAnnotation] == downstreamNS {
		return nil
	}

	patch := client.MergeFrom(deployment.DeepCopy())
	if deployment.Annotations == nil {
		deployment.Annotations = map[string]string{}
	}
	deployment.Annotations[computev1alpha.FederationNamespaceAnnotation] = downstreamNS
	if err := projectClient.Patch(ctx, deployment, patch); err != nil {
		return fmt.Errorf("failed recording federation namespace %q on %s/%s: %w",
			downstreamNS, deployment.Namespace, deployment.Name, err)
	}
	return nil
}

// ensureDownstreamNamespace creates or updates the downstream namespace, stamping
// it with the upstream tracking labels that MappedNamespaceResourceStrategy uses.
// This allows the InstanceProjector to resolve the project namespace name via a
// direct label lookup rather than scanning all namespaces by UID.
func (r *WorkloadDeploymentFederator) ensureDownstreamNamespace(ctx context.Context, name, upstreamNamespace, clusterName string) error {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.FederationClient, ns, func() error {
		if ns.Labels == nil {
			ns.Labels = make(map[string]string)
		}
		ns.Labels[downstreamclient.UpstreamOwnerClusterNameLabel] = EncodeClusterName(clusterName)
		ns.Labels[downstreamclient.UpstreamOwnerNamespaceLabel] = upstreamNamespace
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to ensure downstream namespace %q: %w", name, err)
	}
	return nil
}

// upsertDownstreamDeployment creates or updates the WorkloadDeployment in the
// downstream namespace via the provided client (expected to be strategy.GetClient()
// so the downstream namespace is created with upstream tracking labels).
//
// It returns the downstream object as it now stands, which is what anything
// hanging off the hub deployment — its UID for an owner reference, its
// aggregated status for the location it landed in — has to be built from.
func (r *WorkloadDeploymentFederator) upsertDownstreamDeployment(
	ctx context.Context,
	downstreamClient client.Client,
	deployment *computev1alpha.WorkloadDeployment,
	downstreamNS string,
	runtimeClass string,
) (*computev1alpha.WorkloadDeployment, error) {
	kd := &computev1alpha.WorkloadDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      deployment.Name,
			Namespace: downstreamNS,
		},
	}

	result, err := controllerutil.CreateOrPatch(ctx, downstreamClient, kd, func() error {
		if kd.Labels == nil {
			kd.Labels = make(map[string]string)
		}
		kd.Labels[locationLabel] = deployment.Spec.LocationRef.Name
		kd.Labels[downstreamclient.UpstreamOwnerNamespaceLabel] = deployment.Namespace
		// A class-aware PropagationPolicy selects on this label, so the label
		// must track the policy that propagates this deployment. A leftover
		// label would leave the hub copy claimed by a policy the federator no
		// longer maintains.
		if runtimeClass != "" {
			kd.Labels[computev1alpha.RuntimeClassLabel] = runtimeClass
		} else {
			delete(kd.Labels, computev1alpha.RuntimeClassLabel)
		}
		kd.Spec = deployment.Spec
		// The cell initializes an unset replica target to minReplicas. Send that
		// same target through Karmada so it does not repeatedly undo the cell's
		// initialization and trigger a spec/status update loop.
		if kd.Spec.Replicas == nil {
			kd.Spec.Replicas = new(kd.Spec.ScaleSettings.MinReplicas)
		}
		// Propagate controller-managed annotations from the project WD to the
		// downstream WD. The cell reads the expected-referenced-data annotation
		// to gate-clear instances; without this copy it would never arrive.
		// Absence must mirror downstream too: the cell gate treats an absent
		// annotation as "resolver hasn't run" (wait), distinct from an empty
		// list ("nothing needed"). The resolver deletes the annotation — along
		// with the companions — when the template drops all references, so a
		// stale downstream copy would gate new instances forever on companions
		// that no longer exist.
		if anno, ok := deployment.Annotations[computev1alpha.ExpectedReferencedDataAnnotation]; ok {
			if kd.Annotations == nil {
				kd.Annotations = make(map[string]string)
			}
			kd.Annotations[computev1alpha.ExpectedReferencedDataAnnotation] = anno
		} else {
			delete(kd.Annotations, computev1alpha.ExpectedReferencedDataAnnotation)
		}
		// The resolver's refusal (a referenced object missing, unreadable, or too
		// large) reaches the cell only through this annotation, because status
		// never flows hub->cell. Without it the cell reports the deployment as
		// provisioning forever, and so does the workload above it.
		if anno, ok := deployment.Annotations[computev1alpha.ReferencedDataErrorAnnotation]; ok {
			if kd.Annotations == nil {
				kd.Annotations = make(map[string]string)
			}
			kd.Annotations[computev1alpha.ReferencedDataErrorAnnotation] = anno
		} else {
			delete(kd.Annotations, computev1alpha.ReferencedDataErrorAnnotation)
		}
		// Propagate the suspend request so the cell can act on it: Status is
		// never pushed hub->cell (only pulled cell->hub in
		// syncStatusFromDownstream), so SuspendedAnnotation is the only channel
		// the ComputeSuspend/ComputeResume hooks have to reach the cell.
		if anno, ok := deployment.Annotations[computev1alpha.SuspendedAnnotation]; ok {
			if kd.Annotations == nil {
				kd.Annotations = make(map[string]string)
			}
			kd.Annotations[computev1alpha.SuspendedAnnotation] = anno
		} else {
			delete(kd.Annotations, computev1alpha.SuspendedAnnotation)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to upsert downstream deployment %s/%s: %w", downstreamNS, deployment.Name, err)
	}

	log.FromContext(ctx).Info("upserted downstream deployment", "result", result, "downstreamNamespace", downstreamNS)
	return kd, nil
}

// ensurePropagationPolicy creates or updates a PropagationPolicy in the downstream
// namespace that selects all WorkloadDeployments with the given location label
// and targets clusters carrying the same label.
//
// A non-empty runtimeClass narrows both halves of that match to the (location,
// class) pair. Only deployments in the class are selected, and only cells that
// advertise they serve the class are targeted. An empty runtimeClass adds no
// class selector, so cells that advertise no class remain eligible.
//
// The policy selects deployments only. Referenced data travels as the
// deployment's declared dependencies, which is what lets one shared companion
// reach several locations at once.
func (r *WorkloadDeploymentFederator) ensurePropagationPolicy(
	ctx context.Context,
	downstreamNS string,
	locationName string,
	runtimeClass string,
) error {
	deploymentLabels := map[string]string{locationLabel: locationName}
	clusterLabels := map[string]string{locationLabel: locationName}
	if runtimeClass != "" {
		deploymentLabels[computev1alpha.RuntimeClassLabel] = runtimeClass
		clusterLabels[computev1alpha.RuntimeClassServedLabel(runtimeClass)] = computev1alpha.RuntimeClassServedLabelValue
	}

	pp := &karmadapolicyv1alpha1.PropagationPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      propagationPolicyNameFor(locationName, runtimeClass),
			Namespace: downstreamNS,
		},
	}

	result, err := controllerutil.CreateOrPatch(ctx, r.FederationClient, pp, func() error {
		pp.Spec = karmadapolicyv1alpha1.PropagationSpec{
			// Companion ConfigMaps and Secrets are deliberately NOT selected
			// here. A companion is shared: one object per referenced source,
			// used by every deployment in the namespace that references it. A
			// policy claim is exclusive and sticky to the first claimant, so
			// naming a companion on each location's policy delivers it to one
			// location and silently starves the rest.
			//
			// PropagateDeps hands companion delivery to the engine instead. The
			// dependency-interpretation hook on the WorkloadDeployment
			// interpreter reads the expected-referenced-data annotation, and the
			// engine maintains an attached binding per companion whose
			// destinations are the union of every referencing deployment's
			// placements. No policy claims a companion, so there is no claim to
			// win or lose, and delivery still reaches only cells that run a
			// referencing workload.
			//
			// The hub has to run karmada-controller-manager with
			// --feature-gates=PropagateDeps=true. The Karmada Helm chart pins
			// the gate off, overriding the upstream default, so a hub installed
			// from the chart without an explicit override ignores this field:
			// companions stay on the hub and every instance that references
			// data holds its gate with AwaitingPropagation.
			//
			// Upgrading a namespace that already has companion selectors
			// briefly removes the delivered copies: the engine strips the claim
			// and deletes the derived binding for an object a policy no longer
			// selects, and re-delivery goes through a new attached binding.
			// Both are driven by this single policy update, so the gap is short,
			// but it is a gap. Setting both fields in one write is deliberate —
			// splitting them across reconciles would widen it.
			PropagateDeps: true,
			// The field defaults to Abort, which stops propagation when an
			// object of the same name already exists on the cell. Everything
			// this policy delivers is compute-owned and lands in a
			// compute-owned cell namespace, so a name collision is never
			// another owner's object to protect — it is a stray copy, and
			// compute's copy is the authority. Aborting instead leaves the work
			// AppliedFailed on a hub object the customer cannot read, with no
			// signal on the deployment, so a single stray object on one cell
			// strands delivery indefinitely and invisibly.
			//
			// This also covers the companions, which no policy selects: an
			// attached dependency binding inherits its parent binding's
			// conflict resolution, so the deployment's policy is the only place
			// to set it for them.
			ConflictResolution: karmadapolicyv1alpha1.ConflictOverwrite,
			ResourceSelectors: []karmadapolicyv1alpha1.ResourceSelector{
				{
					APIVersion: computev1alpha.GroupVersion.String(),
					Kind:       kindWorkloadDeployment,
					LabelSelector: &metav1.LabelSelector{
						MatchLabels: deploymentLabels,
					},
				},
			},
			Placement: karmadapolicyv1alpha1.Placement{
				// Route to clusters that carry the same location label. POP-cell
				// clusters registered with the downstream control plane must be
				// labeled accordingly.
				ClusterAffinity: &karmadapolicyv1alpha1.ClusterAffinity{
					LabelSelector: &metav1.LabelSelector{
						MatchLabels: clusterLabels,
					},
				},
			},
		}
		if r.ConsoleSessionsEnabled {
			pp.Spec.ResourceSelectors = append(pp.Spec.ResourceSelectors, karmadapolicyv1alpha1.ResourceSelector{
				APIVersion: computev1alpha.GroupVersion.String(),
				Kind:       kindInstanceConsoleSession,
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: maps.Clone(deploymentLabels),
				},
			})
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to upsert PropagationPolicy for location %q in %s: %w", locationName, downstreamNS, err)
	}

	log.FromContext(ctx).Info("upserted PropagationPolicy", "result", result, "location", locationName, "runtimeClass", runtimeClass, "downstreamNamespace", downstreamNS)
	return nil
}

// syncStatusFromDownstream reads the aggregated status of the WorkloadDeployment
// from the downstream namespace and merges it back into the project-namespace
// object. It is a no-op when the downstream object does not yet exist.
//
// Merge semantics: the resolver (ReferencedDataController) owns the
// ReferencedDataReady condition and any conditions with SourceNotFound,
// SourceUnauthorized, or SourceTooLarge reasons. This method preserves those
// conditions, overwriting only the downstream-owned portion of the status
// (replica counts, Programmed, Ready, etc.). Without this merge a concurrent
// federator status sync would overwrite the resolver's condition with whatever
// (empty or stale) value the downstream WD carries.
func (r *WorkloadDeploymentFederator) syncStatusFromDownstream(
	ctx context.Context,
	projectClient client.Client,
	deployment *computev1alpha.WorkloadDeployment,
	downstreamNS string,
	binding *networkingv1alpha.NetworkBinding,
	classRefusal *metav1.Condition,
) error {
	var kd computev1alpha.WorkloadDeployment
	if err := r.FederationClient.Get(ctx, types.NamespacedName{
		Name:      deployment.Name,
		Namespace: downstreamNS,
	}, &kd); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get downstream deployment for status sync: %w", err)
	}

	// Build the merged status: start from downstream, then re-apply the
	// resolver-owned ReferencedDataReady condition from the project WD so we
	// never overwrite it with the downstream's copy.
	merged := kd.Status.DeepCopy()
	if resolverCond := apimeta.FindStatusCondition(deployment.Status.Conditions, computev1alpha.ReferencedDataReady); resolverCond != nil {
		apimeta.SetStatusCondition(&merged.Conditions, *resolverCond)
	}
	applyNetworkBindingRefusal(merged, binding, deployment.Generation)
	applyPlacementRefusal(merged, classRefusal, deployment.Generation)

	if equality.Semantic.DeepEqual(deployment.Status, *merged) {
		return nil
	}

	// Wrap in RetryOnConflict so a concurrent annotation Patch by the resolver
	// does not cause a hard error. The status write is idempotent from the
	// perspective of the downstream fields it carries.
	key := types.NamespacedName{Namespace: deployment.Namespace, Name: deployment.Name}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := projectClient.Get(ctx, key, deployment); err != nil {
			return err
		}
		// Re-compute merged on each attempt in case the resolver condition changed.
		merged = kd.Status.DeepCopy()
		if resolverCond := apimeta.FindStatusCondition(deployment.Status.Conditions, computev1alpha.ReferencedDataReady); resolverCond != nil {
			apimeta.SetStatusCondition(&merged.Conditions, *resolverCond)
		}
		applyNetworkBindingRefusal(merged, binding, deployment.Generation)
		applyPlacementRefusal(merged, classRefusal, deployment.Generation)
		if equality.Semantic.DeepEqual(deployment.Status, *merged) {
			return nil
		}
		deployment.Status = *merged
		if err := projectClient.Status().Update(ctx, deployment); err != nil {
			return err
		}
		return nil
	})
}

// pruneStaleClasslessPropagationPolicy removes the class-blind
// location-<location> policy once no hub deployment at that location
// propagates without a runtime class.
//
// A namespace federated before the RuntimeClasses gate was enabled holds such a
// policy, and the federator stops writing to it the moment every deployment in
// the namespace carries a class. Karmada breaks a tie between two policies of
// equal priority by name, taking the alphabetically smaller one, and
// location-<location> always sorts before location-<location>-class-<class>.
// The stale policy therefore keeps claiming every deployment the class policy
// was written for, and the class policy — including its PropagateDeps and its
// class-aware cluster affinity — never applies. The stale policy is not inert,
// so it has to be removed rather than left alone.
//
// Deleting it releases its claims; Karmada then re-matches each deployment and
// its dependencies against the class policy. The prune runs on the normal
// reconcile path rather than only on finalization so an existing namespace
// migrates on the next reconcile of any of its deployments.
//
// This is a no-op unless the gate is on and the caller's deployment carries a
// class. With the gate off every deployment resolves to the empty class, the
// class-blind policy is the live one, and no suffixed policy is ever written.
func (r *WorkloadDeploymentFederator) pruneStaleClasslessPropagationPolicy(
	ctx context.Context,
	downstreamNS string,
	locationName string,
	runtimeClass string,
) error {
	if !r.RuntimeClassesEnabled || runtimeClass == "" {
		return nil
	}

	// An empty location would build an empty-valued label selector below, which
	// matches the wrong deployment set and mis-decides the prune. The webhook
	// requires locationRef.name, so an empty value here is corruption.
	if locationName == "" {
		return fmt.Errorf("cannot evaluate stale class-blind PropagationPolicy in namespace %q: location name is empty", downstreamNS)
	}

	name := propagationPolicyNameFor(locationName, "")

	// Get first so the steady state — where the stale policy was already pruned
	// or never existed — costs one cached read and no List.
	var stale karmadapolicyv1alpha1.PropagationPolicy
	if err := r.FederationClient.Get(ctx, types.NamespacedName{Namespace: downstreamNS, Name: name}, &stale); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to read PropagationPolicy %s/%s: %w", downstreamNS, name, err)
	}

	selector, err := r.propagationPolicyUsageSelector(locationName, "")
	if err != nil {
		return err
	}

	var classless computev1alpha.WorkloadDeploymentList
	if err := r.FederationClient.List(ctx, &classless,
		client.InNamespace(downstreamNS),
		selector,
	); err != nil {
		return fmt.Errorf("failed to list class-blind downstream deployments for location %q: %w", locationName, err)
	}

	if len(classless.Items) > 0 {
		// A deployment at this location still propagates without a class, so the
		// policy is live for it and the tie-break it wins is the correct outcome.
		return nil
	}

	// The UID precondition keeps a concurrent reconcile that legitimately
	// recreated this policy for a newly class-blind deployment from losing it to
	// a decision made against the object we read.
	if err := r.FederationClient.Delete(ctx, &stale, client.Preconditions{UID: &stale.UID}); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed to delete stale class-blind PropagationPolicy %s/%s: %w", downstreamNS, name, err)
	}

	log.FromContext(ctx).Info("deleted stale class-blind PropagationPolicy (every deployment at this location carries a runtime class)",
		"policy", name, "location", locationName, "downstreamNamespace", downstreamNS)
	return nil
}

// cleanupPropagationPolicyIfUnused deletes the PropagationPolicy for the given
// location and runtime class if no WorkloadDeployments propagated by it remain
// in the downstream namespace.
//
// Usage is counted by the (location, class) pair because the policy is keyed
// by that pair. Counting the location alone would keep a class policy alive
// for deployments in another class, and would keep the no-class policy alive
// for deployments that no longer use it.
//
// This is the finalization path, and it only ever considers the finalizing
// deployment's own key. A policy that no deployment is keyed by any more — the
// class-blind policy of a namespace federated before the RuntimeClasses gate —
// is pruned on the reconcile path by pruneStaleClasslessPropagationPolicy.
func (r *WorkloadDeploymentFederator) cleanupPropagationPolicyIfUnused(
	ctx context.Context,
	downstreamNS string,
	locationName string,
	runtimeClass string,
) error {
	// The webhook requires locationRef.name, so an empty value here is corruption. An
	// empty-valued label selector would match the wrong deployment set and
	// mis-decide whether the PropagationPolicy is still in use.
	if locationName == "" {
		return fmt.Errorf("cannot evaluate PropagationPolicy usage in namespace %q: location name is empty", downstreamNS)
	}

	selector, err := r.propagationPolicyUsageSelector(locationName, runtimeClass)
	if err != nil {
		return err
	}

	var remaining computev1alpha.WorkloadDeploymentList
	if err := r.FederationClient.List(ctx, &remaining,
		client.InNamespace(downstreamNS),
		selector,
	); err != nil {
		return fmt.Errorf("failed to list remaining downstream deployments for location %q: %w", locationName, err)
	}

	if len(remaining.Items) > 0 {
		// Other deployments still need this PropagationPolicy.
		return nil
	}

	pp := &karmadapolicyv1alpha1.PropagationPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      propagationPolicyNameFor(locationName, runtimeClass),
			Namespace: downstreamNS,
		},
	}
	if err := r.FederationClient.Delete(ctx, pp); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed to delete PropagationPolicy for location %q in %s: %w", locationName, downstreamNS, err)
	}

	log.FromContext(ctx).Info("deleted PropagationPolicy (no more deployments for location)", "location", locationName, "runtimeClass", runtimeClass, "downstreamNamespace", downstreamNS)
	return nil
}

// propagationRuntimeClass returns the runtime class a deployment propagates
// under, or "" when propagation must ignore runtime classes.
//
// With the gate off, no cell advertises a class, so a class-selecting policy
// would match no cluster and the deployment would never be placed. A deployment
// that selects no class also propagates without a class selector.
func (r *WorkloadDeploymentFederator) propagationRuntimeClass(deployment *computev1alpha.WorkloadDeployment) string {
	if !r.RuntimeClassesEnabled {
		return ""
	}
	return deployment.Spec.Template.Spec.Runtime.Class
}

// propagationPolicyUsageSelector returns the selector matching exactly the
// deployments a (location, class) policy propagates.
//
// The no-class policy matches only deployments that carry no class label, so a
// class-labeled deployment does not keep that policy alive.
func (r *WorkloadDeploymentFederator) propagationPolicyUsageSelector(locationName, runtimeClass string) (client.ListOption, error) {
	if runtimeClass != "" {
		return client.MatchingLabels{
			locationLabel:                    locationName,
			computev1alpha.RuntimeClassLabel: runtimeClass,
		}, nil
	}

	if !r.RuntimeClassesEnabled {
		return client.MatchingLabels{locationLabel: locationName}, nil
	}

	unclassed, err := labels.NewRequirement(computev1alpha.RuntimeClassLabel, selection.DoesNotExist, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to build runtime class selector for location %q: %w", locationName, err)
	}
	return client.MatchingLabelsSelector{
		Selector: labels.SelectorFromSet(labels.Set{locationLabel: locationName}).Add(*unclassed),
	}, nil
}

// runtimeClassPlacementRefusal reports that no cell serving the deployment's
// location advertises its runtime class. The Cluster read targets the federation hub,
// which the hand-written compute-manager ClusterRole in
// config/base/downstream-rbac grants. The generated role covers the project
// control planes and is not involved.
//
// Karmada records the failure only on a hub object the customer cannot read.
// The returned condition names both the runtime class and the location,
// because the customer can change either one.
func (r *WorkloadDeploymentFederator) runtimeClassPlacementRefusal(
	ctx context.Context,
	locationName string,
	runtimeClass string,
) (*metav1.Condition, error) {
	if runtimeClass == "" {
		return nil, nil
	}

	var cells karmadaclusterv1alpha1.ClusterList
	if err := r.FederationClient.List(ctx, &cells, client.MatchingLabels{
		locationLabel: locationName,
		computev1alpha.RuntimeClassServedLabel(runtimeClass): computev1alpha.RuntimeClassServedLabelValue,
	}); err != nil {
		return nil, fmt.Errorf("failed to list cells serving runtime class %q at location %q: %w", runtimeClass, locationName, err)
	}

	if len(cells.Items) > 0 {
		return nil, nil
	}

	return &metav1.Condition{
		Type:   computev1alpha.WorkloadDeploymentAvailable,
		Status: metav1.ConditionFalse,
		Reason: computev1alpha.WorkloadDeploymentReasonRuntimeClassNotServed,
		Message: fmt.Sprintf(
			"No cell in %s serves runtime class %q, so no instance for this deployment can be placed. Select a runtime class the location offers, or a location that offers this class.",
			locationName, runtimeClass),
	}, nil
}

// applyPlacementRefusal merges a placement refusal into the status the
// federator is about to write, so the reason nothing was placed appears on the
// deployment the customer can read.
//
// An already-available deployment keeps its existing condition. Observed
// instance state takes precedence over a predicted refusal, matching how a
// refused network binding is applied.
func applyPlacementRefusal(
	status *computev1alpha.WorkloadDeploymentStatus,
	refusal *metav1.Condition,
	observedGeneration int64,
) {
	if refusal == nil {
		return
	}
	if apimeta.IsStatusConditionTrue(status.Conditions, computev1alpha.WorkloadDeploymentAvailable) {
		return
	}
	applied := *refusal
	applied.ObservedGeneration = observedGeneration
	apimeta.SetStatusCondition(&status.Conditions, applied)
}

// SetupWithManager registers the controller with the multicluster manager.
// It must only be called when FederationClient is non-nil.
//
// The controller watches two control planes:
//
//   - The VCP/project WorkloadDeployment (via For), so spec changes in the
//     project namespace trigger federation to the downstream control plane.
//   - The downstream Karmada WorkloadDeployment (via WatchesRawSource against
//     FederationCluster), so when Karmada aggregates new status onto the
//     downstream WD the corresponding project WD is reconciled immediately and
//     the status is mirrored back. Without this second watch the federator only
//     caught up on the next informer resync (~10h), causing status lag.
func (r *WorkloadDeploymentFederator) SetupWithManager(mgr mcmanager.Manager) error {
	r.mgr = mgr
	r.finalizers = finalizer.NewFinalizers()
	if err := r.finalizers.Register(federatorFinalizer, r); err != nil {
		return fmt.Errorf("failed to register federator finalizer: %w", err)
	}

	// This finalizer is the only thing that can remove a hub WorkloadDeployment,
	// so a federator without a client would release finalizers it cannot honour.
	// Fail at startup instead.
	if r.FederationClient == nil {
		return fmt.Errorf("workload deployment federator requires a federation client")
	}

	b := mcbuilder.ControllerManagedBy(mgr).
		For(&computev1alpha.WorkloadDeployment{}, mcbuilder.WithEngageWithLocalCluster(false)).
		Named("workload-deployment-federator").
		// One worker, set here so a manager-wide default cannot raise it.
		// Finalizing deletes a location's PropagationPolicy once no other
		// deployment uses it, and a second worker could add one in between.
		WithOptions(mccontroller.Options{MaxConcurrentReconciles: 1})

	// Watch the downstream Karmada WorkloadDeployment whose status we mirror.
	// FederationCluster is a watchable handle for the federation control plane;
	// it is nil in unit tests, where only the For watch is exercised.
	//
	// The handler MUST preserve the ClusterName that mapDownstreamDeploymentToRequest
	// sets. milosource binds the raw source to the empty cluster name, and the
	// default TypedEnqueueRequestsFromMapFunc wraps the map in TypedInjectCluster,
	// which overwrites each request's ClusterName with that bound empty name — so
	// every request would resolve to the local host cluster (no compute CRDs) and
	// fail with "no matches for kind WorkloadDeployment". The preservation variant
	// skips that injection so our project-cluster ClusterName survives to Reconcile.
	if r.FederationCluster != nil {
		preserveClusterName := func(_ multicluster.ClusterName, _ cluster.Cluster) handler.TypedEventHandler[*computev1alpha.WorkloadDeployment, mcreconcile.Request] {
			return mchandler.TypedEnqueueRequestsFromMapFuncWithClusterPreservation(r.mapDownstreamDeploymentToRequest)
		}
		b = b.WatchesRawSource(milosource.MustNewClusterSource(
			r.FederationCluster,
			&computev1alpha.WorkloadDeployment{},
			preserveClusterName,
		))

		// Watch the NetworkBindings this controller writes, so what NSO says
		// about a declared presence reaches the deployment's own status without
		// waiting for a resync, and so a recreate after a location change is
		// driven by the old binding disappearing.
		preserveOnBinding := func(_ multicluster.ClusterName, _ cluster.Cluster) handler.TypedEventHandler[*networkingv1alpha.NetworkBinding, mcreconcile.Request] {
			return mchandler.TypedEnqueueRequestsFromMapFuncWithClusterPreservation(r.mapNetworkBindingToRequest)
		}
		b = b.WatchesRawSource(milosource.MustNewClusterSource(
			r.FederationCluster,
			&networkingv1alpha.NetworkBinding{},
			preserveOnBinding,
			networkBindingChanged(),
		))
	}

	return b.Complete(r)
}

// mapDownstreamDeploymentToRequest maps an event on a downstream Karmada
// WorkloadDeployment to a reconcile request for the corresponding
// project-namespace WorkloadDeployment.
//
// Correlation mirrors the identity the federator establishes when it mirrors the
// object downstream (see upsertDownstreamDeployment / ensureDownstreamNamespace):
//
//   - The WD name is stable across all planes, so the request name equals the
//     downstream WD name.
//   - upsertDownstreamDeployment stamps the downstream WD with
//     UpstreamOwnerNamespaceLabel = the project namespace, which becomes the
//     request namespace.
//   - The project cluster name is not on the WD itself; ensureDownstreamNamespace
//     stamps it as UpstreamOwnerClusterNameLabel on the downstream namespace
//     (encoded "cluster-<name>" with "/" -> "_"). We read the namespace from the
//     federation plane to recover and decode it.
//
// Both correlation labels are stamped unconditionally by this controller
// (upsertDownstreamDeployment / ensureDownstreamNamespace), so a downstream WD
// or namespace lacking one is corruption, not a foreign object. Map functions
// cannot return errors and there is no polling backstop — a dropped event
// means permanently stale status on the project WD — so those drops are logged
// at error level to make the corruption visible.
func (r *WorkloadDeploymentFederator) mapDownstreamDeploymentToRequest(
	ctx context.Context,
	downstream *computev1alpha.WorkloadDeployment,
) []mcreconcile.Request {
	logger := log.FromContext(ctx)

	projectNamespace := downstream.Labels[downstreamclient.UpstreamOwnerNamespaceLabel]
	if projectNamespace == "" {
		logger.Error(nil, "downstream WorkloadDeployment is missing the upstream-namespace label; dropping status event",
			"downstreamNamespace", downstream.Namespace, "name", downstream.Name,
			"label", downstreamclient.UpstreamOwnerNamespaceLabel)
		return nil
	}

	var ns corev1.Namespace
	if err := r.FederationCluster.GetClient().Get(ctx, types.NamespacedName{Name: downstream.Namespace}, &ns); err != nil {
		logger.V(1).Info("unable to resolve downstream namespace for status mapping; dropping event",
			"downstreamNamespace", downstream.Namespace, "error", err)
		return nil
	}
	encodedClusterName := ns.Labels[downstreamclient.UpstreamOwnerClusterNameLabel]
	if encodedClusterName == "" {
		logger.Error(nil, "downstream namespace is missing the upstream-cluster-name label; dropping status event",
			"downstreamNamespace", downstream.Namespace, "name", downstream.Name,
			"label", downstreamclient.UpstreamOwnerClusterNameLabel)
		return nil
	}
	clusterName := projectClusterNameFromLabel(encodedClusterName)
	if clusterName == "" {
		logger.Error(nil, "undecodable upstream-cluster-name label on downstream namespace; dropping status event",
			"downstreamNamespace", downstream.Namespace, "name", downstream.Name,
			"label", downstreamclient.UpstreamOwnerClusterNameLabel, "encoded", encodedClusterName)
		return nil
	}

	// Verify the project cluster is engaged before enqueuing. The Milo
	// multicluster provider keys clusters by bare project name, and GetCluster
	// returns an error for an unknown name. Without this guard, an unresolvable
	// name — or the empty string, which mcmanager routes to the local host
	// cluster that has no compute CRDs — would make Reconcile fail with
	// "no matches for kind WorkloadDeployment" in a hot loop. Dropping the event
	// is safe: once the provider engages the project cluster, the For watch
	// reconciles it and the next downstream status event maps cleanly.
	if _, err := r.mgr.GetCluster(ctx, multicluster.ClusterName(clusterName)); err != nil {
		logger.V(1).Info("project cluster not engaged for downstream status mapping; dropping event",
			"clusterName", clusterName, "downstreamNamespace", downstream.Namespace, "error", err)
		return nil
	}

	return []mcreconcile.Request{
		{
			ClusterName: multicluster.ClusterName(clusterName),
			Request: ctrl.Request{
				NamespacedName: types.NamespacedName{
					Namespace: projectNamespace,
					Name:      downstream.Name,
				},
			},
		},
	}
}

// projectClusterNameFromLabel extracts the project cluster name that the Milo
// multicluster provider uses as its cluster key from a downstream namespace's
// UpstreamOwnerClusterNameLabel value.
//
// MappedNamespaceResourceStrategy encodes the label as "cluster-<org>_<project>"
// (with "/" replaced by "_"), e.g. "cluster-datum-cloud" (no org) or
// "cluster-_test-project-abc" (empty org). The provider, however, keys clusters
// by bare project name only (multicluster provider: key = project.Name), so we
// strip the "cluster-" prefix, decode "_" back to "/", and return the final path
// segment — the project name. Examples:
//
//	"cluster-datum-cloud"        -> "datum-cloud"
//	"cluster-_test-project-abc"  -> "test-project-abc"
func projectClusterNameFromLabel(encoded string) string {
	name := DecodeClusterName(encoded)
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	return name
}

// propagationPolicyNameFor returns the PropagationPolicy name for a given
// location and runtime class. The name is stable and deterministic so that
// multiple reconciles of different deployments sharing the same pair converge
// on the same policy.
//
// An empty runtimeClass yields a location-only name. Renaming an existing
// policy would orphan it and briefly leave running deployments unpropagated.
func propagationPolicyNameFor(locationName, runtimeClass string) string {
	sanitized := sanitizePolicyNameSegment(locationName)
	if runtimeClass == "" {
		return fmt.Sprintf("location-%s", sanitized)
	}
	return fmt.Sprintf("location-%s-class-%s", sanitized, sanitizePolicyNameSegment(runtimeClass))
}

func sanitizePolicyNameSegment(segment string) string {
	return strings.ToLower(strings.ReplaceAll(segment, " ", "-"))
}
