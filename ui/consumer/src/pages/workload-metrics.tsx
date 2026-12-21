/**
 * Workload Metrics tab: CPU/memory aggregated across every instance, plus
 * ALB traffic when the workload is published. Region / instance filters
 * scope the CPU and memory numbers; the per-instance charts draw the busiest
 * few replicas until specific instances are picked.
 */
import { InstanceFilters } from '../components/instance-filters';
import { MetricAreaChart } from '../components/metric-area-chart';
import { formatCardValue } from '../lib/chart-format';
import { MetricsKpiCell, MetricsKpiRow } from '../components/metrics-kpis';
import { MetricsTimeRangeToolbar } from '../components/metrics-toolbar';
import { useWorkloadOutlet } from './workload-outlet-context';
import {
  allocatedCores,
  allocatedMemory,
  allocatedTotal,
  cpuUsageHint,
  formatCpuUsage,
  formatMemoryUsage,
  memoryUsageHint,
} from '../lib/resource-usage';
import { useInstanceFilters } from '../lib/instance-filters';
import { useWorkloadNetworkMetrics } from '../lib/network-interface-metrics';
import {
  albErrorRateQuery,
  albP99Query,
  albRpsQuery,
  identityValues,
  workloadCpuByInstanceQuery,
  workloadCpuSumQuery,
  workloadMemoryByInstanceQuery,
  workloadMemorySumQuery,
} from '../lib/metrics-queries';
import { useMetricsTimeRange } from '../lib/metrics-time-range';
import { usePrometheusCard, type MetricFormat } from '../lib/prometheus';
import { MAX_INSTANCE_SERIES, shortInstanceLabels } from '../lib/series-view';
import { useMemo } from 'react';

const NOT_CONNECTED = 'Not connected';
const NETWORK_IO_UNAVAILABLE = 'Not collected yet';
const NO_MATCHING_INSTANCES = 'No instances match these filters';

/**
 * A known allocation is already totalled over the filtered instances ("of 3
 * vCPU"), so the scope is only spelled out when the figure is absolute.
 */
function resourceHint(hint: string, allocated: number | undefined, scope: string | undefined): string {
  return allocated || !scope ? hint : `${hint} · ${scope}`;
}

function useKpi(
  projectId: string | undefined,
  query: string | undefined,
  format: MetricFormat,
  enabled: boolean
) {
  return usePrometheusCard(projectId, query, format, { enabled: enabled && !!query });
}

export default function WorkloadMetrics() {
  const {
    projectId,
    proxyId,
    instances,
    locationIndex,
    identityLabel,
    identityLoading,
    identityDenied,
  } = useWorkloadOutlet();
  const range = useMetricsTimeRange();
  const filters = useInstanceFilters(instances, locationIndex);
  const metricKeys = useMemo(() => identityValues(filters.matching), [filters.matching]);
  // Labels come from every instance so a series keeps its name as filters change.
  const seriesLabels = useMemo(
    () => shortInstanceLabels(instances.map((instance) => instance.name)),
    [instances]
  );
  // Percent needs every instance's size; fall back to cores / bytes when one is unknown.
  const coresByInstance = useMemo(() => allocatedCores(instances), [instances]);
  const memoryByInstance = useMemo(() => allocatedMemory(instances), [instances]);
  const cpuDivisor = useMemo(
    () => (coresByInstance ? (name: string) => coresByInstance.get(name) : undefined),
    [coresByInstance]
  );
  const memoryDivisor = useMemo(
    () => (memoryByInstance ? (name: string) => memoryByInstance.get(name) : undefined),
    [memoryByInstance]
  );
  const coresTotal = allocatedTotal(coresByInstance, filters.matching);
  const memoryTotal = allocatedTotal(memoryByInstance, filters.matching);
  const noMatch = filters.isFiltered && filters.matching.length === 0;
  const network = useWorkloadNetworkMetrics(projectId, filters.matching);
  const scopeHint = filters.isFiltered
    ? `${filters.matching.length} of ${instances.length} instances`
    : undefined;

  const chartsEnabled =
    !identityLoading && !identityDenied && !!identityLabel && !!projectId && metricKeys.length > 0;
  const cpuSumQuery =
    chartsEnabled && identityLabel && projectId
      ? workloadCpuSumQuery(projectId, identityLabel, metricKeys)
      : undefined;
  const memorySumQuery =
    chartsEnabled && identityLabel && projectId
      ? workloadMemorySumQuery(projectId, identityLabel, metricKeys)
      : undefined;
  const cpuByInstanceQuery =
    chartsEnabled && identityLabel && projectId
      ? workloadCpuByInstanceQuery(projectId, identityLabel, metricKeys)
      : undefined;
  const memoryByInstanceQuery =
    chartsEnabled && identityLabel && projectId
      ? workloadMemoryByInstanceQuery(projectId, identityLabel, metricKeys)
      : undefined;
  const rpsQuery = projectId && proxyId ? albRpsQuery(projectId, proxyId) : undefined;
  const p99Query = projectId && proxyId ? albP99Query(projectId, proxyId) : undefined;
  const errorQuery = projectId && proxyId ? albErrorRateQuery(projectId, proxyId) : undefined;

  const cpuCard = useKpi(projectId, cpuSumQuery, 'number', chartsEnabled);
  const memoryCard = useKpi(projectId, memorySumQuery, 'bytes', chartsEnabled);
  const rpsCard = useKpi(projectId, rpsQuery, 'requestsPerSecond', !!proxyId);
  const p99Card = useKpi(projectId, p99Query, 'milliseconds-auto', !!proxyId);
  const errorCard = useKpi(projectId, errorQuery, 'percent', !!proxyId);

  return (
    <div className="flex flex-col gap-6" data-testid="compute-plugin-workload-metrics-page">
      <MetricsTimeRangeToolbar
        range={range}
        filters={
          instances.length > 1 ? (
            <InstanceFilters filters={filters} />
          ) : null
        }
      />

      <MetricsKpiRow>
        <MetricsKpiCell
          label="CPU"
          value={
            noMatch
              ? '—'
              : identityLoading
                ? 'Loading…'
                : formatCpuUsage(cpuCard.data?.value, coresTotal)
          }
          hint={resourceHint(cpuUsageHint(cpuCard.data?.value, coresTotal), coresTotal, scopeHint)}
        />
        <MetricsKpiCell
          label="Memory"
          value={
            noMatch
              ? '—'
              : identityLoading
                ? 'Loading…'
                : formatMemoryUsage(memoryCard.data?.value, memoryTotal)
          }
          hint={resourceHint(memoryUsageHint(memoryCard.data?.value, memoryTotal), memoryTotal, scopeHint)}
        />
        {proxyId ? (
          <>
            <MetricsKpiCell
              label="Requests"
              value={formatCardValue(rpsCard.data, 'requestsPerSecond')}
              hint="load balancer"
            />
            <MetricsKpiCell
              label="p99"
              value={formatCardValue(p99Card.data, 'milliseconds-auto')}
              hint="load balancer"
            />
            <MetricsKpiCell
              label="Errors"
              value={formatCardValue(errorCard.data, 'percent')}
              hint="load balancer"
            />
          </>
        ) : (
          <>
            <MetricsKpiCell label="Requests" value={NOT_CONNECTED} />
            <MetricsKpiCell label="p99" value={NOT_CONNECTED} />
            <MetricsKpiCell label="Errors" value={NOT_CONNECTED} />
          </>
        )}
      </MetricsKpiRow>

      <div className="grid grid-cols-1 gap-6 lg:grid-cols-2">
        <MetricAreaChart
          projectId={projectId}
          title="CPU"
          query={cpuByInstanceQuery}
          timeRange={range.timeRange}
          format={coresByInstance ? 'percent' : 'cores'}
          seriesDivisor={cpuDivisor}
          rawFormat="cores"
          enabled={chartsEnabled}
          pending={identityLoading}
          denied={identityDenied}
          unavailable={noMatch}
          unavailableLabel={NO_MATCHING_INSTANCES}
          maxSeries={filters.instancesPicked ? undefined : MAX_INSTANCE_SERIES}
          seriesLabels={seriesLabels}
        />
        <MetricAreaChart
          projectId={projectId}
          title="Memory"
          query={memoryByInstanceQuery}
          timeRange={range.timeRange}
          format={memoryByInstance ? 'percent' : 'bytes'}
          seriesDivisor={memoryDivisor}
          rawFormat="bytes"
          enabled={chartsEnabled}
          pending={identityLoading}
          denied={identityDenied}
          unavailable={noMatch}
          unavailableLabel={NO_MATCHING_INSTANCES}
          maxSeries={filters.instancesPicked ? undefined : MAX_INSTANCE_SERIES}
          seriesLabels={seriesLabels}
        />
      </div>

      <div className="grid grid-cols-1 gap-6 lg:grid-cols-2">
        <MetricAreaChart
          projectId={projectId}
          title="Network in"
          query={network.receiveQuery}
          timeRange={range.timeRange}
          format="bitsPerSecond"
          seriesLabels={network.seriesLabels}
          pending={network.isLoading}
          denied={network.isDenied}
          error={network.error}
          unavailable={noMatch || network.unavailable}
          unavailableLabel={noMatch ? NO_MATCHING_INSTANCES : NETWORK_IO_UNAVAILABLE}
          maxSeries={filters.instancesPicked ? undefined : MAX_INSTANCE_SERIES}
        />
        <MetricAreaChart
          projectId={projectId}
          title="Network out"
          query={network.transmitQuery}
          timeRange={range.timeRange}
          format="bitsPerSecond"
          seriesLabels={network.seriesLabels}
          pending={network.isLoading}
          denied={network.isDenied}
          error={network.error}
          unavailable={noMatch || network.unavailable}
          unavailableLabel={noMatch ? NO_MATCHING_INSTANCES : NETWORK_IO_UNAVAILABLE}
          maxSeries={filters.instancesPicked ? undefined : MAX_INSTANCE_SERIES}
        />
      </div>

      {proxyId ? (
        <div className="grid grid-cols-1 gap-6 lg:grid-cols-2">
          <MetricAreaChart
            projectId={projectId}
            title="Requests"
            query={rpsQuery}
            timeRange={range.timeRange}
            format="requestsPerSecond"
            color="var(--color-chart-2)"
          />
          <MetricAreaChart
            projectId={projectId}
            title="Latency p99"
            query={p99Query}
            timeRange={range.timeRange}
            format="milliseconds-auto"
            color="var(--color-chart-1)"
          />
          <MetricAreaChart
            projectId={projectId}
            title="Error rate"
            query={errorQuery}
            timeRange={range.timeRange}
            format="percent"
            color="var(--color-chart-3)"
          />
        </div>
      ) : null}
    </div>
  );
}
