// The focus moves of a dialog that opens on a key press (pklnx/archivum#254).
import { expect, type Locator } from "@playwright/test";

export interface Opening {
  /**
   * What took the focus, in order: "dialog" or the field's label, and how
   * many of the calendars in the document at the end were there by then
   * (Carbon's date pickers rebuild theirs while the dialog opens).
   */
  moves: { target: string; calendars: number }[];
  /** The calendars in the document at the end, and how many of them are open. */
  calendars: number;
  open: number;
}

/**
 * Presses Enter on the button and returns the focus moves from the click it
 * makes to the next task: everything later, from a timer or a frame, is not
 * in it. The recording is installed before the key press.
 */
export async function openByKeyboard(button: Locator): Promise<Opening> {
  await button.focus();
  await expect(button).toBeFocused();
  const opening = await button.evaluateHandle(() => {
    const calendars = () => [...document.querySelectorAll(".flatpickr-calendar")];
    const seen: { target: string; calendars: Element[] }[] = [];
    const record = (e: FocusEvent) => {
      const el = e.target as HTMLInputElement;
      seen.push({ target: el.getAttribute("role") === "dialog" ? "dialog" : (el.labels?.[0]?.textContent ?? el.tagName), calendars: calendars() });
    };
    const done = new Promise<Opening>((resolve) => {
      const onClick = () => {
        document.addEventListener("focusin", record, true);
        setTimeout(() => {
          document.removeEventListener("focusin", record, true);
          const last = calendars();
          resolve({
            moves: seen.map((m) => ({ target: m.target, calendars: last.filter((c) => m.calendars.includes(c)).length })),
            calendars: last.length,
            open: last.filter((c) => c.classList.contains("open")).length,
          });
        }, 0);
      };
      document.addEventListener("click", onClick, { capture: true, once: true });
    });
    // In an object: a handle to the promise itself would wait for it.
    return { done };
  });
  await button.press("Enter");
  return opening.evaluate((o) => o.done);
}
