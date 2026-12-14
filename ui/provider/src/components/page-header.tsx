/**
 * staff-portal's detail-page header (`app/components/page-header/`): a bold
 * sans h1 with a muted description under it. Plugin pages use it so they
 * read like the portal's own resource pages. `meta` is an extra line under
 * the description for status and counts. (The host's version also takes
 * actions; no plugin page has any yet.)
 */
import { Text, Title } from '@datum-cloud/datum-ui/typography';
import { cn } from '@datum-cloud/datum-ui/utils';
import type { ReactNode } from 'react';

export function PageHeader({
  title,
  description,
  meta,
  className,
}: {
  title: ReactNode;
  description?: ReactNode;
  meta?: ReactNode;
  className?: string;
}) {
  return (
    <div className={cn('flex min-w-0 flex-col', className)} data-slot="page-header">
      <Title level={1} className="truncate">
        {title}
      </Title>
      {description && (
        <Text textColor="muted" className="truncate">
          {description}
        </Text>
      )}
      {meta && <div className="mt-2">{meta}</div>}
    </div>
  );
}
