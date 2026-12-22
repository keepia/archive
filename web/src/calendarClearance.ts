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
//
// Browsers pan to the focused field in two ways (pklnx/archivum#227, measured
// on iOS 27.3 Safari): the spec's way moves the visual viewport inside the
// layout viewport (offsetTop grows, rects stay); Safari scrolls the window
// and reports the same value as offsetTop, and every rect moves with the
// window. visibleView and keyboardHeight hold in both.

/** What the helper changes: px of container scroll (negative: back down, see clearance), px of calendar lift (>= 0). */
export interface Clearance {
  scroll: number;
  lift: number;
}

/** A rect's top and bottom. */
export interface Span {
  top: number;
  bottom: number;
}

/**
 * The visible part of the page in rect coordinates (getBoundingClientRect):
 * the visual viewport's top in the document (`pageTop`; the spec has
 * pageTop = scrollY + offsetTop) plus the top of the root element's rect,
 * which is minus the window's scroll. In the spec's pan that is offsetTop;
 * in Safari's (the window scrolled by offsetTop, the rects moved with it) it
 * is 0, where offsetTop would count the pan twice (pklnx/archivum#227).
 * Without `pageTop` it is taken from the spec.
 */
export function visibleView(vv: { offsetTop: number; pageTop?: number; height: number }, scrollY: number, rootTop: number): Span {
  const top = (vv.pageTop ?? scrollY + vv.offsetTop) + rootTop;
  return { top, bottom: top + vv.height };
}

/**
 * The keyboard's height in px: the layout viewport's height
 * (documentElement.clientHeight, which stays while the keyboard opens) less
 * what the visual viewport shows of it at scale 1, so a pinch zoom alone is
 * no keyboard. Not from `innerHeight`: Safari changes it while the keyboard
 * slides in and fires no event after the last change (pklnx/archivum#227),
 * and not less the pan: the keyboard covers the screen's bottom however far
 * the view is panned. Less than 1 px (rounding at a zoom) is none.
 */
export function keyboardHeight(layoutHeight: number, vv: { height: number; scale?: number }): number {
  const k = layoutHeight - vv.height * (vv.scale ?? 1);
  return k >= 1 ? k : 0;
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
 * How far the container may scroll the field up: until the field's top is
 * `gap` below the header, the container's own top or the view's top,
 * whichever is lowest (>= 0).
 */
export function scrollRoom(field: { top: number }, view: { top: number }, scrollerTop: number, headerBottom: number, gap = 8): number {
  return Math.max(0, field.top - (Math.max(view.top, scrollerTop, headerBottom) + gap));
}

/**
 * How much to scroll and lift. All rects and `view` (visibleView) are in
 * rect coordinates; `scrollerTop` the top of the field's scroll container
 * (the view's top without one) and
 * `headerBottom` the bottom of the fixed app header (0 without one). The
 * container scrolls by what is covered, at least so far that the bottom of
 * the field the user types in (`field.bottom`, pklnx/archivum#227) stays
 * `gap` inside the view, but never so far that the field (`field.top`, the
 * start field) goes under the header, the container's own top or the view's
 * top; the rest of what covers the calendar is the lift of the calendar
 * alone. With `back` (a keyboard is open and the field has a scroll
 * container) a start field above that limit is scrolled back down to it, a
 * negative scroll: the container's scroll and the browser's pan to the
 * focused field, in either order, must not add up and leave the field above
 * the view (pklnx/archivum#227).
 */
export function clearance(
  calendar: { top: number; bottom: number },
  field: { top: number; bottom?: number },
  view: { top: number; bottom: number },
  scrollerTop: number,
  headerBottom: number,
  gap = 8,
  back = false,
): Clearance {
  const over = calendar.bottom + gap - view.bottom;
  const fieldOver = field.bottom === undefined ? 0 : field.bottom + gap - view.bottom;
  const needed = Math.max(over, fieldOver);
  const room = field.top - (Math.max(view.top, scrollerTop, headerBottom) + gap);
  let scroll: number;
  if (back && room < 0) scroll = room;
  else if (needed <= 0) return { scroll: 0, lift: 0 };
  else scroll = Math.min(needed, Math.max(0, room));
  const height = calendar.bottom - calendar.top;
  return { scroll, lift: liftFor(over - scroll, calendar.top - scroll, height, view, gap) };
}

/** Where the calendar lies, above or below the start field. */
export type Side = "above" | "below";

/**
 * The side of the start field the calendar goes on, in the visual viewport
 * (pklnx/archivum#227): below if it fits below (with `room`, how far
 * scrolling the field's container up may move the field: the distance to
 * the container's top, given only while a keyboard is open), else above if
 * it fits there, else `previous`: a second tap keeps the side of the first.
 * null when neither fits and there is no previous side: flatpickr's
 * placement stays, and the calendar may cover the field (#205). flatpickr's
 * own rule, in the layout viewport, is the same without `room`, so where the
 * visual viewport is the layout viewport and no keyboard is open (a desktop)
 * this is flatpickr's choice.
 */
export function sideFor(
  field: { top: number; bottom: number },
  calendarHeight: number,
  view: { top: number; bottom: number },
  previous: Side | null,
  room = 0,
): Side | null {
  if (field.bottom + calendarHeight <= view.bottom + room) return "below";
  if (field.top - calendarHeight >= view.top) return "above";
  return previous;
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

/** What keepCalendarClear keeps between its runs. */
export interface ClearOptions {
  /**
   * The side the calendar was on, kept by the caller across the range
   * plugin's reopen on every tap and reset when the calendar closes
   * (sideFor). Without it the side is flatpickr's.
   */
  side?: { current: Side | null };
}

/** Ends a run; `reopen` keeps --app-keyboard-inset for the run that follows (pklnx/archivum#227). */
export type StopClear = (options?: { reopen?: boolean }) => void;

/**
 * While the calendar is open, keeps it inside the visual viewport. `field` is
 * the start field: the range plugin anchors the calendar there whichever
 * field was tapped. Returns the cleanup; a no-op without `visualViewport`.
 * The cleanup removes --app-keyboard-inset, except for a reopen: removed
 * there, the page would lose its room to scroll for a frame, and the
 * browser would clamp and restore the scroll.
 * Runs on every visual viewport resize or scroll and every window scroll
 * (pklnx/archivum#227: the browser's pan may come before or after the
 * keyboard's resize), once after the first placement, and whenever
 * flatpickr puts the calendar back under the field (its debounced window
 * resize). A run starts from flatpickr's own placement and writes only what
 * it needs, so a second run changes nothing and neither the style writes
 * nor the container's scroll (no window scroll) can loop. `onPlaced` is called at the end of
 * every run that placed the calendar (pklnx/archivum#205: DateRange then
 * checks whether the calendar lies over the field the user types in).
 */
export function keepCalendarClear(fp: ClearCalendar, field: HTMLElement | null, gap = 8, onPlaced?: () => void, options: ClearOptions = {}): StopClear {
  const vv = window.visualViewport;
  const calendar = fp.calendarContainer;
  if (!vv || !calendar || !field) return () => {};
  const side = options.side ?? { current: null };
  const root = document.documentElement;
  // The top the last run left, to tell flatpickr's own writes from ours.
  let ours: string | null = null;
  // The inset last written: the property is set only on a change.
  let inset = "";

  // The slide of the opening animation (a transform) in this run: the rect
  // alone would put the calendar up to 20 px too high.
  let slide = 0;
  /** The calendar's rect without the slide. */
  const rect = () => {
    const r = calendar.getBoundingClientRect();
    return { top: r.top - slide, bottom: r.bottom - slide };
  };
  /** Moves the calendar to that side of the field, at flatpickr's 2 px. */
  const toSide = (to: Side) => {
    const r = rect();
    const f = field.getBoundingClientRect();
    if ((r.top >= f.top ? "below" : "above") === to) return;
    const top = to === "below" ? f.bottom + 2 : f.top - (r.bottom - r.top) - 2;
    calendar.style.top = `${parseFloat(calendar.style.top) + top - r.top}px`;
  };
  const place = (shift: number) => {
    if (!fp._positionCalendar) return void (calendar.style.top = `${parseFloat(calendar.style.top) - shift}px`);
    fp._positionCalendar();
    if (side.current) toSide(side.current);
  };

  const run = () => {
    if (!fp.isOpen) return;
    const scroller = scrollerOf(field);
    // Room to scroll above a keyboard that overlays instead of resizing,
    // laid out before anything is measured.
    const keyboard = keyboardHeight(root.clientHeight, vv);
    const next = `${keyboard}px`;
    if (next !== inset) root.style.setProperty("--app-keyboard-inset", (inset = next));
    void (scroller ?? root).scrollHeight;
    // From flatpickr's own placement, so the keyboard going away puts the
    // calendar back under the field.
    fp._positionCalendar?.();
    const view = visibleView(vv, window.scrollY, root.getBoundingClientRect().top);
    const headerBottom = document.querySelector(".cds--header")?.getBoundingClientRect().bottom ?? 0;
    const transform = getComputedStyle(calendar).transform;
    slide = transform && transform !== "none" && typeof DOMMatrix !== "undefined" ? new DOMMatrix(transform).m42 : 0;
    const f = field.getBoundingClientRect();
    const scrollerTop = scroller ? scroller.getBoundingClientRect().top : view.top;
    // The side in the visual viewport, not flatpickr's from the layout
    // viewport, which the keyboard does not change (pklnx/archivum#227).
    const r = rect();
    // Below by scrolling only above a keyboard: without one (a desktop) the
    // side is flatpickr's choice.
    const room = scroller && keyboard > 0 ? scrollRoom(f, view, scrollerTop, headerBottom, gap) : 0;
    const want = sideFor(f, r.bottom - r.top, view, side.current, room);
    if (want) toSide(want);
    side.current = want ?? (r.top >= f.top ? "below" : "above");
    const c = rect();
    // The field the user types in: the end field lies under the start field
    // when the two are stacked (layout.css).
    const active = document.activeElement;
    const typing = active instanceof HTMLElement && active !== field && field.closest(".cds--date-picker")?.contains(active) ? active.getBoundingClientRect() : f;
    const { scroll } = clearance(c, { top: f.top, bottom: typing.bottom }, view, scrollerTop, headerBottom, gap, !!scroller && keyboard > 0);
    let moved = 0;
    if (scroll !== 0 && scroller) {
      const before = scroller.scrollTop;
      // Whole pixels, as WebKit keeps the scroll: up rounded up, so the field
      // clears the gap, but never past the room under the header; back down
      // rounded up, so the field ends at or below the limit. A second run
      // then scrolls nothing.
      const step = scroll > 0 ? Math.min(Math.ceil(scroll), Math.floor(scrollRoom(f, view, scrollerTop, headerBottom, gap))) : -Math.ceil(-scroll);
      scroller.scrollTop = before + step;
      moved = scroller.scrollTop - before;
    }
    // From the scroll that happened: a container clamped at its end leaves
    // the rest to the lift.
    const lifted = liftFor(c.bottom + gap - view.bottom - moved, c.top - moved, c.bottom - c.top, view, gap);
    if (moved !== 0) place(moved);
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
  // A window scroll moves the rects without a visual viewport event where
  // the browser scrolls the layout viewport to the focused field.
  window.addEventListener("scroll", run, { passive: true });
  // flatpickr's own writes: its first placement (after onOpen) and the
  // repositioning on a window resize put the calendar back under the field.
  const observer = new MutationObserver(() => {
    if (calendar.style.top !== ours) run();
  });
  observer.observe(calendar, { attributes: true, attributeFilter: ["style"] });

  return (stop) => {
    cancelAnimationFrame(raf);
    vv.removeEventListener("resize", run);
    vv.removeEventListener("scroll", run);
    window.removeEventListener("scroll", run);
    observer.disconnect();
    if (!stop?.reopen) root.style.removeProperty("--app-keyboard-inset");
  };
}

/** The class that hides an open calendar while the user types under it (layout.css, #205). */
export const typingClass = "app-calendar-typing";

/** The parts of the flatpickr instance the typing cover uses. */
interface TypedCalendar {
  isOpen?: boolean;
  calendarContainer?: HTMLElement;
}

/**
 * Hides an open calendar while it lies over the field the user types in,
 * so the typed text stays readable (#205; on a phone with the keyboard open
 * a calendar can fit neither below nor above its field). It hides only
 * after the user's own typing, is checked again on every placement
 * (`update`, keepCalendarClear's onPlaced), and shows again at once on
 * `show`: a tap on a field, Tab or ArrowDown (`key`), the calendar opening
 * or closing. DateRange and DayField each keep one; `isField` tells their
 * fields.
 */
export function typingCover() {
  // Whether the user typed in the focused field since the calendar opened or
  // was last shown again.
  let typed = false;
  /** Shows a calendar hidden while typing, at once. */
  const show = (fp: TypedCalendar | null | undefined) => {
    typed = false;
    const calendar = fp?.calendarContainer;
    if (!calendar?.classList.contains(typingClass)) return;
    calendar.classList.remove(typingClass);
    // Carbon's days have "transition: all", which includes the visibility
    // they inherit: shown again, a day would stay hidden for the first frame
    // of that transition and take no focus, so Carbon's Tab would put the
    // focus nowhere. Those visibility transitions end at once.
    for (const a of calendar.getAnimations?.({ subtree: true }) ?? []) {
      if ((a as CSSTransition).transitionProperty === "visibility") a.finish();
    }
  };
  /** Hides the open calendar while it lies over the field the user types in, else shows it. */
  const update = (fp: TypedCalendar | null | undefined, isField: (t: EventTarget | null) => boolean) => {
    const calendar = fp?.calendarContainer;
    if (!fp || !calendar) return;
    const focused = document.activeElement;
    const hide = typed && !!fp.isOpen && isField(focused) && covers(calendar.getBoundingClientRect(), (focused as HTMLElement).getBoundingClientRect());
    calendar.classList.toggle(typingClass, hide);
  };
  /**
   * An input event in a field. Only the user's typing counts: flatpickr
   * sends a plain Event("input") on the field with each of its changes, a
   * calendar click included.
   */
  const input = (e: Event, fp: TypedCalendar | null | undefined, isField: (t: EventTarget | null) => boolean) => {
    if (!(e instanceof InputEvent) || e.target !== document.activeElement || !isField(e.target)) return;
    typed = true;
    update(fp, isField);
  };
  /**
   * A keydown in a field, before Carbon's and flatpickr's (capture). Tab and
   * ArrowDown act on the calendar: Carbon's Tab focuses a day in it (a
   * hidden calendar takes no focus, Tab would be lost) and the event fix
   * plugin's ArrowDown opens it, which fires no onOpen while it is open.
   */
  const key = (e: KeyboardEvent, fp: TypedCalendar | null | undefined, isField: (t: EventTarget | null) => boolean) => {
    if (isField(e.target) && ((e.key === "Tab" && !e.shiftKey) || e.key === "ArrowDown")) show(fp);
  };
  return { show, update, input, key };
}
