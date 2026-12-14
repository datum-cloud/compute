// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilnet "k8s.io/apimachinery/pkg/util/net"

	computev1alpha "go.datum.net/compute/api/v1alpha"
	quotametrics "go.datum.net/compute/internal/quota"
)

// quotaFailureKind pairs a QuotaGranted reason with its failure metric label.
type quotaFailureKind struct {
	reason string
	metric string
}

var (
	quotaBackendUnavailable = quotaFailureKind{
		reason: computev1alpha.InstanceQuotaGrantedReasonBackendUnavailable,
		metric: quotametrics.ReasonBackendUnavailable,
	}
	quotaBackendUnauthorized = quotaFailureKind{
		reason: computev1alpha.InstanceQuotaGrantedReasonBackendUnauthorized,
		metric: quotametrics.ReasonBackendUnauthorized,
	}
	quotaBackendMisconfigured = quotaFailureKind{
		reason: computev1alpha.InstanceQuotaGrantedReasonMisconfigured,
		metric: quotametrics.ReasonMisconfigured,
	}
	quotaProjectUnresolvable = quotaFailureKind{
		reason: computev1alpha.InstanceQuotaGrantedReasonProjectIDUnresolvable,
		metric: quotametrics.ReasonProjectIDUnresolvable,
	}
	// quotaProjectLookupUnavailable is a project lookup that got no answer. It keeps
	// the reason of a missing identity label, but has its own metric label:
	// it keeps a grant while a missing label drops it, so operators alert on
	// the two differently.
	quotaProjectLookupUnavailable = quotaFailureKind{
		reason: computev1alpha.InstanceQuotaGrantedReasonProjectIDUnresolvable,
		metric: quotametrics.ReasonProjectLookupUnavailable,
	}
)

// quotaBackendUnreachable reports whether err means no answer came back: a
// connection failure, a timeout, throttling, a server error, a 401 or a 403.
// Compute reads with its own credential, so a 401 or 403 means the backend
// refused compute, which says nothing about the project's quota. A 403 from
// quota admission on create is a real refusal, and classifyCreateError checks
// for it before calling this. Any other error is an answer, such as a 400, and
// so is a missing project identity label.
func quotaBackendUnreachable(err error) bool {
	if errors.Is(err, errProjectIdentityUnresolvable) {
		return false
	}

	var status apierrors.APIStatus
	if errors.As(err, &status) {
		code := status.Status().Code
		return code >= http.StatusInternalServerError ||
			code == http.StatusTooManyRequests ||
			code == http.StatusUnauthorized ||
			code == http.StatusForbidden ||
			apierrors.IsTimeout(err) ||
			apierrors.IsServerTimeout(err)
	}

	var netErr net.Error
	return errors.As(err, &netErr) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		utilnet.IsConnectionRefused(err) ||
		utilnet.IsConnectionReset(err)
}

// quotaCredentialRefused reports whether err is a 401 or 403: the backend
// answered, but refused compute's own credential. quotaBackendUnreachable
// counts these as no answer too; this tells them apart from an outage, because
// a broken or revoked credential does not recover by itself.
func quotaCredentialRefused(err error) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return false
	}
	code := status.Status().Code
	return code == http.StatusUnauthorized || code == http.StatusForbidden
}

// failQuotaCheck records a failed quota check as a Warning event and a failure
// metric, and returns the QuotaGranted condition to write. When the backend
// gave no answer the condition is Unknown with the unreachable reason, and
// reconcileQuotaCondition keeps any decision already made over it. When the
// quota backend refused compute's credential, the reason is
// QuotaBackendUnauthorized instead of QuotaBackendUnavailable, still Unknown.
// Otherwise the failure is itself an answer: the condition is False with the
// answered reason, and the instance is held.
func (r *InstanceReconciler) failQuotaCheck(
	instance *computev1alpha.Instance,
	err error,
	message string,
	unreachable, answered quotaFailureKind,
) *metav1.Condition {
	kind, status := answered, metav1.ConditionFalse
	if quotaBackendUnreachable(err) {
		kind, status = unreachable, metav1.ConditionUnknown
		if kind == quotaBackendUnavailable && quotaCredentialRefused(err) {
			kind = quotaBackendUnauthorized
		}
	}

	r.emitEvent(instance, corev1.EventTypeWarning, kind.reason, eventActionClaimingQuota, message)
	quotametrics.EvalFailuresTotal.WithLabelValues(kind.metric).Inc()
	return &metav1.Condition{
		Type:    computev1alpha.InstanceQuotaGranted,
		Status:  status,
		Reason:  kind.reason,
		Message: message,
	}
}
