// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/finalizer"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	mcbuilder "sigs.k8s.io/multicluster-runtime/pkg/builder"
	mccontext "sigs.k8s.io/multicluster-runtime/pkg/context"
	mccontroller "sigs.k8s.io/multicluster-runtime/pkg/controller"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"

	computev1alpha "go.datum.net/compute/api/v1alpha"
	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	quotav1alpha1 "go.miloapis.com/milo/pkg/apis/quota/v1alpha1"
	"go.miloapis.com/milo/pkg/downstreamclient"

	"go.datum.net/compute/internal/controller/instancecontrol"
	"go.datum.net/compute/internal/features"
	quotametrics "go.datum.net/compute/internal/quota"
	"go.datum.net/compute/internal/referenceddata"
	"go.datum.net/compute/pkg/instancetype"
)

const (
	// instanceQuotaFinalizer ensures the quota ResourceClaim is deleted when
	// an Instance is removed.
	instanceQuotaFinalizer = "quota.compute.datumapis.com/claim-cleanup"

	// instanceControllerFinalizer is registered with the finalizer framework and
	// triggers downstream write-back cleanup on deletion.
	instanceControllerFinalizer = "compute.datumapis.com/instance-controller"

	// instanceQuotaClaimSourceLabel is stamped on ResourceClaim objects with the
	// name of the edge cluster that created them. The claim watch predicate uses
	// this label to filter out claims written by other edge controllers targeting
	// the same project control planes.
	instanceQuotaClaimSourceLabel = "compute.datumapis.com/source-cluster"

	// instanceQuotaClaimNamespaceLabel records the source Instance's namespace on
	// the ResourceClaim. The claim lives in the project's quota namespace (not the
	// Instance's namespace), so the claim watch reads this label to map a grant
	// back to the owning Instance.
	instanceQuotaClaimNamespaceLabel = "compute.datumapis.com/instance-namespace"

	// instanceQuotaClaimNamePrefix namespaces an Instance's ResourceClaim name by
	// resource type. Claims for different resource kinds share the project quota
	// namespace, so the Instance name alone (unique among Instances, but not
	// across kinds) could collide with another kind's claim — the prefix prevents
	// that. The claim watch strips it to recover the Instance name.
	instanceQuotaClaimNamePrefix = "instance-"

	quotaResourceTypeInstances = "compute.datumapis.com/instances"

	miloProjectAPIGroup = "resourcemanager.miloapis.com"

	miloProjectKind = "Project"

	msgNotProgrammed = "Instance has not been programmed"

	msgInstanceReady = "Instance is ready"

	msgInstanceProgrammed = "Instance has been programmed"

	msgInstanceAvailable = "Instance is available"

	// reasonNetworkFailedToCreate is the reason code for network creation failure.
	reasonNetworkFailedToCreate = "NetworkFailedToCreate"
)

// Event action strings name the controller operation an event describes. The
// events.k8s.io API separates the machine-readable action (what the controller
// was doing, UpperCamelCase) from the reason (the outcome), so the reason
// constants carry the failure mode while these name the operation.
const (
	eventActionResolvingReferencedData = "ResolvingReferencedData"
	eventActionRemovingSchedulingGate  = "RemovingSchedulingGate"
	eventActionClaimingQuota           = "ClaimingQuota"
	eventActionReleasingQuota          = "ReleasingQuota"
)

// maxEventNoteLen bounds an event note's length. events.k8s.io/v1 rejects notes
// longer than 1024 characters server-side, and the awaiting-propagation note
// joins an unbounded list of missing companions, so the note is truncated
// before emission to keep events from being silently dropped.
const maxEventNoteLen = 1024

// instanceTypeD1Standard2 is the platform instance type name for the
// 1 vCPU / 2 GiB size used as the catalog baseline for quota accounting.
const instanceTypeD1Standard2 = instancetype.D1Standard2

// Quota-pending requeue backoff. The instance controller is normally re-queued by
// the ResourceClaim watch when a claim is granted, but that grant event lives on
// the project control plane and can be missed (informer engagement races, watch
// relist gaps), wedging the instance at QuotaGranted!=True indefinitely. While
// quota is pending we requeue on a backing-off schedule as a safety net so a
// missed grant self-heals. The interval lengthens the longer the instance waits:
//
//	elapsed < 60s : every 1s   (catch a grant landing almost immediately)
//	60s – 5m      : every 15s
//	5m – 10m      : every 60s
//	>= 10m        : every 300s
const (
	quotaPendingRequeueFast   = 1 * time.Second
	quotaPendingRequeueMedium = 15 * time.Second
	quotaPendingRequeueSlow   = 60 * time.Second
	quotaPendingRequeueIdle   = 300 * time.Second

	quotaPendingFastWindow   = 60 * time.Second
	quotaPendingMediumWindow = 5 * time.Minute
	quotaPendingSlowWindow   = 10 * time.Minute
)

// clusterGetter is the subset of mcmanager.Manager used by InstanceReconciler.
// Keeping it narrow allows unit tests to substitute a minimal fake.
type clusterGetter interface {
	GetCluster(ctx context.Context, clusterName multicluster.ClusterName) (cluster.Cluster, error)
}

// errProjectIdentityUnresolvable is the sentinel wrapped by project-identity
// resolvers when the edge namespace is missing one of the identity labels
// stamped by NSO's MappedNamespaceResourceStrategy. Both labels are written
// atomically at namespace creation, before any Instance can exist in the
// namespace, so absence is misconfiguration — not a propagation race — and
// retrying cannot fix it. Callers use errors.Is to distinguish this from
// transient resolution failures.
var errProjectIdentityUnresolvable = errors.New("project identity unresolvable")

// InstanceProjectIDFunc derives the Milo project ID for a given Instance.
// In Milo mode the project ID equals the multicluster ClusterName. In
// single-cell mode it is decoded from the upstream-cluster-name namespace label.
// Returns an error wrapping errProjectIdentityUnresolvable when the identity
// label is missing (misconfiguration); transient failures return ordinary
// errors that should trigger a requeue.
type InstanceProjectIDFunc func(
	ctx context.Context,
	clusterName multicluster.ClusterName,
	instance *computev1alpha.Instance,
) (string, error)

// InstanceProjectNamespaceFunc derives the in-project namespace where
// ResourceClaims for a given Instance should be created. In Milo mode this
// equals instance.Namespace. In single-cell mode it comes from the
// upstream-namespace namespace label.
// Returns an error wrapping errProjectIdentityUnresolvable when the identity
// label is missing (misconfiguration); transient failures return ordinary
// errors that should trigger a requeue.
type InstanceProjectNamespaceFunc func(
	ctx context.Context,
	clusterName multicluster.ClusterName,
	instance *computev1alpha.Instance,
) (string, error)

// InstanceReconciler reconciles an Instance object
type InstanceReconciler struct {
	// InternalDNSEnabled enables publication identity and status isolation.
	InternalDNSEnabled bool
	mgr                clusterGetter
	scheme             *runtime.Scheme
	quotaClientManager *quotametrics.ProjectQuotaClientManager
	edgeClusterName    string
	// recorder emits Kubernetes events on the Instance object for quota failure
	// modes so operators can diagnose issues via `kubectl describe`.
	recorder events.EventRecorder
	// events records the instance's lifecycle for the project activity timeline.
	events *lifecycleEventWriter
	// projectIDForInstance derives the Milo project ID used for quota
	// ResourceClaim management. In Milo mode it returns string(clusterName); in
	// single-cell mode it reads the upstream-cluster-name label from the edge
	// namespace and decodes "cluster-<name>" → "<name>".
	projectIDForInstance InstanceProjectIDFunc
	// projectNamespaceForInstance derives the in-project namespace where
	// ResourceClaims must be created. In Milo mode the ResourceClaim lives in
	// instance.Namespace (the project-level namespace); in single-cell mode the
	// edge namespace is ns-{uid} which does not exist in the project control
	// plane — the real namespace is the upstream-namespace label value (e.g.
	// "default"). When nil, falls back to instance.Namespace.
	projectNamespaceForInstance InstanceProjectNamespaceFunc
	// clusterNameForProject maps a Milo project ID back to the multicluster
	// ClusterName that owns that project's workloads. In Milo mode the
	// ClusterName equals the project ID. In single-cell mode the only registered
	// cluster is "single" regardless of project ID. When nil, falls back to
	// multicluster.ClusterName(projectID), which is correct for Milo mode.
	clusterNameForProject func(projectID string) multicluster.ClusterName
	// FederationClient is an optional client pointing at the upstream
	// Karmada/federation control plane (configured via --federation-kubeconfig).
	// When non-nil, the reconciler writes a copy of each Instance back to the
	// federation control plane so that the InstanceProjector (running in the
	// management cluster) can aggregate status across all POP cells. Set to nil to
	// disable federation write-back (e.g. in non-federation deployments).
	FederationClient client.Client
	// NetworkingEnabled mirrors the NetworkingIntegration feature gate. When false
	// the reconciler neither reads interface claims nor publishes their addresses:
	// cells without the networking CRDs installed would otherwise fail every
	// reconcile on a "no matches for kind NetworkInterfaceClaim" RESTMapper error,
	// aborting before the scheduling gates are cleared and wedging the instance in
	// Pending. The WorkloadDeployment controller honors the same gate for claim
	// creation and the Network scheduling gate.
	NetworkingEnabled bool
	finalizers        finalizer.Finalizers
}

// +kubebuilder:rbac:groups=compute.datumapis.com,resources=instances,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=compute.datumapis.com,resources=instances/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=compute.datumapis.com,resources=instances/finalizers,verbs=update
// +kubebuilder:rbac:groups=quota.miloapis.com,resources=resourceclaims,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=networkinterfaceclaims,verbs=get;list;watch
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=networkinterfaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=networking.datumapis.com,resources=networkinterfaces/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

//nolint:gocyclo // conditions are reconciled, persisted, then returned as errors; the ordered pipeline is inherently branchy
func (r *InstanceReconciler) Reconcile(ctx context.Context, req mcreconcile.Request) (out ctrl.Result, err error) {
	defer func(ctx context.Context) { out, err = settleRoutineErrors(ctx, "instance", out, err) }(ctx)
	logger := log.FromContext(ctx)

	cl, err := r.mgr.GetCluster(ctx, req.ClusterName)
	if err != nil {
		return ctrl.Result{}, err
	}

	ctx = mccontext.WithCluster(ctx, req.ClusterName)
	var instance computev1alpha.Instance
	if err := cl.GetClient().Get(ctx, req.NamespacedName, &instance); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Run the finalizer framework first. This handles downstream write-back cleanup
	// via the Finalize method registered below.
	finalizationResult, err := r.finalizers.Finalize(ctx, &instance)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to finalize: %w", err)
	}
	if finalizationResult.Updated {
		if err = cl.GetClient().Update(ctx, &instance); client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, fmt.Errorf("failed to update based on finalization result: %w", err)
		}
		return ctrl.Result{}, nil
	}

	logger.Info("reconciling instance")
	defer logger.Info("reconcile complete")

	if !instance.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.reconcileDeletion(ctx, cl.GetClient(), req.ClusterName, &instance)
	}

	// Honor project suspension: stop all normal provisioning and mark the
	// instance unavailable. Placement, quota claim, and disk attachments are
	// intentionally left intact so the instance can restart from disk when
	// Status.Suspended is cleared on reinstatement.
	if instance.Status.Suspended {
		return ctrl.Result{}, r.reconcileSuspendedState(ctx, cl.GetClient(), &instance)
	}

	if !controllerutil.ContainsFinalizer(&instance, instanceQuotaFinalizer) {
		controllerutil.AddFinalizer(&instance, instanceQuotaFinalizer)
		if err := cl.GetClient().Update(ctx, &instance); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed adding quota finalizer: %w", err)
		}
		return ctrl.Result{}, nil
	}

	priorReadyReason := readyReason(&instance)

	statusChanged, quotaErr := r.reconcileQuotaCondition(ctx, req.ClusterName, &instance)

	// Safety-net requeue while quota is not yet granted, computed up front so
	// every return path below honors it. A conflict during the pending window
	// must not drop the instance onto controller-runtime's exponential
	// error-backoff (which can stretch to minutes), which would defeat recovery
	// from a missed ResourceClaim grant event. Logged so the requeue is
	// observable: a re-firing requeue prints this every pass while pending.
	quotaReq := quotaPendingRequeueAfter(&instance, time.Now())
	if quotaReq > 0 {
		logger.Info("quota pending; scheduling safety-net requeue",
			"after", quotaReq.String(), "cluster", req.ClusterName.String(), "instance", instance.Name)
	}

	// Reconcile the ReferencedData condition: diff expected companions against
	// those present on the cell. The result tells us whether the gate may be
	// cleared in the spec-patch pass below.
	refDataResult, requeueAfter, err := r.reconcileReferencedDataCondition(ctx, cl.GetClient(), &instance)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed reconciling referenced data condition: %w", err)
	}
	statusChanged = refDataResult.conditionChanged || statusChanged

	// Publish the addresses the instance's interface claims hold. This runs
	// before the Ready condition so a claim rejection reported there is visible
	// alongside the per-interface conditions that explain it. Its error is held
	// like the ones below, so whatever was learned is persisted first.
	interfacesChanged, interfacesErr := r.reconcileNetworkInterfaceStatus(ctx, cl.GetClient(), &instance)
	statusChanged = interfacesChanged || statusChanged

	runtimeChanged, runtimeRecheck, runtimeErr := r.reconcileRuntimeReadyCondition(ctx, cl.GetClient(), &instance)
	statusChanged = runtimeChanged || statusChanged

	// Transient errors from the quota and Ready-condition reconciles are
	// returned only after any condition change has been persisted, so the
	// failure reason is visible on the Instance while controller-runtime
	// requeues with backoff.
	readyChanged, readyErr := r.reconcileInstanceReadyCondition(ctx, cl.GetClient(), &instance, r.checkForNetworkCreationFailure)
	readyChanged = repairReadyTransitionTime(&instance) || readyChanged
	if readyErr == nil && interfacesErr != nil {
		readyErr = fmt.Errorf("failed reconciling network interface status: %w", interfacesErr)
	}
	if readyErr == nil && runtimeErr != nil {
		readyErr = fmt.Errorf("failed reconciling runtime ready condition: %w", runtimeErr)
	}

	// Publish availability to the interfaces the instance holds while every
	// condition is settled in memory. This sits above the quota and status-update
	// returns below, because an instance stuck on one of them is precisely an
	// instance that should stop receiving traffic.
	if err := r.reconcileHolderAvailability(ctx, cl.GetClient(), &instance); err != nil && readyErr == nil {
		readyErr = err
	}

	if statusChanged || readyChanged {
		if err := cl.GetClient().Status().Update(ctx, &instance); err != nil {
			if quotaReq > 0 && apierrors.IsConflict(err) {
				logger.Info("status update conflicted while quota pending; requeuing instead of error-backoff",
					"after", quotaReq.String(), "instance", instance.Name)
				return ctrl.Result{RequeueAfter: quotaReq}, nil
			}
			return ctrl.Result{}, err
		}
		r.events.recordInstanceReadyTransition(ctx, cl, &instance, priorReadyReason)
		if readyErr != nil {
			return ctrl.Result{}, readyErr
		}
		// Return with the quota error (nil or transient) so controller-runtime
		// requeues with backoff on failures. On the success path (quotaErr==nil)
		// we fall through to reconcileSchedulingGates below instead of returning
		// early, so gates are cleared in the same reconcile pass rather than
		// waiting for a requeue that may never come (ResourceClaim is immutable
		// and local Instances are not watched).
		if quotaErr != nil {
			if err := r.writeBackToUpstream(ctx, &instance); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, quotaErr
		}
	} else if readyErr != nil {
		return ctrl.Result{}, readyErr
	} else if quotaErr != nil {
		// No status change but quota evaluation failed — return error to requeue.
		return ctrl.Result{}, quotaErr
	}

	// Spec-patch pass: remove scheduling gates for conditions that are now
	// persisted as True. Handles both the Quota gate and the ReferencedData gate
	// in a single patch to avoid duplicate API calls.
	if err := r.reconcileSchedulingGates(ctx, cl.GetClient(), &instance); err != nil {
		return ctrl.Result{}, err
	}

	if err := r.writeBackToUpstream(ctx, &instance); err != nil {
		if quotaReq > 0 && apierrors.IsConflict(err) {
			logger.Info("upstream writeback conflicted while quota pending; requeuing instead of error-backoff",
				"after", quotaReq.String(), "instance", instance.Name)
			return ctrl.Result{RequeueAfter: quotaReq}, nil
		}
		return ctrl.Result{}, err
	}

	// Honor the quota safety-net requeue, the referenced-data resolver requeue,
	// and the end of a runtime crash window: pick the soonest non-zero deadline
	// so no pending wait is dropped.
	effectiveRequeue := quotaReq
	_, _, interfaceRecheck := unprogrammedInterface(&instance, time.Now())
	for _, after := range []time.Duration{requeueAfter, runtimeRecheck, interfaceRecheck} {
		if after > 0 && (effectiveRequeue == 0 || after < effectiveRequeue) {
			effectiveRequeue = after
		}
	}
	if effectiveRequeue > 0 {
		logger.Info("requeuing instance", "after", effectiveRequeue.String(),
			"cluster", req.ClusterName.String(), "instance", instance.Name)
	}

	return ctrl.Result{RequeueAfter: effectiveRequeue}, nil
}

// reconcileSchedulingGates removes scheduling gates whose corresponding
// conditions have been persisted as True. It handles both the Quota gate and
// the ReferencedData gate in a single patch to avoid duplicate API calls.
//
// Both gates are guarded by ObservedGeneration == instance.Generation to
// prevent a stale True condition from generation N unblocking a generation N+1
// instance before quota/referenced-data for the new spec has been re-evaluated.
func (r *InstanceReconciler) reconcileSchedulingGates(
	ctx context.Context,
	cl client.Client,
	instance *computev1alpha.Instance,
) error {
	if instance.Spec.Controller == nil || len(instance.Spec.Controller.SchedulingGates) == 0 {
		return nil
	}

	quotaGrantedCond := apimeta.FindStatusCondition(instance.Status.Conditions, computev1alpha.InstanceQuotaGranted)
	refDataCond := apimeta.FindStatusCondition(instance.Status.Conditions, computev1alpha.ReferencedDataReady)

	newGates := make([]computev1alpha.SchedulingGate, 0, len(instance.Spec.Controller.SchedulingGates))
	gatesRemoved := false
	for _, gate := range instance.Spec.Controller.SchedulingGates {
		// Guard on ObservedGeneration to prevent a stale True condition from a
		// prior generation clearing a freshly-stamped gate before the condition
		// has been re-evaluated at the current generation.
		removeQuota := gate.Name == instancecontrol.QuotaSchedulingGate.String() &&
			quotaGrantedCond != nil && quotaGrantedCond.Status == metav1.ConditionTrue &&
			quotaGrantedCond.ObservedGeneration == instance.Generation
		removeRefData := gate.Name == instancecontrol.ReferencedDataSchedulingGate.String() &&
			refDataCond != nil && refDataCond.Status == metav1.ConditionTrue &&
			refDataCond.ObservedGeneration == instance.Generation
		if removeQuota || removeRefData {
			gatesRemoved = true
			// Observe gate-wait duration and emit event when the ReferencedData
			// gate clears.
			if removeRefData {
				r.observeGateWaitDuration(instance)
				r.emitReferencedDataClearedEvent(instance)
			}
			continue
		}
		newGates = append(newGates, gate)
	}
	if gatesRemoved {
		patch := client.MergeFrom(instance.DeepCopy())
		instance.Spec.Controller.SchedulingGates = newGates
		if err := cl.Patch(ctx, instance, patch); err != nil {
			return fmt.Errorf("failed patching scheduling gates: %w", err)
		}
	}
	return nil
}

// referencedDataResult carries outputs of reconcileReferencedDataCondition.
type referencedDataResult struct {
	// conditionChanged is true when the ReferencedDataReady condition was updated.
	conditionChanged bool
}

// reconcileUngatedReferencedData reports referenced-data state for an
// Instance that carries no ReferencedData gate. Without the gate the runtime
// starts as soon as the Instance exists, so a source the resolver refused
// (missing, unreadable, or too large) leaves the runtime waiting on a mount
// that never arrives. The refusal goes on the Instance so its Ready condition
// names the cause instead of reading as provisioning.
//
// Otherwise it only self-heals a condition left False by an earlier pass, and
// only once every expected companion is confirmed present on the cell.
func (r *InstanceReconciler) reconcileUngatedReferencedData(
	ctx context.Context,
	cl client.Client,
	instance *computev1alpha.Instance,
) (referencedDataResult, time.Duration, error) {
	if metav1.GetControllerOf(instance) == nil {
		return referencedDataResult{}, 0, nil
	}
	wd, err := r.fetchOwnerWorkloadDeployment(ctx, cl, instance)
	if apierrors.IsNotFound(err) {
		return referencedDataResult{}, 0, nil
	}
	if err != nil {
		return referencedDataResult{}, 0, err
	}
	if changed, terminal := r.applyTerminalErrorFromWD(ctx, wd, instance); terminal {
		return referencedDataResult{conditionChanged: changed}, 0, nil
	}

	existing := apimeta.FindStatusCondition(instance.Status.Conditions, computev1alpha.ReferencedDataReady)
	if existing == nil || existing.Status == metav1.ConditionTrue {
		return referencedDataResult{}, 0, nil
	}
	annoRaw, hasAnno := wd.Annotations[computev1alpha.ExpectedReferencedDataAnnotation]
	if !hasAnno || annoRaw == "" {
		// Resolver hasn't stamped the annotation yet — cannot confirm readiness.
		return referencedDataResult{}, 0, nil
	}
	var expectedTokens []string
	if err := json.Unmarshal([]byte(annoRaw), &expectedTokens); err != nil {
		// Malformed annotation — cannot confirm readiness.
		return referencedDataResult{}, 0, nil
	}
	if len(expectedTokens) > 0 {
		presentByKindName, err := r.listPresentCompanionsByKindName(ctx, cl, instance.Namespace)
		if err != nil {
			return referencedDataResult{}, 0, fmt.Errorf("failed listing companion objects during self-heal check: %w", err)
		}
		for _, token := range expectedTokens {
			if _, ok := presentByKindName[token]; !ok {
				// At least one companion is missing — do not self-heal to True.
				return referencedDataResult{}, 0, nil
			}
		}
	}
	// All companions confirmed present (or none expected) — mark ready.
	changed := apimeta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
		Type:               computev1alpha.ReferencedDataReady,
		Status:             metav1.ConditionTrue,
		Reason:             computev1alpha.ReferencedDataReasonReady,
		Message:            "All referenced companions are available",
		ObservedGeneration: instance.Generation,
	})
	return referencedDataResult{conditionChanged: changed}, 0, nil
}

// reconcileReferencedDataCondition checks whether all expected companion
// ConfigMaps/Secrets are present on the cell for the given instance.
//
// It reads the expected-set annotation from the owning WorkloadDeployment,
// lists labeled companions in the namespace, and computes the diff.
//
//   - Annotation absent (resolver not yet finished): Resolving / Unknown, requeueAfter.
//   - Expected set present but some companions missing: AwaitingPropagation / False.
//   - All companions present: Ready / True (gate cleared by caller).
//
// Returns a requeueAfter duration when the annotation is not yet stamped on the
// WD, so the instance reconciler retries even without a watch event.
func (r *InstanceReconciler) reconcileReferencedDataCondition(
	ctx context.Context,
	cl client.Client,
	instance *computev1alpha.Instance,
) (referencedDataResult, time.Duration, error) {
	// If the instance does not carry the ReferencedData gate there is nothing to
	// reconcile here — skip silently.
	hasGate := false
	if instance.Spec.Controller != nil {
		for _, g := range instance.Spec.Controller.SchedulingGates {
			if g.Name == instancecontrol.ReferencedDataSchedulingGate.String() {
				hasGate = true
				break
			}
		}
	}
	if !hasGate {
		return r.reconcileUngatedReferencedData(ctx, cl, instance)
	}

	// Stamp the gate-start annotation once so we can measure duration later.
	r.stampGateStartAnnotation(ctx, cl, instance)

	// Fetch the owning WorkloadDeployment to read the expected-set annotation and
	// the resolver's verdict. fetchOwnerWorkloadDeployment is already called every
	// reconcile on this path, so this is zero extra API calls.
	wd, err := r.fetchOwnerWorkloadDeployment(ctx, cl, instance)
	if err != nil {
		return referencedDataResult{}, 0, err
	}

	// When the resolver has determined a terminal source error (the source object
	// is missing, unauthorized, or too large), the companion will never arrive.
	// Promote the terminal error to the Instance condition so it is visible without
	// a secondary fetch. Returns (changed, true) when a terminal error was found.
	if changed, terminal := r.applyTerminalErrorFromWD(ctx, wd, instance); terminal {
		return referencedDataResult{conditionChanged: changed}, 0, nil
	}

	// Annotation not yet present — the resolver hasn't finished. Signal Resolving
	// and requeue so we re-check even without a new watch event.
	annoRaw, hasAnno := wd.Annotations[computev1alpha.ExpectedReferencedDataAnnotation]
	if !hasAnno || annoRaw == "" {
		changed := r.setReferencedDataCondition(instance, metav1.ConditionUnknown,
			computev1alpha.ReferencedDataReasonResolving,
			"Waiting for the resolver to finish reading source objects")
		return referencedDataResult{conditionChanged: changed}, 5 * time.Second, nil
	}

	// Decode the expected companion tokens (kind-qualified "Kind/name" strings).
	var expectedTokens []string
	if err := json.Unmarshal([]byte(annoRaw), &expectedTokens); err != nil {
		// Malformed annotation — treat like absent; the resolver will fix it.
		changed := r.setReferencedDataCondition(instance, metav1.ConditionUnknown,
			computev1alpha.ReferencedDataReasonResolving,
			"expected-referenced-data annotation is malformed; waiting for resolver")
		return referencedDataResult{conditionChanged: changed}, 5 * time.Second, nil
	}

	// No companions expected (WD template has no references) — clear the gate.
	if len(expectedTokens) == 0 {
		changed := r.setReferencedDataCondition(instance, metav1.ConditionTrue,
			computev1alpha.ReferencedDataReasonReady,
			"No referenced companions required")
		return referencedDataResult{conditionChanged: changed}, 0, nil
	}

	// List labeled companions in the instance's namespace, keyed by "Kind/name"
	// to match the kind-qualified tokens in the annotation.
	presentByKindName, err := r.listPresentCompanionsByKindName(ctx, cl, instance.Namespace)
	if err != nil {
		return referencedDataResult{}, 0, fmt.Errorf("failed listing companion objects: %w", err)
	}

	// Diff: find which expected companions are missing.
	// expectedTokens contains "Kind/name" tokens; presentByKindName is keyed the same way.
	var missing []string
	for _, token := range expectedTokens {
		if _, ok := presentByKindName[token]; !ok {
			missing = append(missing, token)
		}
	}

	// Update metrics (aggregated per namespace to avoid high-cardinality per-instance series).
	present := len(expectedTokens) - len(missing)
	referenceddata.CompanionsExpected.WithLabelValues(instance.Namespace).Set(float64(len(expectedTokens)))
	referenceddata.CompanionsPresent.WithLabelValues(instance.Namespace).Set(float64(present))

	if len(missing) > 0 {
		msg := fmt.Sprintf("Waiting for %d companion(s) to arrive on cell: %s",
			len(missing), strings.Join(missing, ", "))
		// Capture the previous reason before the condition is updated, so we can
		// determine whether the reason has transitioned. We emit a Warning event
		// only on a reason transition (not on every reconcile where the missing-set
		// message changes) to avoid event floods.
		prevCond := apimeta.FindStatusCondition(instance.Status.Conditions, computev1alpha.ReferencedDataReady)
		prevReason := ""
		if prevCond != nil {
			prevReason = prevCond.Reason
		}
		changed := r.setReferencedDataConditionWithTransition(instance, metav1.ConditionFalse,
			computev1alpha.ReferencedDataReasonAwaitingPropagation, msg)
		if prevReason != computev1alpha.ReferencedDataReasonAwaitingPropagation {
			r.emitEvent(instance, corev1.EventTypeWarning,
				computev1alpha.ReferencedDataReasonAwaitingPropagation,
				eventActionResolvingReferencedData, msg)
		}
		return referencedDataResult{conditionChanged: changed}, 0, nil
	}

	// All companions present.
	changed := r.setReferencedDataConditionWithTransition(instance, metav1.ConditionTrue,
		computev1alpha.ReferencedDataReasonReady,
		fmt.Sprintf("All %d referenced companion(s) are present on cell", len(expectedTokens)))
	return referencedDataResult{conditionChanged: changed}, 0, nil
}

// setReferencedDataCondition sets the ReferencedDataReady condition and returns
// whether it changed.
func (r *InstanceReconciler) setReferencedDataCondition(
	instance *computev1alpha.Instance,
	status metav1.ConditionStatus,
	reason, message string,
) bool {
	return apimeta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
		Type:               computev1alpha.ReferencedDataReady,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: instance.Generation,
	})
}

// setReferencedDataConditionWithTransition sets the condition and, when it
// changed, increments the condition-transition metric.
func (r *InstanceReconciler) setReferencedDataConditionWithTransition(
	instance *computev1alpha.Instance,
	status metav1.ConditionStatus,
	reason, message string,
) bool {
	prev := apimeta.FindStatusCondition(instance.Status.Conditions, computev1alpha.ReferencedDataReady)
	fromReason := "none"
	if prev != nil {
		fromReason = prev.Reason
	}
	changed := r.setReferencedDataCondition(instance, status, reason, message)
	if changed && fromReason != reason {
		referenceddata.ConditionTransitions.WithLabelValues(instance.Namespace, fromReason, reason).Inc()
	}
	return changed
}

// reconcileGatedReadyCondition handles the scheduling-gates branch of
// reconcileInstanceReadyCondition. It evaluates ALL blocking sub-conditions
// (quota, referenced-data, network failure) via the priority function and sets
// Instance.Ready to the highest-priority cause.
//
// When quota is denied, Programmed=False and Running=False are also set
// regardless of which reason wins Ready — quota gates programmatic activity
// independently of the Ready reason displayed to the user.
//
// This is extracted from reconcileInstanceReadyCondition to keep that function's
// cyclomatic complexity within the project lint limit.
func (r *InstanceReconciler) reconcileGatedReadyCondition(
	ctx context.Context,
	clusterClient client.Client,
	instance *computev1alpha.Instance,
	quotaDenied bool,
	quotaGrantedCondition *metav1.Condition,
	readyCondition *metav1.Condition,
	checker networkFailureChecker,
) (changed bool, err error) {
	schedulingGateNames := make([]string, 0, len(instance.Spec.Controller.SchedulingGates))
	for _, gate := range instance.Spec.Controller.SchedulingGates {
		schedulingGateNames = append(schedulingGateNames, gate.Name)
	}

	type candidate struct {
		status   metav1.ConditionStatus
		reason   string
		message  string
		priority int
	}

	// Start with the generic fallback so there is always a winner.
	best := candidate{
		status:   metav1.ConditionFalse,
		reason:   computev1alpha.InstanceReadyReasonSchedulingGatesPresent,
		message:  fmt.Sprintf("Scheduling gates present: %s", strings.Join(schedulingGateNames, ", ")),
		priority: 0,
	}

	consider := func(status metav1.ConditionStatus, reason, message string) {
		p := instanceBlockingReasonPriority(reason)
		if p > best.priority {
			best = candidate{status: status, reason: reason, message: message, priority: p}
		}
	}

	// Quota is a gate-level blocker: feed it through the priority function so it
	// competes fairly with other causes (priority 3). A co-occurring SourceNotFound
	// (priority 5) will correctly beat it.
	if quotaDenied {
		consider(metav1.ConditionFalse, computev1alpha.InstanceProgrammedReasonPendingQuota, quotaGrantedCondition.Message)
	}

	// Check the ReferencedDataReady sub-condition set earlier in this reconcile.
	if refDataCond := apimeta.FindStatusCondition(instance.Status.Conditions, computev1alpha.ReferencedDataReady); refDataCond != nil && refDataCond.Status != metav1.ConditionTrue {
		consider(refDataCond.Status, refDataCond.Reason, refDataCond.Message)
	}

	// Network creation failure is a hard error; call the checker unconditionally
	// so priority logic can compare it against other blocking causes.
	networkCreationFailure, networkCreationFailureMessage, err := checker(ctx, clusterClient, instance)
	if err != nil {
		return false, fmt.Errorf("failed checking for network creation failure: %w", err)
	}
	if networkCreationFailure {
		consider(metav1.ConditionFalse, reasonNetworkFailedToCreate, networkCreationFailureMessage)
	}

	// When quota is denied, always stamp Programmed=False and Available=False
	// regardless of which reason wins Ready. These reflect quota state independently
	// of the Ready reason selection.
	if quotaDenied {
		msg := quotaGrantedCondition.Message
		changed = apimeta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
			Type:               computev1alpha.InstanceProgrammed,
			Status:             metav1.ConditionFalse,
			Reason:             computev1alpha.InstanceProgrammedReasonPendingQuota,
			Message:            msg,
			ObservedGeneration: instance.Generation,
		})
		changed = apimeta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
			Type:               computev1alpha.InstanceAvailable,
			Status:             metav1.ConditionFalse,
			Reason:             computev1alpha.InstanceProgrammedReasonPendingQuota,
			Message:            msg,
			ObservedGeneration: instance.Generation,
		}) || changed
	}

	readyCondition.Status = best.status
	readyCondition.Reason = best.reason
	readyCondition.Message = best.message

	return apimeta.SetStatusCondition(&instance.Status.Conditions, *readyCondition) || changed, nil
}

// isTerminalReferencedDataReason reports whether the given ReferencedData reason
// is terminal — i.e., the companion will never arrive because the source object
// is permanently unavailable, not just slow to propagate.
func isTerminalReferencedDataReason(reason string) bool {
	switch reason {
	case computev1alpha.ReferencedDataReasonSourceNotFound,
		computev1alpha.ReferencedDataReasonSourceUnauthorized,
		computev1alpha.ReferencedDataReasonSourceTooLarge,
		computev1alpha.ReferencedDataReasonSourceNameTooLong:
		return true
	}
	return false
}

// applyTerminalErrorFromWD reads the terminal-error signal from the owner WD and,
// when a valid terminal error is found, sets the Instance's ReferencedDataReady
// condition. Returns (changed, true) when a terminal error was applied, or
// (false, false) when there is no terminal error to apply.
//
// The signal is read from two places in priority order:
//  1. ReferencedDataErrorAnnotation on the WD metadata — the primary path in
//     federation, because Karmada propagates annotations hub→cell but does not
//     propagate status.conditions in that direction.
//  2. The WD's ReferencedDataReady status condition — the fallback for
//     single-cluster deployments or during a controller version upgrade before
//     the annotation was introduced.
func (r *InstanceReconciler) applyTerminalErrorFromWD(
	ctx context.Context,
	wd *computev1alpha.WorkloadDeployment,
	instance *computev1alpha.Instance,
) (changed, terminal bool) {
	// Path 1: annotation (federation-safe).
	if termErrRaw := wd.Annotations[computev1alpha.ReferencedDataErrorAnnotation]; termErrRaw != "" {
		termReason, termMessage, decodeErr := decodeTerminalError(termErrRaw)
		if decodeErr != nil {
			log.FromContext(ctx).V(1).Info("malformed referenced-data-error annotation on WD; ignoring",
				"workloadDeployment", wd.Name, "error", decodeErr)
		} else if isTerminalReferencedDataReason(termReason) {
			ch := r.setReferencedDataConditionWithTransition(instance, metav1.ConditionFalse,
				termReason, termMessage)
			return ch, true
		}
	}

	// Path 2: status condition fallback (single-cluster).
	wdCond := apimeta.FindStatusCondition(wd.Status.Conditions, computev1alpha.ReferencedDataReady)
	if wdCond != nil && wdCond.Status == metav1.ConditionFalse && isTerminalReferencedDataReason(wdCond.Reason) {
		ch := r.setReferencedDataConditionWithTransition(instance, metav1.ConditionFalse,
			wdCond.Reason, wdCond.Message)
		return ch, true
	}

	return false, false
}

// listPresentCompanionsByKindName returns a set keyed by kind-qualified tokens
// ("Kind/name", e.g. "ConfigMap/app-config") for every companion ConfigMap and
// Secret present in the given namespace (matched by ReferencedDataLabel). This
// allows the gate-clearing logic to match the kind-qualified tokens stored in
// the expected-referenced-data annotation without ambiguity.
func (r *InstanceReconciler) listPresentCompanionsByKindName(
	ctx context.Context,
	cl client.Client,
	namespace string,
) (map[string]struct{}, error) {
	labelSel := client.MatchingLabels{computev1alpha.ReferencedDataLabel: computev1alpha.ReferencedDataLabelValue}
	inNs := client.InNamespace(namespace)

	present := make(map[string]struct{})

	var cmList corev1.ConfigMapList
	if err := cl.List(ctx, &cmList, inNs, labelSel); err != nil {
		return nil, fmt.Errorf("list companion ConfigMaps: %w", err)
	}
	for _, cm := range cmList.Items {
		present[referenceddata.CompanionToken(kindConfigMap, cm.Name)] = struct{}{}
	}

	var secretList corev1.SecretList
	if err := cl.List(ctx, &secretList, inNs, labelSel); err != nil {
		return nil, fmt.Errorf("list companion Secrets: %w", err)
	}
	for _, s := range secretList.Items {
		present[referenceddata.CompanionToken(kindSecret, s.Name)] = struct{}{}
	}

	return present, nil
}

// fetchOwnerWorkloadDeployment retrieves the WorkloadDeployment that owns the
// given instance. It is shared by the network-failure check and the
// referenced-data condition reconciler to avoid duplicate fetches; callers
// that already hold the WD should not call this a second time.
func (r *InstanceReconciler) fetchOwnerWorkloadDeployment(
	ctx context.Context,
	cl client.Client,
	instance *computev1alpha.Instance,
) (*computev1alpha.WorkloadDeployment, error) {
	ownerRef := metav1.GetControllerOf(instance)
	if ownerRef == nil {
		return nil, fmt.Errorf("instance %s/%s has no controller owner reference", instance.Namespace, instance.Name)
	}
	var wd computev1alpha.WorkloadDeployment
	if err := cl.Get(ctx, client.ObjectKey{Namespace: instance.Namespace, Name: ownerRef.Name}, &wd); err != nil {
		return nil, fmt.Errorf("failed fetching owning WorkloadDeployment %q: %w", ownerRef.Name, err)
	}
	return &wd, nil
}

// stampGateStartAnnotation records the RFC3339 time at which the ReferencedData
// gate was first observed. It is a best-effort, no-op if the annotation is
// already present or the patch fails.
//
// The status conditions on instance are preserved across the patch: the fake
// client (and real API server) does not touch status in a metadata-only Patch,
// but the controller-runtime fake client zeroes and re-unmarshals instance from
// the server response, which would lose any in-memory status changes not yet
// persisted via Status().Update(). We save and restore them explicitly.
func (r *InstanceReconciler) stampGateStartAnnotation(
	ctx context.Context,
	cl client.Client,
	instance *computev1alpha.Instance,
) {
	if instance.Annotations != nil {
		if _, ok := instance.Annotations[computev1alpha.ReferencedDataGateStartAnnotation]; ok {
			return
		}
	}
	// Preserve in-memory status so the Patch does not discard conditions that
	// have been set by earlier reconcile steps but not yet persisted to the
	// API server via Status().Update().
	savedStatus := instance.Status.DeepCopy()

	patch := client.MergeFrom(instance.DeepCopy())
	if instance.Annotations == nil {
		instance.Annotations = make(map[string]string)
	}
	instance.Annotations[computev1alpha.ReferencedDataGateStartAnnotation] = time.Now().UTC().Format(time.RFC3339)
	if err := cl.Patch(ctx, instance, patch); err != nil {
		log.FromContext(ctx).V(1).Info("could not stamp gate-start annotation (non-fatal)", "error", err)
	}

	// Restore the in-memory status after the patch overwrites it with the
	// server-side state.
	instance.Status = *savedStatus
}

// observeGateWaitDuration records the gate-wait histogram when the
// ReferencedData gate is being cleared. It reads the start annotation stamped
// when the gate was first observed.
func (r *InstanceReconciler) observeGateWaitDuration(instance *computev1alpha.Instance) {
	if instance.Annotations == nil {
		return
	}
	startStr, ok := instance.Annotations[computev1alpha.ReferencedDataGateStartAnnotation]
	if !ok {
		return
	}
	startTime, err := time.Parse(time.RFC3339, startStr)
	if err != nil {
		return
	}
	elapsed := time.Since(startTime).Seconds()
	referenceddata.GateWaitDuration.WithLabelValues(instance.Namespace).Observe(elapsed)
}

// emitReferencedDataClearedEvent records a Normal event on the instance when
// the ReferencedData gate is cleared.
func (r *InstanceReconciler) emitReferencedDataClearedEvent(instance *computev1alpha.Instance) {
	r.emitEvent(instance, corev1.EventTypeNormal,
		computev1alpha.ReferencedDataReasonReady,
		eventActionRemovingSchedulingGate,
		"All referenced companion ConfigMaps/Secrets are present; ReferencedData gate cleared")
}

// emitEvent emits a Kubernetes event if a recorder is available. Guard against
// a nil recorder so that unit tests that don't wire up a recorder don't panic.
// The pre-built message is passed as the "%s" argument, never as the note format
// string itself, because the events API treats the note as a printf format and
// the quota messages embed backend error text that can contain literal '%'.
func (r *InstanceReconciler) emitEvent(obj *computev1alpha.Instance, eventType, reason, action, message string) {
	if r.recorder == nil {
		return
	}
	if len(message) > maxEventNoteLen {
		message = strings.ToValidUTF8(message[:maxEventNoteLen-3], "") + "..."
	}
	r.recorder.Eventf(obj, nil, eventType, reason, action, "%s", message)
}

// reconcileSuspendedState is called when instance.Status.Suspended is true. It
// sets Ready=False/Suspended and Available=False/Suspended without touching the
// instance's placement, quota claim, or disk attachments. Scheduling gates are
// left in place; quota is not re-evaluated. The only work done here is a status
// update (if anything changed) and a write-back to the upstream hub so the
// management plane reflects the suspended state.
func (r *InstanceReconciler) reconcileSuspendedState(
	ctx context.Context,
	cl client.Client,
	instance *computev1alpha.Instance,
) error {
	changed := apimeta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
		Type:               computev1alpha.InstanceReady,
		Status:             metav1.ConditionFalse,
		Reason:             computev1alpha.InstanceReadyReasonSuspended,
		Message:            "Instance is suspended due to project suspension.",
		ObservedGeneration: instance.Generation,
	})
	changed = apimeta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
		Type:               computev1alpha.InstanceAvailable,
		Status:             metav1.ConditionFalse,
		Reason:             computev1alpha.InstanceAvailableReasonSuspended,
		Message:            "Instance is suspended and not serving traffic.",
		ObservedGeneration: instance.Generation,
	}) || changed

	if changed {
		if err := cl.Status().Update(ctx, instance); err != nil {
			return fmt.Errorf("updating instance status for suspension: %w", err)
		}
	}

	// A suspended instance must stop receiving traffic, so the interfaces it
	// holds are told before the hub is.
	if err := r.reconcileHolderAvailability(ctx, cl, instance); err != nil {
		return err
	}

	// Write suspended status back to the federation hub so the management
	// plane aggregates the correct per-instance state.
	return r.writeBackToUpstream(ctx, instance)
}

// reconcileDeletion handles quota-claim cleanup when an Instance is being
// deleted. It removes the quota finalizer once the ResourceClaim is gone.
func (r *InstanceReconciler) reconcileDeletion(ctx context.Context, cl client.Client, clusterName multicluster.ClusterName, instance *computev1alpha.Instance) error {
	// Stop traffic first. Deletion is the drain path that matters — every
	// scale-down, rolling update, and redeploy goes through it — and the
	// interfaces must be told before the instance's own cleanup runs, not after.
	// Best effort: this must never be what keeps an instance in Terminating.
	r.drainHolderAvailability(ctx, cl, instance)

	if !controllerutil.ContainsFinalizer(instance, instanceQuotaFinalizer) {
		return nil
	}

	if r.quotaClientManager != nil {
		if err := r.cleanupQuotaClaim(ctx, clusterName, instance); err != nil {
			if !errors.Is(err, errProjectIdentityUnresolvable) {
				// Transient failure (API unreachable, quota client errors) —
				// retry with backoff rather than risking an orphaned claim.
				return err
			}
			// Unresolvable project identity must not wedge deletion: the identity
			// labels are stamped at namespace creation, so absence is
			// misconfiguration that no retry fixes. Log at ERROR and emit an event
			// so the operator is aware, then fall through to finalizer removal so
			// the Instance is not permanently stuck in Terminating. The orphaned
			// claim will count against project budget until Milo's TTL/GC removes it.
			log.FromContext(ctx).Error(err, "project identity unresolvable during deletion; ResourceClaim may be orphaned — budget leak possible",
				"instance", instance.Name, "namespace", instance.Namespace)
			r.emitEvent(instance, corev1.EventTypeWarning,
				"QuotaClaimOrphaned",
				eventActionReleasingQuota,
				"Skipping ResourceClaim cleanup: project identity could not be resolved; claim may be orphaned in Milo project control plane")
			quotametrics.ClaimOrphanedTotal.Inc()
		}
	}

	controllerutil.RemoveFinalizer(instance, instanceQuotaFinalizer)
	if err := cl.Update(ctx, instance); err != nil {
		return fmt.Errorf("failed removing quota finalizer: %w", err)
	}
	return nil
}

// cleanupQuotaClaim deletes the ResourceClaim backing an Instance from the
// project control plane. Errors wrapping errProjectIdentityUnresolvable mean
// the claim cannot even be located; the caller decides whether deletion
// proceeds without cleanup.
func (r *InstanceReconciler) cleanupQuotaClaim(ctx context.Context, clusterName multicluster.ClusterName, instance *computev1alpha.Instance) error {
	projectID, err := r.resolveProjectID(ctx, clusterName, instance)
	if err != nil {
		return fmt.Errorf("resolving project ID during deletion: %w", err)
	}

	projectClient, err := r.quotaClientManager.ClientForProject(ctx, projectID, r.scheme)
	if err != nil {
		return fmt.Errorf("failed getting quota client for deletion: %w", err)
	}

	claimNamespace, err := r.resolveProjectNamespace(ctx, clusterName, instance)
	if err != nil {
		return fmt.Errorf("resolving project namespace during deletion: %w", err)
	}
	claimName := quotaClaimName(instance)
	var claim quotav1alpha1.ResourceClaim
	if err := projectClient.Get(ctx, client.ObjectKey{Namespace: claimNamespace, Name: claimName}, &claim); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed getting resource claim for deletion: %w", err)
		}
		return nil
	}
	if err := projectClient.Delete(ctx, &claim); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed deleting resource claim: %w", err)
	}
	return nil
}

// quotaClaimName returns the name of the ResourceClaim backing an Instance's
// quota: the Instance name (unique among Instances within the project control
// plane) prefixed by instanceQuotaClaimNamePrefix to avoid colliding with other
// resource kinds' claims in the shared quota namespace. The owning Instance's
// namespace is preserved on the claim via instanceQuotaClaimNamespaceLabel so
// the claim watch can map a grant back to the Instance.
func quotaClaimName(instance *computev1alpha.Instance) string {
	return instanceQuotaClaimNamePrefix + instance.Name
}

// quotaPendingRequeueAfter returns a safety-net requeue interval while the
// instance's quota is not yet granted, backing off the longer it has waited (see
// the quotaPendingRequeue* constants). It returns 0 when quota is already granted
// (QuotaGranted=True) or the condition is absent, so a granted/normal instance is
// not needlessly requeued.
//
// Elapsed time is anchored on the instance's creation timestamp, NOT the
// QuotaGranted condition's LastTransitionTime: while quota is pending the
// condition stays Unknown (PendingEvaluation and NoBudget are both Unknown), so
// SetStatusCondition never bumps LastTransitionTime off its 1970-01-01 CRD
// default — which would peg every pending instance to the slowest tier.
func quotaPendingRequeueAfter(instance *computev1alpha.Instance, now time.Time) time.Duration {
	cond := apimeta.FindStatusCondition(instance.Status.Conditions, computev1alpha.InstanceQuotaGranted)
	if cond == nil || cond.Status == metav1.ConditionTrue {
		return 0
	}
	elapsed := now.Sub(instance.CreationTimestamp.Time)
	switch {
	case elapsed < quotaPendingFastWindow:
		return quotaPendingRequeueFast
	case elapsed < quotaPendingMediumWindow:
		return quotaPendingRequeueMedium
	case elapsed < quotaPendingSlowWindow:
		return quotaPendingRequeueSlow
	default:
		return quotaPendingRequeueIdle
	}
}

// reconcileQuotaCondition reconciles the ResourceClaim and updates the
// InstanceQuotaGranted status condition. It returns (changed, err) where
// changed=true means a status update is required, and err non-nil means the
// reconciler should requeue (with backoff) in addition to writing the condition.
func (r *InstanceReconciler) reconcileQuotaCondition(ctx context.Context, clusterName multicluster.ClusterName, instance *computev1alpha.Instance) (bool, error) {
	grantedCondition, claimErr := r.reconcileQuotaClaim(ctx, clusterName, instance)

	// reconcileQuotaClaim returns (condition, err). A non-nil error signals a
	// transient infrastructure failure; a non-nil condition carries the reason to
	// write. Both can be non-nil: write the condition AND requeue with backoff.
	switch {
	case grantedCondition == nil && claimErr == nil:
		// No grant decision yet: the claim was just created or carries no
		// Granted condition. Stay PendingEvaluation until the claim watch or
		// the safety-net requeue observes the decision.
		return apimeta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
			Type:               computev1alpha.InstanceQuotaGranted,
			Status:             metav1.ConditionUnknown,
			Reason:             computev1alpha.InstanceQuotaGrantedReasonPendingEvaluation,
			Message:            "Waiting for quota evaluation",
			ObservedGeneration: instance.Generation,
		}), nil

	case grantedCondition != nil && grantedCondition.Status == metav1.ConditionFalse &&
		grantedCondition.Reason == quotav1alpha1.ResourceClaimPendingReason:
		// Claim exists but pending — no AllowanceBucket. Distinct from "evaluating".
		changed := apimeta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
			Type:               computev1alpha.InstanceQuotaGranted,
			Status:             metav1.ConditionUnknown,
			Reason:             computev1alpha.InstanceQuotaGrantedReasonNoBudget,
			Message:            "ResourceClaim is pending: no AllowanceBucket configured for this project",
			ObservedGeneration: instance.Generation,
		})
		r.emitEvent(instance, corev1.EventTypeWarning,
			computev1alpha.InstanceQuotaGrantedReasonNoBudget,
			eventActionClaimingQuota,
			"ResourceClaim pending: no AllowanceBucket configured for this project")
		quotametrics.EvalFailuresTotal.WithLabelValues(quotametrics.ReasonNoBudget).Inc()
		return changed, claimErr

	case grantedCondition != nil && grantedCondition.Type == computev1alpha.InstanceQuotaGranted &&
		grantedCondition.Status == metav1.ConditionUnknown && quotaDeniedEarlier(instance):
		// No new answer, so an earlier denial stands, whatever spec it was made
		// for. The event and metric were recorded, and the error requeues.
		return false, claimErr

	case grantedCondition != nil && grantedCondition.Type == computev1alpha.InstanceQuotaGranted &&
		grantedCondition.Status == metav1.ConditionUnknown && quotaGrantedAtGeneration(instance):
		// The quota backend could not be asked, so no new decision exists. A
		// grant already made for this spec stands: overwriting it would take a
		// running instance out of service for the length of a backend outage.
		// The event and metric were recorded by reconcileQuotaClaim, and the
		// error requeues with backoff. The message says the grant is unchecked,
		// so the object itself shows the failure; the next successful check
		// writes the claim's message back.
		current := apimeta.FindStatusCondition(instance.Status.Conditions, computev1alpha.InstanceQuotaGranted)
		return apimeta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
			Type:               computev1alpha.InstanceQuotaGranted,
			Status:             metav1.ConditionTrue,
			Reason:             current.Reason,
			Message:            "Quota was granted for this spec, but the grant could not be re-checked: " + grantedCondition.Message,
			ObservedGeneration: instance.Generation,
		}), claimErr

	case grantedCondition != nil && grantedCondition.Type == computev1alpha.InstanceQuotaGranted:
		// reconcileQuotaClaim populated a structured failure condition.
		changed := apimeta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
			Type:               computev1alpha.InstanceQuotaGranted,
			Status:             grantedCondition.Status,
			Reason:             grantedCondition.Reason,
			Message:            grantedCondition.Message,
			ObservedGeneration: instance.Generation,
		})
		return changed, claimErr

	case grantedCondition != nil && grantedCondition.Status == metav1.ConditionTrue:
		return apimeta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
			Type:               computev1alpha.InstanceQuotaGranted,
			Status:             metav1.ConditionTrue,
			Reason:             computev1alpha.InstanceQuotaGrantedReasonQuotaAvailable,
			Message:            grantedCondition.Message,
			ObservedGeneration: instance.Generation,
		}), claimErr

	case grantedCondition != nil: // False, non-pending reason from ResourceClaim
		reason := computev1alpha.InstanceQuotaGrantedReasonQuotaExceeded
		if grantedCondition.Reason == quotav1alpha1.ResourceClaimValidationFailedReason {
			reason = computev1alpha.InstanceQuotaGrantedReasonValidationFailed
		}
		return apimeta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
			Type:               computev1alpha.InstanceQuotaGranted,
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            grantedCondition.Message,
			ObservedGeneration: instance.Generation,
		}), claimErr

	default: // grantedCondition == nil && claimErr != nil — should not reach here
		return false, claimErr
	}
}

// quotaDeniedEarlier reports whether the quota backend has denied the
// instance, for this spec or an earlier one.
func quotaDeniedEarlier(instance *computev1alpha.Instance) bool {
	return apimeta.IsStatusConditionFalse(instance.Status.Conditions, computev1alpha.InstanceQuotaGranted)
}

// quotaGrantedAtGeneration reports whether the instance holds a quota grant
// made for its current spec.
func quotaGrantedAtGeneration(instance *computev1alpha.Instance) bool {
	cond := apimeta.FindStatusCondition(instance.Status.Conditions, computev1alpha.InstanceQuotaGranted)
	return cond != nil && cond.Status == metav1.ConditionTrue && cond.ObservedGeneration == instance.Generation
}

// quotaUnchecked reports whether the quota backend could not be asked for a
// decision, as opposed to still deciding or having decided.
func quotaUnchecked(cond *metav1.Condition) bool {
	return cond != nil && cond.Status == metav1.ConditionUnknown &&
		(cond.Reason == computev1alpha.InstanceQuotaGrantedReasonBackendUnavailable ||
			cond.Reason == computev1alpha.InstanceQuotaGrantedReasonBackendUnauthorized ||
			cond.Reason == computev1alpha.InstanceQuotaGrantedReasonProjectIDUnresolvable)
}

// Finalize removes the write-back Instance before releasing the cell Instance.
// The write-back's projection finalizer removes the project copy first.
func (r *InstanceReconciler) Finalize(ctx context.Context, obj client.Object) (finalizer.Result, error) {
	instance := obj.(*computev1alpha.Instance)

	downstreamInstance := &computev1alpha.Instance{}
	err := r.FederationClient.Get(ctx, client.ObjectKeyFromObject(instance), downstreamInstance)
	if apierrors.IsNotFound(err) {
		return finalizer.Result{}, nil
	}
	if err != nil {
		return finalizer.Result{}, fmt.Errorf("failed getting downstream instance for deletion: %w", err)
	}

	if err := r.FederationClient.Delete(ctx, downstreamInstance); client.IgnoreNotFound(err) != nil {
		return finalizer.Result{}, fmt.Errorf("failed deleting downstream write-back instance: %w", err)
	}
	// Delete returns before the write-back's projection finalizer has run. Keep
	// the cell Instance until the project projection and write-back are gone.
	if err := r.FederationClient.Get(ctx, client.ObjectKeyFromObject(instance), downstreamInstance); err != nil {
		if apierrors.IsNotFound(err) {
			return finalizer.Result{}, nil
		}
		return finalizer.Result{}, fmt.Errorf("failed checking downstream write-back deletion: %w", err)
	}
	return finalizer.Result{}, fmt.Errorf("%w: downstream write-back instance %s/%s", errRemovalPending, instance.Namespace, instance.Name)
}

// writeBackToUpstream copies the Instance spec and status to the upstream
// Karmada/federation control plane so that the InstanceProjector can aggregate
// state from all POP cells. It is a no-op when FederationClient is nil (federation disabled).
func (r *InstanceReconciler) writeBackToUpstream(ctx context.Context, instance *computev1alpha.Instance) error {
	if r.FederationClient == nil {
		return nil
	}

	logger := log.FromContext(ctx)

	// Read the upstream project namespace name and encoded cluster name from
	// the federation-plane namespace. The federator stamps both labels
	// atomically when it creates the namespace, before any cell Instance can
	// exist in it, so they are the sole source of write-back identity: a
	// failed read or a missing label is corruption, never a propagation race.
	// Deriving substitute values here would write WRONG identity upstream,
	// where the InstanceProjector could mislink the projection — erroring
	// retries with backoff instead.
	var downstreamNS corev1.Namespace
	if err := r.FederationClient.Get(ctx, client.ObjectKey{Name: instance.Namespace}, &downstreamNS); err != nil {
		return fmt.Errorf("failed getting federation namespace %q for write-back identity: %w", instance.Namespace, err)
	}
	upstreamNamespace := downstreamNS.Labels[downstreamclient.UpstreamOwnerNamespaceLabel]
	if upstreamNamespace == "" {
		return fmt.Errorf("federation namespace %q is missing the %s label required for write-back identity",
			instance.Namespace, downstreamclient.UpstreamOwnerNamespaceLabel)
	}
	encodedClusterName := downstreamNS.Labels[downstreamclient.UpstreamOwnerClusterNameLabel]
	if encodedClusterName == "" {
		return fmt.Errorf("federation namespace %q is missing the %s label required for write-back identity",
			instance.Namespace, downstreamclient.UpstreamOwnerClusterNameLabel)
	}

	// The write-back copy must carry every label the stateful control strategy
	// stamps atomically at Instance creation (with a backfill pass converging
	// live instances), so absence of any of them is transient. Erroring retries
	// with backoff until the labels land, instead of propagating incomplete
	// identity upstream where the projection could never be linked back to its
	// owners or routed by city/placement.
	var missingLabels []string
	for _, key := range []string{
		computev1alpha.WorkloadUIDLabel,
		computev1alpha.WorkloadDeploymentUIDLabel,
		computev1alpha.InstanceIndexLabel,
		computev1alpha.WorkloadDeploymentNameLabel,
		computev1alpha.LocationLabel,
		computev1alpha.WorkloadNameLabel,
		computev1alpha.PlacementNameLabel,
	} {
		if instance.Labels[key] == "" {
			missingLabels = append(missingLabels, key)
		}
	}
	if len(missingLabels) > 0 {
		return fmt.Errorf("instance %s/%s is missing linking labels required for write-back: %s",
			instance.Namespace, instance.Name, strings.Join(missingLabels, ", "))
	}

	// The hub WorkloadDeployment owns every write-back copy derived from it: same
	// hub cluster, same hub namespace, hub-native UID. Its absence is the correct
	// steady state for a deployment whose propagation was withdrawn, because the
	// cell is being torn down and nothing should recreate its copies. Write-back
	// stops here and reports no error. Creating a copy without that owner is what
	// lets a stranded hub deployment regenerate hub Instances forever
	// (datum-cloud/compute#218).
	hubDeploymentName := instance.Labels[computev1alpha.WorkloadDeploymentNameLabel]
	hubDeployment := &computev1alpha.WorkloadDeployment{}
	hubDeploymentKey := client.ObjectKey{Namespace: instance.Namespace, Name: hubDeploymentName}
	if err := r.FederationClient.Get(ctx, hubDeploymentKey, hubDeployment); err != nil {
		if apierrors.IsNotFound(err) {
			logger.V(1).Info("skipping write-back: the hub WorkloadDeployment that would own the copy does not exist",
				"hubWorkloadDeployment", hubDeploymentKey.String())
			return nil
		}
		return fmt.Errorf("failed getting hub workload deployment %q for write-back ownership: %w",
			hubDeploymentKey.String(), err)
	}

	writeBack := &computev1alpha.Instance{
		ObjectMeta: metav1.ObjectMeta{
			Name:       instance.Name,
			Namespace:  instance.Namespace,
			Finalizers: []string{instanceProjectionFinalizer},
			Labels: map[string]string{
				downstreamclient.UpstreamOwnerClusterNameLabel: encodedClusterName,
				downstreamclient.UpstreamOwnerNamespaceLabel:   upstreamNamespace,
				computev1alpha.WorkloadUIDLabel:                instance.Labels[computev1alpha.WorkloadUIDLabel],
				computev1alpha.WorkloadDeploymentUIDLabel:      instance.Labels[computev1alpha.WorkloadDeploymentUIDLabel],
				computev1alpha.InstanceIndexLabel:              instance.Labels[computev1alpha.InstanceIndexLabel],
				computev1alpha.WorkloadDeploymentNameLabel:     instance.Labels[computev1alpha.WorkloadDeploymentNameLabel],
				computev1alpha.LocationLabel:                   instance.Labels[computev1alpha.LocationLabel],
				computev1alpha.WorkloadNameLabel:               instance.Labels[computev1alpha.WorkloadNameLabel],
				computev1alpha.PlacementNameLabel:              instance.Labels[computev1alpha.PlacementNameLabel],
			},
		},
		Spec: instance.Spec,
	}

	if r.InternalDNSEnabled {
		writeBack.Labels[computev1alpha.InstanceSourceUIDLabel] = string(instance.UID)
	}

	// The hub's garbage collector reclaims every copy when the deployment is
	// removed, with no cross-plane cascade and no dependence on the cell-side
	// finalizer running.
	if err := controllerutil.SetControllerReference(hubDeployment, writeBack, federationScheme(r.scheme)); err != nil {
		return fmt.Errorf("failed setting hub owner reference on write-back instance: %w", err)
	}

	existing := &computev1alpha.Instance{}
	err := r.FederationClient.Get(ctx, client.ObjectKeyFromObject(writeBack), existing)
	if apierrors.IsNotFound(err) {
		// The federation namespace already exists: the identity Get above read
		// it, and the federator guarantees a labeled namespace before any cell
		// Instance can exist. If it disappears between the Get and this Create,
		// the Create fails NotFound and retries via backoff until the federator
		// restores it — creating an unlabeled namespace here would manufacture
		// the very corruption the identity checks reject.
		if err := r.FederationClient.Create(ctx, writeBack); err != nil {
			return fmt.Errorf("failed creating downstream write-back instance: %w", err)
		}
		writeBack.Status = instance.Status
		if err := r.FederationClient.Status().Update(ctx, writeBack); err != nil {
			return fmt.Errorf("failed updating downstream write-back instance status after create: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed getting downstream instance: %w", err)
	}

	// Build a comparable map containing only the keys this function owns so that
	// Karmada-managed labels on the existing object do not cause spurious updates.
	ownedLabels := make(map[string]string, len(writeBack.Labels))
	for k := range writeBack.Labels {
		ownedLabels[k] = existing.Labels[k]
	}

	// Copies created before hub-local ownership existed carry no controller
	// reference. Adopt them here, because owner-gated write-back never recreates
	// a copy that already exists.
	ownerChanged, err := reconcileHubOwnerReference(hubDeployment, existing, federationScheme(r.scheme))
	if err != nil {
		return err
	}

	finalizerChanged := controllerutil.AddFinalizer(existing, instanceProjectionFinalizer)
	if ownerChanged || finalizerChanged ||
		!apiequality.Semantic.DeepEqual(existing.Spec, instance.Spec) ||
		!apiequality.Semantic.DeepEqual(ownedLabels, writeBack.Labels) {
		existing.Spec = instance.Spec
		// Merge writeBack.Labels into existing.Labels. Only keys owned by
		// writeBackToUpstream are written; any labels Karmada or other actors
		// have placed on the downstream object are preserved.
		if existing.Labels == nil {
			existing.Labels = make(map[string]string)
		}
		maps.Copy(existing.Labels, writeBack.Labels)
		if err := r.FederationClient.Update(ctx, existing); err != nil {
			return fmt.Errorf("failed updating downstream write-back instance: %w", err)
		}
	}

	if !apiequality.Semantic.DeepEqual(existing.Status, instance.Status) {
		existing.Status = instance.Status
		if err := r.FederationClient.Status().Update(ctx, existing); err != nil {
			return fmt.Errorf("failed updating downstream write-back instance status: %w", err)
		}
	}

	return nil
}

// reconcileQuotaClaim attempts to create or observe a ResourceClaim for the
// given instance. It returns:
//   - (nil, nil)       — no grant decision yet: the claim was just created or
//     carries no Granted condition; caller sets PendingEvaluation
//   - (condition, nil) — terminal condition (True/False/Unknown from claim or failure)
//   - (condition, err) — condition to write + transient error to requeue with backoff.
//     A failure to reach or ask the backend is Unknown, never False, and
//     reconcileQuotaCondition keeps an existing grant over it.
//
// The condition's Type field is always InstanceQuotaGranted when set by this function
// to distinguish it from ResourceClaim conditions returned directly.
func (r *InstanceReconciler) reconcileQuotaClaim(ctx context.Context, clusterName multicluster.ClusterName, instance *computev1alpha.Instance) (*metav1.Condition, error) {
	if r.quotaClientManager == nil {
		return &metav1.Condition{
			Type:    computev1alpha.InstanceQuotaGranted,
			Status:  metav1.ConditionTrue,
			Reason:  computev1alpha.InstanceQuotaGrantedReasonQuotaDisabled,
			Message: "Quota enforcement disabled: no credential configured",
		}, nil
	}

	logger := log.FromContext(ctx)

	projectID, err := r.resolveProjectID(ctx, clusterName, instance)
	if err != nil {
		// Transient (namespace API unreachable) or permanent (identity labels
		// missing). Either way the failure is surfaced as a condition, an event
		// and an error return, instead of silently parking the instance at
		// PendingEvaluation. Only the transient case is Unknown, and it counts
		// as project_lookup_unavailable because it keeps an existing grant.
		msg := fmt.Sprintf("Could not resolve project ID: %v", err)
		return r.failQuotaCheck(instance, err, msg, quotaProjectLookupUnavailable, quotaProjectUnresolvable), fmt.Errorf("resolving project ID for instance %s/%s: %w", instance.Namespace, instance.Name, err)
	}

	projectClient, err := r.quotaClientManager.ClientForProject(ctx, projectID, r.scheme)
	if err != nil {
		msg := fmt.Sprintf("Failed to build quota client for project %q: %v", projectID, err)
		return r.failQuotaCheck(instance, err, msg, quotaBackendUnavailable, quotaBackendMisconfigured), fmt.Errorf("failed getting quota client for project %q: %w", projectID, err)
	}

	claimNamespace, err := r.resolveProjectNamespace(ctx, clusterName, instance)
	if err != nil {
		msg := fmt.Sprintf("Could not resolve project namespace: %v", err)
		return r.failQuotaCheck(instance, err, msg, quotaProjectLookupUnavailable, quotaProjectUnresolvable), fmt.Errorf("resolving project namespace for instance %s/%s: %w", instance.Namespace, instance.Name, err)
	}

	claimName := quotaClaimName(instance)

	requests := []quotav1alpha1.ResourceRequest{
		{
			ResourceType: quotaResourceTypeInstances,
			Amount:       1,
		},
	}

	// InstanceType objects are published into each project's control plane and
	// nothing copies them into cells, so they are read from the project that
	// owns the instance, through the same client its claim is written with.
	// While the gate is off there is no catalog to read and sizing comes from
	// the hardcoded catalog alone, so the cell takes no dependency on the
	// InstanceType API.
	var readInstanceType instanceTypeReader
	if features.FeatureGate.Enabled(features.InstanceTypes) {
		readInstanceType = instanceTypeReaderFromClient(projectClient)
	}

	cpuMillicores, memMiB, resolved, err := resolveInstanceResources(ctx, instance, readInstanceType)
	if err != nil {
		msg := fmt.Sprintf("Quota sizing unavailable for instance %s/%s: %v", instance.Namespace, instance.Name, err)
		return r.failQuotaCheck(instance, err, msg, quotaBackendUnavailable, quotaBackendMisconfigured), fmt.Errorf("sizing instance %s/%s: %w", instance.Namespace, instance.Name, err)
	}
	if !resolved {
		logger.Info("unable to resolve resource amounts from instance spec, claiming instance count only")
	} else {
		requests = append(requests,
			quotav1alpha1.ResourceRequest{
				ResourceType: "compute.datumapis.com/vcpus",
				Amount:       cpuMillicores,
			},
			quotav1alpha1.ResourceRequest{
				ResourceType: "compute.datumapis.com/memory",
				Amount:       memMiB,
			},
		)
	}

	claimLabels := map[string]string{
		instanceQuotaClaimSourceLabel:    r.edgeClusterName,
		instanceQuotaClaimNamespaceLabel: instance.Namespace,
	}
	// Records which runtime class consumed the budget. Claim requests name flat
	// resource types and are immutable after creation, so entitling a class
	// separately would require splitting the pooled resource types and
	// re-granting every project. This label makes per-class consumption of the
	// pooled budget measurable before that one-way split.
	if class := instance.Spec.Runtime.Class; class != "" {
		claimLabels[computev1alpha.RuntimeClassLabel] = class
	}

	desired := &quotav1alpha1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      claimName,
			Namespace: claimNamespace,
			Labels:    claimLabels,
		},
		Spec: quotav1alpha1.ResourceClaimSpec{
			ConsumerRef: quotav1alpha1.ConsumerRef{
				APIGroup: miloProjectAPIGroup,
				Kind:     miloProjectKind,
				Name:     projectID,
			},
			ResourceRef: &quotav1alpha1.UnversionedObjectReference{
				APIGroup: miloProjectAPIGroup,
				Kind:     miloProjectKind,
				Name:     projectID,
			},
			Requests: requests,
		},
	}

	var existing quotav1alpha1.ResourceClaim
	if err := projectClient.Get(ctx, client.ObjectKey{Namespace: desired.Namespace, Name: desired.Name}, &existing); err != nil {
		if apierrors.IsNotFound(err) {
			// Claim doesn't exist yet — attempt to create it.
			createErr := projectClient.Create(ctx, desired)
			if createErr == nil {
				return nil, nil
			}
			return r.classifyCreateError(instance, projectID, claimNamespace, createErr)
		}
		// GET itself failed — treat as backend unavailable.
		msg := fmt.Sprintf("Quota check failed getting ResourceClaim: %v", err)
		return r.failQuotaCheck(instance, err, msg, quotaBackendUnavailable, quotaBackendMisconfigured), fmt.Errorf("failed getting resource claim: %w", err)
	}

	grantedCondition := apimeta.FindStatusCondition(existing.Status.Conditions, quotav1alpha1.ResourceClaimGranted)
	return grantedCondition, nil
}

// classifyCreateError maps a ResourceClaim creation error to a structured
// QuotaGranted condition with a specific reason, emits a Kubernetes event, and
// increments the appropriate metric counter.
func (r *InstanceReconciler) classifyCreateError(
	instance *computev1alpha.Instance,
	projectID, claimNamespace string,
	err error,
) (*metav1.Condition, error) {
	var reason, metricLabel, msg string
	status := metav1.ConditionFalse

	switch {
	case apierrors.IsNotFound(err):
		// 404 on Create: either the project control plane path doesn't exist
		// (project deleted) or the namespace doesn't exist yet.
		if claimNamespace != "" {
			reason = computev1alpha.InstanceQuotaGrantedReasonNamespaceNotFound
			metricLabel = quotametrics.ReasonNamespaceNotFound
			msg = fmt.Sprintf("Quota claim namespace %q not found on project %q control plane", claimNamespace, projectID)
		} else {
			reason = computev1alpha.InstanceQuotaGrantedReasonProjectNotFound
			metricLabel = quotametrics.ReasonProjectNotFound
			msg = fmt.Sprintf("Milo project %q not found", projectID)
		}
	case apierrors.IsForbidden(err) || apierrors.IsInvalid(err):
		// 403/422: quota admission plugin rejected the claim.
		reason = computev1alpha.InstanceQuotaGrantedReasonMisconfigured
		metricLabel = quotametrics.ReasonMisconfigured
		msg = fmt.Sprintf("Quota admission rejected ResourceClaim for project %q: %v", projectID, err)
	case apierrors.IsUnauthorized(err):
		// The backend refused compute's credential, which says nothing about
		// the project's quota: Unknown, so an earlier decision stands.
		status = metav1.ConditionUnknown
		reason = computev1alpha.InstanceQuotaGrantedReasonBackendUnauthorized
		metricLabel = quotametrics.ReasonBackendUnauthorized
		msg = fmt.Sprintf("Quota backend refused compute's credential creating ResourceClaim: %v", err)
	case quotaBackendUnreachable(err):
		// No answer from the backend: Unknown, so an earlier decision stands.
		status = metav1.ConditionUnknown
		reason = computev1alpha.InstanceQuotaGrantedReasonBackendUnavailable
		metricLabel = quotametrics.ReasonBackendUnavailable
		msg = fmt.Sprintf("Quota backend unreachable creating ResourceClaim: %v", err)
	default:
		// Any other refusal is an answer, so the instance is held.
		reason = computev1alpha.InstanceQuotaGrantedReasonMisconfigured
		metricLabel = quotametrics.ReasonMisconfigured
		msg = fmt.Sprintf("Quota backend refused ResourceClaim for project %q: %v", projectID, err)
	}

	r.emitEvent(instance, corev1.EventTypeWarning, reason, eventActionClaimingQuota, msg)
	quotametrics.EvalFailuresTotal.WithLabelValues(metricLabel).Inc()
	return &metav1.Condition{
		Type:    computev1alpha.InstanceQuotaGranted,
		Status:  status,
		Reason:  reason,
		Message: msg,
	}, fmt.Errorf("failed creating resource claim: %w", err)
}

// instanceTypeReader fetches an InstanceType object by name from the project
// control plane that owns an instance. It returns (nil, nil) when the project
// does not publish the type, so a caller can fall through to the hardcoded
// catalog before declaring the sizing unresolved. A non-nil error is transient
// and the caller retries rather than under-claiming quota.
type instanceTypeReader func(ctx context.Context, name string) (*computev1alpha.InstanceType, error)

// instanceTypeReaderFromClient returns an instanceTypeReader backed by a live
// client Get against a project control plane. A retired name is read under the
// name that replaced it. A project that does not serve the InstanceType kind
// yet (its provisioning has not reached it) is treated like one that does not
// publish the type, so sizing falls back to the hardcoded catalog.
func instanceTypeReaderFromClient(c client.Client) instanceTypeReader {
	return func(ctx context.Context, name string) (*computev1alpha.InstanceType, error) {
		var t computev1alpha.InstanceType
		err := c.Get(ctx, types.NamespacedName{Name: instancetype.Canonical(name)}, &t)
		if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return &t, nil
	}
}

// resolveInstanceResources determines the vCPU and memory amounts to claim
// for an instance. The instance type is the instance's whole budget, and its
// containers divide it with their limits, so a named type always sizes the
// claim even when the containers' limits add up to less.
//
// Precedence order:
//  1. The published InstanceType object the instance selects, when its name is
//     non-empty and a reader is available.
//  2. The hardcoded instancetype catalog, which every consumer imports so the
//     claimed amounts match what the provider runs. This covers old installs
//     and a type not yet projected into the cell.
//  3. Instance-level Resources.Requests, both cpu and memory. Reached only when
//     no type is named or the named type resolves from neither catalog.
//  4. Sandbox container Limits summed across all containers, reached under the
//     same condition. Every container must set both cpu and memory Limits.
//
// Returns (0, 0, false, nil) when none of the above yield a complete sizing, so
// the caller falls back to claiming only the instance count. A failed
// InstanceType read (readInstanceType non-nil) returns a non-nil error instead,
// so the caller surfaces a transient failure rather than under-claiming.
func resolveInstanceResources(ctx context.Context, instance *computev1alpha.Instance, readInstanceType instanceTypeReader) (cpuMillicores int64, memMiB int64, resolved bool, err error) {
	rt := instance.Spec.Runtime

	// Path 1: the InstanceType object the owning project publishes for the
	// selected name.
	if readInstanceType != nil && rt.Resources.InstanceType != "" {
		t, rerr := readInstanceType(ctx, rt.Resources.InstanceType)
		if rerr != nil {
			return 0, 0, false, fmt.Errorf("reading InstanceType %q: %w", rt.Resources.InstanceType, rerr)
		}
		if t != nil {
			cpuMillicores = t.Spec.Resources.CPU.MilliValue()
			memMiB = t.Spec.Resources.Memory.Value() / (1024 * 1024)
			if cpuMillicores > 0 && memMiB > 0 {
				return cpuMillicores, memMiB, true, nil
			}
			// A type published with a zero dimension is invalid; fall through to
			// the hardcoded catalog rather than claim an empty amount.
		}
	}

	// TODO(instance-type-catalog): delete this hardcoded lookup table once the
	// live InstanceType CRD read path above is proven in production. The static
	// go.datum.net/compute/pkg/instancetype catalog only covers names the reader
	// does not hold yet (old installs, types not projected into this cell); once
	// every cell reliably serves InstanceType objects, sizing must come from a
	// single source — the published catalog — and could otherwise drift from the
	// footprint compute claims against quota.

	// Path 2: hardcoded instance type catalog. The providers that run the
	// instance share this catalog, so the claimed amounts match the amounts the
	// instance receives.
	if sizing, ok := instancetype.Lookup(rt.Resources.InstanceType); ok {
		return sizing.CPUMillicores, sizing.MemoryMiB, true, nil
	}

	// Path 3: instance-level resource requests.
	cpu, hasCPU := rt.Resources.Requests[corev1.ResourceCPU]
	mem, hasMem := rt.Resources.Requests[corev1.ResourceMemory]
	if hasCPU && hasMem {
		return cpu.MilliValue(), mem.Value() / (1024 * 1024), true, nil
	}

	// Path 4: per-container Limits, only when every container sets both.
	if rt.Sandbox != nil && len(rt.Sandbox.Containers) > 0 {
		var totalCPU resource.Quantity
		var totalMem resource.Quantity
		for _, c := range rt.Sandbox.Containers {
			if c.Resources == nil {
				return 0, 0, false, nil
			}
			cpu, hasCPU := c.Resources.Limits[corev1.ResourceCPU]
			mem, hasMem := c.Resources.Limits[corev1.ResourceMemory]
			if !hasCPU || !hasMem {
				return 0, 0, false, nil
			}
			totalCPU.Add(cpu)
			totalMem.Add(mem)
		}
		return totalCPU.MilliValue(), totalMem.Value() / (1024 * 1024), true, nil
	}

	return 0, 0, false, nil
}

// instanceBlockingReasonPriority ranks Instance blocking reasons so the most
// specific, user-actionable cause wins when several conditions are unsatisfied.
// Higher numbers are more specific. Reasons absent from the table rank 0.
//
//	0 - unknown/default
//	1 - Provisioning              (transient runtime startup)
//	3 - PendingQuota              (operator action may be needed)
//	4 - ReferencedDataNotReady / AwaitingPropagation / Resolving
//	    (transient referenced-data propagation)
//	5 - ImageUnavailable / InstanceCrashing / ConfigurationError /
//	    SourceNotFound / SourceTooLarge / SourceUnauthorized
//	    (hard runtime or referenced-data spec error, user-actionable)
//	7 - NetworkFailedToCreate     (hard infra error)
func instanceBlockingReasonPriority(reason string) int {
	switch reason {
	case computev1alpha.InstanceReadyReasonProvisioning:
		return 1
	case computev1alpha.InstanceProgrammedReasonPendingQuota:
		return 3
	case computev1alpha.WorkloadDeploymentReasonReferencedDataNotReady,
		computev1alpha.ReferencedDataReasonAwaitingPropagation,
		computev1alpha.ReferencedDataReasonResolving:
		// Transient referenced-data propagation ranks above quota but below hard
		// spec errors: the companion is still on its way to the cell.
		return 4
	case computev1alpha.InstanceReadyReasonImageUnavailable,
		computev1alpha.InstanceReadyReasonInstanceCrashing,
		computev1alpha.InstanceReadyReasonConfigurationError,
		computev1alpha.ReferencedDataReasonSourceNotFound,
		computev1alpha.ReferencedDataReasonSourceTooLarge,
		computev1alpha.ReferencedDataReasonSourceNameTooLong,
		computev1alpha.ReferencedDataReasonSourceUnauthorized:
		// Hard runtime errors are user-actionable (wrong image, crashing app, bad
		// config) and rank highest among non-infra reasons so they are not buried
		// under transient startup/quota reasons. Terminal referenced-data source
		// errors (missing/too-large/unauthorized source object) are equally
		// actionable spec errors and share this tier.
		return 5
	case reasonNetworkFailedToCreate:
		return 7
	default:
		return 0
	}
}

// networkFailureChecker is a function that checks if a network creation failure
// has occurred. It returns a boolean indicating if a failure has occurred, a
// message describing the failure, and an error if the check fails.
type networkFailureChecker func(ctx context.Context, upstreamClient client.Client, instance *computev1alpha.Instance) (failed bool, message string, err error)

func (r *InstanceReconciler) reconcileInstanceReadyCondition(
	ctx context.Context,
	clusterClient client.Client,
	instance *computev1alpha.Instance,
	networkFailureChecker networkFailureChecker,
) (changed bool, err error) {
	logger := log.FromContext(ctx)

	quotaGrantedCondition := apimeta.FindStatusCondition(instance.Status.Conditions, computev1alpha.InstanceQuotaGranted)
	// quotaDenied holds the instance: quota was denied, or it could not be
	// checked for this spec. A grant kept through an outage is True, so it is
	// not held.
	quotaDenied := quotaGrantedCondition != nil &&
		(quotaGrantedCondition.Status == metav1.ConditionFalse || quotaUnchecked(quotaGrantedCondition))

	// When scheduling gates are present, all blocking causes — including quota —
	// are evaluated together so the priority function picks the most actionable
	// one to surface on Ready. Quota side effects (Programmed=False, Running=False)
	// are preserved unconditionally when quota is denied, regardless of which
	// reason wins Ready.
	//
	// When no gates are present and quota is denied, fall through to the early
	// return below which sets Ready, Programmed, and Running atomically.
	hasSchedulingGates := instance.Spec.Controller != nil && len(instance.Spec.Controller.SchedulingGates) > 0

	if quotaDenied && !hasSchedulingGates {
		// No gates: quota is the only active blocking cause. Set all three
		// conditions atomically and return — same behavior as before.
		msg := quotaGrantedCondition.Message
		changed = apimeta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
			Type:               computev1alpha.InstanceProgrammed,
			Status:             metav1.ConditionFalse,
			Reason:             computev1alpha.InstanceProgrammedReasonPendingQuota,
			Message:            msg,
			ObservedGeneration: instance.Generation,
		})
		changed = apimeta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
			Type:               computev1alpha.InstanceAvailable,
			Status:             metav1.ConditionFalse,
			Reason:             computev1alpha.InstanceProgrammedReasonPendingQuota,
			Message:            msg,
			ObservedGeneration: instance.Generation,
		}) || changed
		changed = apimeta.SetStatusCondition(&instance.Status.Conditions, metav1.Condition{
			Type:               computev1alpha.InstanceReady,
			Status:             metav1.ConditionFalse,
			Reason:             computev1alpha.InstanceProgrammedReasonPendingQuota,
			Message:            msg,
			ObservedGeneration: instance.Generation,
		}) || changed
		return changed, nil
	}

	readyCondition := apimeta.FindStatusCondition(instance.Status.Conditions, computev1alpha.InstanceReady)
	if readyCondition == nil {
		readyCondition = &metav1.Condition{
			Type:               computev1alpha.InstanceReady,
			Status:             metav1.ConditionFalse,
			Reason:             computev1alpha.InstanceProgrammedReasonPendingProgramming,
			ObservedGeneration: instance.Generation,
			Message:            msgNotProgrammed,
		}
	} else {
		readyCondition = readyCondition.DeepCopy()
		readyCondition.LastTransitionTime = metav1.Time{}
	}

	if hasSchedulingGates {
		return r.reconcileGatedReadyCondition(ctx, clusterClient, instance, quotaDenied, quotaGrantedCondition, readyCondition, networkFailureChecker)
	}

	pendingReason := "Pending"
	programmedCondition := apimeta.FindStatusCondition(instance.Status.Conditions, computev1alpha.InstanceProgrammed)
	if programmedCondition == nil || programmedCondition.Status != metav1.ConditionTrue {
		logger.Info("instance is not programmed", "instance", instance.Name)

		// Surface the most specific provider sub-condition rather than a generic
		// "Instance has not been programmed". A provider reason like
		// ImageUnavailable (set on the Available condition while Programmed is
		// still Unknown) must surface on Ready with its actionable message.
		//
		// Two tiers are tracked:
		//   - bestKnown: the best candidate from the priority table (ranked 1-7).
		//   - fallback:  the Programmed condition's own reason/message when it has
		//                one but it is not in the priority table (e.g. a provider
		//                writes a custom Programmed reason otherwise unknown to
		//                this controller). Preserves Programmed.Reason → Ready.Reason
		//                pass-through behavior.
		type candidate struct {
			status   metav1.ConditionStatus
			reason   string
			message  string
			priority int
		}

		// Generic default — used only when nothing better is found.
		fallbackCandidate := candidate{
			status:   metav1.ConditionFalse,
			reason:   computev1alpha.InstanceProgrammedReasonPendingProgramming,
			message:  msgNotProgrammed,
			priority: -1,
		}
		// Promote the Programmed condition's own reason as a fallback when it is
		// more specific than PendingProgramming/Pending but not in the priority
		// table. Preserves pass-through for provider-written Programmed reasons.
		if programmedCondition != nil && programmedCondition.Reason != pendingReason &&
			programmedCondition.Reason != computev1alpha.InstanceProgrammedReasonPendingProgramming {
			fallbackCandidate = candidate{
				status:   programmedCondition.Status,
				reason:   programmedCondition.Reason,
				message:  programmedCondition.Message,
				priority: 0,
			}
		}

		best := fallbackCandidate
		consider := func(status metav1.ConditionStatus, reason, message string) {
			// A generic "Pending" reason carries no actionable signal; skip it so
			// it cannot displace an already-set specific reason from the provider.
			if reason == pendingReason {
				return
			}
			p := instanceBlockingReasonPriority(reason)
			if p > best.priority {
				best = candidate{status: status, reason: reason, message: message, priority: p}
			}
		}

		// Sub-conditions set by the provider (e.g. Available=Unknown/ImageUnavailable)
		// may be more specific than the Programmed condition. Consult each one so
		// the highest-priority reason wins, regardless of which condition carries it.
		for _, cond := range instance.Status.Conditions {
			if cond.Status == metav1.ConditionTrue {
				// Satisfied conditions are not blocking; skip them.
				continue
			}
			switch cond.Type {
			case computev1alpha.InstanceProgrammed,
				computev1alpha.InstanceReady,
				computev1alpha.InstanceQuotaGranted:
				// InstanceProgrammed is handled below; InstanceReady is being set
				// now. InstanceQuotaGranted is a gate-level signal evaluated before
				// this branch is reached — including it here would let a transient
				// PendingEvaluation reason displace the generic not-programmed
				// fallback when no provider sub-condition is set yet.
				continue
			case computev1alpha.InstanceRuntimeReady:
				// No runtime Pod is expected before the instance is programmed, so
				// RuntimeNotObserved is not a cause.
				if cond.Status != metav1.ConditionFalse {
					continue
				}
			}
			consider(cond.Status, cond.Reason, cond.Message)
		}
		// Also let the Programmed condition itself compete through the priority table
		// in case it carries a known reason (e.g. PendingQuota).
		if programmedCondition != nil {
			consider(programmedCondition.Status, programmedCondition.Reason, programmedCondition.Message)
		}

		readyCondition.Status = best.status
		readyCondition.Reason = best.reason
		readyCondition.Message = best.message

		return apimeta.SetStatusCondition(&instance.Status.Conditions, *readyCondition), nil
	}

	logger.Info("instance is programmed", "instance", instance.Name)

	availableCondition := apimeta.FindStatusCondition(instance.Status.Conditions, computev1alpha.InstanceAvailable)
	if availableCondition == nil || availableCondition.Status != metav1.ConditionTrue {
		logger.Info("instance is not available", "instance", instance.Name)

		// Propagate the Available condition's reason and message directly —
		// including when the status is Unknown — so provider-set reasons like
		// ImageUnavailable surface on Ready rather than a generic message.
		readyStatus := metav1.ConditionFalse
		readyReason := pendingReason
		readyMessage := "Instance is not available"
		if availableCondition != nil && availableCondition.Reason != pendingReason {
			readyStatus = availableCondition.Status
			readyReason = availableCondition.Reason
			readyMessage = availableCondition.Message
		}

		readyCondition.Status = readyStatus
		readyCondition.Reason = readyReason
		readyCondition.Message = readyMessage

		return apimeta.SetStatusCondition(&instance.Status.Conditions, *readyCondition), nil
	}

	// Available is reported once by the provider when the instance starts, so
	// RuntimeReady is what withdraws Ready from an instance that fails later.
	// Only False blocks: Unknown means no runtime Pod has been seen, which a
	// runtime that does not run instances as Pods never produces.
	runtimeCondition := apimeta.FindStatusCondition(instance.Status.Conditions, computev1alpha.InstanceRuntimeReady)
	if runtimeCondition != nil && runtimeCondition.Status == metav1.ConditionFalse {
		logger.Info("instance runtime is not ready", "instance", instance.Name, "reason", runtimeCondition.Reason)

		readyCondition.Status = metav1.ConditionFalse
		readyCondition.Reason = runtimeCondition.Reason
		readyCondition.Message = runtimeCondition.Message

		return apimeta.SetStatusCondition(&instance.Status.Conditions, *readyCondition), nil
	}

	if message, unprogrammed, _ := unprogrammedInterface(instance, time.Now()); unprogrammed {
		logger.Info("instance network interface is not programmed", "instance", instance.Name)

		readyCondition.Status = metav1.ConditionFalse
		readyCondition.Reason = computev1alpha.InstanceReadyReasonNetworkInterfaceNotProgrammed
		readyCondition.Message = message

		return apimeta.SetStatusCondition(&instance.Status.Conditions, *readyCondition), nil
	}

	readyCondition.Status = metav1.ConditionTrue
	readyCondition.Reason = computev1alpha.InstanceReadyReasonAvailable
	readyCondition.Message = msgInstanceReady

	return apimeta.SetStatusCondition(&instance.Status.Conditions, *readyCondition), nil
}

func repairReadyTransitionTime(instance *computev1alpha.Instance) bool {
	ready := apimeta.FindStatusCondition(instance.Status.Conditions, computev1alpha.InstanceReady)
	if ready == nil || ready.LastTransitionTime.Unix() > 0 {
		return false
	}
	ready.LastTransitionTime = metav1.Now()
	for _, cond := range instance.Status.Conditions {
		if cond.Type != computev1alpha.InstanceReady && cond.Status == ready.Status && cond.Reason == ready.Reason &&
			cond.LastTransitionTime.Unix() > 0 {
			ready.LastTransitionTime = cond.LastTransitionTime
			break
		}
	}
	return true
}

// checkForNetworkCreationFailure reports whether any of the instance's interface
// claims has been refused, so the reason reaches the user on Ready rather than
// leaving the instance gated with no explanation.
//
// The claim's own reason and message are passed through verbatim. NSO refuses a
// claim with a reason naming the cause — NetworkNotFound, AddressPoolExhausted,
// RetainedAddressConflict and the like — and those are written to be read by
// whoever has to act on them.
func (r *InstanceReconciler) checkForNetworkCreationFailure(ctx context.Context, clusterClient client.Client, instance *computev1alpha.Instance) (failed bool, message string, err error) {
	// The claim CRD is not installed on cells that don't run the networking
	// integration, so this lookup would otherwise fail with a "no matches for
	// kind NetworkInterfaceClaim" RESTMapper error and wedge the reconcile before
	// the scheduling gates are cleared. Report no failure.
	if !r.NetworkingEnabled {
		return false, "", nil
	}

	for _, networkInterface := range instance.Spec.NetworkInterfaces {
		interfaceName := instanceInterfaceName(networkInterface)

		var claim networkingv1alpha.NetworkInterfaceClaim
		key := client.ObjectKey{
			Namespace: instance.Namespace,
			Name:      networkInterfaceClaimName(instance.Name, interfaceName),
		}
		if err := clusterClient.Get(ctx, key, &claim); err != nil {
			if apierrors.IsNotFound(err) {
				// The deployment reconciler has not created it yet; that is a wait,
				// not a failure.
				continue
			}
			return false, "", fmt.Errorf("failed fetching network interface claim: %w", err)
		}
		switch networkInterfaceClaimHoldingFor(&claim, instance) {
		case claimHeld:
		case claimForeign:
			// Something that may still be live holds a claim of this slot's name,
			// and compute never releases it. Name the holder, since the instance
			// stays gated until someone removes it.
			holder := metav1.GetControllerOf(&claim)
			return true, fmt.Sprintf("Interface %q: NetworkInterfaceClaimInUse: claim %s is controlled by %s %s",
				interfaceName, claim.Name, holder.Kind, holder.Name), nil
		default:
			// A previous instance's claim, or one being deleted, is about to be
			// replaced. Its rejection says nothing about this instance.
			continue
		}

		if reason, claimMessage := networkInterfaceClaimRejection(&claim); reason != "" {
			return true, fmt.Sprintf("Interface %q: %s: %s", interfaceName, reason, claimMessage), nil
		}
	}

	return false, "", nil
}

// reconcileNetworkInterfaceStatus publishes the addresses the instance's
// interface claims hold onto the instance status, so a client reads one object
// instead of following a claim per interface. The claim is the source of truth
// for these addresses; the status is a copy of it.
//
// Returns whether the status changed. The caller persists it.
func (r *InstanceReconciler) reconcileNetworkInterfaceStatus(
	ctx context.Context,
	clusterClient client.Client,
	instance *computev1alpha.Instance,
) (bool, error) {
	if !r.NetworkingEnabled {
		return false, nil
	}

	// Left nil rather than empty so an instance with no interfaces compares equal
	// to its own published status instead of rewriting it on every pass.
	var interfaces []computev1alpha.InstanceNetworkInterfaceStatus

	for _, networkInterface := range instance.Spec.NetworkInterfaces {
		interfaceName := instanceInterfaceName(networkInterface)

		var claim networkingv1alpha.NetworkInterfaceClaim
		key := client.ObjectKey{
			Namespace: instance.Namespace,
			Name:      networkInterfaceClaimName(instance.Name, interfaceName),
		}
		err := clusterClient.Get(ctx, key, &claim)
		if err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("failed fetching network interface claim: %w", err)
		}

		// A previous instance's claim, or one being deleted, is reported as
		// absent. Publishing its interface reference would point a provider at an
		// interface that is torn down when the claim goes.
		if apierrors.IsNotFound(err) || networkInterfaceClaimHoldingFor(&claim, instance) != claimHeld {
			// Report the interface by name while its claim is still being created,
			// so the shape of the status matches the spec from the start.
			interfaces = append(interfaces, instanceNetworkInterfaceStatus(interfaceName, nil))
			continue
		}

		interfaces = append(interfaces, instanceNetworkInterfaceStatus(interfaceName, &claim))
	}

	if apiequality.Semantic.DeepEqual(instance.Status.NetworkInterfaces, interfaces) {
		return false, nil
	}

	instance.Status.NetworkInterfaces = interfaces
	return true, nil
}

// resolveProjectID delegates to projectIDForInstance; when nil it falls back
// to string(clusterName) (Milo mode).
func (r *InstanceReconciler) resolveProjectID(ctx context.Context, clusterName multicluster.ClusterName, instance *computev1alpha.Instance) (string, error) {
	if r.projectIDForInstance != nil {
		return r.projectIDForInstance(ctx, clusterName, instance)
	}
	return string(clusterName), nil
}

// resolveProjectNamespace delegates to projectNamespaceForInstance; when nil
// it falls back to instance.Namespace (Milo mode).
func (r *InstanceReconciler) resolveProjectNamespace(ctx context.Context, clusterName multicluster.ClusterName, instance *computev1alpha.Instance) (string, error) {
	if r.projectNamespaceForInstance != nil {
		return r.projectNamespaceForInstance(ctx, clusterName, instance)
	}
	return instance.Namespace, nil
}

// resolveClusterNameForProject delegates to clusterNameForProject; when nil it
// falls back to multicluster.ClusterName(projectID) (Milo mode).
func (r *InstanceReconciler) resolveClusterNameForProject(projectID string) multicluster.ClusterName {
	if r.clusterNameForProject != nil {
		return r.clusterNameForProject(projectID)
	}
	return multicluster.ClusterName(projectID)
}

// mapClaimToInstanceRequest maps a granted ResourceClaim back to a reconcile
// request for its owning Instance. The Instance namespace is carried on a label
// (the claim itself lives in the project's quota namespace) and the Instance
// name is the claim name with the resource-kind prefix stripped. Returns nil
// when the namespace label is absent, so a claim not stamped by this controller
// is ignored.
func (r *InstanceReconciler) mapClaimToInstanceRequest(claim *quotav1alpha1.ResourceClaim) []mcreconcile.Request {
	instanceNamespace := claim.GetLabels()[instanceQuotaClaimNamespaceLabel]
	if instanceNamespace == "" {
		return nil
	}
	return []mcreconcile.Request{
		{
			Request: reconcile.Request{
				NamespacedName: types.NamespacedName{
					Namespace: instanceNamespace,
					Name:      strings.TrimPrefix(claim.Name, instanceQuotaClaimNamePrefix),
				},
			},
			ClusterName: r.resolveClusterNameForProject(claim.Spec.ConsumerRef.Name),
		},
	}
}

// SetupWithManager sets up the controller with the Manager.
//
// quotaRestConfig is the REST config used to reach Milo project control planes
// for ResourceClaim management. Pass nil to disable quota accounting.
//
// projectIDForInstance derives the Milo project ID for each reconcile request.
// In Milo mode pass nil (falls back to using ClusterName). In single-cell mode
// pass a function that decodes the project ID from the edge namespace's
// upstream-cluster-name label.
//
// clusterNameForProject maps a project ID back to the multicluster ClusterName.
// In Milo mode pass nil (falls back to ClusterName(projectID)). In single-cell
// mode pass a function that always returns "single".
//
// watchProviderClaims registers the direct ResourceClaim watch on provider
// clusters. It is independent of quotaRestConfig: claim writes (CRUD) run
// whenever quotaRestConfig is set, in any mode, because they are REST calls to
// the owning project's quota API and need no local CRD. The watch, however,
// needs the quota CRD, which lives only on the Milo project control planes, so
// pass true only in Milo mode. In single/cluster mode pass false (with a non-nil
// quotaRestConfig): claim writes still work, but no watch is registered, so the
// manager never engages a ResourceClaim watch against a cell with no quota CRD
// (#171); grants are observed via the pending-quota requeue.
func (r *InstanceReconciler) SetupWithManager(
	mgr mcmanager.Manager,
	quotaRestConfig *rest.Config,
	projectIDForInstance InstanceProjectIDFunc,
	projectNamespaceForInstance InstanceProjectNamespaceFunc,
	edgeClusterName string,
	clusterNameForProject func(projectID string) multicluster.ClusterName,
	watchProviderClaims bool,
) error {
	r.mgr = mgr
	r.scheme = mgr.GetLocalManager().GetScheme()
	r.recorder = mgr.GetLocalManager().GetEventRecorder("instance-controller")
	r.events = newLifecycleEventWriter(instanceLifecycleReportingController)
	r.edgeClusterName = edgeClusterName
	r.projectIDForInstance = projectIDForInstance
	r.projectNamespaceForInstance = projectNamespaceForInstance
	r.clusterNameForProject = clusterNameForProject
	if quotaRestConfig != nil {
		if edgeClusterName == "" {
			return fmt.Errorf("edgeClusterName must be set when quota enforcement is enabled; set discovery.clusterName in the server config")
		}
		r.quotaClientManager = quotametrics.New(quotaRestConfig)
	}

	r.finalizers = finalizer.NewFinalizers()
	if err := r.finalizers.Register(instanceControllerFinalizer, r); err != nil {
		return fmt.Errorf("failed to register finalizer: %w", err)
	}

	// Write-back is the only path that makes a cell Instance visible upstream, so
	// a cell without a federation client would run silently doing nothing useful.
	// Fail at startup rather than letting the finalizer discover it later.
	if r.FederationClient == nil {
		return fmt.Errorf("instance reconciler requires a federation client")
	}

	edgeClusterNameVal := r.edgeClusterName

	b := mcbuilder.ControllerManagedBy(mgr).
		For(&computev1alpha.Instance{}, mcbuilder.WithEngageWithLocalCluster(false))

	// The runtime Pod is the only signal of a crash after the instance starts;
	// the provider does not revisit the instance's own conditions.
	b = b.Owns(&corev1.Pod{}, mcbuilder.WithEngageWithLocalCluster(false))

	// A claim binding and allocating is what fills in the instance's addresses,
	// and no instance event follows it. Registered only with the networking
	// integration on, because the claim CRD is absent on cells without it.
	if r.NetworkingEnabled {
		b = b.Owns(&networkingv1alpha.NetworkInterfaceClaim{}, mcbuilder.WithEngageWithLocalCluster(false))
	}

	// The direct ResourceClaim watch resolves the quota.miloapis.com CRD only on
	// the Milo project control planes, so the caller gates registration on
	// watchProviderClaims (milo mode only); in single/cluster mode it is never
	// registered, so the manager can't engage it against a cell that has no quota
	// CRD (#171). Claim writes are unaffected — they run wherever quotaRestConfig
	// is set.
	if watchProviderClaims {
		b = b.Watches(
			&quotav1alpha1.ResourceClaim{},
			func(_ multicluster.ClusterName, _ cluster.Cluster) handler.TypedEventHandler[client.Object, mcreconcile.Request] {
				return handler.TypedEnqueueRequestsFromMapFunc(
					func(_ context.Context, obj client.Object) []mcreconcile.Request {
						return r.mapClaimToInstanceRequest(obj.(*quotav1alpha1.ResourceClaim))
					},
				)
			},
			mcbuilder.WithEngageWithProviderClusters(true),
			mcbuilder.WithEngageWithLocalCluster(false),
			mcbuilder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
				return obj.GetLabels()[instanceQuotaClaimSourceLabel] == edgeClusterNameVal
			})),
		)
	}

	// The resolver's refusal reaches the cell on the owning WorkloadDeployment,
	// and an ungated Instance has no requeue of its own to pick it up later.
	b = b.Watches(
		&computev1alpha.WorkloadDeployment{},
		func(clusterName multicluster.ClusterName, cl cluster.Cluster) handler.TypedEventHandler[client.Object, mcreconcile.Request] {
			return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []mcreconcile.Request {
				return enqueueInstancesOwnedBy(ctx, cl.GetClient(), string(clusterName), obj)
			})
		},
		mcbuilder.WithEngageWithLocalCluster(false),
		mcbuilder.WithPredicates(referencedDataErrorChanged()),
	)

	return b.
		// Watch companion ConfigMaps: when one arrives (or is updated) re-queue all
		// Instances in the namespace so they can attempt gate-clearing.
		Watches(&corev1.ConfigMap{}, func(clusterName multicluster.ClusterName, cl cluster.Cluster) handler.TypedEventHandler[client.Object, mcreconcile.Request] {
			return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []mcreconcile.Request {
				if obj.GetLabels()[computev1alpha.ReferencedDataLabel] != computev1alpha.ReferencedDataLabelValue {
					return nil
				}
				return enqueueInstancesInNamespace(ctx, cl.GetClient(), string(clusterName), obj.GetNamespace())
			})
		}).
		// Watch companion Secrets for the same reason.
		Watches(&corev1.Secret{}, func(clusterName multicluster.ClusterName, cl cluster.Cluster) handler.TypedEventHandler[client.Object, mcreconcile.Request] {
			return handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []mcreconcile.Request {
				if obj.GetLabels()[computev1alpha.ReferencedDataLabel] != computev1alpha.ReferencedDataLabelValue {
					return nil
				}
				return enqueueInstancesInNamespace(ctx, cl.GetClient(), string(clusterName), obj.GetNamespace())
			})
		}).
		WithOptions(mccontroller.Options{MaxConcurrentReconciles: objectConcurrentReconciles}).
		Complete(r)
}

// referencedDataErrorChanged passes a WorkloadDeployment event only when the
// resolver's refusal on it appears, changes, or clears. Every other change to
// the deployment is already covered by the Instance's own events.
func referencedDataErrorChanged() predicate.Funcs {
	value := func(obj client.Object) string {
		return obj.GetAnnotations()[computev1alpha.ReferencedDataErrorAnnotation]
	}
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return value(e.Object) != "" },
		UpdateFunc:  func(e event.UpdateEvent) bool { return value(e.ObjectOld) != value(e.ObjectNew) },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// enqueueInstancesOwnedBy returns reconcile requests for every Instance in the
// deployment's namespace that the deployment controls.
func enqueueInstancesOwnedBy(
	ctx context.Context,
	cl client.Client,
	clusterName string,
	deployment client.Object,
) []mcreconcile.Request {
	var instanceList computev1alpha.InstanceList
	if err := cl.List(ctx, &instanceList, client.InNamespace(deployment.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "failed listing instances for deployment watch", "namespace", deployment.GetNamespace())
		return nil
	}
	var requests []mcreconcile.Request
	for _, inst := range instanceList.Items {
		owner := metav1.GetControllerOf(&inst)
		if owner == nil || owner.Kind != kindWorkloadDeployment || owner.Name != deployment.GetName() {
			continue
		}
		requests = append(requests, mcreconcile.Request{
			Request:     reconcile.Request{NamespacedName: types.NamespacedName{Namespace: inst.Namespace, Name: inst.Name}},
			ClusterName: multicluster.ClusterName(clusterName),
		})
	}
	return requests
}

// enqueueInstancesInNamespace returns reconcile requests for every Instance
// in the given namespace. Companions are shared across all Instances in a
// namespace, so any gated instance in the namespace should re-check when a
// companion ConfigMap or Secret arrives.
func enqueueInstancesInNamespace(
	ctx context.Context,
	cl client.Client,
	clusterName, namespace string,
) []mcreconcile.Request {
	logger := log.FromContext(ctx)

	var instanceList computev1alpha.InstanceList
	if err := cl.List(ctx, &instanceList, client.InNamespace(namespace)); err != nil {
		logger.Error(err, "failed listing instances for companion watch", "namespace", namespace)
		return nil
	}

	requests := make([]mcreconcile.Request, 0, len(instanceList.Items))
	for _, inst := range instanceList.Items {
		requests = append(requests, mcreconcile.Request{
			Request: reconcile.Request{
				NamespacedName: types.NamespacedName{
					Namespace: inst.Namespace,
					Name:      inst.Name,
				},
			},
			ClusterName: multicluster.ClusterName(clusterName),
		})
	}
	return requests
}
