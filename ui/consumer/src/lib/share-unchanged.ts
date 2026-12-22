/**
 * React Query keeps the previous objects for the parts of a result that didn't
 * change, so a poll that finds nothing new re-renders nothing. It compares
 * anything that isn't a plain object or array by reference, though, and the
 * adapters build new `Date`s on every read. Reusing the previous `Date` for the
 * same instant lets the rest of the comparison work.
 */
import { replaceEqualDeep } from '@tanstack/react-query';

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && Object.getPrototypeOf(value) === Object.prototype;
}

/** A copy of `next` holding `previous`'s `Date` wherever both mean the same instant. */
function withPreviousDates(previous: unknown, next: unknown): unknown {
  if (next instanceof Date) {
    return previous instanceof Date && previous.getTime() === next.getTime() ? previous : next;
  }
  if (Array.isArray(next)) {
    const before = Array.isArray(previous) ? previous : [];
    return next.map((item, index) => withPreviousDates(before[index], item));
  }
  if (isPlainObject(next)) {
    const before = isPlainObject(previous) ? previous : {};
    return Object.fromEntries(
      Object.entries(next).map(([key, value]) => [key, withPreviousDates(before[key], value)])
    );
  }
  return next;
}

export function shareUnchanged(previous: unknown, next: unknown): unknown {
  return replaceEqualDeep(previous, withPreviousDates(previous, next));
}
