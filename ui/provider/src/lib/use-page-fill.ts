/**
 * Lets a tab fill the rest of the page below the header and tabs, as
 * staff-portal's own Events and Audit Logs explorers do, using the host's
 * page-fill contract (staff-portal's `PluginComponentProps`): the filling
 * element is marked `data-page-fill` and is a growing flex column with
 * `contain: size` (so its rows don't stretch `<main>` past the viewport),
 * and everything between it and the plugin page's root is a growing flex
 * column too. The host's outlet wrappers then pass the marker up and grow,
 * down to the bottom of the viewport, with no measuring. The 28rem floor
 * keeps it usable on a short window, where the page scrolls instead.
 *
 * Hosts that predate the contract never pass the marker up, so nothing
 * around the page grows and the element would sit at its floor. On those,
 * and only once no ancestor has picked the marker up, it measures its own
 * top and takes `calc(100svh - <top>px)` instead.
 */
import { useLayoutEffect, useRef, useState, type CSSProperties } from 'react';

const MIN_HEIGHT = '28rem';

/** Applied with the marker; inline, as the host's CSS may lack the arbitrary-value classes. */
const FILL_STYLE: CSSProperties = { minHeight: MIN_HEIGHT, contain: 'size' };

/** Whether the host has passed the element's marker up to one of its ancestors. */
function hostFills(el: HTMLElement): boolean {
  return !!el.parentElement?.closest('[data-page-fill]');
}

export function usePageFill<T extends HTMLElement>(): {
  ref: React.RefObject<T | null>;
  /** Spread on the filling element, together with `flex flex-1 flex-col`. */
  props: { 'data-page-fill': ''; style: CSSProperties };
} {
  const ref = useRef<T>(null);
  /** The element's top on an older host; undefined while the host fills it. */
  const [fallbackTop, setFallbackTop] = useState<number>();

  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const update = () =>
      setFallbackTop(
        hostFills(el) ? undefined : Math.round(el.getBoundingClientRect().top + window.scrollY)
      );
    update();
    // The host marks its wrappers just after the page mounts; content above
    // can change height (a header line wrapping, a banner).
    const marks = new MutationObserver(update);
    marks.observe(document.body, {
      subtree: true,
      attributes: true,
      attributeFilter: ['data-page-fill'],
    });
    const sizes = new ResizeObserver(update);
    sizes.observe(document.body);
    window.addEventListener('resize', update);
    return () => {
      marks.disconnect();
      sizes.disconnect();
      window.removeEventListener('resize', update);
    };
  }, []);

  return {
    ref,
    props: {
      'data-page-fill': '',
      style:
        fallbackTop === undefined
          ? FILL_STYLE
          : { ...FILL_STYLE, height: `calc(100svh - ${fallbackTop}px)` },
    },
  };
}
