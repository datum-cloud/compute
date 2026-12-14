/**
 * The signed-in staff member, as staff-portal passes it to every exposed
 * component (`currentUser`, the same value its own activity pages give
 * datum-ui). Hosts that predate the prop pass nothing, and the feed then
 * shows every actor by name.
 */
import type { ActivityCurrentUser } from '@datum-cloud/datum-ui/activity';
import { useMemo } from 'react';

/** Props staff-portal passes an exposed page component. */
export interface HostPageProps {
  currentUser?: ActivityCurrentUser;
}

function nonEmpty(value: unknown): string | undefined {
  return typeof value === 'string' && value.trim() !== '' ? value : undefined;
}

/** The host's value with only the fields datum-ui matches on; undefined when it names no one. */
export function normalizeCurrentUser(value: unknown): ActivityCurrentUser | undefined {
  if (!value || typeof value !== 'object') return undefined;
  const record = value as Record<string, unknown>;
  const user: ActivityCurrentUser = {
    uid: nonEmpty(record.uid),
    email: nonEmpty(record.email),
    username: nonEmpty(record.username),
  };
  return user.uid || user.email || user.username ? user : undefined;
}

/**
 * {@link normalizeCurrentUser}, kept stable while the user is the same, so a
 * host that builds a new object on every render doesn't re-render the feed.
 */
export function useHostCurrentUser(value: unknown): ActivityCurrentUser | undefined {
  const user = normalizeCurrentUser(value);
  const { uid, email, username } = user ?? {};
  return useMemo(
    () => (uid || email || username ? { uid, email, username } : undefined),
    [uid, email, username]
  );
}
