import { afterEach, beforeEach, describe, expect, test } from 'vitest';
import { focusManager, MutationObserver, QueryClient, QueryObserver } from '@tanstack/react-query';
import {
  albRoutes,
  canDeleteWorkloadQueryOptions,
  computeEntitlementQueryOptions,
  workloadRelatedQueryOptions,
  createDemoWorkloadMutationOptions,
  deleteWorkloadMutationOptions,
  instanceQueryOptions,
  workloadQueryOptions,
  PLUGIN_ID,
  workloadsQueryOptions,
  type ComputeEntitlement,
  type DeleteWorkloadInput,
  type RawHttpProxy,
  type RawNetworkService,
  servicePortName,
  workloadServicePayload,
} from './api';
import type { Workload } from '../schema';

const PROJECT_ID = 'p-1';
const ENTITLEMENT_KEY = [PLUGIN_ID, 'compute-entitlement', PROJECT_ID];
const HOST_ACTIVE_ENTITLEMENTS_KEY = ['service-entitlements', 'active', PROJECT_ID];
const HOST_KEYS = [['http-proxies'], ['network-services'], ['compute-workloads'], ['domains']];
const POLL_INTERVAL_MS = 10_000;
const ENABLING_POLL_INTERVAL_MS = 2_000;

const realFetch = globalThis.fetch;
let fetchCalls: string[] = [];

function stubFetch(respond: (url: string, init?: RequestInit) => Response): void {
  globalThis.fetch = (async (input: string | URL | Request, init?: RequestInit) => {
    const url = String(input);
    fetchCalls.push(`${init?.method ?? 'GET'} ${url}`);
    return respond(url, init);
  }) as typeof fetch;
}

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), { status });
}

/** A client configured like cloud-portal's: 5-minute staleTime, focus refetch off. */
function hostQueryClient(): QueryClient {
  return new QueryClient({
    defaultOptions: {
      queries: { staleTime: 5 * 60 * 1000, refetchOnWindowFocus: false, retry: false },
    },
  });
}

/** Seeds a host key and returns a reader for whether it has been invalidated. */
function seedHostKey(client: QueryClient, queryKey: readonly unknown[]): () => boolean {
  client.setQueryData(queryKey, []);
  return () => client.getQueryState(queryKey)?.isInvalidated ?? false;
}

beforeEach(() => {
  fetchCalls = [];
});

afterEach(() => {
  globalThis.fetch = realFetch;
  focusManager.setFocused(undefined);
});

describe('workload polling', () => {
  test('workload queries refetch on window focus', async () => {
    stubFetch(() => json({ items: [] }));
    const client = hostQueryClient();
    const options = workloadsQueryOptions(PROJECT_ID);
    // The host's QueryClientProvider mounts the client, wiring it to focus events.
    client.mount();
    const unsubscribe = new QueryObserver(client, options).subscribe(() => {});
    try {
      await client.fetchQuery(options);
      // Data older than one poll interval: the tab was hidden, so polling paused.
      client.setQueryData(options.queryKey, [], { updatedAt: Date.now() - POLL_INTERVAL_MS - 1 });
      fetchCalls = [];

      focusManager.setFocused(false);
      focusManager.setFocused(true);
      await new Promise((resolve) => setTimeout(resolve, 0));

      expect(fetchCalls).toHaveLength(1);
    } finally {
      unsubscribe();
      client.unmount();
    }
  });
});

describe('compute entitlement', () => {
  test('the entitlement query polls fast while activating, slowly otherwise, and stops when Active', () => {
    const client = hostQueryClient();
    const options = computeEntitlementQueryOptions(PROJECT_ID);
    const query = client.getQueryCache().build(client, options);
    const interval = options.refetchInterval;
    if (typeof interval !== 'function') throw new Error('refetchInterval must depend on the phase');

    query.setData({ phase: 'PendingApproval' });
    expect(interval(query)).toBe(ENABLING_POLL_INTERVAL_MS);
    const phases: ComputeEntitlement['phase'][] = [null, 'Rejected'];
    for (const phase of phases) {
      query.setData({ phase });
      expect(interval(query)).toBe(POLL_INTERVAL_MS);
    }
    query.setData({ phase: 'Active' });
    expect(interval(query)).toBe(false);
  });

  test('becoming Active invalidates the host active-entitlements key', async () => {
    stubFetch(() => json({ status: { phase: 'Active' } }));
    const client = hostQueryClient();
    const options = computeEntitlementQueryOptions(PROJECT_ID);
    const hostInvalidated = seedHostKey(client, HOST_ACTIVE_ENTITLEMENTS_KEY);
    client.setQueryData<ComputeEntitlement>(ENTITLEMENT_KEY, { phase: 'PendingApproval' });

    await client.fetchQuery({ ...options, staleTime: 0 });

    expect(client.getQueryData<ComputeEntitlement>(ENTITLEMENT_KEY)?.phase).toBe('Active');
    expect(hostInvalidated()).toBe(true);
  });

  test('staying Active leaves the host active-entitlements key alone', async () => {
    stubFetch(() => json({ status: { phase: 'Active' } }));
    const client = hostQueryClient();
    const options = computeEntitlementQueryOptions(PROJECT_ID);
    const hostInvalidated = seedHostKey(client, HOST_ACTIVE_ENTITLEMENTS_KEY);
    client.setQueryData<ComputeEntitlement>(ENTITLEMENT_KEY, { phase: 'Active' });

    await client.fetchQuery({ ...options, staleTime: 0 });

    expect(hostInvalidated()).toBe(false);
  });

  test.each([['compute'], ['compute.datumapis.com']])(
    'answers Active without a request when the host already lists %s as active',
    async (serviceId) => {
      stubFetch(() => json({ status: { phase: 'Active' } }));
      const client = hostQueryClient();
      client.setQueryData(HOST_ACTIVE_ENTITLEMENTS_KEY, ['networking', serviceId]);

      const entitlement = await client.fetchQuery(computeEntitlementQueryOptions(PROJECT_ID));

      expect(entitlement).toEqual({ phase: 'Active' });
      expect(fetchCalls).toEqual([]);
    }
  );

  test.each([
    ['has not loaded its list', undefined],
    ['lists only other services', ['networking', 'networking.datumapis.com']],
    ['caches something other than a list', { compute: true }],
  ])('asks the API when the host %s', async (_case, hostData) => {
    stubFetch(() => json({}, 404));
    const client = hostQueryClient();
    client.setQueryData(HOST_ACTIVE_ENTITLEMENTS_KEY, hostData);

    const entitlement = await client.fetchQuery(computeEntitlementQueryOptions(PROJECT_ID));

    expect(entitlement).toEqual({ phase: null });
    expect(fetchCalls).toHaveLength(1);
  });

  test('asks the API when the host list is older than a minute', async () => {
    stubFetch(() => json({}, 404));
    const client = hostQueryClient();
    client.setQueryData(HOST_ACTIVE_ENTITLEMENTS_KEY, ['compute'], {
      updatedAt: Date.now() - 60_000 - 1,
    });

    await client.fetchQuery(computeEntitlementQueryOptions(PROJECT_ID));

    expect(fetchCalls).toHaveLength(1);
  });

  test('asks the API when the host has marked its list out of date', async () => {
    stubFetch(() => json({}, 404));
    const client = hostQueryClient();
    client.setQueryData(HOST_ACTIVE_ENTITLEMENTS_KEY, ['compute']);
    await client.invalidateQueries({ queryKey: HOST_ACTIVE_ENTITLEMENTS_KEY });

    await client.fetchQuery(computeEntitlementQueryOptions(PROJECT_ID));

    expect(fetchCalls).toHaveLength(1);
  });
});

describe('host caches after writes', () => {
  test('demo create invalidates host roots and domains', async () => {
    stubFetch(() => json({}, 201));
    const client = hostQueryClient();
    const readers = HOST_KEYS.map((key) => seedHostKey(client, key));

    await new MutationObserver(client, createDemoWorkloadMutationOptions(PROJECT_ID)).mutate();

    expect(readers.map((read) => read())).toEqual(HOST_KEYS.map(() => true));
  });

  test('demo create joins the project network when there is exactly one', async () => {
    stubFetch((url, init) =>
      (init?.method ?? 'GET') === 'GET' && url.includes('/networks?')
        ? json({ items: [{ metadata: { name: 'default' } }] })
        : json({}, 201)
    );

    await new MutationObserver(hostQueryClient(), createDemoWorkloadMutationOptions(PROJECT_ID)).mutate();

    const networkPosts = fetchCalls.filter((call) => call.startsWith('POST') && call.endsWith('/networks'));
    expect(networkPosts).toEqual([]);
  });

  test('demo create makes its own network when the project has none or several', async () => {
    for (const items of [[], [{ metadata: { name: 'a' } }, { metadata: { name: 'b' } }]]) {
      fetchCalls = [];
      stubFetch((url, init) =>
        (init?.method ?? 'GET') === 'GET' && url.includes('/networks?')
          ? json({ items })
          : json({}, 201)
      );

      await new MutationObserver(hostQueryClient(), createDemoWorkloadMutationOptions(PROJECT_ID)).mutate();

      const networkPosts = fetchCalls.filter((call) => call.startsWith('POST') && call.endsWith('/networks'));
      expect(networkPosts).toHaveLength(1);
    }
  });

  test('delete invalidates domains', async () => {
    stubFetch(() => new Response(null, { status: 200 }));
    const client = hostQueryClient();
    const domainsInvalidated = seedHostKey(client, ['domains']);
    const input: DeleteWorkloadInput = {
      workloadName: 'web',
      albs: [],
      networks: [],
      related: {
        albs: [],
        networks: [],
        serviceProxies: {},
        permissions: { canDeleteAlb: false, canDeleteNetworkService: false, canDeleteNetwork: false },
      },
      canDeleteNetworkService: false,
    };

    await new MutationObserver(client, deleteWorkloadMutationOptions(PROJECT_ID)).mutate(input);

    expect(domainsInvalidated()).toBe(true);
  });
});

describe('albRoutes', () => {
  const service: RawNetworkService = {
    metadata: { name: 'web' },
    spec: { ports: [{ name: 'http', port: 8080, protocol: 'TCP' }] },
  };
  const proxy = (rules: NonNullable<RawHttpProxy['spec']>['rules']): RawHttpProxy => ({
    metadata: { name: 'web-alb' },
    spec: { rules },
  });
  const toWorkload = { networkService: { name: 'web', port: 'http' } };

  test('a rule with no matches routes / to the named port', () => {
    expect(albRoutes(proxy([{ backends: [toWorkload] }]), [service])).toEqual([
      { paths: ['/'], narrowed: false, port: { name: 'http', number: 8080, appProtocol: undefined }, percent: undefined, sharedWith: 0 },
    ]);
  });

  test('keeps only the rules that send traffic to this workload', () => {
    const routes = albRoutes(
      proxy([
        { matches: [{ path: { type: 'PathPrefix', value: '/api' } }], backends: [toWorkload] },
        { matches: [{ path: { type: 'PathPrefix', value: '/other' } }], backends: [{ endpoint: 'https://example.com' }] },
      ]),
      [service]
    );
    expect(routes.map((r) => r.paths)).toEqual([['/api']]);
  });

  test("a split rule gives this workload's share and how many backends share it", () => {
    const [route] = albRoutes(
      proxy([{ backends: [{ ...toWorkload, weight: 1 }, { endpoint: 'https://a.example', weight: 3 }] }]),
      [service]
    );
    expect(route.percent).toBe(25);
    expect(route.sharedWith).toBe(1);
  });

  test('unset weights count as 1', () => {
    const [route] = albRoutes(proxy([{ backends: [toWorkload, { endpoint: 'https://a.example' }] }]), [service]);
    expect(route.percent).toBe(50);
  });

  test('marks rules narrowed by headers, query or method, and regular expressions', () => {
    const [route] = albRoutes(
      proxy([
        {
          matches: [{ path: { type: 'RegularExpression', value: '/v[0-9]+' }, method: 'GET' }],
          backends: [toWorkload],
        },
      ]),
      [service]
    );
    expect(route.paths).toEqual(['~ /v[0-9]+']);
    expect(route.narrowed).toBe(true);
  });

  test('a port the service does not declare keeps its name without a number', () => {
    const [route] = albRoutes(
      proxy([{ backends: [{ networkService: { name: 'web', port: 'grpc' } }] }]),
      [service]
    );
    expect(route.port).toEqual({ name: 'grpc', number: undefined, appProtocol: undefined });
  });

  test('a proxy with no backend on this workload has no routes', () => {
    expect(albRoutes(proxy([{ backends: [{ endpoint: 'https://a.example' }] }]), [service])).toEqual([]);
    expect(albRoutes(proxy(undefined), [])).toEqual([]);
  });
});

describe('workloadServicePayload', () => {
  const workload = (namedPorts: Workload['namedPorts']) =>
    ({ name: 'cpu-mem-wave', uid: 'uid-1', namedPorts }) as unknown as Workload;

  test("matches the CLI's service: named for the workload, labelled, selecting its instances", () => {
    const payload = workloadServicePayload(workload([{ name: 'http', port: 3000, protocol: 'TCP' }]));
    expect(payload?.metadata).toMatchObject({
      name: 'cpu-mem-wave',
      labels: {
        'compute.datumapis.com/workload-name': 'cpu-mem-wave',
        'compute.datumapis.com/workload-uid': 'uid-1',
      },
    });
    expect(payload?.spec).toEqual({
      networkInterfaces: { selector: { matchLabels: { 'compute.datumapis.com/workload-name': 'cpu-mem-wave' } } },
      ports: [{ name: 'http', port: 3000, protocol: 'TCP' }],
    });
  });

  test('cleans port names into DNS labels and skips UDP and duplicates', () => {
    const payload = workloadServicePayload(
      workload([
        { name: 'Web_UI', port: 8080, protocol: 'TCP' },
        { name: 'web-ui', port: 8081, protocol: 'TCP' },
        { name: 'dns', port: 53, protocol: 'UDP' },
      ])
    );
    expect(payload?.spec.ports).toEqual([{ name: 'web-ui', port: 8080, protocol: 'TCP' }]);
  });

  test('is undefined with no named TCP port', () => {
    expect(workloadServicePayload(workload([]))).toBeUndefined();
    expect(servicePortName('--')).toBeUndefined();
  });
});

describe('a detail page opened from a list', () => {
  const WORKLOADS_KEY = [PLUGIN_ID, 'workloads', PROJECT_ID];
  const INSTANCES_KEY = [PLUGIN_ID, 'instances', PROJECT_ID];
  const WORKLOAD_INSTANCES_KEY = [PLUGIN_ID, 'workload-instances', PROJECT_ID, 'web'];

  beforeEach(() => {
    globalThis.fetch = (() => new Promise<Response>(() => {})) as typeof fetch;
  });

  function workloadShown(client: QueryClient) {
    const observer = new QueryObserver(client, workloadQueryOptions(PROJECT_ID, 'web', client));
    const unsubscribe = observer.subscribe(() => {});
    const { data } = observer.getCurrentResult();
    unsubscribe();
    return data;
  }

  function instanceShown(client: QueryClient) {
    const observer = new QueryObserver(client, instanceQueryOptions(PROJECT_ID, 'web-0', client));
    const unsubscribe = observer.subscribe(() => {});
    const { data } = observer.getCurrentResult();
    unsubscribe();
    return data;
  }

  test("shows the workload from the plugin's list while its own read is out", () => {
    const client = hostQueryClient();
    client.setQueryData(WORKLOADS_KEY, [{ name: 'api' }, { name: 'web' }]);

    expect(workloadShown(client)?.name).toBe('web');
  });

  test("shows it from the portal's list when the plugin has none", () => {
    const client = hostQueryClient();
    client.setQueryData(['compute-workloads', 'list', PROJECT_ID], [{ metadata: { name: 'web' } }]);

    expect(workloadShown(client)?.name).toBe('web');
  });

  test('waits when no list names the workload', () => {
    const client = hostQueryClient();
    client.setQueryData(WORKLOADS_KEY, [{ name: 'api' }]);

    expect(workloadShown(client)).toBeUndefined();
  });

  test('waits when the list is older than a minute', () => {
    const client = hostQueryClient();
    client.setQueryData(WORKLOADS_KEY, [{ name: 'web' }], { updatedAt: Date.now() - 61_000 });

    expect(workloadShown(client)).toBeUndefined();
  });

  test('waits when the list was marked out of date', async () => {
    const client = hostQueryClient();
    client.setQueryData(WORKLOADS_KEY, [{ name: 'web' }]);
    await client.invalidateQueries({ queryKey: WORKLOADS_KEY });

    expect(workloadShown(client)).toBeUndefined();
  });

  test.each([
    ['the project', INSTANCES_KEY],
    ["the workload's", WORKLOAD_INSTANCES_KEY],
  ])('shows the instance from %s instance list', (_label, key) => {
    const client = hostQueryClient();
    client.setQueryData(key, [{ name: 'web-0' }]);

    expect(instanceShown(client)?.name).toBe('web-0');
  });
});

describe('a poll that finds nothing new', () => {
  const item = (name: string, readyReplicas = 1) => ({
    metadata: { name, uid: name, creationTimestamp: '2026-01-02T03:04:05Z' },
    status: { readyReplicas },
  });

  /** The cached list after reading `first`, then after reading `second`. */
  async function readTwice(first: unknown[], second: unknown[]) {
    const client = hostQueryClient();
    const options = { ...workloadsQueryOptions(PROJECT_ID), staleTime: 0 };
    const read = async (items: unknown[]) => {
      stubFetch(() => json({ items }));
      await client.fetchQuery(options);
      return client.getQueryData<Workload[]>(options.queryKey)!;
    };
    return [await read(first), await read(second)] as const;
  }

  test('keeps the same list, so nothing re-renders', async () => {
    const [before, after] = await readTwice([item('api'), item('web')], [item('api'), item('web')]);

    expect(after).toBe(before);
  });

  test('replaces only the workload that changed', async () => {
    const [before, after] = await readTwice(
      [item('api'), item('web')],
      [item('api'), item('web', 2)]
    );

    expect(after[0]).toBe(before[0]);
    expect(after[1]).not.toBe(before[1]);
    expect(after[1].readyReplicas).toBe(2);
  });
});

describe('delete permissions', () => {
  /** Answers every review "allowed" and records which resources were asked about. */
  function stubReviews(allowed: (resource: string) => boolean = () => true): string[] {
    const asked: string[] = [];
    stubFetch((url, init) => {
      if (!url.endsWith('selfsubjectaccessreviews')) return json({ items: [] });
      const { resource } = JSON.parse(String(init?.body)).spec.resourceAttributes;
      asked.push(resource);
      return json({ status: { allowed: allowed(resource) } });
    });
    return asked;
  }

  test('asks only about the workload before the dialog opens', async () => {
    const asked = stubReviews();

    await expect(
      hostQueryClient().fetchQuery(canDeleteWorkloadQueryOptions(PROJECT_ID))
    ).resolves.toBe(true);
    expect(asked).toEqual(['workloads']);
  });

  test('brings the rest with the related resources the dialog waits for', async () => {
    const asked = stubReviews((resource) => resource !== 'networks');
    const workload = { name: 'web', networks: ['default'] } as Workload;

    const related = await hostQueryClient().fetchQuery(
      workloadRelatedQueryOptions(PROJECT_ID, workload)
    );

    expect(related.permissions).toEqual({
      canDeleteAlb: true,
      canDeleteNetworkService: true,
      canDeleteNetwork: false,
    });
    expect(asked.sort()).toEqual(['httpproxies', 'networks', 'networkservices']);
  });
});
