/**
 * What the plugin borrows from cloud-portal's React Query cache, which it
 * shares. The portal writes these keys and may rename or reshape them, so every
 * reader treats anything unexpected as "don't know" and leaves the plugin to
 * ask for itself. The same goes for a value that is old or marked out of date.
 */
import type { QueryClient, QueryState } from '@tanstack/react-query';

/** How old a cached value may be and still be used in place of a new read. */
const BORROWED_DATA_MAX_AGE_MS = 60_000;

/** Read within the last minute and not marked out of date since. */
export function isRecent(state: QueryState): boolean {
  return !state.isInvalidated && Date.now() - state.dataUpdatedAt <= BORROWED_DATA_MAX_AGE_MS;
}

/** cloud-portal's `serviceEntitlementKeys.active`: ids of the project's Active services. */
export function hostActiveEntitlementsKey(projectId: string | undefined): unknown[] {
  return ['service-entitlements', 'active', projectId];
}

/** The list under `queryKey`, unless it is missing, old, out of date or not a list. */
function freshHostList(client: QueryClient, queryKey: unknown[]): unknown[] | undefined {
  const state = client.getQueryState(queryKey);
  if (!state || !isRecent(state)) return undefined;
  return Array.isArray(state.data) ? state.data : undefined;
}

/** `ids` holds each Active service's name and canonical name. */
export function hostSaysServiceIsActive(
  client: QueryClient,
  projectId: string | undefined,
  names: readonly string[]
): boolean {
  const ids = freshHostList(client, hostActiveEntitlementsKey(projectId));
  return !!ids?.some((id) => names.includes(id as string));
}

/**
 * cloud-portal's `computeWorkloadKeys.list`: the raw Workload objects. The
 * portal also stores an empty list when the read was refused, so an empty one
 * says nothing.
 */
export function hostWorkloadItems(
  client: QueryClient,
  projectId: string | undefined
): unknown[] | undefined {
  const items = freshHostList(client, ['compute-workloads', 'list', projectId]);
  return items?.length ? items : undefined;
}

/** cloud-portal's `pluginKeys.list`: the plugins registered for the project. */
export function hostPluginSlug(
  client: QueryClient,
  projectId: string,
  pluginName: string
): string | undefined {
  const plugins = freshHostList(client, ['plugins', 'list', projectId]) as
    | Array<{ slug?: string; manifest?: { name?: string } } | null>
    | undefined;
  return plugins?.find((plugin) => plugin?.manifest?.name === pluginName)?.slug;
}
