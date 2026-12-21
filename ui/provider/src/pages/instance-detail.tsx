/**
 * `portal.page/project` extension at `:workloadName/instances/:instanceName`,
 * exposed as `InstanceDetail` — the staff-portal support view for a single
 * Instance of a Workload.
 *
 * Linked from the workload Overview's instance table and the Instances tab.
 * Overview leads with anything wrong on this instance (non-True conditions,
 * scheduling gates, the `Available` condition's message), then its own
 * CPU/memory and full conditions, with the spec and addresses on the side.
 * Activity and Audit Logs are the workload page's explorers limited
 * to this instance; Logs is the same explorer as the workload's, scoped to
 * this instance.
 *
 * The instance comes from the workload's instance list (same query and cache
 * as the workload page), so navigating between them doesn't refetch.
 */
import { ConditionsTable } from '../components/conditions-table';
import { CopyableMono } from '../components/copyable-mono';
import { DetailList, StatusBadge } from '../components/detail-list';
import { SparklineStatCard } from '../components/sparkline-stat-card';
import { PageHeader } from '../components/page-header';
import { SectionCard, TitleCount } from '../components/section-card';
import { ErrorOrRestrictedState, LoadingSkeleton } from '../components/states';
import { TabStrip, useTabParam } from '../components/tab-strip';
import { useWorkloadInstances } from '../lib/api';
import { useHostCurrentUser, type HostPageProps } from '../lib/current-user';
import { formatLocationName, useLocationIndex } from '../lib/locations';
import { cpuUsageQuery, memoryUsageQuery, useInstanceMetricIdentity } from '../lib/metrics-queries';
import { useRollingLastHour } from '../lib/use-rolling-range';
import type { Instance, InstanceStatusValue } from '../schema';
import { Button } from '@datum-cloud/datum-ui/button';
import { EmptyContent } from '@datum-cloud/datum-ui/empty-content';
import { formatDistanceToNowStrict } from 'date-fns';
import { TriangleAlertIcon } from 'lucide-react';
import { lazy, Suspense, useMemo, type ReactNode } from 'react';
import { Link, useParams } from 'react-router';

// datum-ui's Activity and Logs explorers are large; load them with their tab.
const WorkloadLogsExplorer = lazy(() =>
  import('../components/workload-logs').then((m) => ({ default: m.WorkloadLogsExplorer }))
);
const ResourceActivity = lazy(() =>
  import('../components/resource-history').then((m) => ({ default: m.ResourceActivity }))
);
const ResourceAuditLogs = lazy(() =>
  import('../components/resource-history').then((m) => ({ default: m.ResourceAuditLogs }))
);

const TABS = ['Overview', 'Activity', 'Audit Logs', 'Logs'] as const;

function instanceBadgeType(instance: Instance): 'success' | 'warning' | 'danger' | 'muted' {
  if (instance.suspended) return 'muted';
  const byStatus: Record<InstanceStatusValue, 'success' | 'warning' | 'danger' | 'muted'> = {
    Available: 'success',
    Pending: 'warning',
    Failed: 'danger',
    Unknown: 'muted',
  };
  return byStatus[instance.status];
}

function InstanceSummary({
  instance,
  workloadName,
  locationLabel,
}: {
  instance: Instance;
  workloadName: string;
  locationLabel: string;
}) {
  return (
    <div className="text-muted-foreground flex flex-wrap items-center gap-x-2 gap-y-1 text-sm">
      <StatusBadge type={instanceBadgeType(instance)}>
        {instance.suspended ? 'Suspended' : instance.status}
      </StatusBadge>
      <span>
        workload{' '}
        <Link to="../.." relative="path">
          {workloadName}
        </Link>
      </span>
      <span aria-hidden>·</span>
      <span title={instance.location}>{locationLabel}</span>
      <span aria-hidden>·</span>
      <span>created {formatDistanceToNowStrict(instance.createdAt, { addSuffix: true })}</span>
    </div>
  );
}

function AttentionCard({ instance }: { instance: Instance }) {
  const items: Array<{ key: string; title: string; detail?: string }> = [];
  if (instance.schedulingGates.length > 0) {
    items.push({
      key: 'gates',
      title: `Gated: ${instance.schedulingGates.join(', ')}`,
    });
  }
  for (const c of instance.conditions.filter((c) => c.status !== 'True')) {
    items.push({
      key: c.type,
      title: `${c.type}: ${c.reason ?? c.status}`,
      detail: c.message,
    });
  }
  if (items.length === 0) return null;

  return (
    <SectionCard
      title={
        <>
          <TriangleAlertIcon className="text-destructive size-4 stroke-2" />
          Needs attention <TitleCount count={items.length} />
        </>
      }
      contentClassName="px-0 pb-1"
      testId="instance-attention">
      <ul className="divide-border divide-y">
        {items.map((item) => (
          <li key={item.key} className="flex flex-col gap-0.5 px-4 py-3">
            <span className="text-sm font-medium">{item.title}</span>
            {item.detail ? (
              <p className="text-muted-foreground text-sm whitespace-normal">{item.detail}</p>
            ) : null}
          </li>
        ))}
      </ul>
    </SectionCard>
  );
}

function DetailsCard({
  instance,
  workloadName,
  locationLabel,
}: {
  instance: Instance;
  workloadName: string;
  locationLabel: string;
}) {
  const resources = [
    instance.cpu && `${instance.cpu} CPU`,
    instance.memory && `${instance.memory} memory`,
  ]
    .filter(Boolean)
    .join(' · ');

  return (
    <SectionCard title="Details" testId="instance-details">
      <DetailList
        labelWidth="7rem"
        items={[
          { label: 'Name', content: <CopyableMono value={instance.name} /> },
          {
            label: 'Workload',
            content: <CopyableMono value={workloadName} />,
          },
          { label: 'Placement', content: instance.placement ?? '—' },
          {
            label: 'Location',
            content: <span title={instance.location}>{locationLabel}</span>,
          },
          { label: 'Instance type', content: instance.instanceType ?? '—' },
          {
            label: 'Resources',
            content: resources || '—',
            hidden: !resources,
          },
          {
            label: 'Image',
            content: instance.image ? <CopyableMono value={instance.image} /> : '—',
          },
          {
            label: 'Created',
            content: (
              <span title={instance.createdAt.toISOString()}>
                {formatDistanceToNowStrict(instance.createdAt, {
                  addSuffix: true,
                })}
              </span>
            ),
          },
        ]}
      />
    </SectionCard>
  );
}

function NetworkCard({ instance }: { instance: Instance }) {
  return (
    <SectionCard title="Network" testId="instance-network">
      <DetailList
        labelWidth="7rem"
        items={[
          {
            label: 'Internal IP',
            content: instance.internalIP ? <CopyableMono value={instance.internalIP} /> : '—',
          },
          {
            label: 'External IP',
            content: instance.externalIP ? <CopyableMono value={instance.externalIP} /> : '—',
          },
        ]}
      />
    </SectionCard>
  );
}

function OverviewTab({
  instance,
  workloadName,
  projectName,
  locationLabel,
  onOpenLogs,
}: {
  instance: Instance;
  workloadName: string;
  projectName?: string;
  locationLabel: string;
  onOpenLogs: () => void;
}) {
  const timeRange = useRollingLastHour();
  const { identity, isLoading, isDenied } = useInstanceMetricIdentity(projectName, instance);
  const cpuQuery = projectName && identity ? cpuUsageQuery(projectName, identity) : undefined;
  const memoryQuery = projectName && identity ? memoryUsageQuery(projectName, identity) : undefined;

  return (
    <div className="flex flex-col gap-4">
      <AttentionCard instance={instance} />
      <div className="grid grid-cols-1 gap-4 lg:grid-cols-3">
        <div className="flex min-w-0 flex-col gap-4 lg:col-span-2">
          <div className="grid grid-cols-2 gap-3">
            <SparklineStatCard
              title="CPU (cores)"
              query={cpuQuery}
              format="number"
              timeRange={timeRange}
              rangeLabel="Last 1h"
              pending={isLoading}
              denied={isDenied}
              unavailable={!isLoading && !isDenied && !cpuQuery}
              unavailableLabel="No data"
            />
            <SparklineStatCard
              title="Memory"
              query={memoryQuery}
              format="bytes"
              color="var(--color-chart-1)"
              timeRange={timeRange}
              rangeLabel="Last 1h"
              pending={isLoading}
              denied={isDenied}
              unavailable={!isLoading && !isDenied && !memoryQuery}
              unavailableLabel="No data"
            />
          </div>
          {instance.statusMessage ? (
            <SectionCard
              title={`Status${instance.statusReason ? ` · ${instance.statusReason}` : ''}`}
              action={
                <Button type="secondary" theme="link" size="link" onClick={onOpenLogs}>
                  View logs
                </Button>
              }>
              <p className="text-sm whitespace-normal">{instance.statusMessage}</p>
            </SectionCard>
          ) : null}
          <SectionCard title="Conditions" testId="instance-conditions">
            <ConditionsTable conditions={instance.conditions} />
          </SectionCard>
        </div>
        <div className="flex min-w-0 flex-col gap-4">
          <DetailsCard
            instance={instance}
            workloadName={workloadName}
            locationLabel={locationLabel}
          />
          <NetworkCard instance={instance} />
        </div>
      </div>
    </div>
  );
}

export default function InstanceDetail({ currentUser: hostCurrentUser }: HostPageProps) {
  const currentUser = useHostCurrentUser(hostCurrentUser);
  const { projectName, workloadName, instanceName } = useParams<{
    projectName: string;
    workloadName: string;
    instanceName: string;
  }>();
  const [tab, setTab] = useTabParam(TABS);
  const {
    data: instances,
    isLoading,
    error,
    refetch,
  } = useWorkloadInstances(projectName, workloadName);
  const instance = useMemo(
    () => instances?.find((i) => i.name === instanceName),
    [instances, instanceName]
  );
  const instanceNames = useMemo(() => (instance ? [instance.name] : []), [instance]);
  const locationIndex = useLocationIndex(projectName);
  const locationLabel = instance ? formatLocationName(instance.location, locationIndex) : '';
  const subject = useMemo(
    () => ({ type: 'instance' as const, name: instanceName ?? '' }),
    [instanceName]
  );

  return (
    <div
      // flex-1: a growing flex column, so the Audit Logs tab's page-fill
      // element (a direct child) can take the rest of the page's height.
      className="flex min-w-0 flex-1 flex-col"
      // Size from the host's column, not from content: without inline-size
      // containment a long instance name or table row widens the whole
      // host page instead of scrolling inside its own card.
      style={{ containerType: 'inline-size' }}
      data-testid="provider-plugin-instance-detail">
      <div className="px-4 pt-4">
        <PageHeader
          title={instanceName ?? 'Instance'}
          description={`Instance: ${instanceName ?? ''}`}
          meta={
            instance && workloadName ? (
              <InstanceSummary
                instance={instance}
                workloadName={workloadName}
                locationLabel={locationLabel}
              />
            ) : undefined
          }
        />
      </div>

      {isLoading && (
        <div className="p-4">
          <LoadingSkeleton />
        </div>
      )}

      {!isLoading && error && (
        <div className="p-4">
          <ErrorOrRestrictedState
            error={error}
            restrictedMessage="You don't have permission to view this instance."
            onRetry={() => void refetch()}
          />
        </div>
      )}

      {!isLoading && !error && projectName && workloadName && instanceName && (
        <>
          <TabStrip tabs={TABS} value={tab} onChange={setTab} label="Instance" />
          <Suspense
            fallback={
              <TabBody>
                <LoadingSkeleton />
              </TabBody>
            }>
            {tab === 'Overview' && (
              <TabBody>
                {instance ? (
                  <OverviewTab
                    instance={instance}
                    workloadName={workloadName}
                    projectName={projectName}
                    locationLabel={locationLabel}
                    onOpenLogs={() => setTab('Logs')}
                  />
                ) : (
                  // A replaced or deleted instance still has its history in the other tabs.
                  <EmptyContent
                    title="instance not found"
                    subtitle={`${workloadName} has no instance named ${instanceName}. It may have been replaced; its Activity and Audit Logs tabs still show its history.`}
                    size="sm"
                    variant="dashed"
                  />
                )}
              </TabBody>
            )}
            {tab === 'Activity' && (
              <ResourceActivity
                projectName={projectName}
                subject={subject}
                workloadName={workloadName}
                currentUser={currentUser}
              />
            )}
            {tab === 'Audit Logs' && (
              <ResourceAuditLogs
                projectName={projectName}
                subject={subject}
                workloadName={workloadName}
              />
            )}
            {tab === 'Logs' && (
              <TabBody>
                <WorkloadLogsExplorer projectName={projectName} instanceNames={instanceNames} />
              </TabBody>
            )}
          </Suspense>
        </>
      )}
    </div>
  );
}

/** A tab's content, inset like the header above it. */
function TabBody({ children }: { children: ReactNode }) {
  return <div className="px-4 pb-4">{children}</div>;
}
