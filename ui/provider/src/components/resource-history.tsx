/**
 * The Activity and Audit Logs tabs of the workload and instance pages:
 * datum-ui's Activity feed and AuditLogs explorer, set up as staff-portal's
 * own project pages set them up (`app/features/activity/datum-ui/`), each
 * limited to one workload or instance (see `../lib/activity-sources.ts` for
 * the filters).
 *
 * Each keeps its view in the URL under its own prefix, so the two don't read
 * each other's filters and a shared link reopens the same view.
 *
 * There's no Events tab: compute's objects have no Kubernetes events at
 * project scope, so one would always be empty.
 */
import {
  activityClient,
  activityResourceFilter,
  auditLogCel,
  auditLogsClient,
  resolveProjectResourceHref,
  sourceLinkResolver,
  type ComputeSubject,
} from '../lib/activity-sources';
import { usePageFill } from '../lib/use-page-fill';
import {
  Activity,
  useActivityUrlState,
  type ActivityCurrentUser,
  type ActivityFilters,
  type ActivityLinkResolver,
  type ActivityScope,
  type SetActivitySearchParams,
} from '@datum-cloud/datum-ui/activity';
import {
  AuditLogs,
  useAuditLogsUrlState,
  type SetLogsSearchParams,
} from '@datum-cloud/datum-ui/logs';
import { useCallback, useMemo, type ReactNode } from 'react';
import { Link, useParams, useSearchParams } from 'react-router';

/** People and system activity alike: staff look at both. */
const DEFAULT_FILTERS: ActivityFilters = {};
const FILL_EXPLORER = { layout: 'fill' } as const;

export interface ResourceHistoryProps {
  projectName: string;
  subject: ComputeSubject;
  /** The workload the subject belongs to, so its instances link to their pages. */
  workloadName: string;
}

/** Search params written through the router, replacing the entry without scrolling. */
function useRouterSearchParams() {
  const [searchParams, setRouterSearchParams] = useSearchParams();
  const setSearchParams = useCallback<SetLogsSearchParams & SetActivitySearchParams>(
    (update, options) =>
      setRouterSearchParams(update, {
        replace: options?.replace ?? true,
        preventScrollReset: true,
      }),
    [setRouterSearchParams]
  );
  return { searchParams, setSearchParams };
}

function useLinkContext(projectName: string, workloadName: string) {
  const { slug } = useParams<{ slug: string }>();
  return useMemo(
    () => ({ projectName, pluginSlug: slug, workloadName }),
    [projectName, slug, workloadName]
  );
}

function useProjectScope(projectName: string): ActivityScope {
  return useMemo(() => ({ type: 'project', projectId: projectName }), [projectName]);
}

/**
 * The subject's activity feed, as on staff-portal's project Activity page.
 * `currentUser` is the host's signed-in staff member (absent on hosts that
 * don't pass it yet): their own changes read "You".
 */
export function ResourceActivity({
  projectName,
  subject,
  workloadName,
  currentUser,
}: ResourceHistoryProps & { currentUser?: ActivityCurrentUser }) {
  const scope = useProjectScope(projectName);
  const linkContext = useLinkContext(projectName, workloadName);
  const resource = useMemo(() => activityResourceFilter(subject), [subject]);
  const resolveLink = useCallback<ActivityLinkResolver>(
    ({ resource: ref }) => {
      const href = resolveProjectResourceHref(ref, linkContext);
      return href ? { href } : null;
    },
    [linkContext]
  );
  const view = useActivityUrlState({
    ...useRouterSearchParams(),
    defaultFilters: DEFAULT_FILTERS,
    prefix: 'activity.',
  });

  return (
    <div className="px-4 pb-4">
      <Activity.Root
        client={activityClient}
        scope={scope}
        resolveLink={resolveLink}
        linkComponent={Link}
        resource={resource}
        currentUser={currentUser}
        defaultFilters={DEFAULT_FILTERS}
        defaultLive
        showSystemDetails
        className="[--activity-surface:var(--card)]"
        {...view}>
        <div className="flex w-full flex-col gap-1" data-slot="activity-explorer">
          <Activity.Toolbar displayOptions={false} liveToggle />
          <Activity.Feed detail="inline" />
        </div>
      </Activity.Root>
    </div>
  );
}

/**
 * Fills the rest of the page flush to the content edges, like staff-portal's
 * `PageFill`, with the explorer's sidebar and table scrolling inside. It
 * must be a direct child of the page's root, itself a growing flex column
 * (see `../lib/use-page-fill.ts`).
 */
function PageFill({ children }: { children: ReactNode }) {
  const { ref, props } = usePageFill<HTMLDivElement>();
  return (
    <div ref={ref} className="flex flex-1 flex-col border-t" {...props}>
      {children}
    </div>
  );
}

/** Audit events for the subject's compute objects, with the free-form CEL filter. */
export function ResourceAuditLogs({ projectName, subject, workloadName }: ResourceHistoryProps) {
  const scope = useProjectScope(projectName);
  const linkContext = useLinkContext(projectName, workloadName);
  const resolveLink = useMemo(() => sourceLinkResolver(linkContext), [linkContext]);
  const extra = useMemo(() => auditLogCel(subject), [subject]);
  // Audit logs can't be watched, so the live state isn't passed on.
  const {
    cel,
    onCelChange,
    live: _live,
    onLiveChange: _onLiveChange,
    ...view
  } = useAuditLogsUrlState({ ...useRouterSearchParams(), prefix: 'audit.' });

  return (
    <PageFill>
      <AuditLogs.Explorer
        client={auditLogsClient}
        scope={scope}
        extra={extra}
        resolveLink={resolveLink}
        linkComponent={Link}
        rawObject
        celFilter
        cel={cel}
        onCelChange={onCelChange}
        explorer={FILL_EXPLORER}
        className="min-h-0 flex-1"
        {...view}
      />
    </PageFill>
  );
}
