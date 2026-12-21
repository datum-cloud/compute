// SPDX-License-Identifier: AGPL-3.0-only

package controller

// objectConcurrentReconciles is the worker count for controllers that write
// only what belongs to the one object they are reconciling. controller-runtime
// never hands the same object to two workers, so more of them let one slow
// object stop holding up the rest.
//
// WorkloadDeploymentFederator and ReferencedDataController stay at one worker.
// Each deletes something its neighbours share (a PropagationPolicy, a companion
// ConfigMap or Secret) once it finds no other user, which is only safe while
// nothing can add a user in between.
const objectConcurrentReconciles = 4
