/** The line and fill of a `MetricSparkline`, in its own chunk with the chart library. */
import { Area, AreaChart, YAxis } from 'recharts';

export default function SparkArea({
  rows,
  dataKey,
  color,
  height,
  yMax,
  gradientId,
}: {
  rows: Array<Record<string, number | string>>;
  dataKey: string;
  color: string;
  height: number;
  yMax: number;
  gradientId: string;
}) {
  return (
    <AreaChart
      data={rows}
      responsive
      width="100%"
      height={height}
      margin={{ top: 2, right: 0, left: 0, bottom: 2 }}>
      <defs>
        <linearGradient id={gradientId} x1="0" y1="0" x2="0" y2="1">
          <stop offset="0%" stopColor={color} stopOpacity={0.3} />
          <stop offset="100%" stopColor={color} stopOpacity={0} />
        </linearGradient>
      </defs>
      <YAxis hide domain={[0, yMax]} />
      <Area
        type="monotone"
        dataKey={dataKey}
        stroke={color}
        strokeWidth={1.5}
        fill={`url(#${gradientId})`}
        fillOpacity={1}
        dot={false}
        activeDot={false}
        isAnimationActive={false}
      />
    </AreaChart>
  );
}
