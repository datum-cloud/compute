/**
 * Activity for one workload or instance, with datum-ui's Activity components
 * composed as cloud-portal composes them (`PortalActivityExplorer` on detail
 * pages' Activity tabs, `PortalActivityPanel` on overviews), so the plugin's
 * activity looks like the portal's own. datum-ui is pinned to the version
 * cloud-portal ships: the host compiles datum-ui's Tailwind classes, so a
 * different version could use classes the host never built.
 *
 * Both read the host's signed-in user from `useCurrentUser()` (set by the
 * exposed page), so the viewer's own changes read "You".
 */
import { activityClient, useProjectActivityScope } from '../lib/activity';
import { useCurrentUser } from '../lib/current-user';
import {
  Activity,
  useActivityUrlState,
  type ActivityFilters,
  type ActivityLinkResolver,
  type ActivityResourceFilter,
  type SetActivitySearchParams,
} from '@datum-cloud/datum-ui/activity';
import { useCallback, type CSSProperties, type ReactNode } from 'react';
import { Link, useNavigate, useSearchParams } from 'react-router';

/**
 * People and automation alike: most of a workload's activity is its
 * instances starting, stopping and failing, which is system activity.
 */
const ALL_SOURCES: ActivityFilters = {};

/**
 * Sticky day headers paint this. Set as an inline custom property, which the
 * feed inherits, rather than an arbitrary-value class the host may not have.
 */
const SURFACE = { '--activity-surface': 'var(--card)' } as CSSProperties;

interface ResourceActivityProps {
  projectId?: string;
  resource: ActivityResourceFilter;
  resolveLink: ActivityLinkResolver;
}

/**
 * An Activity tab: the toolbar, then the feed in the page's flow with details
 * opening in place. Filters, search, time range and the open activity live in
 * the URL, so the Overview can link straight to one activity.
 */
export function ResourceActivityExplorer({ projectId, resource, resolveLink }: ResourceActivityProps) {
  const scope = useProjectActivityScope(projectId);
  const [searchParams, setRouterSearchParams] = useSearchParams();
  const setSearchParams = useCallback<SetActivitySearchParams>(
    (update, options) =>
      setRouterSearchParams(update, { replace: options?.replace ?? true, preventScrollReset: true }),
    [setRouterSearchParams]
  );
  const view = useActivityUrlState({ searchParams, setSearchParams, defaultFilters: ALL_SOURCES });
  const currentUser = useCurrentUser();

  if (!scope) return null;
  return (
    <div style={SURFACE} data-testid="compute-plugin-activity">
      <Activity.Root
        client={activityClient}
        scope={scope}
        resource={resource}
        resolveLink={resolveLink}
        linkComponent={Link}
        currentUser={currentUser}
        defaultFilters={ALL_SOURCES}
        defaultLive
        {...view}>
        <div className="flex w-full flex-col gap-1">
          {/* The display options only hold "Show system activity", shown by default here. */}
          <Activity.Toolbar displayOptions={false} />
          <Activity.Feed detail="inline" />
        </div>
      </Activity.Root>
    </div>
  );
}

/**
 * The latest few changes for an Overview: compact rows grouped by day, live,
 * with no filter controls. A row opens on the Activity tab (`activityHref`),
 * where its details unfold in place.
 */
export function ResourceActivityPanel({
  projectId,
  resource,
  resolveLink,
  activityHref,
  limit = 6,
  emptyState,
  'aria-label': ariaLabel,
}: ResourceActivityProps & {
  activityHref: string;
  limit?: number;
  emptyState?: ReactNode;
  'aria-label'?: string;
}) {
  const scope = useProjectActivityScope(projectId);
  const currentUser = useCurrentUser();
  const navigate = useNavigate();
  const open = useCallback(
    (activity: { metadata: { name: string } }) =>
      void navigate(`${activityHref}?activity=${encodeURIComponent(activity.metadata.name)}`),
    [navigate, activityHref]
  );

  if (!scope) return null;
  return (
    <div style={SURFACE} data-testid="compute-plugin-activity">
      <Activity.Root
        client={activityClient}
        scope={scope}
        resource={resource}
        resolveLink={resolveLink}
        linkComponent={Link}
        currentUser={currentUser}
        defaultFilters={ALL_SOURCES}
        // The activity API caps one query at 30 days; reach as far as it allows.
        defaultTimeRange={{ start: 'now-30d' }}
        pageSize={limit}
        defaultLive>
        <Activity.Feed
          density="compact"
          dayHeaders
          limit={limit}
          onItemClick={open}
          aria-label={ariaLabel}
          emptyState={emptyState}
        />
      </Activity.Root>
    </div>
  );
}
