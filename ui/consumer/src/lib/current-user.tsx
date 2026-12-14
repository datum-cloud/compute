/**
 * The signed-in user, as cloud-portal passes it to every exposed component
 * (`currentUser`, the same value the portal's own activity UI gives
 * datum-ui). An exposed page puts it in {@link CurrentUserProvider} so its
 * nested routes' Activity feeds can read it with {@link useCurrentUser}.
 * Hosts that predate the prop pass nothing, and the feeds then show every
 * actor by name.
 */
import type { ActivityCurrentUser } from '@datum-cloud/datum-ui/activity';
import { createContext, useContext, useMemo, type ReactNode } from 'react';

/** Props cloud-portal passes an exposed component. */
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

const CurrentUserContext = createContext<ActivityCurrentUser | undefined>(undefined);

/**
 * Shares the host's `currentUser` below an exposed page. The value stays the
 * same object while the user is the same, so a host that builds a new one on
 * every render doesn't re-render the feeds.
 */
export function CurrentUserProvider({
  currentUser,
  children,
}: {
  currentUser: unknown;
  children: ReactNode;
}) {
  const { uid, email, username } = normalizeCurrentUser(currentUser) ?? {};
  const value = useMemo(
    () => (uid || email || username ? { uid, email, username } : undefined),
    [uid, email, username]
  );
  return <CurrentUserContext.Provider value={value}>{children}</CurrentUserContext.Provider>;
}

/** The signed-in user, or undefined outside a provider or on hosts that don't pass one. */
export function useCurrentUser(): ActivityCurrentUser | undefined {
  return useContext(CurrentUserContext);
}
