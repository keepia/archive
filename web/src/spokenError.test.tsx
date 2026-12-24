// The repeat of a refused field's error for VoiceOver (pklnx/archivum#268),
// with fake timers: the delay is moved on, never waited for.
// Counter-proofs, each failing the test it stands at: named per test.
import { act, cleanup, render } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { speakDelay, useSpokenError } from "./spokenError";

let spoken: ReturnType<typeof useSpokenError>;
function Form() {
  spoken = useSpokenError();
  return <form>{spoken.region}</form>;
}

beforeEach(() => void vi.useFakeTimers());
afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

const show = () => {
  const { container, unmount } = render(<Form />);
  return { region: () => container.querySelector("[aria-live=assertive]"), unmount };
};
const pass = (ms: number) => act(() => void vi.advanceTimersByTime(ms));

// Counter-proofs: render the region only with a text; fill it at once.
it("the region is in place and empty before the first error, and holds it only after the delay", () => {
  const { region } = show();
  const before = region();
  expect(before?.textContent).toBe("");
  expect(before?.getAttribute("role")).toBeNull();
  act(() => spoken.speak("No such user."));
  pass(speakDelay - 1);
  expect(region()?.textContent).toBe("");
  pass(1);
  expect(region()?.textContent).toBe("No such user.");
  expect(region()).toBe(before);
});

// Counter-proof: drop the clearTimeout in quiet.
it("quiet before the delay: nothing is said", () => {
  const { region } = show();
  act(() => spoken.speak("No such user."));
  pass(speakDelay - 1);
  act(() => spoken.quiet());
  pass(speakDelay);
  expect(region()?.textContent).toBe("");
});

// Counter-proof: drop the setText("") in quiet.
it("quiet after the delay empties the region", () => {
  const { region } = show();
  act(() => spoken.speak("No such user."));
  pass(speakDelay);
  expect(region()?.textContent).toBe("No such user.");
  act(() => spoken.quiet());
  expect(region()?.textContent).toBe("");
});

// Counter-proof: drop the quiet() in speak.
it("the same error twice empties the region in between, so it is said twice", () => {
  const { region } = show();
  act(() => spoken.speak("No such user."));
  pass(speakDelay);
  act(() => spoken.speak("No such user."));
  expect(region()?.textContent).toBe("");
  pass(speakDelay);
  expect(region()?.textContent).toBe("No such user.");
});

// Counter-proof: drop the effect's cleanup.
it("leaves no timer behind when the form goes", () => {
  const { unmount } = show();
  act(() => spoken.speak("No such user."));
  expect(vi.getTimerCount()).toBe(1);
  unmount();
  expect(vi.getTimerCount()).toBe(0);
});
