/**
 * Key/value rows in the style of staff-portal's `DescriptionList`
 * (`app/components/description-list/`): a label column and a value column
 * with a divider between rows on desktop, label above value on mobile.
 */
import { Badge } from '@datum-cloud/datum-ui/badge';
import { cn } from '@datum-cloud/datum-ui/utils';
import { Fragment } from 'react';

export interface DetailListItem {
  label: React.ReactNode;
  content: React.ReactNode;
  hidden?: boolean;
}

export function DetailList({
  items,
  labelWidth = '25%',
  className,
}: {
  items: DetailListItem[];
  /** Width of the label column on desktop. Inline: plugins can't ship arbitrary Tailwind values. */
  labelWidth?: string;
  className?: string;
}) {
  const visible = items.filter((item) => !item.hidden);
  return (
    <dl
      className={cn('flex flex-col md:grid', className)}
      style={{ gridTemplateColumns: `${labelWidth} minmax(0, 1fr)` }}>
      {visible.map((item, index) => {
        const isLast = index === visible.length - 1;
        return (
          <Fragment key={index}>
            <dt
              className={cn(
                'text-muted-foreground text-sm',
                'pt-3 pb-1',
                'md:flex md:items-center md:py-2 md:pr-4',
                !isLast && 'md:border-b'
              )}>
              {item.label}
            </dt>
            <dd
              className={cn(
                'm-0 min-w-0 pb-3 text-sm wrap-break-word',
                'md:flex md:items-center md:py-2',
                !isLast && 'border-b md:border-b'
              )}>
              {item.content}
            </dd>
          </Fragment>
        );
      })}
    </dl>
  );
}

/** Compact status badge matching portal `BadgeStatus` sizing. */
export function StatusBadge({
  type,
  children,
}: {
  type: 'success' | 'warning' | 'danger' | 'info' | 'secondary' | 'muted' | 'primary';
  children: React.ReactNode;
}) {
  return (
    <div className="w-fit">
      <Badge
        type={type}
        theme="light"
        className="text-5xs flex cursor-default items-center gap-1.5 px-1 py-0.5 font-bold tracking-wide uppercase">
        {children}
      </Badge>
    </div>
  );
}
