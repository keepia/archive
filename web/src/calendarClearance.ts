// Keeps an open date calendar clear of the soft keyboard (#125).
//
// flatpickr places its calendar (appended to the body) under the field in
// document coordinates and learns of nothing but a `window` resize. On a
// phone the keyboard shrinks the visual viewport only: the layout viewport
// and `window.innerHeight` stay, no resize event fires, and the keyboard
// covers the calendar's last rows. This module reads the visual viewport
// and corrects what is covered: it scrolls the field's own scroll
// container, then moves the calendar by itself, and it holds the calendar's
// top below the view's top (a calendar above a low field, in a view the
// browser panned to the focused field, #150). It never resizes the layout
// and never touches zoom or the window's scroll position.

/** What the helper changes: px of container scroll, px of calendar lift (both >= 0). */
export interface Clearance {
  scroll: number;
  lift: number;
}

/** The part of the calendar that is covered, from `top` and the measured `height`, by `rest` px: how far it is lifted. */
export function liftFor(rest: number, top: number, height: number, view: { top: number; bottom: number }, gap = 8): number {
  if (rest <= 0) return 0;
  // The calendar alone fits: its bottom ends at the visible bottom less the gap.
  if (height + 2 * gap <= view.bottom - view.top) return rest;
  // It does not (landscape, small phones): its top is held at the visible top
  // plus the gap, never above, and its lower rows stay covered.
  return Math.max(0, Math.min(rest, top - (view.top + gap)));
}

/**
 * How far a calendar whose top is above the view's top plus the gap moves
 * down, in px (>= 0): its top then lies `gap` below the view's top. The
 * counterpart of `liftFor`. It has no height: a calendar that fits then also
 * keeps its bottom `gap` above the view's bottom, and one that does not fit
 * keeps the top over the bottom, as `liftFor` does. `top` and `view` are in
 * viewport coordinates.
 */
export function dropFor(top: number, view: { top: number }, gap = 8): number {
  return Math.max(0, view.top + gap - top);
}

/**
 * How much to scroll and lift. All rects are in layout-viewport coordinates;
 * `view` is the visual viewport (offsetTop, offsetTop + height), `scrollerTop`
 * the top of the field's scroll container (the view's top without one) and
 * `headerBottom` the bottom of the fixed app header (0 without one). The
 * container scrolls by what is covered, but never so far that the field goes
 * under the header, the container's own top or the view's top; the rest of
 * what is covered is the lift of the calendar alone.
 */
export function clearance(
  calendar: { top: number; bottom: number },
  field: { top: number },
  view: { top: number; bottom: number },
  scrollerTop: number,
  headerBottom: number,
  gap = 8,
): Clearance {
  const over = calendar.bottom + gap - view.bottom;
  if (over <= 0) return { scroll: 0, lift: 0 };
  const visibleTop = Math.max(view.top, scrollerTop, headerBottom);
  const limit = field.top - (visibleTop + gap);
  const scroll = Math.max(0, Math.min(over, limit));
  const height = calendar.bottom - calendar.top;
  return { scroll, lift: liftFor(over - scroll, calendar.top - scroll, height, view, gap) };
}

/**
 * Whether the calendar lies over the field: the boxes share an area in both
 * directions. Touching edges and empty boxes do not count (pklnx/archivum#205).
 */
export function covers(
  calendar: { top: number; bottom: number; left: number; right: number },
  field: { top: number; bottom: number; left: number; right: number },
): boolean {
  const width = Math.min(calendar.right, field.right) - Math.max(calendar.left, field.left);
  const height = Math.min(calendar.bottom, field.bottom) - Math.max(calendar.top, field.top);
  return width > 0 && height > 0;
}

/** The parts of the flatpickr instance used here. */
export interface ClearCalendar {
  calendarContainer?: HTMLElement;
  isOpen: boolean;
  /** flatpickr's own placement under the field (4.6.x). */
  _positionCalendar?: () => void;
}

/** The nearest ancestor that scrolls vertically, or null (a popover has none). */
function scrollerOf(el: HTMLElement): HTMLElement | null {
  for (let p = el.parentElement; p; p = p.parentElement) {
    const y = getComputedStyle(p).overflowY;
    if (y === "auto" || y === "scroll") return p;
  }
  return null;
}

/**
 * While the calendar is open, keeps it inside the visual viewport. `field` is
 * the start field: the range plugin anchors the calendar there whichever
 * field was tapped. Returns the cleanup; a no-op without `visualViewport`.
 * Runs on every visual viewport resize or scroll, once after the first
 * placement, and whenever flatpickr puts the calendar back under the field
 * (its debounced window resize). A run starts from flatpickr's own
 * placement and writes only what it needs, so a second run changes nothing
 * and the style writes cannot loop. `onPlaced` is called at the end of
 * every run that placed the calendar (pklnx/archivum#205: DateRange then
 * checks whether the calendar lies over the field the user types in).
 */
export function keepCalendarClear(fp: ClearCalendar, field: HTMLElement | null, gap = 8, onPlaced?: () => void): () => void {
  const vv = window.visualViewport;
  const calendar = fp.calendarContainer;
  if (!vv || !calendar || !field) return () => {};
  const root = document.documentElement;
  // The top the last run left, to tell flatpickr's own writes from ours.
  let ours: string | null = null;
  // The inset last written: the property is set only on a change.
  let inset = "";

  const place = (shift: number) => {
    if (fp._positionCalendar) fp._positionCalendar();
    else calendar.style.top = `${parseFloat(calendar.style.top) - shift}px`;
  };

  const run = () => {
    if (!fp.isOpen) return;
    const scroller = scrollerOf(field);
    // Room to scroll above a keyboard that overlays instead of resizing,
    // laid out before anything is measured.
    const next = `${Math.max(0, window.innerHeight - vv.height - vv.offsetTop)}px`;
    if (next !== inset) root.style.setProperty("--app-keyboard-inset", (inset = next));
    void (scroller ?? root).scrollHeight;
    // From flatpickr's own placement, so the keyboard going away puts the
    // calendar back under the field.
    fp._positionCalendar?.();
    const view = { top: vv.offsetTop, bottom: vv.offsetTop + vv.height };
    const headerBottom = document.querySelector(".cds--header")?.getBoundingClientRect().bottom ?? 0;
    // Without the slide of the opening animation (a transform): the rect
    // alone would put the calendar up to 20 px too high.
    const r = calendar.getBoundingClientRect();
    const transform = getComputedStyle(calendar).transform;
    const slide = transform && transform !== "none" && typeof DOMMatrix !== "undefined" ? new DOMMatrix(transform).m42 : 0;
    const c = { top: r.top - slide, bottom: r.bottom - slide };
    const f = field.getBoundingClientRect();
    const { scroll, lift } = clearance(c, f, view, scroller ? scroller.getBoundingClientRect().top : view.top, headerBottom, gap);
    let moved = 0;
    if (scroll > 0 && scroller) {
      const before = scroller.scrollTop;
      scroller.scrollTop = before + scroll;
      moved = scroller.scrollTop - before;
    }
    // A container clamped at its end leaves the rest to the lift.
    const rest = scroll - moved;
    const lifted = rest > 0 ? liftFor(c.bottom + gap - view.bottom - moved, c.top - moved, c.bottom - c.top, view, gap) : lift;
    if (moved > 0) place(moved);
    if (lifted > 0) calendar.style.top = `${parseFloat(calendar.style.top) - lifted}px`;
    // A calendar above its field (flatpickr's choice near the screen's bottom)
    // can still lie above the view's top when the view is panned. Written
    // relatively: `top` is in viewport coordinates, `style.top` in document
    // coordinates.
    const drop = dropFor(c.top - moved - lifted, view, gap);
    if (drop > 0) calendar.style.top = `${parseFloat(calendar.style.top) + drop}px`;
    ours = calendar.style.top;
    onPlaced?.();
  };

  const raf = requestAnimationFrame(run);
  vv.addEventListener("resize", run);
  vv.addEventListener("scroll", run);
  // flatpickr's own writes: its first placement (after onOpen) and the
  // repositioning on a window resize put the calendar back under the field.
  const observer = new MutationObserver(() => {
    if (calendar.style.top !== ours) run();
  });
  observer.observe(calendar, { attributes: true, attributeFilter: ["style"] });

  return () => {
    cancelAnimationFrame(raf);
    vv.removeEventListener("resize", run);
    vv.removeEventListener("scroll", run);
    observer.disconnect();
    root.style.removeProperty("--app-keyboard-inset");
  };
}
