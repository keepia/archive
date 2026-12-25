// The repeat of a refused field's error for VoiceOver (pklnx/archivum#268,
// pklnx/archivum#241; the fields' own part is in fields.test.tsx),
// with fake timers: the delay is moved on, never waited for.
// Counter-proofs, each failing the test it stands at: named per test.
import { act, cleanup, fireEvent, render } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { resetTyping, speakDelay, typingPause, useSpokenError } from "./spokenError";

let spoken: ReturnType<typeof useSpokenError>;
function Form() {
  spoken = useSpokenError();
  return <form>{spoken.region}</form>;
}

beforeEach(() => {
  vi.useFakeTimers();
  resetTyping();
});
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

/** A form with a text field to type in, and its region. */
const typed = () => {
  const { container } = render(
    <>
      <Form />
      <input />
    </>,
  );
  return { region: () => container.querySelector("[aria-live=assertive]")?.textContent, input: container.querySelector("input")! };
};

// Counter-proof: speakDelay alone in speak.
it("after typing it waits until typingPause after the last key", () => {
  const { region, input } = typed();
  fireEvent.input(input, { target: { value: "k" } });
  pass(1000);
  fireEvent.input(input, { target: { value: "ki" } });
  pass(300);
  act(() => spoken.speak("No such user."));
  pass(typingPause - 301);
  expect(region()).toBe("");
  pass(1);
  expect(region()).toBe("No such user.");
});

// Counter-proof: speak without the lower bound speakDelay.
it("at the end of the pause it still waits speakDelay", () => {
  const { region, input } = typed();
  fireEvent.input(input, { target: { value: "k" } });
  pass(typingPause - 10);
  act(() => spoken.speak("No such user."));
  pass(speakDelay - 1);
  expect(region()).toBe("");
  pass(1);
  expect(region()).toBe("No such user.");
});

// Counter-proof: drop the InputEvent check in the listener.
it("an input event that is no typing (a calendar, a checkbox, a select) does not lengthen the wait", () => {
  const { region, input } = typed();
  act(() => void input.dispatchEvent(new Event("input", { bubbles: true })));
  act(() => spoken.speak("No such user."));
  pass(speakDelay);
  expect(region()).toBe("No such user.");
});

// Counter-proof: drop the compositionend listener.
it("the end of an IME composition counts as a key", () => {
  const { region, input } = typed();
  fireEvent.compositionEnd(input);
  act(() => spoken.speak("No such user."));
  pass(typingPause - 1);
  expect(region()).toBe("");
  pass(1);
  expect(region()).toBe("No such user.");
});

// Counter-proof: drop the last?.() in speak.
it("a second form's error ends the first one's, waiting or said", () => {
  const hooks: ReturnType<typeof useSpokenError>[] = [];
  function Two({ i }: { i: number }) {
    hooks[i] = useSpokenError();
    return hooks[i].region;
  }
  const { container } = render(
    <>
      <Two i={0} />
      <Two i={1} />
    </>,
  );
  const texts = () => [...container.querySelectorAll("[aria-live=assertive]")].map((r) => r.textContent);
  act(() => hooks[0]!.speak("First."));
  act(() => hooks[1]!.speak("Second."));
  pass(speakDelay);
  expect(texts()).toEqual(["", "Second."]);
  act(() => hooks[0]!.speak("First."));
  expect(texts()).toEqual(["", ""]);
  pass(speakDelay);
  expect(texts()).toEqual(["First.", ""]);
});
