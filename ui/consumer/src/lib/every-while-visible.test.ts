import { afterEach, beforeEach, describe, expect, test, vi } from 'vitest';
import { everyWhileVisible } from './every-while-visible';

function fakePage(initial: DocumentVisibilityState) {
  const target = new EventTarget();
  const page = {
    visibilityState: initial,
    addEventListener: target.addEventListener.bind(target),
    removeEventListener: target.removeEventListener.bind(target),
    become(state: DocumentVisibilityState) {
      page.visibilityState = state;
      target.dispatchEvent(new Event('visibilitychange'));
    },
  };
  return page;
}

beforeEach(() => {
  vi.useFakeTimers();
});

afterEach(() => {
  vi.useRealTimers();
});

describe('a chart window timer', () => {
  test('ticks on the interval while the tab is showing', () => {
    const tick = vi.fn();
    everyWhileVisible(tick, 1_000, fakePage('visible'));

    vi.advanceTimersByTime(3_000);

    expect(tick).toHaveBeenCalledTimes(3);
  });

  test('stays still while the tab is hidden', () => {
    const tick = vi.fn();
    everyWhileVisible(tick, 1_000, fakePage('hidden'));

    vi.advanceTimersByTime(3_000);

    expect(tick).not.toHaveBeenCalled();
  });

  test('catches up as soon as the tab returns', () => {
    const tick = vi.fn();
    const page = fakePage('hidden');
    everyWhileVisible(tick, 1_000, page);

    page.become('visible');

    expect(tick).toHaveBeenCalledTimes(1);
  });

  test('does nothing after it is stopped', () => {
    const tick = vi.fn();
    const page = fakePage('visible');
    const stop = everyWhileVisible(tick, 1_000, page);

    stop();
    vi.advanceTimersByTime(3_000);
    page.become('visible');

    expect(tick).not.toHaveBeenCalled();
  });
});
