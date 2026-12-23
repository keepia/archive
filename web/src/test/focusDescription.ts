import { afterEach } from "vitest";

const stops: (() => void)[] = [];
afterEach(() => {
  for (const stop of stops.splice(0)) stop();
});

/**
 * What each element's aria-describedby resolves to at the moment it gets the
 * focus (its last focus), as a screen reader reads it then
 * (pklnx/archivum#234). Stops after the test.
 */
export function recordDescriptionAtFocus(): Map<Element, string> {
  const seen = new Map<Element, string>();
  const record = (e: FocusEvent) => {
    const el = e.target as Element;
    const ids = (el.getAttribute?.("aria-describedby") ?? "").split(/\s+/).filter(Boolean);
    seen.set(el, ids.map((id) => document.getElementById(id)?.textContent ?? "").join(" "));
  };
  document.addEventListener("focusin", record);
  stops.push(() => document.removeEventListener("focusin", record));
  return seen;
}
