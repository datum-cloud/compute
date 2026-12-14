/**
 * Raw condition table (Type/Status/Reason/Message/Last Transition) — the
 * "why is this broken" surface this support view is built around. Shared by
 * the Workload conditions card, per-placement conditions, and the Instances
 * tab's per-row condition detail.
 */
import { StatusBadge } from './detail-list';
import { EMBEDDED_TABLE as T } from './list-table';
import type { Condition } from '../schema';
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@datum-cloud/datum-ui/table';
import { cn } from '@datum-cloud/datum-ui/utils';
import { formatDistanceToNowStrict } from 'date-fns';

function conditionBadgeType(status: Condition['status']): 'success' | 'danger' | 'muted' {
  if (status === 'True') return 'success';
  if (status === 'False') return 'danger';
  return 'muted';
}

export function ConditionsTable({ conditions }: { conditions: Condition[] }) {
  if (conditions.length === 0) {
    return <p className="text-muted-foreground text-sm">No conditions reported.</p>;
  }

  return (
    <div className={T.frame} data-testid="conditions-table">
      <Table>
        <TableHeader className={T.header}>
          <TableRow className={T.headerRow}>
            {['Type', 'Status', 'Reason', 'Message', 'Last Transition'].map((label) => (
              <TableHead key={label} className={T.headerCell}>
                {label}
              </TableHead>
            ))}
          </TableRow>
        </TableHeader>
        <TableBody className={T.body}>
          {conditions.map((c, index) => (
            <TableRow key={`${c.type}-${index}`} className={T.row}>
              <TableCell className={cn(T.cell, 'font-mono')}>{c.type}</TableCell>
              <TableCell className={T.cell}>
                <StatusBadge type={conditionBadgeType(c.status)}>{c.status}</StatusBadge>
              </TableCell>
              <TableCell className={cn(T.cell, 'font-mono')}>{c.reason ?? '—'}</TableCell>
              <TableCell className={cn(T.cell, 'max-w-md whitespace-normal')}>
                {c.message ?? '—'}
              </TableCell>
              <TableCell className={cn(T.cell, 'text-muted-foreground')}>
                {c.lastTransitionTime
                  ? formatDistanceToNowStrict(new Date(c.lastTransitionTime), { addSuffix: true })
                  : '—'}
              </TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </div>
  );
}
