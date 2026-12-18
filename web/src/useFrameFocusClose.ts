import { useEffect, useRef } from "react";

/**
 * Closes a popover when the focus moves into an iframe (the mail frame,
 * #349). A click into a same-origin frame reaches no listener of this
 * window: Carbon's outside-click handler never fires, the blur has no
 * relatedTarget, and Escape goes to the frame's document. The window's
 * blur does fire then, but Firefox fires it while the body is still the
 * active element and makes the frame active afterwards (WebKit and Chromium
 * have the frame active at the blur). So the check runs one task after the
 * blur (#134). A tab switch also blurs the window, but leaves the active
 * element where it was, so the popover stays. The listener exists only
 * while the popover is open; a pending check is dropped with it.
 */
export function useFrameFocusClose(open: boolean, close: () => void) {
  const closeRef = useRef(close);
  closeRef.current = close;
  useEffect(() => {
    if (!open) return;
    let pending: ReturnType<typeof setTimeout> | undefined;
    const onBlur = () => {
      clearTimeout(pending);
      pending = setTimeout(() => {
        if (document.activeElement instanceof HTMLIFrameElement) closeRef.current();
      }, 0);
    };
    window.addEventListener("blur", onBlur);
    return () => {
      window.removeEventListener("blur", onBlur);
      clearTimeout(pending);
    };
  }, [open]);
}
