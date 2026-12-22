// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// The federation request alerts and their runbook read these. controller-runtime
// exports only the request count unless the process asks for the rest.
func TestClientRequestDurationsAreExported(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nothing here", http.StatusNotFound)
	}))
	defer server.Close()

	// One request through a real client, so each histogram has a series.
	c, err := client.New(&rest.Config{Host: server.URL}, client.Options{Scheme: scheme})
	require.NoError(t, err)
	_ = c.List(t.Context(), &corev1.ConfigMapList{})

	families, err := metrics.Registry.Gather()
	require.NoError(t, err)
	exported := map[string]bool{}
	for _, family := range families {
		exported[family.GetName()] = true
	}

	assert.True(t, exported["rest_client_request_duration_seconds"], "request latency")
	assert.True(t, exported["rest_client_rate_limiter_duration_seconds"], "time spent waiting on the client's own limit")
}
