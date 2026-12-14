/**
 * `portal.page/project` extension at `""` (the plugin mount's index),
 * exposed as `WorkloadList` — every Workload in this project, linking into
 * the existing `WorkloadDetail` support view (`:workloadName`, a sibling
 * route under the same mount).
 *
 * Laid out like staff-portal's own resource pages: its page header (the
 * project totals as the description) over its card list table.
 *
 * `projectName` comes from `useParams()` the same way `WorkloadDetail` gets
 * it — see `../lib/api.ts`'s header comment.
 */
import { StatusBadge } from '../components/detail-list';
import { ListTableCard, SortableHeader } from '../components/list-table';
import { formatKpiValue } from '../components/metric-area-chart';
import { PageHeader } from '../components/page-header';
import { ErrorOrRestrictedState, LoadingSkeleton } from '../components/states';
import { useInstances, usePublishedUrls, useWorkloads } from '../lib/api';
import { formatLocationNames, useLocationIndex, type LocationIndex } from '../lib/locations';
import {
  albRpsQuery,
  albRpsQueryMany,
  identityValues,
  type InstanceIdentityLabel,
  useProjectResourceIdentity,
  workloadCpuAvgQuery,
} from '../lib/metrics-queries';
import { usePrometheusCard } from '../lib/prometheus';
import { createColumnHelper } from '../lib/table';
import { healthToBadgeType, type Workload } from '../schema';
import { EmptyContent } from '@datum-cloud/datum-ui/empty-content';
import { formatDistanceToNowStrict } from 'date-fns';
import { useMemo } from 'react';
import { Link, useParams } from 'react-router';

interface WorkloadRow {
  workload: Workload;
  instanceKeys: string[];
  proxyId?: string;
  locationLabel: string;
}

const columnHelper = createColumnHelper<WorkloadRow>();

function RequestsCell({ projectName, proxyId }: { projectName?: string; proxyId?: string }) {
  const query = projectName && proxyId ? albRpsQuery(projectName, proxyId) : undefined;
  const rps = usePrometheusCard(query, 'requestsPerSecond', { enabled: !!query });
  if (!query) return <span className="text-muted-foreground">—</span>;
  return (
    <span className="text-muted-foreground">
      {rps.data?.formattedValue ?? formatKpiValue(rps.data?.value, 'requestsPerSecond')}
    </span>
  );
}

function CpuCell({
  projectName,
  identityLabel,
  instanceKeys,
}: {
  projectName?: string;
  identityLabel?: InstanceIdentityLabel;
  instanceKeys: string[];
}) {
  const query =
    projectName && identityLabel && instanceKeys.length > 0
      ? workloadCpuAvgQuery(projectName, identityLabel, instanceKeys)
      : undefined;
  const cpu = usePrometheusCard(query, 'number', { enabled: !!query });
  if (!query) return <span className="text-muted-foreground">—</span>;
  return (
    <span className="text-muted-foreground">
      {cpu.data?.formattedValue ?? formatKpiValue(cpu.data?.value, 'number')}
    </span>
  );
}

function useColumns(projectName: string | undefined, identityLabel?: InstanceIdentityLabel) {
  return useMemo(
    () => [
      columnHelper.accessor((row) => row.workload.name, {
        id: 'name',
        header: ({ column }) => <SortableHeader column={column} title="Name" />,
        cell: ({ getValue }) => <Link to={getValue()}>{getValue()}</Link>,
      }),
      columnHelper.accessor((row) => row.workload.health, {
        id: 'health',
        header: ({ column }) => <SortableHeader column={column} title="Health" />,
        cell: ({ getValue }) => (
          <StatusBadge type={healthToBadgeType(getValue())}>{getValue()}</StatusBadge>
        ),
      }),
      columnHelper.display({
        id: 'ready',
        header: 'Ready',
        cell: ({ row }) => (
          <span className="text-muted-foreground">
            {row.original.workload.readyReplicas}/{row.original.workload.desiredReplicas}
          </span>
        ),
      }),
      columnHelper.display({
        id: 'requests',
        header: 'Requests',
        cell: ({ row }) => (
          <RequestsCell projectName={projectName} proxyId={row.original.proxyId} />
        ),
      }),
      columnHelper.display({
        id: 'cpu',
        header: 'Avg CPU',
        cell: ({ row }) => (
          <CpuCell
            projectName={projectName}
            identityLabel={identityLabel}
            instanceKeys={row.original.instanceKeys}
          />
        ),
      }),
      columnHelper.accessor((row) => row.locationLabel, {
        id: 'locations',
        header: 'Locations',
        cell: ({ row, getValue }) => (
          <span
            className="text-muted-foreground"
            title={row.original.workload.locations.join(', ') || undefined}>
            {getValue() || '—'}
          </span>
        ),
      }),
      columnHelper.accessor((row) => row.workload.createdAt.getTime(), {
        id: 'created',
        header: ({ column }) => <SortableHeader column={column} title="Created" />,
        cell: ({ row }) => (
          <span className="text-muted-foreground">
            {formatDistanceToNowStrict(row.original.workload.createdAt, { addSuffix: true })}
          </span>
        ),
      }),
    ],
    [projectName, identityLabel]
  );
}

function matchesSearch(row: WorkloadRow, search: string): boolean {
  const q = search.trim().toLowerCase();
  if (!q) return true;
  return [row.workload.name, row.workload.health, row.locationLabel, ...row.workload.locations]
    .join(' ')
    .toLowerCase()
    .includes(q);
}

function plural(count: number, word: string): string {
  return `${count} ${word}${count === 1 ? '' : 's'}`;
}

function buildRows(
  workloads: Workload[],
  keysByWorkload: Map<string, string[]>,
  proxyByWorkload: Record<string, { proxyName: string }>,
  locationIndex: LocationIndex
): WorkloadRow[] {
  return workloads.map((workload) => ({
    workload,
    instanceKeys: keysByWorkload.get(workload.name) ?? [],
    proxyId: proxyByWorkload[workload.name]?.proxyName,
    locationLabel: formatLocationNames(workload.locations, locationIndex),
  }));
}

export default function WorkloadList() {
  const { projectName } = useParams<{ projectName: string }>();
  const { data: workloads, isLoading, error, refetch } = useWorkloads(projectName);
  const { data: instances = [] } = useInstances(projectName);
  const { data: publishedByWorkload = {} } = usePublishedUrls(projectName);
  const { identityLabel } = useProjectResourceIdentity(projectName);
  const locationIndex = useLocationIndex(projectName);
  const keysByWorkload = useMemo(() => {
    const grouped = new Map<string, typeof instances>();
    for (const instance of instances) {
      const key = instance.workloadName;
      if (!key) continue;
      grouped.set(key, [...(grouped.get(key) ?? []), instance]);
    }
    return new Map([...grouped].map(([name, group]) => [name, identityValues(group)]));
  }, [instances]);
  const fleetProxyIds = useMemo(
    () => Object.values(publishedByWorkload).map((published) => published.proxyName),
    [publishedByWorkload]
  );
  const fleetRpsQuery =
    projectName && fleetProxyIds.length > 0
      ? albRpsQueryMany(projectName, fleetProxyIds)
      : undefined;
  const fleetRps = usePrometheusCard(fleetRpsQuery, 'requestsPerSecond', {
    enabled: fleetProxyIds.length > 0,
  });
  const columns = useColumns(projectName, identityLabel);
  const rows = useMemo(
    () => buildRows(workloads ?? [], keysByWorkload, publishedByWorkload, locationIndex),
    [workloads, keysByWorkload, publishedByWorkload, locationIndex]
  );

  const readyInstances = (workloads ?? []).reduce((sum, w) => sum + w.readyReplicas, 0);
  const desiredInstances = (workloads ?? []).reduce((sum, w) => sum + w.desiredReplicas, 0);
  const summary = workloads
    ? [
        plural(workloads.length, 'workload'),
        desiredInstances > 0
          ? `${readyInstances}/${desiredInstances} instances ready`
          : plural(readyInstances, 'instance'),
        fleetProxyIds.length > 0
          ? (fleetRps.data?.formattedValue ??
            formatKpiValue(fleetRps.data?.value, 'requestsPerSecond'))
          : undefined,
      ]
        .filter(Boolean)
        .join(' · ')
    : undefined;

  return (
    <div className="m-4 flex min-w-0 flex-col gap-4" data-testid="provider-plugin-workload-list">
      <PageHeader title="Workloads" description={summary ?? 'Compute workloads in this project'} />

      {isLoading && <LoadingSkeleton />}

      {!isLoading && error && (
        <ErrorOrRestrictedState
          error={error}
          restrictedMessage="You don't have permission to view workloads in this project."
          onRetry={() => void refetch()}
        />
      )}

      {!isLoading && !error && workloads && workloads.length === 0 && (
        <EmptyContent title="there are no workloads in this project" size="sm" variant="dashed" />
      )}

      {!isLoading && !error && workloads && workloads.length > 0 && (
        <ListTableCard
          data={rows}
          columns={columns}
          getRowId={(row) => row.workload.uid || row.workload.name}
          searchPlaceholder="Search workloads..."
          searchFn={matchesSearch}
          emptyMessage="No workloads match your search."
          defaultSort={[{ id: 'name', desc: false }]}
          testId="provider-plugin-workload-list-search"
        />
      )}
    </div>
  );
}
