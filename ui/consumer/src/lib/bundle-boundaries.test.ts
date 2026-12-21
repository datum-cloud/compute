/**
 * The chart library and the logs explorer are a large share of a page's
 * JavaScript, so neither may be imported up front by a page that can draw
 * without it, and a tab's code loads when the tab opens. This follows static
 * imports from each page; `import()` starts a new chunk.
 */
import { existsSync, readFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { describe, expect, test } from 'vitest';

const SRC = resolve(__dirname, '..');
// The staff portal plugin has no test runner of its own.
const PROVIDER_SRC = resolve(SRC, '../../provider/src');
const CHART_PACKAGES = ['recharts', '@datum-cloud/datum-ui/chart'];
const LOGS_PACKAGE = '@datum-cloud/datum-ui/logs';
const STATIC_IMPORT = /^(?:import|export)\s+(?!type\s)(?:[^'";]*?\sfrom\s+)?['"]([^'"]+)['"]/gm;

function sourceFile(from: string, specifier: string): string | undefined {
  const base = resolve(dirname(from), specifier);
  return ['', '.ts', '.tsx', '/index.ts', '/index.tsx']
    .map((suffix) => `${base}${suffix}`)
    .find((path) => /\.tsx?$/.test(path) && existsSync(path));
}

/**
 * Everything `entry` imports up front: each package with the file that imports
 * it, and the source files reached.
 */
function staticImports(entry: string, root = SRC) {
  const packages = new Map<string, string>();
  const files = new Set<string>();
  const queue = [resolve(root, entry)];
  for (let file = queue.pop(); file; file = queue.pop()) {
    const name = file.slice(root.length + 1);
    if (files.has(name)) continue;
    files.add(name);
    for (const [, specifier] of readFileSync(file, 'utf8').matchAll(STATIC_IMPORT)) {
      if (!specifier.startsWith('.')) {
        packages.set(specifier, name);
        continue;
      }
      const next = sourceFile(file, specifier);
      if (next) queue.push(next);
    }
  }
  return { packages, files };
}

const PAGES = [
  'pages/workload-list.tsx',
  'pages/workload-detail.tsx',
  'pages/instance-detail.tsx',
  'cards/workloads-home-column.tsx',
];

describe('pages open without the heavy libraries', () => {
  test.each(PAGES)('%s', (entry) => {
    const { packages } = staticImports(entry);
    // Guards the walk itself: a page that imports nothing would pass for free.
    expect(packages.has('react-router')).toBe(true);

    expect([...CHART_PACKAGES, LOGS_PACKAGE].flatMap((name) => packages.get(name) ?? [])).toEqual(
      []
    );
  });

  test('the walk does see them where they are imported', () => {
    expect(staticImports('components/metric-area-chart.tsx').packages.has('recharts')).toBe(true);
    expect(staticImports('components/instance-logs.tsx').packages.has(LOGS_PACKAGE)).toBe(true);
  });
});

describe('a tab loads when it opens', () => {
  test.each([
    [
      'consumer',
      SRC,
      'pages/instance-detail.tsx',
      ['pages/instance-logs.tsx', 'pages/instance-metrics.tsx'],
    ],
    [
      'consumer',
      SRC,
      'pages/workload-detail.tsx',
      ['pages/workload-logs.tsx', 'pages/workload-metrics.tsx'],
    ],
    ['provider', PROVIDER_SRC, 'pages/workload-detail.tsx', ['components/workload-metrics.tsx']],
  ])('%s %s', (_plugin, root, page, tabs) => {
    const { files } = staticImports(page, root);
    // The page itself was read, and each tab still exists under that name.
    expect(files.has(page)).toBe(true);
    expect(tabs.filter((tab) => !existsSync(resolve(root, tab)))).toEqual([]);

    expect(tabs.filter((tab) => files.has(tab))).toEqual([]);
  });
});
