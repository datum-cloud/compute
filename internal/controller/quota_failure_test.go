// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/url"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// errQuotaConnRefused is the error client-go returns when nothing listens at
// the quota backend's address.
var errQuotaConnRefused = &url.Error{
	Op:  "Get",
	URL: "https://milo.example/apis/quota.miloapis.com/v1alpha1/resourceclaims",
	Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
}

func TestQuotaBackendUnreachable(t *testing.T) {
	t.Parallel()

	gr := schema.GroupResource{Group: testQuotaAPIGroup, Resource: testQuotaResource}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"connection refused", errQuotaConnRefused, true},
		{"wrapped connection refused", fmt.Errorf("failed getting resource claim: %w", errQuotaConnRefused), true},
		{"deadline exceeded", context.DeadlineExceeded, true},
		{"unexpected EOF", io.ErrUnexpectedEOF, true},
		{"503", apierrors.NewServiceUnavailable("down"), true},
		{"500", apierrors.NewInternalError(fmt.Errorf("boom")), true},
		{"504", apierrors.NewTimeoutError("slow", 1), true},
		{"429", apierrors.NewTooManyRequests("throttled", 1), true},
		{"400", apierrors.NewBadRequest("bad"), false},
		{"401", apierrors.NewUnauthorized("expired"), true},
		{"403", apierrors.NewForbidden(gr, "claim", fmt.Errorf("revoked")), true},
		{"409", apierrors.NewConflict(gr, "claim", fmt.Errorf("conflict")), false},
		{"missing identity label", fmt.Errorf("namespace label missing: %w", errProjectIdentityUnresolvable), false},
		{"plain error", fmt.Errorf("unknown instance type"), false},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, quotaBackendUnreachable(tc.err), tc.name)
	}
}

func TestQuotaCredentialRefused(t *testing.T) {
	t.Parallel()

	gr := schema.GroupResource{Group: testQuotaAPIGroup, Resource: testQuotaResource}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"401", apierrors.NewUnauthorized("expired"), true},
		{"wrapped 401", fmt.Errorf("failed getting resource claim: %w", apierrors.NewUnauthorized("expired")), true},
		{"403", apierrors.NewForbidden(gr, "claim", fmt.Errorf("revoked")), true},
		{"503", apierrors.NewServiceUnavailable("down"), false},
		{"429", apierrors.NewTooManyRequests("throttled", 1), false},
		{"400", apierrors.NewBadRequest("bad"), false},
		{"connection refused", errQuotaConnRefused, false},
		{"plain error", fmt.Errorf("unknown instance type"), false},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, quotaCredentialRefused(tc.err), tc.name)
	}
}
