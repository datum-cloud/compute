/**
 * The chart library is a large share of a page's JavaScript, so the pages that
 * only need a small line or a formatted number must not import it up front.
 * This follows static imports from each page; `import()` starts a new chunk.
 */
import { existsSync, readFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { describe, expect, test } from 'vitest';

const SRC = resolve(__dirname, '..');
const CHART_PACKAGES = ['recharts', '@datum-cloud/datum-ui/chart'];
const STATIC_IMPORT = /^(?:import|export)\s+(?!type\s)(?:[^'";]*?\sfrom\s+)?['"]([^'"]+)['"]/gm;

function sourceFile(from: string, specifier: string): string | undefined {
  const base = resolve(dirname(from), specifier);
  return ['', '.ts', '.tsx', '/index.ts', '/index.tsx']
    .map((suffix) => `${base}${suffix}`)
    .find((path) => /\.tsx?$/.test(path) && existsSync(path));
}

/** Every package `entry` imports up front, with the file that imports it. */
function staticPackages(entry: string): Map<string, string> {
  const packages = new Map<string, string>();
  const seen = new Set<string>();
  const queue = [resolve(SRC, entry)];
  for (let file = queue.pop(); file; file = queue.pop()) {
    if (seen.has(file)) continue;
    seen.add(file);
    for (const [, specifier] of readFileSync(file, 'utf8').matchAll(STATIC_IMPORT)) {
      if (!specifier.startsWith('.')) {
        packages.set(specifier, file.slice(SRC.length + 1));
        continue;
      }
      const next = sourceFile(file, specifier);
      if (next) queue.push(next);
    }
  }
  return packages;
}

describe('pages that must open without the chart library', () => {
  test.each([
    'pages/workload-list.tsx',
    'pages/workload-detail.tsx',
    'cards/workloads-home-column.tsx',
  ])('%s', (entry) => {
    const packages = staticPackages(entry);
    // Guards the walk itself: a page that imports nothing would pass for free.
    expect(packages.has('react-router')).toBe(true);

    expect(CHART_PACKAGES.flatMap((name) => packages.get(name) ?? [])).toEqual([]);
  });

  test('the walk does see the chart library where it is imported', () => {
    expect(staticPackages('components/metric-area-chart.tsx').has('recharts')).toBe(true);
  });
});
