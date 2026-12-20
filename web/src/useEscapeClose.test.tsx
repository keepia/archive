import { cleanup, renderHook } from "@testing-library/react";
import { act } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { useEscapeClose } from "./useEscapeClose";

afterEach(() => {
  cleanup();
  document.body.replaceChildren();
});

function setup(open = true, close: () => void = vi.fn()) {
  const trigger = document.body.appendChild(document.createElement("button"));
  const ref = { current: trigger };
  const hook = renderHook((p: { open: boolean; close: () => void }) => useEscapeClose(p.open, p.close, ref), { initialProps: { open, close } });
  return { trigger, hook, close };
}

/** Returns false when a listener prevented the default. */
const press = (key: string, target: EventTarget = document.body) => {
  let result = true;
  act(() => {
    result = target.dispatchEvent(new KeyboardEvent("keydown", { key, bubbles: true, cancelable: true }));
  });
  return result;
};

describe("useEscapeClose (pklnx/archivum#133)", () => {
  it("closes on Escape with the focus on the body, and focuses the trigger", () => {
    const { trigger, close } = setup();
    expect(document.activeElement).toBe(document.body);
    press("Escape");
    expect(close).toHaveBeenCalledTimes(1);
    expect(document.activeElement).toBe(trigger);
  });

  it("closes on Escape on the trigger even when a handler above it stops the key (an open tooltip does)", () => {
    const { trigger, close } = setup();
    const stop = (e: Event) => e.stopPropagation();
    document.body.addEventListener("keydown", stop);
    press("Escape", trigger);
    document.body.removeEventListener("keydown", stop);
    expect(close).toHaveBeenCalledTimes(1);
    expect(document.activeElement).toBe(trigger);
  });

  it("handles one Escape on the trigger once", () => {
    const { close } = setup();
    const { body } = document;
    expect(press("Escape", body.firstElementChild!)).toBe(false);
    expect(close).toHaveBeenCalledTimes(1);
  });

  it("does nothing while closed", () => {
    const { trigger, close } = setup(false);
    press("Escape");
    expect(close).not.toHaveBeenCalled();
    expect(document.activeElement).not.toBe(trigger);
  });

  it("leaves an Escape that a component already handled", () => {
    const { trigger, close } = setup();
    const handled = (e: Event) => e.preventDefault();
    document.body.addEventListener("keydown", handled);
    press("Escape");
    document.body.removeEventListener("keydown", handled);
    expect(close).not.toHaveBeenCalled();
    expect(document.activeElement).not.toBe(trigger);
  });

  it("ignores other keys", () => {
    const { close } = setup();
    press("Enter");
    press("a");
    expect(close).not.toHaveBeenCalled();
  });

  it("removes the listener when the popover closes and when the component unmounts", () => {
    const { hook, close } = setup();
    hook.rerender({ open: false, close });
    press("Escape");
    expect(close).not.toHaveBeenCalled();
    hook.rerender({ open: true, close });
    press("Escape");
    expect(close).toHaveBeenCalledTimes(1);
    hook.unmount();
    press("Escape");
    expect(close).toHaveBeenCalledTimes(1);
  });

  it("calls the latest close without attaching the listener again", () => {
    const add = vi.spyOn(document, "addEventListener");
    const first = vi.fn();
    const second = vi.fn();
    const { hook } = setup(true, first);
    const attached = add.mock.calls.filter(([type]) => type === "keydown").length;
    hook.rerender({ open: true, close: second });
    press("Escape");
    expect(first).not.toHaveBeenCalled();
    expect(second).toHaveBeenCalledTimes(1);
    expect(add.mock.calls.filter(([type]) => type === "keydown").length).toBe(attached);
    add.mockRestore();
  });
});
