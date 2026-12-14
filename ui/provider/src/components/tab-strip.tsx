/**
 * The segmented tab strip staff-portal's detail pages use
 * (`app/features/milo/components/page/tab-strip.tsx`, under the sticky
 * `EntityTabNav`), with the same class strings so it renders identically
 * from the host's CSS. The host's tabs are routes; a plugin page is one
 * route, so these are buttons and the open tab lives in `?tab=`, which keeps
 * a shared link (and each explorer's own URL state) on the right tab.
 */
import { cn } from '@datum-cloud/datum-ui/utils';
import { useCallback } from 'react';
import { useSearchParams } from 'react-router';

const stripClass = 'bg-border/50 flex items-center gap-1 overflow-x-auto rounded-lg p-1';
const itemClass =
  'flex items-center gap-2 rounded-md px-4 py-2 text-sm font-normal whitespace-nowrap transition-colors';
const activeClass = 'bg-card text-primary';
const idleClass = 'text-foreground hover:bg-card/60 hover:text-primary';

/** staff-portal's `HEADER_STACK_H`: the navbar and context bar the strip sticks under. */
const HEADER_STACK_H = 92;

const TAB_PARAM = 'tab';

function tabSlug(tab: string): string {
  return tab.toLowerCase().replace(/\s+/g, '-');
}

/** The open tab from `?tab=`, falling back to the first. */
export function useTabParam<T extends string>(tabs: readonly T[]): [T, (tab: T) => void] {
  const [searchParams, setSearchParams] = useSearchParams();
  const slug = searchParams.get(TAB_PARAM);
  const current = tabs.find((tab) => tabSlug(tab) === slug) ?? tabs[0];
  const setTab = useCallback(
    (tab: T) =>
      setSearchParams(
        (prev) => {
          const next = new URLSearchParams(prev);
          if (tab === tabs[0]) next.delete(TAB_PARAM);
          else next.set(TAB_PARAM, tabSlug(tab));
          return next;
        },
        { preventScrollReset: true }
      ),
    [setSearchParams, tabs]
  );
  return [current, setTab];
}

export function TabStrip<T extends string>({
  tabs,
  value,
  onChange,
  label,
}: {
  tabs: readonly T[];
  value: T;
  onChange: (tab: T) => void;
  label: string;
}) {
  return (
    <div className="bg-card sticky z-20 px-4 py-3" style={{ top: HEADER_STACK_H }}>
      <nav className={stripClass} role="tablist" aria-label={label}>
        {tabs.map((tab) => (
          <button
            key={tab}
            type="button"
            role="tab"
            aria-selected={tab === value}
            onClick={() => onChange(tab)}
            className={cn(itemClass, tab === value ? activeClass : idleClass)}>
            {tab}
          </button>
        ))}
      </nav>
    </div>
  );
}
