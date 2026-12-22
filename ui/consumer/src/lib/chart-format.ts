/** Chart and KPI number formats, apart from the chart library so any page can use them. */
import type { MetricFormat } from './prometheus';
import { formatBitsPerSecond } from './format-bits';
import { formatBytes, formatCores, formatPercent } from './resource-usage';

/** Portal formats plus `cores`, which only the plugin renders (CPU in cores, not SI). */
export type ChartFormat = MetricFormat | 'cores';

/** SI-scale CPU-style numbers so a 0.00008 domain does not label every tick 0.0. */
function formatCompactNumber(value: number, forTick: boolean): string {
  if (Math.abs(value) < 1e-12) return '0';
  const sign = value < 0 ? '-' : '';
  const n = Math.abs(value);

  const scaled = (x: number, suffix: string) => {
    const digits = x >= 10 ? 0 : forTick ? 1 : 2;
    return `${sign}${Number(x.toFixed(digits))}${suffix}`;
  };

  if (n >= 1_000_000) return scaled(n / 1_000_000, 'M');
  if (n >= 1000) return scaled(n / 1000, 'k');
  if (n >= 10) return `${sign}${Math.round(n)}`;
  if (n >= 1) return `${sign}${n.toFixed(forTick ? 1 : 2)}`;
  if (n >= 0.01) return `${sign}${n.toFixed(2)}`;
  if (n >= 1e-3) return scaled(n * 1e3, 'm');
  if (n >= 1e-6) return scaled(n * 1e6, 'µ');
  return `${sign}${n.toExponential(1)}`;
}

export function formatAxisValue(value: number, format: ChartFormat): string {
  if (!Number.isFinite(value)) return '—';
  switch (format) {
    case 'bytes':
      return formatBytes(value);
    case 'bytesPerSecond':
      return `${formatBytes(value)}/s`;
    case 'bitsPerSecond':
      return formatBitsPerSecond(value);
    case 'percent':
      return formatPercent(value, false);
    case 'cores':
      return formatCores(value, false);
    case 'requestsPerSecond':
      return value >= 10 ? `${value.toFixed(0)}/s` : `${value.toFixed(2)}/s`;
    case 'milliseconds':
    case 'milliseconds-auto':
      return value >= 1000 ? `${(value / 1000).toFixed(2)}s` : `${value.toFixed(0)}ms`;
    default:
      return formatCompactNumber(value, false);
  }
}

export function formatAxisTick(value: number, format: ChartFormat): string {
  if (!Number.isFinite(value)) return '';
  switch (format) {
    case 'bytes':
      return formatBytes(value);
    case 'bytesPerSecond':
      return `${formatBytes(value)}/s`;
    case 'bitsPerSecond':
      return formatBitsPerSecond(value);
    case 'percent':
      return formatPercent(value, true);
    case 'cores':
      return formatCores(value, true);
    case 'milliseconds':
    case 'milliseconds-auto':
      return value >= 1000 ? `${(value / 1000).toFixed(1)}s` : `${Math.round(value)}`;
    default:
      return formatCompactNumber(value, true);
  }
}

export function formatKpiValue(value: number | undefined, format: ChartFormat): string {
  if (value === undefined || !Number.isFinite(value)) return '—';
  return formatAxisValue(value, format);
}

/** Portal card `formattedValue` rounds tiny CPU to "0"; keep local SI formatting. */
export function formatCardValue(
  data: { value?: number; formattedValue?: string } | undefined,
  format: MetricFormat
): string {
  if (format === 'number') return formatKpiValue(data?.value, format);
  return data?.formattedValue ?? formatKpiValue(data?.value, format);
}
