/**
 * Clients and resource filters for the Activity and Audit Logs tabs,
 * built on datum-ui's `/activity` and `/logs` features and pointed at
 * staff-portal's same-origin `/api/internal` proxy.
 *
 * With a project scope datum-ui appends
 * `/apis/resourcemanager.miloapis.com/v1alpha1/projects/<project>/control-plane`
 * to `baseUrl` (its `activityScopePath`), the same path `./api.ts` reads
 * workloads from, so these run under the viewing staff member's session too.
 */
import {
  createActivityHttpClient,
  type ActivityFetch,
  type ActivityResourceFilter,
} from '@datum-cloud/datum-ui/activity';
import { createAuditLogsHttpClient, type SourceLinkResolver } from '@datum-cloud/datum-ui/logs';

/** staff-portal's same-origin API proxy, which adds the session's token. */
const PROXY_BASE_URL = '/api/internal';

const COMPUTE_API_GROUP = 'compute.datumapis.com';

interface ProxyEnvelope {
  code?: unknown;
  data?: unknown;
  error?: unknown;
}

function isEnvelope(body: unknown): body is ProxyEnvelope {
  return (
    !!body && typeof body === 'object' && 'code' in body && ('data' in body || 'error' in body)
  );
}

function isWatchUrl(input: string): boolean {
  const watch = new URL(input, 'http://proxy.invalid').searchParams.get('watch');
  return watch !== null && watch !== 'false' && watch !== '0';
}

/**
 * `fetch` for datum-ui's clients through `/api/internal`. Copied from
 * staff-portal's `app/features/activity/datum-ui/adapters.ts` (a plugin
 * can't import host modules).
 *
 * The proxy wraps buffered JSON replies as `{ requestId, code, data, path }`
 * and errors as `{ ..., error }`. This hands datum-ui the API's own body:
 * `data` on success, and `{ message }` on failure so its error carries the
 * proxy's message.
 *
 * An open watch passes through untouched: the proxy doesn't wrap it, and its
 * body never ends, so it must not be read here. (Kubernetes may label it
 * plain `application/json`, so it's recognised by the request, not the
 * reply.)
 */
export const unwrapProxyFetch: ActivityFetch = async (input, init) => {
  const res = await fetch(input, init);
  if (res.ok && isWatchUrl(input)) return res;
  if (!res.headers.get('content-type')?.includes('application/json')) return res;

  let body: unknown;
  try {
    body = await res.clone().json();
  } catch {
    return res;
  }
  if (!isEnvelope(body)) return res;

  const unwrapped = res.ok
    ? body.data
    : { message: typeof body.error === 'string' ? body.error : undefined };
  const headers = new Headers(res.headers);
  headers.delete('content-length');
  return new Response(JSON.stringify(unwrapped), {
    status: res.status,
    statusText: res.statusText,
    headers,
  });
};

const clientOptions = { baseUrl: PROXY_BASE_URL, fetch: unwrapProxyFetch };

export const activityClient = createActivityHttpClient(clientOptions);
export const auditLogsClient = createAuditLogsHttpClient(clientOptions);

/**
 * What one tab is about: a whole workload (its Workload, WorkloadDeployments
 * and Instances, all named `<workload>` or `<workload>-…`) or one instance.
 */
export type ComputeSubject =
  { type: 'workload'; name: string; uid?: string } | { type: 'instance'; name: string };

/**
 * The Activity feed's resource filter.
 *
 * A workload uses its UID with related activities: compute's instance
 * activities link their workload, so `'<uid>' in spec.relatedUIDs` catches
 * them as well as the workload's own changes. Before the UID has loaded, the
 * name prefix covers the same objects.
 *
 * An instance matches by name: its activities come from edge-cluster events
 * whose Instance UID is the edge copy's, not the project control plane's.
 */
export function activityResourceFilter(subject: ComputeSubject): ActivityResourceFilter {
  if (subject.type === 'workload') {
    return subject.uid
      ? { uid: subject.uid, includeRelated: true }
      : { apiGroup: COMPUTE_API_GROUP, name: subject.name, match: 'prefix' };
  }
  return { apiGroup: COMPUTE_API_GROUP, kind: 'Instance', name: subject.name, match: 'exact' };
}

function celString(value: string): string {
  return `'${value.replace(/\\/g, '\\\\').replace(/'/g, "\\'")}'`;
}

/** The Audit Logs explorer's fixed CEL (`extra`), ANDed with every query and facet. */
export function auditLogCel(subject: ComputeSubject): string {
  const group = `objectRef.apiGroup == ${celString(COMPUTE_API_GROUP)}`;
  if (subject.type === 'instance') {
    return `${group} && objectRef.resource == 'instances' && objectRef.name == ${celString(subject.name)}`;
  }
  return `${group} && (objectRef.name == ${celString(subject.name)} || objectRef.name.startsWith(${celString(`${subject.name}-`)}))`;
}

interface ProjectLinkContext {
  projectName: string;
  /** This plugin's registered slug, from the mount's `:slug` param. */
  pluginSlug?: string;
  /** The workload being viewed: its instances link to their pages. */
  workloadName?: string;
}

/**
 * Where a resource mentioned in a row links, inside staff-portal: compute
 * Workloads (and the viewed workload's Instances) open this plugin's pages,
 * load balancers their native page, and iam Users their customer page.
 */
export function resolveProjectResourceHref(
  ref: { apiGroup?: string; kind?: string; name?: string },
  { projectName, pluginSlug, workloadName }: ProjectLinkContext
): string | null {
  const { apiGroup, kind, name } = ref;
  if (!kind || !name) return null;
  if (kind === 'User' && apiGroup === 'iam.miloapis.com')
    return `/customers/users/${encodeURIComponent(name)}`;
  const project = `/customers/projects/${encodeURIComponent(projectName)}`;
  if (kind === 'HTTPProxy' && apiGroup === 'networking.datumapis.com')
    return `${project}/albs/${encodeURIComponent(name)}`;
  if (apiGroup !== COMPUTE_API_GROUP || !pluginSlug) return null;
  const plugin = `${project}/plugins/${encodeURIComponent(pluginSlug)}`;
  if (kind === 'Workload') return `${plugin}/${encodeURIComponent(name)}`;
  if (kind === 'Instance' && workloadName && name.startsWith(`${workloadName}-`))
    return `${plugin}/${encodeURIComponent(workloadName)}/instances/${encodeURIComponent(name)}`;
  return null;
}

/** Audit events name a resource by its plural; these are the ones that link. */
const KIND_BY_RESOURCE: Record<string, string> = {
  workloads: 'Workload',
  instances: 'Instance',
  httpproxies: 'HTTPProxy',
  users: 'User',
};

/** {@link resolveProjectResourceHref} for the Audit Logs explorer. */
export function sourceLinkResolver(context: ProjectLinkContext): SourceLinkResolver {
  return (ref) => {
    const apiGroup =
      ref.apiGroup ?? (ref.apiVersion?.includes('/') ? ref.apiVersion.split('/')[0] : '');
    const kind = ref.kind ?? (ref.subresource ? undefined : KIND_BY_RESOURCE[ref.resource ?? '']);
    return resolveProjectResourceHref({ apiGroup, kind, name: ref.name }, context);
  };
}
