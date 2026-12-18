// Carbon's breakpoints (@carbon/layout 11: md 42rem, lg 66rem). From lg up
// the shell's SideNav is a rail and the mail view shows the folder column;
// below lg both are overlays. layout.css uses the same widths, and Carbon's
// own CSS ends "below lg" at 65.98rem.
import { useSyncExternalStore } from "react";

export const lg = "(min-width: 66rem)";

/** Carbon's md. From here up a settings table shows its secondary columns (layout.css, .app-wide-only). */
export const md = "(min-width: 42rem)";

/**
 * Where the header shows the user actions as icons with tooltips (#488),
 * else the user panel with icon and text: from md up, and only with hover,
 * since a tooltip is an icon's only visible text. Touch tablets keep the panel.
 */
export const headerActions = "(min-width: 42rem) and (hover: hover)";

/** From here up the mail view shows the list and the reading pane side by side (layout.css). */
export const twoPane = "(min-width: 48rem)";

/** Below this width the Legal holds filter is an icon-only button; above it carries its label (#122). */
export const narrowToolbar = "(max-width: 21.99rem)";

/** Whether a media query matches right now. False without matchMedia. */
export function matchesNow(query: string): boolean {
  return typeof window.matchMedia === "function" && window.matchMedia(query).matches;
}

/** Whether a media query matches, following changes (resize, rotation). False without matchMedia. */
export function useMediaQuery(query: string): boolean {
  return useSyncExternalStore(
    (changed) => {
      const mql = typeof window.matchMedia === "function" ? window.matchMedia(query) : null;
      mql?.addEventListener("change", changed);
      return () => mql?.removeEventListener("change", changed);
    },
    () => (typeof window.matchMedia === "function" ? window.matchMedia(query).matches : false),
  );
}
