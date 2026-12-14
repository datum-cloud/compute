/**
 * The card list table of staff-portal's own list pages (`ListTable` in
 * `app/features/milo/components/page/list-table.tsx`, `card` layout with the
 * `tab` inset): a bordered card with a borderless search bar, then a dense
 * table with a mist header and column dividers. The class strings are the
 * host's own (`app/features/milo/lib/card-chrome.ts`), so they are in its
 * compiled CSS; see ui/CLAUDE.md.
 *
 * Sorting and search run on datum-ui's `DataTable.Client`. There is no
 * pagination: these lists are short (one project's workloads, one workload's
 * instances), so every row shows.
 */
import { type ColumnDef } from '../lib/table';
import { DataTable } from '@datum-cloud/datum-ui/data-table';
import { cn } from '@datum-cloud/datum-ui/utils';
import type { DataTableFeatures } from '@datum-cloud/datum-ui/data-table';
import type { Column, RowData } from '@tanstack/react-table';
import { SearchIcon } from 'lucide-react';
import type { ReactNode } from 'react';

/** Above any list here, so every row is on the one page. */
const PAGE_SIZE = 500;

const SECTION_CARD_CHROME = 'bg-card text-card-foreground rounded-xl border border-card-border';
const containerClass = 'flex min-h-0 flex-1 flex-col overflow-hidden';
// [&>div]:overflow-visible neutralises the table's own overflow wrapper so the
// sticky header resolves to this scroller; border-separate keeps its border.
const contentClassName =
  'min-h-0 flex-1 overflow-auto [&>div]:overflow-visible [&_table]:border-separate [&_table]:border-spacing-0';
const headerClassName = '[&_tr]:border-0';
const headerRowClassName = 'border-0 hover:bg-transparent';
const headerCellClassNameBase = cn(
  'sticky top-0 z-10 h-9 border-b border-table-line bg-table-surface px-4',
  'text-xs leading-4 font-normal tracking-normal text-foreground/60 uppercase',
  'dark:border-border dark:bg-muted dark:text-muted-foreground'
);
const bodyClassName = '[&_tr:last-child>td]:border-b-0';
const rowClassName = 'border-0 hover:bg-muted/30';
const cellClassName = 'border-b border-border px-4 py-2 text-sm';
// Vertical dividers between columns; the last column has no outer edge to mark.
const columnBorderClass = 'border-r last:border-r-0';
/**
 * The same look for a table built from datum-ui's `Table` parts (one with
 * expandable rows, which `DataTable` doesn't do): `frame` on the card,
 * `content` on a wrapper around the `<Table>`, and the rest on its parts.
 */
export const LIST_TABLE = {
  frame: cn(containerClass, SECTION_CARD_CHROME, 'rounded-md'),
  content: contentClassName,
  header: headerClassName,
  headerRow: headerRowClassName,
  headerCell: cn(headerCellClassNameBase, columnBorderClass),
  body: bodyClassName,
  row: rowClassName,
  cell: cn(cellClassName, columnBorderClass),
} as const;

/**
 * A table nested in a card (the host's `TableCard` frame and embedded
 * header): a thin bordered frame, a lighter, shorter header and small text.
 */
export const EMBEDDED_TABLE = {
  frame: 'dark:border-border overflow-hidden rounded-sm border border-table-line',
  header: headerClassName,
  headerRow: headerRowClassName,
  headerCell: cn(
    'h-8 border-b border-table-line bg-table-surface-subtle/50 px-4',
    'text-2xs leading-4 font-normal tracking-normal text-foreground/60 uppercase',
    'dark:border-border dark:bg-muted dark:text-muted-foreground'
  ),
  body: bodyClassName,
  row: rowClassName,
  cell: 'border-b border-table-line px-4 py-2 text-xs dark:border-border',
} as const;

const searchClassName =
  'h-10 border-0 bg-transparent pl-9 shadow-none focus-visible:shadow-none focus-visible:ring-0';

/**
 * The host's sort carets (`ListColumnHeader`): two small chevrons, the
 * inactive one dimmed. Arbitrary insets are fine here: they are the host's
 * own class strings.
 */
function SortIcon({ sorted }: { sorted: false | 'asc' | 'desc' }) {
  const caret = (path: string, inset: string, on: boolean) => (
    <svg
      viewBox="0 0 5.28572 3.25"
      fill="none"
      className={cn('absolute overflow-visible', inset, on ? 'opacity-100' : 'opacity-35')}>
      <path d={path} stroke="#90969C" strokeLinecap="round" strokeLinejoin="round" />
    </svg>
  );
  return (
    <span className="relative h-3.75 w-1.25 shrink-0" aria-hidden>
      {caret(
        'M0.5 2.75L2.64286 0.5L4.78571 2.75',
        'inset-[26.66%_6.67%_58.34%_7.62%]',
        sorted !== 'desc'
      )}
      {caret(
        'M0.5 0.5L2.64286 2.75L4.78571 0.5',
        'inset-[61.66%_6.67%_23.34%_7.62%]',
        sorted !== 'asc'
      )}
    </span>
  );
}

/** A sortable column header in the host's style (`ListColumnHeader`): uppercase, with sort carets. */
export function SortableHeader<TData extends RowData, TValue>({
  column,
  title,
}: {
  column: Column<DataTableFeatures, TData, TValue>;
  title: string;
}) {
  const sorted = column.getIsSorted();
  return (
    <div className="flex items-center" data-slot="dt-column-header">
      <button
        type="button"
        className={cn(
          'inline-flex h-9 cursor-pointer items-center gap-2',
          'text-xs leading-4 font-normal tracking-normal text-inherit uppercase',
          'hover:text-foreground'
        )}
        onClick={column.getToggleSortingHandler()}
        aria-label={`Sort by ${title}${sorted === 'asc' ? ', sorted ascending' : sorted === 'desc' ? ', sorted descending' : ''}`}>
        <span>{title}</span>
        <SortIcon sorted={sorted} />
      </button>
    </div>
  );
}

export function ListTableCard<TData extends RowData>({
  data,
  columns,
  getRowId,
  searchPlaceholder,
  searchFn,
  emptyMessage,
  defaultSort,
  testId,
}: {
  data: TData[];
  // createColumnHelper yields ColumnDef<TData, any>, one TValue per column.
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  columns: ColumnDef<TData, any>[];
  getRowId: (row: TData) => string;
  searchPlaceholder: string;
  searchFn: (row: TData, search: string) => boolean;
  emptyMessage: ReactNode;
  defaultSort?: { id: string; desc: boolean }[];
  testId?: string;
}) {
  return (
    <DataTable.Client<TData>
      data={data}
      // Each column's own TValue is narrower than the element type wanted
      // here; the host's ListTable casts the same way.
      columns={columns as ColumnDef<TData, unknown>[]}
      getRowId={getRowId}
      searchFn={searchFn}
      defaultSort={defaultSort}
      pageSize={PAGE_SIZE}
      className={LIST_TABLE.frame}>
      <div className="flex shrink-0 items-center gap-1 border-b pr-2" data-testid={testId}>
        <div className="relative min-w-0 flex-1">
          <SearchIcon className="text-muted-foreground absolute top-1/2 left-3 size-4 -translate-y-1/2" />
          <DataTable.Search placeholder={searchPlaceholder} className={searchClassName} />
        </div>
      </div>
      <DataTable.Content
        className={LIST_TABLE.content}
        headerClassName={LIST_TABLE.header}
        headerRowClassName={LIST_TABLE.headerRow}
        headerCellClassName={LIST_TABLE.headerCell}
        bodyClassName={LIST_TABLE.body}
        rowClassName={LIST_TABLE.row}
        cellClassName={LIST_TABLE.cell}
        emptyMessage={emptyMessage}
      />
    </DataTable.Client>
  );
}
