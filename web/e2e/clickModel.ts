// A model of how Safari (WebKit) and Firefox on macOS treat focus on a mouse
// click, for the engines in CI (#335, S1 and S2). In those browsers a clicked button,
// link, checkbox or radio does not take the focus: the element that had it
// blurs on mousedown with no relatedTarget, and the focus goes to the body.
// Chromium focuses the clicked control instead, so a close-on-blur that
// forgets the null relatedTarget passes every plain Chromium test.
// App.test.tsx models the same in jsdom ("keeps the panel open when a click
// blurs the focus first (WebKit, Firefox on macOS)"); here it runs with the
// real order of the app's, Carbon's and flatpickr's listeners.
//
// What it models: the engines move the focus as the mousedown's default
// action, after every listener has seen the event. So a capture-phase
// mousedown listener, the first to run, cancels the browser's focus move for
// those controls (and for a label of a checkbox or radio), and a bubble-phase
// listener on window, the last to run, blurs the focused element (at the
// latest on mouseup, if a listener stopped the mousedown). The click itself
// still happens. What it does not model: the engines themselves (their event
// order, their focus rings, text fields, which do take the focus, or
// elements with a tabindex), so each check under it keeps a manual remainder
// in real Safari and Firefox.
//
// The model is applied in the webkit project too (#398): Playwright's WebKit
// is the Linux port, which focuses a clicked button as Chromium does; not
// focusing on click is macOS platform behaviour. user-panel.spec.ts checks
// the engine's own click focus without the model in both projects.
//
// A second, opt-in model (`focusAncestor`, keepia/archive#133) moves the
// focus to the nearest focusable ancestor instead of the body, as Safari does
// on macOS; see ClickModelOptions.
import type { Page } from "@playwright/test";

export type ClickModelOptions = {
  /**
   * The second model, of Safari on macOS (keepia/archive#133): the focus does
   * not go to the body but to the nearest focusable ancestor of the clicked
   * control (a `tabindex` element, searched from the control's parent; the
   * clicked control and form controls never take it), or to the body when
   * there is none. The reading pane's region is such an ancestor (App.tsx).
   * The move is a real focus change, so the element that had the focus gets
   * a blur and focusout with a relatedTarget, which Carbon's toggletip closes
   * on. As in the engine, a mousedown the app cancelled moves nothing. The
   * default model, with the body, stays as it is: filters.spec.ts and
   * user-panel.spec.ts assert it.
   */
  focusAncestor?: boolean;
};

/** Installs the model in every document the page loads from now on. */
export async function useClickModel(page: Page, options: ClickModelOptions = {}): Promise<void> {
  await page.addInitScript((ancestorModel: boolean) => {
    const controls = 'button, a[href], input[type="checkbox"], input[type="radio"]';
    let pending = false;
    // The element whose ancestors take the focus, and whether the app cancelled the mousedown.
    let clicked: Element | null = null;
    let appPrevented = false;
    const move = () => {
      if (!pending) return;
      pending = false;
      const active = document.activeElement;
      if (ancestorModel) {
        if (appPrevented) return;
        for (let el = clicked?.parentElement ?? null; el && el !== document.body; el = el.parentElement) {
          if (!el.matches("[tabindex]") || el.matches(controls + ", input, select, textarea")) continue;
          el.focus({ preventScroll: true });
          if (document.activeElement === el) return;
          break;
        }
      }
      if (active instanceof HTMLElement && active !== document.body) active.blur();
    };
    window.addEventListener(
      "mousedown",
      (e) => {
        const target = e.target instanceof Element ? e.target : null;
        const label = target?.closest("label");
        const control = target?.closest(controls) ?? (label?.control?.matches('input[type="checkbox"], input[type="radio"]') ? label.control : null);
        if (!control) return;
        clicked = target?.closest(controls) ? control : (label ?? null);
        // Watch for the app's own preventDefault, before cancelling the move ourselves.
        appPrevented = false;
        const cancel = e.preventDefault.bind(e);
        e.preventDefault = () => {
          appPrevented = true;
          cancel();
        };
        // No focus move on this mousedown, as in WebKit.
        cancel();
        pending = true;
      },
      { capture: true },
    );
    // After the listeners: the focus moves (to the body, or the nearest focusable ancestor).
    window.addEventListener("mousedown", move);
    window.addEventListener("mouseup", move, { capture: true });
  }, options.focusAncestor === true);
}

/** Whether nothing has the focus (the body has it), as the model leaves it after a mousedown on a control. */
export function focusOnBody(page: Page): Promise<boolean> {
  return page.evaluate(() => document.activeElement === document.body || document.activeElement === null);
}
