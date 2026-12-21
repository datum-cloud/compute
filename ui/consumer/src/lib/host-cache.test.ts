import { afterEach, beforeEach, describe, expect, test } from 'vitest';
import { QueryClient, QueryObserver } from '@tanstack/react-query';
import { workloadsQueryOptions } from './api';
import { ownPluginSlugQueryOptions } from './plugin-slug';

const PROJECT_ID = 'p-1';
const HOST_WORKLOADS_KEY = ['compute-workloads', 'list', PROJECT_ID];
const HOST_PLUGINS_KEY = ['plugins', 'list', PROJECT_ID];
const HOST_WORKLOADS = [{ metadata: { name: 'web', uid: 'u-1' } }];
const HOST_PLUGINS = [{ slug: 'compute-x', manifest: { name: 'workload.compute.datumapis.com' } }];

const realFetch = globalThis.fetch;
let fetchCalls: string[] = [];

beforeEach(() => {
  fetchCalls = [];
  // Never answers: whatever a query shows came from somewhere else.
  globalThis.fetch = ((input: string | URL | Request) => {
    fetchCalls.push(String(input));
    return new Promise<Response>(() => {});
  }) as typeof fetch;
});

afterEach(() => {
  globalThis.fetch = realFetch;
});

function workloadNamesShown(client: QueryClient): string[] | undefined {
  const observer = new QueryObserver(client, workloadsQueryOptions(PROJECT_ID, true, client));
  const unsubscribe = observer.subscribe(() => {});
  const { data } = observer.getCurrentResult();
  unsubscribe();
  return data?.map((workload) => workload.name);
}

describe('workloads the portal already holds', () => {
  test('show while the plugin reads its own', () => {
    const client = new QueryClient();
    client.setQueryData(HOST_WORKLOADS_KEY, HOST_WORKLOADS);

    expect(workloadNamesShown(client)).toEqual(['web']);
    expect(fetchCalls).toHaveLength(1);
  });

  test.each([
    ['nothing', undefined],
    ['an empty list, which is also what a refused read leaves', []],
    ['something that is not a list', { items: HOST_WORKLOADS }],
  ])('are ignored when the portal holds %s', (_label, held) => {
    const client = new QueryClient();
    if (held !== undefined) client.setQueryData(HOST_WORKLOADS_KEY, held);

    expect(workloadNamesShown(client)).toBeUndefined();
  });

  test('are ignored when older than a minute', () => {
    const client = new QueryClient();
    client.setQueryData(HOST_WORKLOADS_KEY, HOST_WORKLOADS, { updatedAt: Date.now() - 61_000 });

    expect(workloadNamesShown(client)).toBeUndefined();
  });

  test('are ignored once marked out of date', async () => {
    const client = new QueryClient();
    client.setQueryData(HOST_WORKLOADS_KEY, HOST_WORKLOADS);
    await client.invalidateQueries({ queryKey: HOST_WORKLOADS_KEY });

    expect(workloadNamesShown(client)).toBeUndefined();
  });
});

describe("the plugin's own slug", () => {
  test("comes from the portal's plugin list without a request", async () => {
    const client = new QueryClient();
    client.setQueryData(HOST_PLUGINS_KEY, HOST_PLUGINS);

    await expect(client.fetchQuery(ownPluginSlugQueryOptions(PROJECT_ID))).resolves.toBe(
      'compute-x'
    );
    expect(fetchCalls).toHaveLength(0);
  });

  test('is requested when the portal has no plugin list', () => {
    const client = new QueryClient();

    void client.fetchQuery(ownPluginSlugQueryOptions(PROJECT_ID));

    expect(fetchCalls).toEqual([`/api/plugins?projectId=${PROJECT_ID}`]);
  });
});
