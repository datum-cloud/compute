import { ApiError } from './api';
import { fetchFleetHealth } from './fleet-health';
import { QueryClient } from '@tanstack/react-query';
import { afterEach, describe, expect, it, vi } from 'vitest';

const available = { status: { conditions: [{ type: 'Available', status: 'True' }] } };

function consumer(project: string, organizationDisplayName: string | null) {
  return {
    name: `sc-${project}`,
    phase: 'Active',
    consumerProject: {
      name: project,
      displayName: project,
      organizationName: `org-${project}`,
      organizationDisplayName,
    },
  };
}

/** Serves one workload per project, and `graphql` as the consumer query's response. */
function stubHost(graphql: unknown, failingProject?: string) {
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string) => {
      if (url === '/api/graphql') return Response.json(graphql);
      if (url.endsWith('/services/compute')) {
        return Response.json({
          data: {
            metadata: { name: 'compute' },
            spec: {
              serviceName: 'compute.datumapis.com',
              owner: { producerProjectRef: { name: 'producer' } },
            },
          },
        });
      }
      if (failingProject && url.includes(`/projects/${failingProject}/`)) {
        return new Response(null, { status: 503 });
      }
      if (url.includes('/workloads')) {
        return Response.json({ data: { items: [{ metadata: { name: 'web' }, ...available }] } });
      }
      return Response.json({ data: { items: [] } });
    })
  );
}

const load = () => fetchFleetHealth(new QueryClient(), 'compute');

const unreadableOrganization = {
  message: 'organization org-b could not be read',
  path: ['serviceConsumers', 1, 'consumerProject', 'organizationDisplayName'],
  extensions: { code: 'FORBIDDEN', status: 403 },
};

afterEach(() => vi.unstubAllGlobals());

describe('fetchFleetHealth', () => {
  it('counts every consumer when one organization cannot be read', async () => {
    stubHost({
      data: { serviceConsumers: [consumer('a', 'Org A'), consumer('b', null)] },
      errors: [unreadableOrganization],
    });

    const fleet = await load();

    expect(fleet).toMatchObject({ consumerCount: 2, totalWorkloads: 2, healthyCount: 2, failed: [] });
    const row = fleet.workloads.find((w) => w.project.name === 'b');
    expect(row?.project.organization).toEqual({ name: 'org-b', displayName: 'org-b' });
  });

  it('still reports a project whose workloads cannot be read', async () => {
    stubHost(
      {
        data: { serviceConsumers: [consumer('a', 'Org A'), consumer('b', null)] },
        errors: [unreadableOrganization],
      },
      'b'
    );

    const fleet = await load();

    expect(fleet).toMatchObject({ consumerCount: 2, totalWorkloads: 1 });
    expect(fleet.failed.map((f) => f.project.name)).toEqual(['b']);
  });

  it('fails as restricted when the consumer list is refused', async () => {
    stubHost({
      data: null,
      errors: [
        {
          message: 'Upstream request failed with 403',
          path: ['serviceConsumers'],
          extensions: { code: 'UPSTREAM_ERROR', status: 403 },
        },
      ],
    });

    const error = await load().catch((e: unknown) => e);

    expect(error).toBeInstanceOf(ApiError);
    expect(error).toMatchObject({ status: 403 });
  });

  it.each([
    ['the list fails', { data: null, errors: [{ message: 'boom', path: ['serviceConsumers'] }] }],
    ['the error has no path', { data: { serviceConsumers: [] }, errors: [{ message: 'boom' }] }],
  ])('fails when %s', async (_name, response) => {
    stubHost(response);

    await expect(load()).rejects.toThrow('boom');
  });

  it('fails when the response has no list', async () => {
    stubHost({ data: null });

    await expect(load()).rejects.toThrow('no consumer list');
  });
});
