import { cleanup, renderHook } from "@testing-library/react";
import { act } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { useFrameFocusClose } from "./useFrameFocusClose";

beforeEach(() => {
  vi.useFakeTimers();
});

afterEach(() => {
  cleanup();
  document.body.replaceChildren();
  vi.useRealTimers();
});

function focused(tag: "iframe" | "button") {
  const el = document.body.appendChild(document.createElement(tag));
  act(() => el.focus());
  expect(document.activeElement).toBe(el);
  return el;
}

const blur = () => act(() => void window.dispatchEvent(new Event("blur")));
/** The task after the blur, in which the hook looks at the active element. */
const nextTask = () => act(() => void vi.runAllTimers());

describe("useFrameFocusClose (#349, #134)", () => {
  it("closes when the window blurs with an iframe active (WebKit and Chromium order)", () => {
    const close = vi.fn();
    renderHook(() => useFrameFocusClose(true, close));
    focused("iframe");
    blur();
    nextTask();
    expect(close).toHaveBeenCalledTimes(1);
  });

  it("closes when the iframe becomes active only after the blur (Firefox order)", () => {
    const close = vi.fn();
    renderHook(() => useFrameFocusClose(true, close));
    const button = focused("button");
    // Firefox: the window blurs while the old element is still active ...
    blur();
    expect(document.activeElement).toBe(button);
    expect(close).not.toHaveBeenCalled();
    // ... and the frame becomes active afterwards, before the next task.
    focused("iframe");
    nextTask();
    expect(close).toHaveBeenCalledTimes(1);
  });

  it("stays open when the window blurs with another element active (tab switch)", () => {
    const close = vi.fn();
    renderHook(() => useFrameFocusClose(true, close));
    focused("button");
    blur();
    nextTask();
    expect(close).not.toHaveBeenCalled();
  });

  it("stays open when the window blurs with the body active and no frame ever gets the focus", () => {
    const close = vi.fn();
    renderHook(() => useFrameFocusClose(true, close));
    expect(document.activeElement).toBe(document.body);
    blur();
    nextTask();
    expect(close).not.toHaveBeenCalled();
  });

  it("does nothing while closed", () => {
    const close = vi.fn();
    renderHook(() => useFrameFocusClose(false, close));
    focused("iframe");
    blur();
    nextTask();
    expect(close).not.toHaveBeenCalled();
  });

  it("drops a pending check when the popover closes or unmounts before it runs", () => {
    const close = vi.fn();
    const { rerender, unmount } = renderHook(({ open }) => useFrameFocusClose(open, close), { initialProps: { open: true } });
    focused("iframe");
    blur();
    rerender({ open: false });
    nextTask();
    expect(close).not.toHaveBeenCalled();
    rerender({ open: true });
    blur();
    unmount();
    nextTask();
    expect(close).not.toHaveBeenCalled();
  });

  it("checks once after several blurs", () => {
    const close = vi.fn();
    renderHook(() => useFrameFocusClose(true, close));
    focused("iframe");
    blur();
    blur();
    nextTask();
    expect(close).toHaveBeenCalledTimes(1);
  });

  it("drops the listener on close and on unmount, and calls the latest callback", () => {
    const first = vi.fn();
    const second = vi.fn();
    const { rerender, unmount } = renderHook(({ open, close }) => useFrameFocusClose(open, close), { initialProps: { open: true, close: first } });
    focused("iframe");
    rerender({ open: true, close: second });
    blur();
    nextTask();
    expect(first).not.toHaveBeenCalled();
    expect(second).toHaveBeenCalledTimes(1);
    rerender({ open: false, close: second });
    blur();
    nextTask();
    expect(second).toHaveBeenCalledTimes(1);
    rerender({ open: true, close: second });
    unmount();
    blur();
    nextTask();
    expect(second).toHaveBeenCalledTimes(1);
  });
});
