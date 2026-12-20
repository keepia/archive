import { useEffect, useRef, type RefObject } from "react";

/**
 * Closes a controlled Carbon Popover on Escape wherever the focus is, and
 * puts the focus back on its trigger (pklnx/archivum#133). Carbon closes a
 * Popover on Escape only when the key press happens inside its content, and
 * the trigger counts as outside. In Safari on macOS a mouse click does not
 * focus a button: the focus goes to the nearest focusable ancestor, or to the
 * body, so after a click Carbon's handler never sees the Escape.
 *
 * Two listeners, both only while the popover is open: one on the document,
 * in the bubble phase, so a component that handles Escape itself first (the
 * date picker's calendar, which prevents the default) keeps it; and one on
 * the trigger itself, which sees the key before any React handler above it.
 * An icon button's tooltip is open while the trigger has the focus, and it
 * stops that Escape from reaching the document. A handled Escape is
 * prevented, so the other listener leaves it. `close` is read through a ref,
 * so a new function each render does not re-attach them.
 */
export function useEscapeClose(open: boolean, close: () => void, trigger: RefObject<HTMLElement | null>) {
  const closeRef = useRef(close);
  closeRef.current = close;
  useEffect(() => {
    if (!open) return;
    const button = trigger.current;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key !== "Escape" || e.defaultPrevented) return;
      e.preventDefault();
      closeRef.current();
      button?.focus();
    };
    document.addEventListener("keydown", onKeyDown);
    button?.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("keydown", onKeyDown);
      button?.removeEventListener("keydown", onKeyDown);
    };
  }, [open, trigger]);
}
