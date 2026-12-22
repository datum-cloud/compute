// SPDX-License-Identifier: AGPL-3.0-only

package main

import "sigs.k8s.io/controller-runtime/pkg/metrics"

// controller-runtime exports only the count of this process's own API requests.
// How long they take, and how much of that is waiting on the client's own
// request limit, is what tells an overloaded federation hub apart from a limit
// set too low. The federation request alerts read the first of these.
func init() {
	metrics.RegisterRESTClientMetrics(metrics.MetricRequestLatency, metrics.MetricRateLimiterLatency)
}
