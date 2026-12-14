# Compute Portal Plugin

An operational dashboard for the compute service (`compute.datumapis.com`),
shipped as a **Module Federation remote** that the cloud portal loads at
runtime — the [Portal Plugin System](https://github.com/datum-cloud/cloud-portal/blob/main/docs/enhancements/portal-plugin-system.md).
Structural template: [`examples/sample-plugin/`](https://github.com/datum-cloud/cloud-portal/tree/main/examples/sample-plugin)
in the `cloud-portal` repo.

## Scope — visibility, plus delete

This is a **CLI-first** service: workload creation, deployment, scaling and
restarts all happen via `datumctl compute …`. The plugin's job is to give
operators visibility into what's already running, and to delete workloads:

Paths below are relative to the plugin mount, `/project/:projectId/services/<slug>`
(the slug is operator-supplied; `workloads` locally). The list page is the
mount root so URLs read `…/services/workloads/<workloadName>`, not
`…/services/workloads/workloads/<workloadName>`.

- **Workloads** (`""`, the mount root) — list, switchable between cards and a
  table, with health, ready count, placements, activity sparkline, age.
- **Workload detail** (`:workloadName/*`) — Overview tab: health strip, live
  metric tiles, topology (load balancer → workload → instances), live traffic,
  instances, locations, recent logs and recent activity panels. Metrics is
  nested at `…/metrics`, Activity at `…/activity`.
- **Instance detail** (`:workloadName/instances/:instanceName/*`) —
  Overview, Metrics, and Logs. Overview shows live CPU/memory KPIs (and ALB
  request/p99/error KPIs when the workload is published on a URL). The Logs
  tab always queries instance stdout; ALB access logs are merged in when an
  HTTPProxy exists. Activity is at `…/activity`; Manage remains a
  placeholder.
- **Instance shell** (`…/instances/:instanceName/shell`) — an interactive
  shell in one of the instance's containers, through an
  `InstanceConsoleSession`. The tab appears only when the plugin was built
  with the wasm client, the user may `create` `instanceconsolesessions`, the
  project's `compute.datumapis.com/instanceconsolesessions` allowance is not
  zero or missing (sessions are enabled per project by granting one; when the
  allowance can't be read the tab shows and a create denial explains it), and the
  instance's runtime class (or the catalog default) declares the `exec`
  feature, so it stays hidden until an environment publishes that feature.
  The connection runs in a Web Worker that loads the wasm client on first
  use and holds the session key; closing the shell or leaving the page
  terminates the worker and deletes the session.
- **Shell window** (`…/instances/:instanceName/shell/window`) — the Shell
  tab's **Open in new window** opens this page in a named browser window.
  The manifest declares it with `layout: "bare"`, so the portal shows only a
  compact title bar and the terminal, without its header or sidebar; portals
  that predate bare pages show it inside the usual chrome. The window starts
  its own session, since a session's key can't leave the worker that made it,
  and the tab's session closes. A second click focuses the open window rather
  than opening another, and closing the window ends its session.

**Delete** is in the workload detail page header.
The confirmation dialog (`src/components/delete-workload-dialog.tsx`) also
offers the workload's Application Load Balancers (HTTPProxy plus the
NetworkService behind it) and Networks as opt-in extras, because deleting the
Workload doesn't remove them. Anything shared with another workload can't be
ticked. Following the portal's RBAC conventions, the delete action is
hidden when a `delete` SelfSubjectAccessReview on `workloads` fails, and
extras the user can't delete are disabled with a tooltip.

No deploy/edit forms. `CliBanner`/`SectionCard` (in `src/components/cli-section.tsx`)
point users at the equivalent `datumctl` commands wherever the portal can't do
something itself.

## Activity

The Activity tabs and the Overview's "What changed" panel use
`@datum-cloud/datum-ui/activity`, composed the way cloud-portal composes it
(`PortalActivityExplorer` for a detail page's Activity tab,
`PortalActivityPanel` for an overview), in
`src/components/resource-activity.tsx`. Requests go through `/api/proxy`
with the project scope, like every other call. Keep `@datum-cloud/datum-ui`
pinned to the version cloud-portal ships: the host compiles datum-ui's
Tailwind classes, so another version could use classes the host never built.

- A **workload's** feed is every activity that references the workload's UID
  (`'<uid>' in spec.relatedUIDs`): its own changes, and its deployments' and
  instances' events, which link back to it.
- An **instance's** feed matches the Instance by name. Compute records
  instance events with the Instance's UID in the edge cluster, which is not
  the UID of the project's Instance the plugin reads, so a UID filter would
  find nothing.

Both show system activity by default, since most of a workload's activity is
its instances starting, stopping and failing. Workload and Instance names in
summaries link to the plugin's own pages (`src/lib/activity.ts`); other kinds
stay plain text.

The signed-in user's own changes read "You". cloud-portal passes every
exposed component a `currentUser` prop (`{ uid?, email? }`, datum-ui's
`ActivityCurrentUser`, the value its own activity UI uses); `WorkloadDetail`
and `InstanceDetail` put it in a React context (`src/lib/current-user.tsx`)
that both activity components read. Hosts that don't pass it yet get every
actor by name.

## Relationship to cloud-portal PR #1315

An earlier, unmerged cloud-portal PR (#1315) built this same dashboard as
**native portal routes**. This plugin ports that UI (Zod schemas, adapters,
JSX) into a standalone remote living in this repo instead, rewriting the
parts that depended on portal internals:

| PR #1315 (portal-internal) | This plugin |
|---|---|
| Generated SDK (`@/modules/control-plane/compute`) | Plain `fetch()` against `/api/proxy/…` (`src/lib/api.ts`) |
| `useResourceWatch` (watch-stream) | `useQuery` with `refetchInterval` (~10s) polling |
| `runDetailLoader`/`runListLoader` server-side RBAC gate | Client-side catch of a non-ok/403 `fetch()` response → inline restricted state |
| `paths.config.ts` + `getPathWithParams` | `useParams()` / `useLocation()` / `useNavigate()` from the shared `react-router` singleton |

`workload.schema.ts`/`instance.schema.ts` (combined into `src/schema.ts`, as
plain types rather than Zod schemas),
`workload.adapter.ts`/`instance.adapter.ts` (combined into `src/adapter.ts`),
`cli-section.tsx`, and `compute.helper.ts` (as `src/lib/format.ts`) ported
over near-verbatim — they were already free of portal internals (aside from
one hook swap: `@/hooks/useCopyToClipboard` → `@datum-cloud/datum-ui/hooks`).

The activity-feed link-resolver changes in PR #1315
(`activity-link-resolvers.ts`/`kinds.ts`) are cloud-portal-side and out of
scope here — a small follow-up for that repo, not this plugin.

## Data fetching — every call goes through Milo

The browser only ever calls the portal origin; the portal mediates all data.
Every API call goes through the portal's existing authenticated proxy at
`/api/proxy/apis/resourcemanager.miloapis.com/v1alpha1/projects/<id>/control-plane/…`,
reaching the compute aggregated apiserver the same way as any other Milo
resource:

```
GET .../control-plane/apis/compute.datumapis.com/v1alpha/namespaces/default/workloads
GET .../control-plane/apis/compute.datumapis.com/v1alpha/namespaces/default/instances?labelSelector=compute.datumapis.com/workload-name=<name>
```

Note the API group version is **`v1alpha`**, not `v1alpha1` — verified against
`api/v1alpha/groupversion_info.go` in this repo.

Data fetching uses `@tanstack/react-query` (a host-shared singleton), so
plugin queries live in the host's cache next to built-in pages. This plugin
does **not** create its own `QueryClient`. In place of PR #1315's watch-stream
hook (`useResourceWatch`, portal-internal and unavailable to plugins), each
query hook in `src/lib/api.ts` sets `refetchInterval: 10_000` for live-ish
updates — a deliberate v1 trade-off, not equivalent to a real watch. Workload
and instance queries drop to 3s while a workload is deploying, and the
load balancer lookup does the same while an ALB is coming up, so the page
catches up as soon as either serves.

### RBAC — known v1 gap

PR #1315 used a server-side loader for per-resource permission checks with a
friendly "restricted" page on 403. A plugin has no server loader, so this
plugin instead catches a non-ok `fetch()` response in `src/lib/api.ts`
(`ApiError`, carrying the HTTP status) and each page renders an inline
"Access restricted" card on `status === 403` (see
`src/components/states.tsx`). This is coarser-grained than PR #1315's
version — accepted for v1.

## This is its own project

`ui/consumer/` has its **own** `package.json` and lockfile,
independent of the rest of this repo. The one exception is the shell's wasm
client: the image builds it with `make build-console-wasm` from the
repository root, and `vite build` emits `bin/console-session.wasm` and
`bin/console-session-wasm_exec.js` (or the files in `$CONSOLE_WASM_DIR`) as
hashed assets, which the portal's asset proxy caches. Without them the build
warns and the Shell tab stays hidden. Install and run it in isolation:

```bash
cd ui/consumer
pnpm install
pnpm dev        # Vite dev server (:7778, HMR) — standalone/direct
pnpm preview    # built dist/ served (:7778) — proxy-safe
pnpm build      # static dist/ (remoteEntry.js + plugin-manifest.json + chunks)
pnpm typecheck  # tsc --noEmit
pnpm test       # vitest unit tests
```

### Serve `dev` or `preview`? (it matters for the portal proxy)

The portal loads plugin assets through its **same-origin asset proxy**
(`/api/plugins/<slug>/…`), never directly from `:7778`. That changes which
server you want running:

- **`preview`** (built) — remote-entry/chunk imports are **proxy-relative**,
  so they load correctly through the portal proxy. Use this whenever the
  portal will load the plugin.
- **`dev`** (Vite, HMR) — the dev remote entry imports host-absolute URLs
  that 404 through the proxy. Use this only for the standalone preview at
  `http://localhost:7778/` (direct, no proxy).

## How it fits the contract

`public/plugin-manifest.json` declares:

- **`portal.nav/project`** — **Compute** under Build (`section: "build"`,
  `order: 10`), with `serviceRef: "compute.datumapis.com"` (canonical Service
  `spec.serviceName`). Every project opens the live `path: ""` mount; one
  without an Active entitlement for that service lands on the same page, which
  enables Compute for it (the service is self-service) before loading.

  The soft launch is over, so the `comingSoon` / `comingSoonMode` /
  `roadmapUrl` trio is gone. While `comingSoon` was set, the portal showed a
  Coming Soon badge on any project lacking an Active entitlement — which
  outlived the launch and made a fresh project look unreleased
  (cloud-portal#1622). `comingSoonMode: "plugin"` only chose where the badged
  item linked (the live mount rather than a holding page), so dropping it
  changes the badge and the muted styling and nothing else; the nav already
  pointed at the real page. Note that the service catalog has had
  `visibility: entitlement: None` throughout
  (`config/components/service-catalog/service-configuration.yaml`) — the nav
  item was never gated, only badged.
- **`portal.page/project`** ×3 — `""` (`WorkloadList`, at the mount root),
  `:workloadName/*` (`WorkloadDetail`), and
  `:workloadName/instances/:instanceName/*` (`InstanceDetail`
  layout). The instance layout owns breadcrumbs / title / tabs and nests
  Overview (index), Metrics (`…/metrics`), and Logs (`…/logs`) through
  `<Outlet />`. The workload splat does the same for Overview and Metrics.
  Instance pages gate on `{compute.datumapis.com, instances, get}`.
  Overview embeds a last-30-minutes `Logs.Table` and live metric KPIs. The
  Logs tab mounts the full explorer against ALB access logs when the workload
  has a published HTTPProxy. Metrics query telemetry queryapi's
  Prometheus-shaped routes through the portal's `/api/proxy`, scoped to the
  project, for `datum_compute_instance_*` CPU/memory (and Envoy ALB series
  when published).

Three things stay in lockstep, same as the sample plugin:

1. MF container `name` (`vite.config.ts`) = manifest `name` = the
   `PortalPlugin` metadata.name (`workload.compute.datumapis.com`).
2. `filename` (`vite.config.ts`) = manifest `remoteEntry` (`remoteEntry.js`).
3. MF `exposes` keys = manifest `exposedModules` keys = the `$codeRef` values.

### Shared singletons

The host provides `react`, `react-dom`, `react-router`, and
`@tanstack/react-query` as shared singletons (host's exact instances — see
`vite.config.ts`). It also shares a curated set of `@datum-cloud/datum-ui`
subpaths (cloud-portal's `federation-host.ts`, `DATUM_UI_SHARED`); the ones
listed in this plugin's `shared` config resolve to the host's copy, and any
other datum-ui subpath the plugin imports is bundled into the remote.
`@datum-cloud/datum-ui/activity` is listed but keeps its bundled copy as a
fallback, for hosts that don't share it yet.

Keep the plugin's versions of these packages at the host's resolved versions
(cloud-portal's lockfile), not the registry's latest: the host's copy is
what runs, so a newer local version only lets the plugin type-check against
APIs the host doesn't have.

## Network interface traffic

The instance Metrics page shows "Network in" and "Network out" charts. They
query two counters through queryapi:

- `datum_vpc_interface_receive_bytes_total`
- `datum_vpc_interface_transmit_bytes_total`

The `network` label on both metrics equals
`status.networkInterfaces[].networkInterfaceRef.name` on the Instance. The
queries in `src/lib/metrics-queries.ts` select series by that value.

Charts show bits per second: `rate(<metric>[5m]) * 8`.

Before charting, `src/lib/network-interface-metrics.ts` probes the label
values of `network` on the receive metric. If no value matches the instance's
interfaces, the page keeps showing "Not collected yet". The charts appear
when series exist for the instance's interfaces.

## Serving

`vite build` minifies and emits source maps; the browser fetches a map only
when devtools is open. `serve.ts` sends a weak `ETag` and `Last-Modified` and
answers conditional requests with `304`. The portal's asset proxy serves
`remoteEntry.js` and the manifests as `no-cache`, so every page load
revalidates them; hashed chunks under `assets/` are cached for a year.

## File layout

```
ui/consumer/
  vite.config.ts          MF container "workload.compute.datumapis.com"
  serve.ts                static HTTPS server for dist/ (the image's entrypoint)
  public/plugin-manifest.json
  src/
    schema.ts             view-model types for Workload / Instance
    adapter.ts            raw K8s JSON → view models
    pages/                exposed pages and the tabs they nest
    cards/                project-home column
    components/           shared UI (tables, topology, charts, shell, dialogs)
    lib/api.ts            fetch wrappers + useQuery hooks (workloads/instances/HTTPProxy)
    lib/prometheus*.ts    queryapi metric queries and result formatting
    lib/metrics-queries.ts  PromQL builders + instance identity discovery
    lib/o11y-logs.ts      Loki query_range + ALB LogQL
    lib/console-client/   shell Web Worker and wasm client adapter
    main.tsx              standalone preview harness only
```
