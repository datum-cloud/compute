import { buildActivityCel, matchActivity, type Activity, type ActivityLinkTarget } from "@datum-cloud/datum-ui/activity";
import { describe, expect, test } from "vitest";
import { computeActivityLinkResolver, instanceActivityResource, workloadActivityResource } from "./activity";

const WORKLOAD_UID = "00000000-0000-4000-8000-000000000001";

function activity(resource: Record<string, string>, links: Array<Record<string, string>> = []): Activity {
  return {
    metadata: { name: "act-1", creationTimestamp: new Date().toISOString() },
    spec: {
      summary: "something happened",
      changeSource: "system",
      resource: { apiGroup: "compute.datumapis.com", ...resource },
      links: links.map((resource) => ({ marker: resource.name, resource })),
    },
  } as unknown as Activity;
}

describe("workloadActivityResource", () => {
  const resource = workloadActivityResource({ uid: WORKLOAD_UID, name: "api" });

  test("queries everything that references the workload's UID", () => {
    expect(buildActivityCel({ resource })).toBe(`'${WORKLOAD_UID}' in spec.relatedUIDs`);
  });

  test("streams in the workload's own records and its instances' events, which link to it", () => {
    expect(matchActivity(activity({ kind: "Workload", name: "api", uid: WORKLOAD_UID }), { resource })).toBe("match");
    const instanceEvent = activity({ kind: "Instance", name: "api-default-us-east-1-0", uid: "edge-uid" }, [
      { apiGroup: "compute.datumapis.com", kind: "Workload", name: "api", uid: WORKLOAD_UID },
    ]);
    expect(matchActivity(instanceEvent, { resource })).toBe("match");
  });

  test("leaves out another workload whose name starts with this one's", () => {
    const other = activity({ kind: "Instance", name: "api-v2-default-us-east-1-0", uid: "edge-uid" }, [
      { apiGroup: "compute.datumapis.com", kind: "Workload", name: "api-v2", uid: "another-uid" },
    ]);
    expect(matchActivity(other, { resource })).toBe("no-match");
  });

  test("falls back to the name prefix without a UID", () => {
    expect(workloadActivityResource({ uid: "", name: "api" })).toEqual({
      apiGroup: "compute.datumapis.com",
      name: "api",
      match: "prefix",
    });
  });
});

describe("instanceActivityResource", () => {
  test("matches one instance by name", () => {
    expect(buildActivityCel({ resource: instanceActivityResource("api-default-us-east-1-0") })).toBe(
      "spec.resource.apiGroup == 'compute.datumapis.com' && spec.resource.kind == 'Instance' && " +
        "spec.resource.name == 'api-default-us-east-1-0'"
    );
  });
});

describe("computeActivityLinkResolver", () => {
  const resolve = computeActivityLinkResolver("api", "/project/p/services/compute/api");
  const target = (kind: string, name: string, apiGroup = "compute.datumapis.com"): ActivityLinkTarget => ({
    resource: { apiGroup, kind, name },
    activity: activity({ kind, name }),
  });

  test("links the workload and its instances to plugin pages", () => {
    expect(resolve(target("Workload", "api"))).toEqual({ href: "/project/p/services/compute/api" });
    expect(resolve(target("Instance", "api-default-us-east-1-0"))).toEqual({
      href: "/project/p/services/compute/api/instances/api-default-us-east-1-0",
    });
  });

  test("leaves other resources as plain text", () => {
    expect(resolve(target("Workload", "other"))).toBeNull();
    expect(resolve(target("HTTPProxy", "api", "networking.datumapis.com"))).toBeNull();
  });
});
