# Runbook: Federation hub requests rejected or slow

**Alerts:** `ComputeFederationRequestsRejected`, `ComputeFederationRequestsSlow`
**Severity:** warning
**Component:** compute-manager (management plane and cells), Karmada federation hub

## What this alert means

compute-manager reads and writes the federation hub to move deployments out to
cells and to bring status back. Either the hub has been answering one cluster
with 429 Too Many Requests, or the slowest 1% of that cluster's requests have
taken more than 2 seconds, for 10 minutes. It fires per cluster.

## Impact

Status reaches the project later, so deploys look stuck or slow to users.
Nothing is lost: rejected requests are retried and reconciles run again.

## How to confirm

1. **Rejections by cluster.** Several cells at once points at the hub. One cell
   points at that cell.

   ```promql
   sum by (cluster) (rate(rest_client_requests_total{job="compute-metrics", host=~"karmada.*", code="429"}[5m]))
   ```

2. **Latency by cluster and verb.**

   ```promql
   histogram_quantile(0.99, sum by (cluster, verb, le) (rate(rest_client_request_duration_seconds_bucket{job="compute-metrics", host=~"karmada.*"}[5m])))
   ```

3. **How much of that is compute's own limit.** The duration above includes it.

   ```promql
   histogram_quantile(0.99, sum by (cluster, le) (rate(rest_client_rate_limiter_duration_seconds_bucket{job="compute-metrics", host=~"karmada.*"}[5m])))
   ```

4. **Whether something restarted.** A rollout or a node drain makes every cell
   resync at once.

   ```promql
   changes(process_start_time_seconds{job="compute-metrics"}[30m])
   ```

## Remediation

- **A mass restart, and the numbers are falling:** wait. The burst drains.
- **The wait on compute's own limit is most of the latency, and nothing is
  rejected:** the limit is too low. Raise `--federation-kube-api-qps` and
  `--federation-kube-api-burst` on the compute-manager that is waiting.
- **The hub is rejecting requests:** do not raise the limit. Lower it on the
  cells, or give the hub more capacity.
- **Requests are slow without waiting or rejections:** the hub is slow. Check
  the Karmada apiserver and its etcd.

## Expected steady state (alert cleared)

No 429s from the hub, and a p99 well under 2 seconds.
