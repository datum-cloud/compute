import type { ActivityCurrentUser } from "@datum-cloud/datum-ui/activity";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, test } from "vitest";
import { CurrentUserProvider, normalizeCurrentUser, useCurrentUser } from "./current-user";

/** What a feed under the provider would get from `useCurrentUser()`. */
function seenBelow(currentUser: unknown, { wrap = true } = {}): ActivityCurrentUser | undefined {
  let seen: ActivityCurrentUser | undefined | "unset" = "unset";
  function Probe() {
    seen = useCurrentUser();
    return null;
  }
  renderToStaticMarkup(
    wrap ? (
      <CurrentUserProvider currentUser={currentUser}>
        <Probe />
      </CurrentUserProvider>
    ) : (
      <Probe />
    ),
  );
  if (seen === "unset") throw new Error("probe did not render");
  return seen;
}

describe("normalizeCurrentUser", () => {
  test("keeps the uid and email the host passes", () => {
    expect(normalizeCurrentUser({ uid: "user-1", email: "me@example.com" })).toEqual({
      uid: "user-1",
      email: "me@example.com",
      username: undefined,
    });
  });

  test("names no one when the host passes nothing usable", () => {
    expect(normalizeCurrentUser(undefined)).toBeUndefined();
    expect(normalizeCurrentUser(null)).toBeUndefined();
    expect(normalizeCurrentUser("me@example.com")).toBeUndefined();
    expect(normalizeCurrentUser({})).toBeUndefined();
    expect(normalizeCurrentUser({ uid: "", email: "  " })).toBeUndefined();
    expect(normalizeCurrentUser({ uid: 42, email: false })).toBeUndefined();
  });

  test("drops fields that aren't strings but keeps the rest", () => {
    expect(normalizeCurrentUser({ uid: 42, email: "me@example.com" })).toEqual({
      uid: undefined,
      email: "me@example.com",
      username: undefined,
    });
  });
});

describe("CurrentUserProvider", () => {
  test("hands the host's user to activity feeds in nested routes", () => {
    expect(seenBelow({ uid: "user-1", email: "me@example.com" })).toMatchObject({
      uid: "user-1",
      email: "me@example.com",
    });
  });

  test("gives feeds no user on hosts that don't pass one", () => {
    expect(seenBelow(undefined)).toBeUndefined();
  });

  test("gives feeds no user outside an exposed page", () => {
    expect(seenBelow({ uid: "user-1" }, { wrap: false })).toBeUndefined();
  });
});
