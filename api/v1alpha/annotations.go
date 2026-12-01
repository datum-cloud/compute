package v1alpha

const (
	AnnotationNamespace = "compute.datumapis.com"

	SSHKeysAnnotation = AnnotationNamespace + "/ssh-keys"

	// ExpectedReferencedDataAnnotation is set on a WorkloadDeployment by the
	// ReferencedDataController. Its value is a JSON-encoded array of companion
	// object names (sorted deterministically) that the cell should expect.
	// The cell does a pure set-membership check against labeled companions
	// without recomputing names.
	//
	// Example value: ["configmap.app-config","secret.db-creds"]
	ExpectedReferencedDataAnnotation = AnnotationNamespace + "/expected-referenced-data"

	// RestartedAtAnnotation may be set on an InstanceTemplateSpec's annotations
	// to trigger a rolling restart. The value is an RFC3339 timestamp. Because
	// this annotation lives in the template metadata, it is included in the
	// template hash and triggers the existing ordered in-place roll.
	RestartedAtAnnotation = AnnotationNamespace + "/restartedAt"

	// LocationRestartAnnotationPrefix prefixes a Workload annotation that asks
	// for a rolling restart of the workload at one location. The annotation
	// name after the prefix is the location name and the value is an RFC3339
	// timestamp, for example
	// location-restart.compute.datumapis.com/us-east-1: 2026-01-02T15:04:05Z.
	//
	// The workload controller copies the value into
	// LocationRestartedAtAnnotation on the template of the deployments at that
	// location only, so a restart there needs only permission to update the
	// Workload. Deployments are owned by the workload controller, and a direct
	// edit to their template is overwritten on its next reconcile.
	//
	// The annotation is left in place after the restart, since a value that
	// does not change does not roll again. Removing it changes the template of
	// that location's deployments, which rolls the location once more. An
	// annotation naming a location the workload does not place in is ignored.
	LocationRestartAnnotationPrefix = "location-restart." + AnnotationNamespace + "/"

	// LocationRestartedAtAnnotation is set by the workload controller on the
	// template of a WorkloadDeployment from the Workload's
	// LocationRestartAnnotationPrefix annotation for its location. Like
	// RestartedAtAnnotation, it is part of the template hash and triggers the
	// ordered in-place roll.
	LocationRestartedAtAnnotation = AnnotationNamespace + "/locationRestartedAt"

	// ReferencedDataGateStartAnnotation is stamped on an Instance by the cell
	// InstanceReconciler the first time it observes the ReferencedData scheduling
	// gate. Its value is an RFC3339 timestamp. Used to compute gate-wait duration
	// for the compute_referenced_data_gate_wait_seconds histogram.
	ReferencedDataGateStartAnnotation = AnnotationNamespace + "/referenced-data-gate-start"

	// FederationNamespaceAnnotation records the federation-hub namespace that a
	// project WorkloadDeployment's hub copy was written to. The federator stamps
	// it when it federates the deployment.
	//
	// Finalization must remove the hub copy before the project object can go
	// away. Reading the namespace from the object being finalized keeps that step
	// from depending on a separate object with its own lifetime. Deployments
	// federated before this annotation existed resolve the namespace live
	// instead.
	FederationNamespaceAnnotation = AnnotationNamespace + "/federation-namespace"

	// ReferencedDataErrorAnnotation is stamped on a WorkloadDeployment by the
	// ReferencedDataController when a terminal source error occurs (SourceNotFound,
	// SourceUnauthorized, or SourceTooLarge). Its value is a JSON object with
	// "reason" and "message" fields carrying the authoritative resolver verdict.
	//
	// Example value:
	//   {"reason":"SourceNotFound","message":"ConfigMap \"app-config\" not found in namespace \"default\""}
	//
	// This annotation bridges the federation boundary: Karmada propagates
	// metadata.annotations hub→cell alongside WorkloadDeployment objects, but
	// status.conditions do not propagate in that direction. The cell
	// InstanceReconciler reads this annotation from the cell WD copy (returned by
	// fetchOwnerWorkloadDeployment) and promotes it to the Instance's
	// ReferencedDataReady condition so the terminal error is visible at the Instance
	// level without requiring a cross-plane condition read.
	//
	// The annotation is removed when the error resolves (companion materialises /
	// ReferencedDataReady flips True), so the absence of the annotation means
	// either no error or the error has cleared.
	ReferencedDataErrorAnnotation = AnnotationNamespace + "/referenced-data-error"

	// SuspendedAnnotation is set on a project-namespace WorkloadDeployment by the
	// ComputeSuspend/ComputeResume consumer hooks to request that the cell stop
	// (or resume) the instances it manages, in response to a project suspension
	// signal. Its value is the string "true" or "false".
	//
	// This is an annotation rather than a direct Status.Suspended write for the
	// same federation-boundary reason as ReferencedDataErrorAnnotation, but in
	// the opposite direction: Karmada propagates metadata.annotations hub→cell,
	// but the hub's WorkloadDeploymentFederator does not propagate Status
	// hub→cell either — it only ever pulls the cell's aggregated status back up
	// (syncStatusFromDownstream). A hub-side Status.Suspended write is therefore
	// invisible to the cell and gets silently overwritten by the next status
	// sync from downstream. The cell's own WorkloadDeploymentReconciler reads
	// this annotation on its local copy and sets Status.Suspended itself, which
	// then aggregates back up to the hub normally.
	SuspendedAnnotation = AnnotationNamespace + "/suspended"

	// InstanceConsoleSessionRequesterAnnotation records who created an
	// InstanceConsoleSession. Admission sets it from the authenticated request
	// and overwrites any value the client supplied, so the session's start and
	// end events can name the requester.
	InstanceConsoleSessionRequesterAnnotation = AnnotationNamespace + "/requester"
	// InstanceConsoleSessionAssistantProofAnnotation is a signed assertion from
	// the compute MCP server. Admission verifies it against the authenticated
	// requester and immutable session spec; the activity writer verifies it
	// again before describing a command as run through the assistant.
	InstanceConsoleSessionAssistantProofAnnotation = AnnotationNamespace + "/assistant-exec-proof"

	// InstanceConsoleSessionCellAnnotation records, on a project
	// InstanceConsoleSession and on its lifecycle events, the cell the session
	// was delivered to. The session controller sets it at delivery, so support
	// can go from one activity event to that cell's logs without a lookup.
	InstanceConsoleSessionCellAnnotation = AnnotationNamespace + "/cell"

	// InstanceConsoleSessionLocationAnnotation records, on a project
	// InstanceConsoleSession and on its lifecycle events, the location of the
	// cell the session was delivered to. The session controller sets it at
	// delivery.
	InstanceConsoleSessionLocationAnnotation = AnnotationNamespace + "/location"

	// RuntimeClassSupersededByAnnotation names the class that replaces this
	// one. A superseded class keeps working for workloads that use it, but it
	// is no longer offered or used as the default.
	RuntimeClassSupersededByAnnotation = AnnotationNamespace + "/superseded-by"
)
