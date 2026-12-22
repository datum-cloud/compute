/**
 * Data-fetching for the compute plugin.
 *
 * Every API call goes through the portal's existing Milo control-plane proxy
 * at `/api/proxy/…` — exactly like `examples/sample-plugin/src/lib/api.ts`'s
 * `fetchDnsZones`. There is no plugin-declared backend proxy, and no
 * generated SDK (PR #1315's `@/modules/control-plane/compute` is
 * portal-internal and unavailable here) — these are plain `fetch()` calls
 * against the compute aggregated apiserver, reached the same way as any other
 * Milo resource.
 *
 * `@tanstack/react-query` is a host-shared singleton (see vite.config.ts), so
 * plugin queries live in the host's cache alongside built-in pages. This
 * plugin must NOT create its own QueryClient.
 *
 * v1 simplifications (accepted, documented in the plugin's README):
 *  - Polling via `refetchInterval` instead of PR #1315's watch-stream hook
 *    (`useResourceWatch`, portal-internal).
 *  - Client-side 403 handling instead of PR #1315's server-loader RBAC gate
 *    (`runDetailLoader`, portal-internal) — see `ApiError` below.
 */
import { workloadSettling } from './workload-settling';
import { toInstance, toInstanceList, toWorkload, toWorkloadList, INSTANCE_LABELS } from '../adapter';
import { anyAlbProvisioning } from './alb-status';
import {
  hostActiveEntitlementsKey,
  hostSaysServiceIsActive,
  hostWorkloadItems,
  isRecent,
} from './host-cache';
import { shareUnchanged } from './share-unchanged';
import type { RawInstance, RawInstanceList, RawWorkload, RawWorkloadList } from '../adapter';
import type { Instance, InstanceCondition, Workload } from '../schema';
import { useEffect } from 'react';
import {
  mutationOptions,
  queryOptions,
  useMutation,
  useQuery,
  useQueryClient,
  type QueryClient,
  type UseMutationResult,
  type UseQueryResult,
} from '@tanstack/react-query';

/**
 * Query keys are NAMESPACED under the canonical plugin id. Plugin queries
 * share the host's single QueryCache (flat global key namespace), so
 * prefixing with the plugin id prevents collisions with host keys or other
 * plugins' keys.
 */
export const PLUGIN_ID = 'workload.compute.datumapis.com';

/** Live-ish polling interval — the v1 substitute for watch-stream updates. */
const REFETCH_INTERVAL_MS = 10_000;
/** While a just-created entitlement activates, which self-service does in moments. */
const ENABLING_REFETCH_INTERVAL_MS = 2_000;
/** While a workload or its load balancer is coming up, so the page catches up as soon as it serves. */
const DEPLOYING_REFETCH_INTERVAL_MS = 3_000;

/**
 * Shared by every polled query. Polling pauses while the tab is hidden, so a
 * returning user sees old data until the next tick; focus refetch closes that
 * gap. It only fires for stale data, and the host's 5-minute default
 * `staleTime` would keep a polled result fresh, so stale time matches the poll.
 */
const POLLED_QUERY = {
  refetchInterval: REFETCH_INTERVAL_MS,
  staleTime: REFETCH_INTERVAL_MS,
  refetchOnWindowFocus: true,
  retry: false, // RBAC/entitlement failures shouldn't retry-storm
  structuralSharing: shareUnchanged,
} as const;

/** Thrown for non-ok proxy responses; carries the HTTP status for 403 handling. */
export class ApiError extends Error {
  status: number;

  constructor(status: number, message: string) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
  }
}

export function getProjectScopedBase(projectId: string): string {
  // Project-scoped control-plane path, forwarded server-side by /api/proxy
  // with the user's token. Mirrors app/resources/base/utils.ts.
  return `/api/proxy/apis/resourcemanager.miloapis.com/v1alpha1/projects/${projectId}/control-plane`;
}

// NOTE: v1alpha, NOT v1alpha1 — verified against api/v1alpha/groupversion_info.go
// in the compute repo.
const WORKLOADS_PATH = '/apis/compute.datumapis.com/v1alpha/namespaces/default/workloads';
const INSTANCES_PATH = '/apis/compute.datumapis.com/v1alpha/namespaces/default/instances';
const WORKLOAD_DEPLOYMENTS_PATH = '/apis/compute.datumapis.com/v1alpha/namespaces/default/workloaddeployments';

async function proxyFetch<T>(projectId: string, path: string): Promise<T> {
  const url = `${getProjectScopedBase(projectId)}${path}`;
  const res = await fetch(url, { headers: { Accept: 'application/json' } });
  if (!res.ok) {
    throw new ApiError(res.status, `Request failed (${res.status}): ${path}`);
  }
  return res.json() as Promise<T>;
}

// ── Workloads ────────────────────────────────────────────────────────────

const WORKLOAD_LIST_LIMIT = 100;

/** The portal's list, to show until the plugin's own read returns. */
function hostWorkloads(client: QueryClient, projectId: string | undefined): Workload[] | undefined {
  const items = hostWorkloadItems(client, projectId) as RawWorkload[] | undefined;
  return items && toWorkloadList(items.slice(0, WORKLOAD_LIST_LIMIT));
}

async function fetchWorkloads(projectId: string): Promise<Workload[]> {
  const body = await proxyFetch<RawWorkloadList>(
    projectId,
    `${WORKLOADS_PATH}?limit=${WORKLOAD_LIST_LIMIT}`
  );
  return toWorkloadList(body.items ?? []);
}

async function fetchWorkload(projectId: string, name: string): Promise<Workload> {
  const raw = await proxyFetch<RawWorkload>(projectId, `${WORKLOADS_PATH}/${name}`);
  return toWorkload(raw);
}

export function workloadsQueryOptions(
  projectId: string | undefined,
  enabled = true,
  client?: QueryClient
) {
  return queryOptions<Workload[], ApiError>({
    queryKey: [PLUGIN_ID, 'workloads', projectId],
    enabled: !!projectId && enabled,
    queryFn: () => fetchWorkloads(projectId as string),
    placeholderData: client && (() => hostWorkloads(client, projectId)),
    ...POLLED_QUERY,
    refetchInterval: (query) =>
      query.state.data?.some((w) => w.health === 'Deploying' && !w.deleting)
        ? DEPLOYING_REFETCH_INTERVAL_MS
        : REFETCH_INTERVAL_MS,
  });
}

export function useWorkloads(
  projectId: string | undefined,
  enabled = true
): UseQueryResult<Workload[], ApiError> {
  const client = useQueryClient();
  return useQuery(workloadsQueryOptions(projectId, enabled, client));
}

/** The item called `name` in any recent list cached under `listKey`, for a page to open with. */
function fromCachedList<T extends { name: string }>(
  client: QueryClient,
  listKey: readonly unknown[],
  name: string | undefined
): T | undefined {
  for (const { state } of client.getQueryCache().findAll({ queryKey: listKey })) {
    if (!isRecent(state) || !Array.isArray(state.data)) continue;
    const item = (state.data as T[]).find((candidate) => candidate.name === name);
    if (item) return item;
  }
  return undefined;
}

// ── Compute service entitlement ─────────────────────────────────────────
//
// Mirrors the service catalog's activation gate (pkg/activation): a project
// must have an Active `ServiceEntitlement` named "compute" before the Compute API is usable. The
// entitlement is a cluster-scoped resource in the project's own control
// plane (services.miloapis.com/v1alpha1), fetched/created through the same
// proxy as everything else above.
//
// Compute is self-service, so the catalog activates a new entitlement
// straight away. `useComputeEnablement` creates it on first visit, the same
// way `datumctl compute deploy` does on first use, so there is no enable step.

const SERVICE_ENTITLEMENTS_PATH = '/apis/services.miloapis.com/v1alpha1/serviceentitlements';

/** metadata.name of the compute ServiceEntitlement — one per project, named after the service. */
const COMPUTE_SERVICE_NAME = 'compute';
/** The names the portal may list an Active compute service under. */
const COMPUTE_SERVICE_NAMES = [COMPUTE_SERVICE_NAME, 'compute.datumapis.com'];

export type EntitlementPhase = 'PendingApproval' | 'Active' | 'Rejected';

const ENTITLEMENT_PHASES: readonly EntitlementPhase[] = ['PendingApproval', 'Active', 'Rejected'];

function isEntitlementPhase(value: unknown): value is EntitlementPhase {
  return typeof value === 'string' && (ENTITLEMENT_PHASES as readonly string[]).includes(value);
}

interface RawServiceEntitlement {
  status?: {
    phase?: string;
  };
}

export interface ComputeEntitlement {
  /** `null` means no ServiceEntitlement has been requested for this project yet. */
  phase: EntitlementPhase | null;
}

async function fetchComputeEntitlement(projectId: string): Promise<ComputeEntitlement> {
  const url = `${getProjectScopedBase(projectId)}${SERVICE_ENTITLEMENTS_PATH}/${COMPUTE_SERVICE_NAME}`;
  const res = await fetch(url, { headers: { Accept: 'application/json' } });
  if (res.status === 404) {
    return { phase: null };
  }
  if (!res.ok) {
    throw new ApiError(res.status, `Request failed (${res.status}): ${SERVICE_ENTITLEMENTS_PATH}`);
  }
  const body = (await res.json()) as RawServiceEntitlement;
  const rawPhase = body.status?.phase;
  // The entitlement exists — a missing or unrecognized phase (a just-created
  // object has no status yet; an unrecognized one means a phase this UI
  // doesn't know about) is treated as PendingApproval rather than passed
  // through raw, so an unknown value can never be mistaken for "not
  // requested" and re-trigger a request.
  return { phase: isEntitlementPhase(rawPhase) ? rawPhase : 'PendingApproval' };
}

export function computeEntitlementQueryOptions(projectId: string | undefined) {
  return queryOptions<ComputeEntitlement, ApiError>({
    queryKey: [PLUGIN_ID, 'compute-entitlement', projectId],
    enabled: !!projectId,
    queryFn: async ({ client, queryKey }) => {
      // Saves a round trip before the first workload request.
      if (hostSaysServiceIsActive(client, projectId, COMPUTE_SERVICE_NAMES)) {
        return { phase: 'Active' };
      }
      const previous = client.getQueryData<ComputeEntitlement>(queryKey);
      const next = await fetchComputeEntitlement(projectId as string);
      // Approval happens elsewhere, so the host's cached gate is still the
      // pre-approval one; refresh it so the Compute nav item unlocks.
      if (previous && previous.phase !== 'Active' && next.phase === 'Active') {
        void client.invalidateQueries({ queryKey: hostActiveEntitlementsKey(projectId) });
      }
      return next;
    },
    // Wait for activation; an Active entitlement doesn't go back.
    refetchInterval: (query) => {
      const phase = query.state.data?.phase;
      if (phase === 'Active') return false;
      return phase === 'PendingApproval' ? ENABLING_REFETCH_INTERVAL_MS : REFETCH_INTERVAL_MS;
    },
    retry: false,
  });
}

export function useComputeEntitlement(
  projectId: string | undefined
): UseQueryResult<ComputeEntitlement, ApiError> {
  return useQuery(computeEntitlementQueryOptions(projectId));
}

async function requestComputeEntitlement(projectId: string): Promise<void> {
  const url = `${getProjectScopedBase(projectId)}${SERVICE_ENTITLEMENTS_PATH}`;
  const res = await fetch(url, {
    method: 'POST',
    headers: { Accept: 'application/json', 'Content-Type': 'application/json' },
    body: JSON.stringify({
      apiVersion: 'services.miloapis.com/v1alpha1',
      kind: 'ServiceEntitlement',
      metadata: { name: COMPUTE_SERVICE_NAME },
      spec: { serviceRef: { name: COMPUTE_SERVICE_NAME } },
    }),
  });
  // 409 AlreadyExists is a benign race (e.g. a second click) — not a failure.
  if (!res.ok && res.status !== 409) {
    throw new ApiError(res.status, `Request failed (${res.status}): ${SERVICE_ENTITLEMENTS_PATH}`);
  }
}

export function useEnableCompute(
  projectId: string | undefined
): UseMutationResult<void, ApiError, void> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: () => requestComputeEntitlement(projectId as string),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: [PLUGIN_ID, 'compute-entitlement', projectId] });
    },
  });
}

export interface ComputeEnablement {
  /** The entitlement is Active, so the Compute API is usable. */
  enabled: boolean;
  /** Still finding out, or enabling and waiting for it to go Active. */
  isLoading: boolean;
  error: ApiError | null;
  retry: () => void;
}

/**
 * Compute's gate for a page: enables Compute for the project if it isn't yet,
 * and reports loading until the entitlement is Active. A Rejected entitlement
 * shouldn't happen under self-service, but it surfaces as an error rather
 * than an endless skeleton.
 */
export function useComputeEnablement(projectId: string | undefined): ComputeEnablement {
  const entitlement = useComputeEntitlement(projectId);
  const enable = useEnableCompute(projectId);
  const phase = entitlement.data?.phase;
  const { mutate, isIdle } = enable;

  // Once per mount: a failed request waits for `retry` rather than looping.
  useEffect(() => {
    if (projectId && phase === null && isIdle) mutate();
  }, [projectId, phase, isIdle, mutate]);

  const rejected =
    phase === 'Rejected'
      ? new ApiError(0, 'Compute could not be enabled for this project. Contact support.')
      : null;
  const error = entitlement.error ?? enable.error ?? rejected;
  const enabled = phase === 'Active';

  return {
    enabled,
    isLoading: !enabled && !error,
    error,
    retry: () => {
      enable.reset();
      void entitlement.refetch();
    },
  };
}

// ── Demo workload: "Global Mesh" ────────────────────────────────────────
//
// The Workloads page's "Try the Demo!" card creates the same four objects
// this manifest does — one microvm instance in DFW, simulating a
// six-region mesh (DEMO_MODE=simulate), reachable over a public HTTPProxy URL
// so it shows up with live "Requests" metrics like any other published
// workload. No credentials Secret is needed: the microvm image pulls
// anonymously. When the project already has exactly one Network (the one the
// home page asks a new project to create), the demo joins it and skips the
// Network below. Names below are per-deploy
// (`datum-demo-<suffix>` / `datum-demo-net-<suffix>`) rather than fixed, and
// every object carries `app.kubernetes.io/managed-by: compute-portal-demo` —
// see `randomDemoSuffix`/`DEMO_LABELS` below. Verified on staging 2026-09-17
// with an earlier image; the image is now the Datum-owned build that
// datum-labs/compute-network-demo publishes, pinned by its index digest:
//
//   apiVersion: networking.datumapis.com/v1alpha
//   kind: Network
//   metadata: {name: datum-demo-net-<suffix>, namespace: default}
//   spec: {ipFamilies: [IPv6], ipam: {mode: Auto}, mtu: 1440}
//   ---
//   apiVersion: compute.datumapis.com/v1alpha
//   kind: Workload
//   metadata: {name: datum-demo-<suffix>, namespace: default}
//   spec:
//     placements:
//     - name: dfw
//       locationSelector: {matchLabels: {topology.datum.net/city-code: DFW}}
//       scaleSettings: {minReplicas: 1}
//     template:
//       spec:
//         networkInterfaces:
//         - {name: eth0, ipFamilies: [IPv6], network: {name: datum-demo-net-<suffix>}}
//         runtime:
//           class: microvm
//           resources: {instanceType: datumcloud-d1-standard-2}
//           sandbox:
//             containers:
//             - name: mesh
//               image: ghcr.io/datum-labs/compute-network-demo-microvm@sha256:09ee77e7b627febc7c4c26388dcb9599beb18b9505235d99c6557b9e2ac3b9a0
//               ports: [{name: http, port: 8080, protocol: TCP}]
//               env: [{name: DEMO_MODE, value: simulate}]
//               securityContext:
//                 capabilities: {drop: [ALL]}
//   ---
//   apiVersion: networking.datumapis.com/v1alpha
//   kind: NetworkService
//   metadata: {name: datum-demo-<suffix>, namespace: default}
//   spec:
//     networkInterfaces:
//       selector: {matchLabels: {compute.datumapis.com/workload-name: datum-demo-<suffix>}}
//     ports: [{name: http, port: 8080, protocol: TCP}]
//     trafficDistribution: {strategy: Nearest}
//   ---
//   apiVersion: networking.datumapis.com/v1alpha
//   kind: HTTPProxy
//   metadata: {name: datum-demo-<suffix>, namespace: default}
//   spec:
//     rules:
//     - backends: [{networkService: {name: datum-demo-<suffix>, port: http}, weight: 1}]
//       matches: [{path: {type: PathPrefix, value: /}}]

const NETWORKS_PATH = '/apis/networking.datumapis.com/v1alpha/namespaces/default/networks';

/** Marks every object this flow creates as demo-origin — e.g. `kubectl get workloads -l app.kubernetes.io/managed-by=compute-portal-demo` to find/clean them up. */
const DEMO_LABELS = { 'app.kubernetes.io/managed-by': 'compute-portal-demo' };

/** Short random suffix so each deploy gets its own Network/Workload/NetworkService/HTTPProxy
 * names — `datumctl compute destroy workload` only removes the Workload, not the networking
 * objects alongside it, so a fixed name would 409 on the next deploy against whatever it left behind. */
function randomDemoSuffix(): string {
  if (typeof crypto !== 'undefined' && 'randomUUID' in crypto) {
    return crypto.randomUUID().replace(/-/g, '').slice(0, 8);
  }
  return Math.random().toString(36).slice(2, 10);
}

function demoNetworkPayload(networkName: string) {
  return {
    apiVersion: 'networking.datumapis.com/v1alpha',
    kind: 'Network',
    metadata: { name: networkName, namespace: 'default', labels: DEMO_LABELS },
    spec: {
      ipFamilies: ['IPv6'],
      ipam: { mode: 'Auto' },
      mtu: 1440,
    },
  };
}

function demoWorkloadPayload(workloadName: string, networkName: string) {
  return {
    apiVersion: 'compute.datumapis.com/v1alpha',
    kind: 'Workload',
    metadata: { name: workloadName, namespace: 'default', labels: DEMO_LABELS },
    spec: {
      placements: [
        {
          name: 'dfw',
          locationSelector: { matchLabels: { 'topology.datum.net/city-code': 'DFW' } },
          scaleSettings: { minReplicas: 1 },
        },
      ],
      template: {
        spec: {
          networkInterfaces: [
            { name: 'eth0', ipFamilies: ['IPv6'], network: { name: networkName } },
          ],
          runtime: {
            class: 'microvm',
            resources: { instanceType: 'datumcloud-d1-standard-2' },
            sandbox: {
              containers: [
                {
                  name: 'mesh',
                  image:
                    'ghcr.io/datum-labs/compute-network-demo-microvm@sha256:09ee77e7b627febc7c4c26388dcb9599beb18b9505235d99c6557b9e2ac3b9a0',
                  ports: [{ name: 'http', port: 8080, protocol: 'TCP' }],
                  env: [{ name: 'DEMO_MODE', value: 'simulate' }],
                  securityContext: {
                    capabilities: { drop: ['ALL'] },
                  },
                },
              ],
            },
          },
        },
      },
    },
  };
}

function demoNetworkServicePayload(name: string, workloadName: string) {
  return {
    apiVersion: 'networking.datumapis.com/v1alpha',
    kind: 'NetworkService',
    metadata: { name, namespace: 'default', labels: DEMO_LABELS },
    spec: {
      networkInterfaces: {
        selector: { matchLabels: { [INSTANCE_LABELS.workloadName]: workloadName } },
      },
      ports: [{ name: 'http', port: 8080, protocol: 'TCP' }],
      trafficDistribution: { strategy: 'Nearest' },
    },
  };
}

function demoHttpProxyPayload(name: string, networkServiceName: string) {
  return {
    apiVersion: 'networking.datumapis.com/v1alpha',
    kind: 'HTTPProxy',
    metadata: { name, namespace: 'default', labels: DEMO_LABELS },
    spec: {
      rules: [
        {
          backends: [{ networkService: { name: networkServiceName, port: 'http' }, weight: 1 }],
          matches: [{ path: { type: 'PathPrefix', value: '/' } }],
        },
      ],
    },
  };
}

/** POSTs one object of the demo manifest, treating 409 AlreadyExists as success (a repeat click racing itself). */
async function applyDemoResource(projectId: string, path: string, body: unknown): Promise<void> {
  const url = `${getProjectScopedBase(projectId)}${path}`;
  const res = await fetch(url, {
    method: 'POST',
    headers: { Accept: 'application/json', 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  });
  if (!res.ok && res.status !== 409) {
    throw new ApiError(res.status, `Request failed (${res.status}): ${path}`);
  }
}

/** The project's network when it has exactly one, which the demo joins instead of making its
 * own. A project the user set up from the home page has one; with none, several, or no read
 * access the demo keeps creating a network of its own. */
async function existingDemoNetwork(projectId: string): Promise<string | undefined> {
  const networks = await listOrUnavailable<{ metadata?: { name?: string } }>(
    projectId,
    NETWORKS_PATH
  ).catch(() => null);
  if (networks?.length !== 1) return undefined;
  return networks[0].metadata?.name || undefined;
}

/** Deploys the Global Mesh demo under a fresh, randomly-suffixed name: the Network (unless
 * the project already has one), then the Workload, then the NetworkService/HTTPProxy that
 * publish it. Returns the Workload's name. */
async function createDemoWorkload(projectId: string): Promise<string> {
  const suffix = randomDemoSuffix();
  const workloadName = `datum-demo-${suffix}`;

  let networkName = await existingDemoNetwork(projectId);
  if (!networkName) {
    networkName = `datum-demo-net-${suffix}`;
    await applyDemoResource(projectId, NETWORKS_PATH, demoNetworkPayload(networkName));
  }
  await applyDemoResource(projectId, WORKLOADS_PATH, demoWorkloadPayload(workloadName, networkName));
  await applyDemoResource(
    projectId,
    NETWORKSERVICES_PATH,
    demoNetworkServicePayload(workloadName, workloadName)
  );
  await applyDemoResource(
    projectId,
    HTTPPROXIES_PATH,
    demoHttpProxyPayload(workloadName, workloadName)
  );

  return workloadName;
}

export function createDemoWorkloadMutationOptions(projectId: string | undefined) {
  return mutationOptions<string, ApiError, void>({
    mutationFn: () => createDemoWorkload(projectId as string),
    onSuccess: (_name, _input, _result, { client }) => {
      void client.invalidateQueries({ queryKey: [PLUGIN_ID, 'workloads', projectId] });
      void client.invalidateQueries({ queryKey: [PLUGIN_ID, 'instances', projectId] });
      void client.invalidateQueries({ queryKey: [PLUGIN_ID, 'published-urls', projectId] });
      invalidateHostCaches(client);
    },
  });
}

export function useCreateDemoWorkload(
  projectId: string | undefined
): UseMutationResult<string, ApiError, void> {
  return useMutation(createDemoWorkloadMutationOptions(projectId));
}

export function workloadQueryOptions(
  projectId: string | undefined,
  name: string | undefined,
  client?: QueryClient
) {
  return queryOptions<Workload, ApiError>({
    queryKey: [PLUGIN_ID, 'workload', projectId, name],
    enabled: !!projectId && !!name,
    queryFn: () => fetchWorkload(projectId as string, name as string),
    placeholderData:
      client &&
      (() =>
        fromCachedList<Workload>(client, [PLUGIN_ID, 'workloads', projectId], name) ??
        hostWorkloads(client, projectId)?.find((workload) => workload.name === name)),
    ...POLLED_QUERY,
    // Fast while deploying, and while instances are still coming up after
    // the workload reports Available (a placement exists seconds before they serve).
    refetchInterval: (query) =>
      query.state.data && workloadSettling(query.state.data) ? DEPLOYING_REFETCH_INTERVAL_MS : REFETCH_INTERVAL_MS,
  });
}

export function useWorkload(
  projectId: string | undefined,
  name: string | undefined
): UseQueryResult<Workload, ApiError> {
  const client = useQueryClient();
  return useQuery(workloadQueryOptions(projectId, name, client));
}

// ── Instances ────────────────────────────────────────────────────────────

/** Builds the labelSelector that scopes instances to a single workload. */
function workloadInstancesSelector(workloadName: string): string {
  return `${INSTANCE_LABELS.workloadName}=${workloadName}`;
}

async function fetchWorkloadInstances(projectId: string, workloadName: string): Promise<Instance[]> {
  const query = new URLSearchParams({ labelSelector: workloadInstancesSelector(workloadName) });
  const body = await proxyFetch<RawInstanceList>(projectId, `${INSTANCES_PATH}?${query.toString()}`);
  return toInstanceList(body.items ?? []);
}

async function fetchInstance(projectId: string, instanceName: string): Promise<Instance> {
  const raw = await proxyFetch<RawInstance>(projectId, `${INSTANCES_PATH}/${instanceName}`);
  return toInstance(raw);
}

/** Every instance in the project. Pages through `continue` so large fleets are not cut off at one page. */
async function fetchInstances(projectId: string): Promise<Instance[]> {
  const items: NonNullable<RawInstanceList['items']> = [];
  let token: string | undefined;
  do {
    const query = new URLSearchParams({ limit: '500' });
    if (token) query.set('continue', token);
    const body = await proxyFetch<RawInstanceList>(projectId, `${INSTANCES_PATH}?${query.toString()}`);
    items.push(...(body.items ?? []));
    token = body.metadata?.continue || undefined;
  } while (token);
  return toInstanceList(items);
}

export function useInstances(
  projectId: string | undefined,
  enabled = true
): UseQueryResult<Instance[], ApiError> {
  return useQuery({
    queryKey: [PLUGIN_ID, 'instances', projectId],
    enabled: !!projectId && enabled,
    queryFn: () => fetchInstances(projectId as string),
    ...POLLED_QUERY,
  });
}

/** `deploying` polls faster while the workload is coming up — see `useWorkload`. */
export function useWorkloadInstances(
  projectId: string | undefined,
  workloadName: string | undefined,
  deploying = false
): UseQueryResult<Instance[], ApiError> {
  return useQuery({
    queryKey: [PLUGIN_ID, 'workload-instances', projectId, workloadName],
    enabled: !!projectId && !!workloadName,
    queryFn: () => fetchWorkloadInstances(projectId as string, workloadName as string),
    ...POLLED_QUERY,
    refetchInterval: deploying ? DEPLOYING_REFETCH_INTERVAL_MS : REFETCH_INTERVAL_MS,
  });
}

export function instanceQueryOptions(
  projectId: string | undefined,
  instanceName: string | undefined,
  client?: QueryClient
) {
  return queryOptions<Instance, ApiError>({
    queryKey: [PLUGIN_ID, 'instance', projectId, instanceName],
    enabled: !!projectId && !!instanceName,
    queryFn: () => fetchInstance(projectId as string, instanceName as string),
    placeholderData:
      client &&
      (() =>
        fromCachedList<Instance>(client, [PLUGIN_ID, 'instances', projectId], instanceName) ??
        fromCachedList<Instance>(client, [PLUGIN_ID, 'workload-instances', projectId], instanceName)),
    ...POLLED_QUERY,
  });
}

export function useInstance(
  projectId: string | undefined,
  instanceName: string | undefined
): UseQueryResult<Instance, ApiError> {
  const client = useQueryClient();
  return useQuery(instanceQueryOptions(projectId, instanceName, client));
}

// ── Workload deployments ─────────────────────────────────────────────────

/** One WorkloadDeployment (a placement in one location), reduced to what explains a stalled deploy. */
export interface WorkloadDeploymentSummary {
  name: string;
  location?: string;
  conditions: InstanceCondition[];
}

interface RawWorkloadDeploymentList {
  items?: Array<{
    metadata?: { name?: string; labels?: Record<string, string> };
    status?: { conditions?: InstanceCondition[] };
  }>;
}

async function fetchWorkloadDeployments(projectId: string, workloadUid: string): Promise<WorkloadDeploymentSummary[]> {
  const query = new URLSearchParams({ labelSelector: `compute.datumapis.com/workload-uid=${workloadUid}` });
  const body = await proxyFetch<RawWorkloadDeploymentList>(projectId, `${WORKLOAD_DEPLOYMENTS_PATH}?${query.toString()}`);
  return (body.items ?? []).map((item) => ({
    name: item.metadata?.name ?? '',
    location: item.metadata?.labels?.['compute.datumapis.com/location'],
    conditions: item.status?.conditions ?? [],
  }));
}

/**
 * A workload's deployments, read only while it is still coming up: some
 * causes of a stalled deploy (a missing Secret, say) are reported only here,
 * not on the Workload or its instances.
 */
export function useWorkloadDeployments(
  projectId: string | undefined,
  workloadUid: string | undefined,
  enabled: boolean
): UseQueryResult<WorkloadDeploymentSummary[], ApiError> {
  return useQuery({
    queryKey: [PLUGIN_ID, 'workload-deployments', projectId, workloadUid],
    enabled: enabled && !!projectId && !!workloadUid,
    queryFn: () => fetchWorkloadDeployments(projectId as string, workloadUid as string),
    ...POLLED_QUERY,
    refetchInterval: DEPLOYING_REFETCH_INTERVAL_MS,
    // A missing permission or an older API just means no extra detail.
    retry: false,
  });
}

// ── Connected ALB (HTTPProxy via NetworkService) ─────────────────────────
//
// A workload is on a public URL when an HTTPProxy (ALB) names a NetworkService
// that selects the workload's interfaces. That covers both `datumctl compute
// url` (labelled pair) and a portal ALB whose backend is the workload's
// NetworkService. ALB logs and Envoy metrics key off the HTTPProxy name.
// 403/404/empty are treated as "not connected" — the Logs tab stays empty
// rather than failing the instance page.

const HTTPPROXIES_PATH = '/apis/networking.datumapis.com/v1alpha/namespaces/default/httpproxies';
const NETWORKSERVICES_PATH =
  '/apis/networking.datumapis.com/v1alpha/namespaces/default/networkservices';

/** A status condition on an HTTPProxy or NetworkService, as served. */
export interface ResourceCondition {
  type: string;
  status: 'True' | 'False' | 'Unknown';
  reason?: string;
  message?: string;
  lastTransitionTime?: string;
}

export interface RawNetworkService {
  metadata?: { name?: string; labels?: Record<string, string> };
  spec?: {
    networkInterfaces?: {
      selector?: { matchLabels?: Record<string, string> };
    };
    /** The ports members answer on; a backend names one of them. */
    ports?: Array<{ name?: string; port?: number; protocol?: string; appProtocol?: string }>;
  };
  status?: { conditions?: ResourceCondition[] };
}

export interface RawHttpProxy {
  metadata?: {
    name?: string;
    creationTimestamp?: string;
    labels?: Record<string, string>;
    annotations?: Record<string, string>;
  };
  spec?: {
    hostnames?: string[];
    rules?: Array<{
      /** Gateway API `HTTPRouteMatch`es; any one matching selects the rule. Unset means `/`. */
      matches?: Array<{
        path?: { type?: string; value?: string };
        headers?: unknown[];
        queryParams?: unknown[];
        method?: string;
      }>;
      backends?: Array<{
        networkService?: { name?: string; port?: string };
        endpoint?: string;
        /** Share of the rule's requests, relative to its other backends. Unset is 1. */
        weight?: number;
      }>;
    }>;
  };
  status?: { canonicalHostname?: string; conditions?: ResourceCondition[] };
}

export interface ConnectedAlb {
  /** HTTPProxy metadata.name — Envoy `gateway_name` and LogQL `route_name`. */
  proxyName: string;
  /** Default hostname (`status.canonicalHostname`, else the first custom hostname). */
  hostname?: string;
  /** User-attached hostnames (`spec.hostnames`), excluding the displayed default. */
  customHostnames: string[];
  /** Portal display name (`app.kubernetes.io/name`, then `kubernetes.io/display-name`). */
  displayName: string;
  createdAt?: Date;
  /** HTTPProxy status conditions (Accepted, Programmed, CertificatesReady, …). */
  conditions: ResourceCondition[];
  /** This workload's NetworkServices the proxy backends to, with their `Ready` condition. */
  services: Array<{ name: string; ready?: ResourceCondition }>;
  /** The proxy's rules that send traffic to this workload, in spec order. */
  routes: AlbRoute[];
}

/** One rule of a load balancer that sends traffic to the workload. */
export interface AlbRoute {
  /** The paths the rule matches, as written: `/`, `/api`. */
  paths: string[];
  /** The rule also matches on headers, query parameters or method. */
  narrowed: boolean;
  /** The workload port the rule sends to, resolved from the service's named port. */
  port?: { name: string; number?: number; appProtocol?: string };
  /** This workload's share of the rule's requests when other backends share it, 0-100. */
  percent?: number;
  /** How many other backends share the rule. */
  sharedWith: number;
}

export interface PublishedUrl {
  /** First connected HTTPProxy — used by instance logs/metrics. */
  proxyName: string;
  hostname?: string;
  displayName: string;
  proxies: ConnectedAlb[];
}

async function listOrUnavailable<T>(projectId: string, path: string): Promise<T[] | null> {
  const url = `${getProjectScopedBase(projectId)}${path}?limit=100`;
  const res = await fetch(url, { headers: { Accept: 'application/json' } });
  if (res.status === 403 || res.status === 404) {
    return null;
  }
  if (!res.ok) {
    throw new ApiError(res.status, `Request failed (${res.status}): ${path}`);
  }
  const body = (await res.json()) as { items?: T[] };
  return body.items ?? [];
}

function proxyNetworkServiceNames(proxy: RawHttpProxy): string[] {
  const names: string[] = [];
  for (const rule of proxy.spec?.rules ?? []) {
    for (const backend of rule.backends ?? []) {
      if (backend.networkService?.name) names.push(backend.networkService.name);
    }
  }
  return names;
}

function proxyHostname(proxy: RawHttpProxy): string | undefined {
  return proxy.status?.canonicalHostname || proxy.spec?.hostnames?.[0];
}

function proxyCustomHostnames(proxy: RawHttpProxy, displayed?: string): string[] {
  const seen = new Set<string>();
  const hosts: string[] = [];
  for (const raw of proxy.spec?.hostnames ?? []) {
    const host = raw.trim();
    if (!host || host === displayed || seen.has(host)) continue;
    seen.add(host);
    hosts.push(host);
  }
  return hosts;
}

function proxyDisplayName(proxy: RawHttpProxy): string {
  const annotations = proxy.metadata?.annotations;
  const chosen = annotations?.['app.kubernetes.io/name']?.trim();
  const display = annotations?.['kubernetes.io/display-name']?.trim();
  return chosen || display || proxy.metadata?.name || '';
}

function workloadNameForService(svc: RawNetworkService): string | undefined {
  return (
    svc.metadata?.labels?.[INSTANCE_LABELS.workloadName] ||
    svc.spec?.networkInterfaces?.selector?.matchLabels?.[INSTANCE_LABELS.workloadName]
  );
}

/** A match's path as a person reads it. A regular expression is marked, since `/a.*` reads as a literal. */
function matchPath(path: { type?: string; value?: string } | undefined): string {
  const value = path?.value || '/';
  return path?.type === 'RegularExpression' ? `~ ${value}` : value;
}

/**
 * The proxy's rules that send traffic to one of `services` (the workload's own
 * NetworkServices), each with the paths it matches, the workload port it sends
 * to and, when the rule splits traffic with other backends, this workload's
 * share. Weights follow the Gateway API: unset is 1.
 */
export function albRoutes(proxy: RawHttpProxy, services: RawNetworkService[]): AlbRoute[] {
  const byName = new Map(services.flatMap((svc) => (svc.metadata?.name ? [[svc.metadata.name, svc] as const] : [])));
  return (proxy.spec?.rules ?? []).flatMap((rule) => {
    const backends = rule.backends ?? [];
    const own = backends.filter((b) => b.networkService?.name && byName.has(b.networkService.name));
    if (own.length === 0) return [];
    const weight = (b: (typeof backends)[number]) => b.weight ?? 1;
    const total = backends.reduce((sum, b) => sum + weight(b), 0);
    const ownWeight = own.reduce((sum, b) => sum + weight(b), 0);
    const matches = rule.matches?.length ? rule.matches : [{}];
    const portName = own[0].networkService?.port;
    const servicePort = portName
      ? byName.get(own[0].networkService!.name!)?.spec?.ports?.find((p) => p.name === portName)
      : undefined;
    const sharedWith = backends.length - own.length;
    return [
      {
        paths: [...new Set(matches.map((m) => matchPath(m.path)))],
        narrowed: matches.some((m) => !!m.method || !!m.headers?.length || !!m.queryParams?.length),
        port: portName
          ? { name: portName, number: servicePort?.port, appProtocol: servicePort?.appProtocol }
          : undefined,
        percent: sharedWith > 0 && total > 0 ? Math.round((ownWeight / total) * 100) : undefined,
        sharedWith,
      },
    ];
  });
}

/** `services` are the workload's own NetworkServices the proxy names as backends. */
function toConnectedAlb(proxy: RawHttpProxy, services: RawNetworkService[] = []): ConnectedAlb | null {
  const proxyName = proxy.metadata?.name ?? '';
  if (!proxyName) return null;
  const hostname = proxyHostname(proxy);
  const created = proxy.metadata?.creationTimestamp;
  return {
    proxyName,
    hostname,
    customHostnames: proxyCustomHostnames(proxy, hostname),
    displayName: proxyDisplayName(proxy),
    createdAt: created ? new Date(created) : undefined,
    conditions: proxy.status?.conditions ?? [],
    services: services.map((svc) => ({
      name: svc.metadata?.name ?? '',
      ready: svc.status?.conditions?.find((c) => c.type === 'Ready'),
    })),
    routes: albRoutes(proxy, services),
  };
}

function publishedFromAlbs(albs: ConnectedAlb[]): PublishedUrl | null {
  if (albs.length === 0) return null;
  return {
    proxyName: albs[0].proxyName,
    hostname: albs[0].hostname,
    displayName: albs[0].displayName,
    proxies: albs,
  };
}

/**
 * Which HTTPProxies reach which workload. Shared by the published-URL lookup
 * and the delete dialog so both agree on what "connected" means: a proxy
 * labelled with the workload's name, or one whose backend names a
 * NetworkService that selects the workload's interfaces.
 */
function indexWorkloadProxies(services: RawNetworkService[], proxies: RawHttpProxy[]) {
  const serviceNamesByWorkload = new Map<string, Set<string>>();
  for (const svc of services) {
    const workload = workloadNameForService(svc);
    const name = svc.metadata?.name;
    if (!workload || !name) continue;
    const set = serviceNamesByWorkload.get(workload) ?? new Set<string>();
    set.add(name);
    serviceNamesByWorkload.set(workload, set);
  }

  const proxiesByWorkload = new Map<string, RawHttpProxy[]>();
  const addProxy = (workload: string, proxy: RawHttpProxy) => {
    const list = proxiesByWorkload.get(workload) ?? [];
    if (!list.some((item) => item.metadata?.name === proxy.metadata?.name)) list.push(proxy);
    proxiesByWorkload.set(workload, list);
  };

  for (const proxy of proxies) {
    if (!proxy.metadata?.name) continue;
    const labelled = proxy.metadata.labels?.[INSTANCE_LABELS.workloadName];
    if (labelled) addProxy(labelled, proxy);
    const nsNames = proxyNetworkServiceNames(proxy);
    for (const [workload, names] of serviceNamesByWorkload) {
      if (nsNames.some((name) => names.has(name))) addProxy(workload, proxy);
    }
  }

  return { serviceNamesByWorkload, proxiesByWorkload };
}

async function fetchPublishedUrls(projectId: string): Promise<Record<string, PublishedUrl>> {
  const [services, proxies] = await Promise.all([
    listOrUnavailable<RawNetworkService>(projectId, NETWORKSERVICES_PATH),
    listOrUnavailable<RawHttpProxy>(projectId, HTTPPROXIES_PATH),
  ]);
  if (services === null || proxies === null) return {};

  const { serviceNamesByWorkload, proxiesByWorkload } = indexWorkloadProxies(services, proxies);
  const servicesByName = new Map(
    services.flatMap((svc) => (svc.metadata?.name ? [[svc.metadata.name, svc] as const] : []))
  );
  const result: Record<string, PublishedUrl> = {};
  for (const [workload, workloadProxies] of proxiesByWorkload) {
    const own = serviceNamesByWorkload.get(workload) ?? new Set<string>();
    const albs = workloadProxies
      .map((proxy) =>
        toConnectedAlb(
          proxy,
          [...new Set(proxyNetworkServiceNames(proxy))]
            .filter((name) => own.has(name))
            .flatMap((name) => servicesByName.get(name) ?? [])
        )
      )
      .filter((alb): alb is ConnectedAlb => !!alb);
    const published = publishedFromAlbs(albs);
    if (published) result[workload] = published;
  }
  return result;
}

export function usePublishedUrls(
  projectId: string | undefined,
  enabled = true
): UseQueryResult<Record<string, PublishedUrl>, ApiError> {
  return useQuery({
    queryKey: [PLUGIN_ID, 'published-urls', projectId],
    enabled: !!projectId && enabled,
    queryFn: () => fetchPublishedUrls(projectId as string),
    ...POLLED_QUERY,
    refetchInterval: (query) =>
      Object.values(query.state.data ?? {}).some((published) => anyAlbProvisioning(published.proxies))
        ? DEPLOYING_REFETCH_INTERVAL_MS
        : REFETCH_INTERVAL_MS,
  });
}

export function usePublishedUrl(
  projectId: string | undefined,
  workloadName: string | undefined
): { data: PublishedUrl | null | undefined; isLoading: boolean } {
  const all = usePublishedUrls(projectId, !!workloadName);
  return {
    data:
      all.data === undefined
        ? undefined
        : workloadName
          ? (all.data[workloadName] ?? null)
          : null,
    isLoading: all.isLoading,
  };
}

// ── Delete workload ──────────────────────────────────────────────────────
//
// Deleting the Workload tears down everything the compute controllers made
// for it (deployments, instances, interface claims, bindings). The ALB
// (HTTPProxy + the NetworkService behind it) and the Network are separate,
// user-created objects that nothing cleans up, so the delete dialog offers
// them as opt-in extras.

export interface RelatedAlb extends ConnectedAlb {
  /** Backend NetworkServices that select this workload — removed with the ALB. */
  serviceNames: string[];
  /** A backend routes to something other than this workload's services. */
  sharedWithOtherWorkloads: boolean;
}

export interface RelatedNetwork {
  name: string;
  /** Other workloads whose template attaches to this network. */
  sharedWith: string[];
}

export interface WorkloadRelatedResources {
  albs: RelatedAlb[];
  networks: RelatedNetwork[];
  /** NetworkService name → every HTTPProxy that backends to it, so a service
   * still used by an ALB the user keeps is not deleted out from under it. */
  serviceProxies: Record<string, string[]>;
  /** What the user may delete of the above; read here so the dialog waits for it. */
  permissions: RelatedDeletePermissions;
}

export interface RelatedDeletePermissions {
  canDeleteAlb: boolean;
  canDeleteNetworkService: boolean;
  canDeleteNetwork: boolean;
}

async function fetchWorkloadRelatedResources(
  projectId: string,
  workload: Workload
): Promise<WorkloadRelatedResources> {
  const [services, proxies, workloads, permissions] = await Promise.all([
    listOrUnavailable<RawNetworkService>(projectId, NETWORKSERVICES_PATH),
    listOrUnavailable<RawHttpProxy>(projectId, HTTPPROXIES_PATH),
    fetchWorkloads(projectId),
    fetchRelatedDeletePermissions(projectId),
  ]);

  const networks = workload.networks.map((name) => ({
    name,
    sharedWith: workloads
      .filter((other) => other.name !== workload.name && other.networks.includes(name))
      .map((other) => other.name),
  }));

  if (services === null || proxies === null) {
    return { albs: [], networks, serviceProxies: {}, permissions };
  }

  const { serviceNamesByWorkload, proxiesByWorkload } = indexWorkloadProxies(services, proxies);
  const ownServices = serviceNamesByWorkload.get(workload.name) ?? new Set<string>();

  const serviceProxies: Record<string, string[]> = {};
  for (const proxy of proxies) {
    const proxyName = proxy.metadata?.name;
    if (!proxyName) continue;
    for (const svc of proxyNetworkServiceNames(proxy)) {
      (serviceProxies[svc] ??= []).push(proxyName);
    }
  }

  const albs: RelatedAlb[] = [];
  for (const proxy of proxiesByWorkload.get(workload.name) ?? []) {
    const alb = toConnectedAlb(proxy);
    if (!alb) continue;
    const backends = proxyNetworkServiceNames(proxy);
    albs.push({
      ...alb,
      serviceNames: backends.filter((name) => ownServices.has(name)),
      sharedWithOtherWorkloads: backends.some((name) => !ownServices.has(name)),
    });
  }

  return { albs, networks, serviceProxies, permissions };
}

export function workloadRelatedQueryOptions(
  projectId: string | undefined,
  workload: Workload | undefined
) {
  return queryOptions<WorkloadRelatedResources, ApiError>({
    queryKey: [PLUGIN_ID, 'workload-related', projectId, workload?.name],
    enabled: !!projectId && !!workload,
    queryFn: () => fetchWorkloadRelatedResources(projectId as string, workload as Workload),
    retry: false,
  });
}

export function useWorkloadRelatedResources(
  projectId: string | undefined,
  workload: Workload | undefined
): UseQueryResult<WorkloadRelatedResources, ApiError> {
  return useQuery(workloadRelatedQueryOptions(projectId, workload));
}

// ── Delete permissions ───────────────────────────────────────────────────
//
// Same answers as the portal's `useResourcePermissions({ scope: 'project' })`
// (app/modules/rbac): a resource-level SelfSubjectAccessReview in the
// project's `default` namespace, failing closed. The host's RBAC hooks aren't
// exposed to plugins, so the SSARs go through the control-plane proxy like
// every other call here. One query per page, not per row.

const SSAR_PATH = '/apis/authorization.k8s.io/v1/selfsubjectaccessreviews';
export const PERMISSION_STALE_MS = 5 * 60_000;

export async function canPerform(
  projectId: string,
  group: string,
  resource: string,
  verb: string
): Promise<boolean> {
  const res = await fetch(`${getProjectScopedBase(projectId)}${SSAR_PATH}`, {
    method: 'POST',
    headers: { Accept: 'application/json', 'Content-Type': 'application/json' },
    body: JSON.stringify({
      apiVersion: 'authorization.k8s.io/v1',
      kind: 'SelfSubjectAccessReview',
      spec: { resourceAttributes: { group, resource, verb, namespace: 'default' } },
    }),
  });
  if (!res.ok) return false;
  const body = (await res.json()) as { status?: { allowed?: boolean; denied?: boolean } };
  return !!body.status?.allowed && !body.status?.denied;
}

async function fetchRelatedDeletePermissions(
  projectId: string
): Promise<RelatedDeletePermissions> {
  const [canDeleteAlb, canDeleteNetworkService, canDeleteNetwork] = await Promise.all([
    canPerform(projectId, 'networking.datumapis.com', 'httpproxies', 'delete'),
    canPerform(projectId, 'networking.datumapis.com', 'networkservices', 'delete'),
    canPerform(projectId, 'networking.datumapis.com', 'networks', 'delete'),
  ]);
  return { canDeleteAlb, canDeleteNetworkService, canDeleteNetwork };
}

export function canDeleteWorkloadQueryOptions(projectId: string | undefined) {
  return queryOptions({
    queryKey: [PLUGIN_ID, 'permissions', projectId],
    enabled: !!projectId,
    queryFn: () => canPerform(projectId as string, 'compute.datumapis.com', 'workloads', 'delete'),
    staleTime: PERMISSION_STALE_MS,
    retry: false,
  });
}

export function useCanDeleteWorkload(projectId: string | undefined): {
  canDeleteWorkload: boolean;
  isLoading: boolean;
} {
  const query = useQuery(canDeleteWorkloadQueryOptions(projectId));
  // Pending (including disabled) reads as loading so nothing flashes in and out.
  return { canDeleteWorkload: query.data ?? false, isLoading: query.isPending };
}

// ── Load balancer backend ────────────────────────────────────────────────

/**
 * A port name a NetworkService (and a load balancer backend naming it) will
 * accept: a DNS label. Mirrors the CLI's `url.PortName`. Undefined when
 * nothing usable is left.
 */
export function servicePortName(name: string): string | undefined {
  const cleaned = name
    .toLowerCase()
    .replace(/[^a-z0-9]/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 63)
    .replace(/-+$/, '');
  return cleaned || undefined;
}

/**
 * The NetworkService that lets a load balancer reach `workload`: the same
 * object `datumctl compute url` makes (named for the workload, labelled with
 * its name and UID, selecting its instances), exposing each named TCP port.
 * Undefined when the workload has no named TCP port to expose.
 */
export function workloadServicePayload(workload: Workload) {
  const seen = new Set<string>();
  const ports = workload.namedPorts.flatMap((p) => {
    const name = servicePortName(p.name);
    if (!name || seen.has(name) || p.protocol.toUpperCase() !== 'TCP') return [];
    seen.add(name);
    return [{ name, port: p.port, protocol: 'TCP' }];
  });
  if (ports.length === 0) return undefined;
  return {
    apiVersion: 'networking.datumapis.com/v1alpha',
    kind: 'NetworkService',
    metadata: {
      name: workload.name,
      namespace: 'default',
      labels: {
        [INSTANCE_LABELS.workloadName]: workload.name,
        'compute.datumapis.com/workload-uid': workload.uid,
      },
      ownerReferences: [
        {
          apiVersion: 'compute.datumapis.com/v1alpha',
          kind: 'Workload',
          name: workload.name,
          uid: workload.uid,
          controller: false,
          blockOwnerDeletion: false,
        },
      ],
    },
    spec: {
      networkInterfaces: { selector: { matchLabels: { [INSTANCE_LABELS.workloadName]: workload.name } } },
      ports,
    },
  };
}

/**
 * Make sure a load balancer can pick `workload` as its backend: creates its
 * NetworkService unless one already selects it. A 409 means one with its name
 * exists already, which is as good.
 */
export async function ensureWorkloadService(projectId: string, workload: Workload): Promise<void> {
  const services = await listOrUnavailable<RawNetworkService>(projectId, NETWORKSERVICES_PATH);
  if (services?.some((svc) => workloadNameForService(svc) === workload.name)) return;
  const payload = workloadServicePayload(workload);
  if (!payload) return;
  const res = await fetch(`${getProjectScopedBase(projectId)}${NETWORKSERVICES_PATH}`, {
    method: 'POST',
    headers: { Accept: 'application/json', 'Content-Type': 'application/json' },
    body: JSON.stringify(payload),
  });
  if (!res.ok && res.status !== 409) {
    throw new ApiError(res.status, `Request failed (${res.status}): ${NETWORKSERVICES_PATH}`);
  }
}

// ── Delete mutation ──────────────────────────────────────────────────────

/** DELETEs one object; a 404 means it's already gone, which is what we wanted. */
async function proxyDelete(projectId: string, path: string): Promise<void> {
  const res = await fetch(`${getProjectScopedBase(projectId)}${path}`, {
    method: 'DELETE',
    headers: { Accept: 'application/json' },
  });
  if (!res.ok && res.status !== 404) {
    throw new ApiError(res.status, `Request failed (${res.status}): ${path}`);
  }
}

export type RelatedKind = 'alb' | 'network';

export interface DeleteWorkloadInput {
  workloadName: string;
  /** HTTPProxy names the user ticked. */
  albs: string[];
  /** Network names the user ticked. */
  networks: string[];
  related: WorkloadRelatedResources;
  canDeleteNetworkService: boolean;
}

export interface DeleteWorkloadResult {
  failed: { kind: RelatedKind; name: string; error: ApiError }[];
}

async function deleteWorkload(
  projectId: string,
  input: DeleteWorkloadInput
): Promise<DeleteWorkloadResult> {
  // The Workload goes first: if that is refused, nothing else is touched.
  await proxyDelete(projectId, `${WORKLOADS_PATH}/${input.workloadName}`);

  const failed: DeleteWorkloadResult['failed'] = [];
  const attempt = async (kind: RelatedKind, name: string, run: () => Promise<void>) => {
    try {
      await run();
    } catch (error) {
      failed.push({
        kind,
        name,
        error: error instanceof ApiError ? error : new ApiError(0, String(error)),
      });
    }
  };

  const selected = new Set(input.albs);
  for (const alb of input.related.albs.filter((item) => selected.has(item.proxyName))) {
    await attempt('alb', alb.proxyName, async () => {
      await proxyDelete(projectId, `${HTTPPROXIES_PATH}/${alb.proxyName}`);
      if (!input.canDeleteNetworkService) return;
      for (const svc of alb.serviceNames) {
        // Keep a service another, un-ticked ALB still routes to.
        const users = input.related.serviceProxies[svc] ?? [];
        if (users.some((proxy) => !selected.has(proxy))) continue;
        await proxyDelete(projectId, `${NETWORKSERVICES_PATH}/${svc}`);
      }
    });
  }

  // The Network's in-use finalizer holds it in Terminating until the workload's
  // bindings are released, so it's safe to ask right away.
  for (const network of input.networks) {
    await attempt('network', network, () => proxyDelete(projectId, `${NETWORKS_PATH}/${network}`));
  }

  return { failed };
}

/**
 * cloud-portal's own query-key roots for the objects a workload delete can
 * remove or orphan. The host's cache is shared with this plugin (see the top
 * of this file), so invalidating these makes the ALB pages refetch on their
 * next mount instead of showing a deleted ALB, or a workload link that now
 * 404s. Mirrors `httpProxyKeys.all`, `networkServiceKeys.all` and
 * `computeWorkloadKeys.all` in cloud-portal's `app/resources/*`.
 */
const HOST_QUERY_ROOTS = [['http-proxies'], ['network-services'], ['compute-workloads']] as const;

/** cloud-portal's `domainKeys.all`: an ALB's hostnames show on the Domains pages. */
const HOST_DOMAINS_KEY = ['domains'] as const;

/** Refreshes the host pages that list what a workload write creates or removes. */
function invalidateHostCaches(client: QueryClient): void {
  for (const queryKey of [...HOST_QUERY_ROOTS, HOST_DOMAINS_KEY]) {
    void client.invalidateQueries({ queryKey: [...queryKey] });
  }
}

type DeleteWorkloadContext = { previous?: Workload[] };

export function deleteWorkloadMutationOptions(projectId: string | undefined) {
  const listKey = [PLUGIN_ID, 'workloads', projectId];
  return mutationOptions<DeleteWorkloadResult, ApiError, DeleteWorkloadInput, DeleteWorkloadContext>({
    mutationFn: (input) => deleteWorkload(projectId as string, input),
    // Show "Deleting" straight away: the detail page navigates to the list on
    // confirm, before the DELETE has returned for the next poll to pick up.
    onMutate: async (input, { client: queryClient }) => {
      await queryClient.cancelQueries({ queryKey: listKey });
      const previous = queryClient.getQueryData<Workload[]>(listKey);
      queryClient.setQueryData<Workload[]>(listKey, (list) =>
        list?.map((item) => (item.name === input.workloadName ? { ...item, deleting: true } : item))
      );
      return { previous };
    },
    onError: (_error, _input, context, { client: queryClient }) => {
      if (context?.previous) queryClient.setQueryData(listKey, context.previous);
    },
    onSettled: (_data, _error, input, _context, { client: queryClient }) => {
      for (const key of ['workloads', 'instances', 'published-urls', 'workload-related']) {
        void queryClient.invalidateQueries({ queryKey: [PLUGIN_ID, key, projectId] });
      }
      invalidateHostCaches(queryClient);
      const detailKeys = [
        [PLUGIN_ID, 'workload', projectId, input.workloadName],
        [PLUGIN_ID, 'workload-instances', projectId, input.workloadName],
      ];
      for (const queryKey of detailKeys) void queryClient.cancelQueries({ queryKey });
      // Drop the detail cache once the page has navigated away, so a later
      // visit doesn't render the deleted workload from cache first. Doing it
      // now would make the still-mounted detail page refetch into a 404.
      setTimeout(() => {
        for (const queryKey of detailKeys) queryClient.removeQueries({ queryKey, type: 'inactive' });
      }, 0);
    },
  });
}

export function useDeleteWorkload(
  projectId: string | undefined
): UseMutationResult<DeleteWorkloadResult, ApiError, DeleteWorkloadInput, DeleteWorkloadContext> {
  return useMutation(deleteWorkloadMutationOptions(projectId));
}
