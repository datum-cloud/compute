/**
 * Per-resource activity for workloads and instances, read from the platform
 * activity API through the portal's control-plane proxy and shown with
 * datum-ui's Activity components, as cloud-portal's own activity pages are.
 *
 * A workload's feed is everything that references its UID
 * (`spec.relatedUIDs`): its own records, and its deployments' and
 * instances' events, which link back to the workload. An instance's feed
 * matches it by name, because compute records instance events with the
 * Instance's UID in the edge cluster, not the project's Instance UID the
 * plugin reads.
 */
import {
  createActivityHttpClient,
  type ActivityLinkResolver,
  type ActivityResourceFilter,
  type ActivityScope,
} from '@datum-cloud/datum-ui/activity';
import { useMemo } from 'react';

export const COMPUTE_API_GROUP = 'compute.datumapis.com';

/**
 * Created once: the scope travels with each request, so one client serves
 * every project. `/api/proxy` adds the session's token and streams watches.
 */
export const activityClient = createActivityHttpClient({ baseUrl: '/api/proxy' });

export function useProjectActivityScope(projectId: string | undefined): ActivityScope | undefined {
  return useMemo(() => (projectId ? { type: 'project', projectId } : undefined), [projectId]);
}

/**
 * The workload's own records plus those of its deployments and instances.
 * Without a UID (not expected from the API) it falls back to the names
 * compute gives them, `<workload>-<placement>-<location>[-<n>]`, which also
 * catches other workloads whose names start with this one's.
 */
export function workloadActivityResource(workload: { uid: string; name: string }): ActivityResourceFilter {
  if (workload.uid) return { uid: workload.uid, includeRelated: true };
  return { apiGroup: COMPUTE_API_GROUP, name: workload.name, match: 'prefix' };
}

export function instanceActivityResource(instanceName: string): ActivityResourceFilter {
  return { apiGroup: COMPUTE_API_GROUP, kind: 'Instance', name: instanceName };
}

/**
 * Links compute resources in activity summaries to the plugin's own pages,
 * relative to the workload they belong to. Other kinds render as plain text.
 */
export function computeActivityLinkResolver(workloadName: string, workloadHref: string): ActivityLinkResolver {
  return ({ resource }) => {
    if (resource.apiGroup && resource.apiGroup !== COMPUTE_API_GROUP) return null;
    if (resource.kind === 'Workload' && resource.name === workloadName) return { href: workloadHref };
    if (resource.kind === 'Instance' && resource.name.startsWith(`${workloadName}-`)) {
      return { href: `${workloadHref}/instances/${encodeURIComponent(resource.name)}` };
    }
    return null;
  };
}
