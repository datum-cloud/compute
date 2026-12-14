/**
 * staff-portal's `SectionCard` (`app/features/milo/components/page/
 * section-card.tsx`): the flat rounded card its resource pages are built
 * from, with a medium-weight title, an optional right-aligned action and
 * 16px padding. Same class strings, so it renders from the host's CSS.
 */
import { Card, CardContent, CardHeader, CardTitle } from '@datum-cloud/datum-ui/card';
import { cn } from '@datum-cloud/datum-ui/utils';
import type { ReactNode } from 'react';

const SECTION_CARD_CHROME = 'bg-card text-card-foreground rounded-xl border border-card-border';

export function SectionCard({
  title,
  action,
  className,
  contentClassName,
  testId,
  children,
}: {
  title?: ReactNode;
  action?: ReactNode;
  className?: string;
  contentClassName?: string;
  testId?: string;
  children: ReactNode;
}) {
  const hasHeader = title != null || action != null;
  return (
    <Card
      className={cn(SECTION_CARD_CHROME, 'gap-0 py-0', className)}
      data-slot="section-card"
      data-testid={testId}>
      {hasHeader && (
        <CardHeader className="flex flex-row items-center justify-between gap-3 space-y-0 px-4 pt-4 pb-0">
          <div className="min-w-0 flex-1 space-y-1">
            {title != null && (
              <CardTitle className="flex items-center gap-2 text-base font-medium">
                {title}
              </CardTitle>
            )}
          </div>
          {action != null && <div className="shrink-0">{action}</div>}
        </CardHeader>
      )}
      <CardContent className={cn('px-4 pb-4', hasHeader ? 'pt-3' : 'pt-4', contentClassName)}>
        {children}
      </CardContent>
    </Card>
  );
}

/** A count after a card title, e.g. "Instances (4)". */
export function TitleCount({ count }: { count: number }) {
  return <span className="text-muted-foreground font-normal">({count})</span>;
}
