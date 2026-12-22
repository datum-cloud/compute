type Page = Pick<Document, 'visibilityState' | 'addEventListener' | 'removeEventListener'>;

/**
 * Calls `tick` every `intervalMs` while the tab is showing, and once when it
 * comes back. For chart windows: each one that moves is a new query, which runs
 * even in a hidden tab, where React Query's own polling would have paused.
 * Returns the stop function.
 */
export function everyWhileVisible(
  tick: () => void,
  intervalMs: number,
  page: Page = document
): () => void {
  const onTimer = () => {
    if (page.visibilityState !== 'hidden') tick();
  };
  const onVisibilityChange = () => {
    if (page.visibilityState === 'visible') tick();
  };
  const timer = setInterval(onTimer, intervalMs);
  page.addEventListener('visibilitychange', onVisibilityChange);
  return () => {
    clearInterval(timer);
    page.removeEventListener('visibilitychange', onVisibilityChange);
  };
}
