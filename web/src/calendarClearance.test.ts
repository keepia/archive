// The calendar above the soft keyboard (#125). jsdom has no layout and no
// visual viewport: the pure function is tested on numbers (the measured
// Pixel 7 keyboard: 423 of 783 px, the 48 px header, a 40 px field and the
// always 336 px high calendar), the wiring on a small model of the page in
// which the scroller moves the field but not the body-appended calendar.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { clearance, covers, dropFor, keepCalendarClear, liftFor, sideFor, type Side } from "./calendarClearance";

const view = { top: 0, bottom: 423 };
const calendarAt = (top: number) => ({ top, bottom: top + 336 });

describe("dropFor", () => {
  const panned = { top: 189, bottom: 548 };
  it("moves a calendar above the view's top plus the gap down to it", () => {
    expect(dropFor(178, panned)).toBe(19);
    expect(dropFor(189, panned)).toBe(8);
  });

  it("is 0 for a calendar at or below the view's top plus the gap", () => {
    expect(dropFor(197, panned)).toBe(0);
    expect(dropFor(200, panned)).toBe(0);
  });

  it("takes the gap as given, and holds for a view the calendar does not fit", () => {
    expect(dropFor(178, panned, 0)).toBe(11);
    expect(dropFor(-10, { top: 0 })).toBe(18);
  });
});

describe("clearance", () => {
  it("does nothing when the calendar is clear of the view", () => {
    expect(clearance(calendarAt(142), { top: 100 }, { top: 0, bottom: 700 }, 48, 48)).toEqual({ scroll: 0, lift: 0 });
    // Clear by less than the gap counts as covered.
    expect(clearance(calendarAt(142), { top: 100 }, { top: 0, bottom: 480 }, 48, 48).scroll).toBeGreaterThan(0);
  });

  it("fits by scrolling: the container scrolls by what is covered, plus the gap, no lift", () => {
    // Bottom 636, view bottom 600: covered 44 with the gap.
    expect(clearance(calendarAt(300), { top: 250 }, { top: 0, bottom: 600 }, 48, 48)).toEqual({ scroll: 44, lift: 0 });
  });

  it("does not fit by scrolling: scrolls to the limit under the header, lifts the calendar by the rest", () => {
    // 142..478 in a view of 423: covered 63; the field may rise by 100 - 56 = 44.
    const c = clearance(calendarAt(142), { top: 100 }, view, 48, 48);
    expect(c).toEqual({ scroll: 44, lift: 19 });
    // The calendar's bottom then sits at the view's bottom less the gap.
    expect(478 - c.scroll - c.lift).toBe(423 - 8);
  });

  it("limits the scroll by the scroller's own top, not only by the header (a dialog's content box)", () => {
    // Header 48, content box from 120: the field (200) may rise by 200 - 128 = 72, not 144.
    expect(clearance(calendarAt(242), { top: 200 }, view, 120, 48)).toEqual({ scroll: 72, lift: 91 });
  });

  it("limits the scroll by a panned view's top", () => {
    expect(clearance(calendarAt(142), { top: 100 }, { top: 50, bottom: 473 }, 48, 48)).toEqual({ scroll: 13, lift: 0 });
    // Covered more: the field may rise to 50 + 8 only.
    expect(clearance(calendarAt(142), { top: 100 }, { top: 50, bottom: 400 }, 48, 48).scroll).toBe(42);
  });

  it("a field already at the limit cannot scroll up: negative room gives 0, the calendar is lifted", () => {
    expect(clearance(calendarAt(90), { top: 48 }, view, 48, 48)).toEqual({ scroll: 0, lift: 11 });
  });

  it("holds the top at the view's top plus the gap when the calendar alone does not fit (landscape)", () => {
    const small = { top: 0, bottom: 180 };
    const c = clearance(calendarAt(142), { top: 100 }, small, 48, 48);
    expect(c.scroll).toBe(44);
    expect(142 - c.scroll - c.lift).toBe(small.top + 8);
  });

  it("never lifts the calendar above the view in the floor case, whatever is covered", () => {
    expect(liftFor(500, 60, 336, { top: 0, bottom: 180 })).toBe(52);
    expect(liftFor(500, 4, 336, { top: 0, bottom: 180 })).toBe(0);
    expect(liftFor(-3, 200, 336, view)).toBe(0);
  });

  it("uses the measured height: a shorter calendar fits where a taller one does not", () => {
    const v = { top: 0, bottom: 300 };
    expect(liftFor(200, 150, 250, v)).toBe(200);
    // 336 + 16 > 300: held at the view's top plus the gap (150 - 8).
    expect(liftFor(200, 150, 336, v)).toBe(142);
    expect(liftFor(100, 150, 336, v)).toBe(100);
  });
});

// Whether the calendar lies over the field the user types in (#205).
// pklnx/archivum#227: the field the user types in stays in view, and the
// calendar's side is decided in the visual viewport.
describe("clearance with the typed-in field's bottom", () => {
  it("scrolls a field below the view's bottom into view, its bottom the gap inside", () => {
    // The calendar is above the field and clear; the end field (stacked)
    // ends at 470, under a view that ends at 423.
    expect(clearance({ top: 60, bottom: 396 }, { top: 400, bottom: 470 }, view, 48, 48)).toEqual({ scroll: 55, lift: 0 });
  });

  it("leaves a field in view as it is", () => {
    expect(clearance({ top: 60, bottom: 396 }, { top: 300, bottom: 340 }, view, 48, 48)).toEqual({ scroll: 0, lift: 0 });
  });

  it("still never scrolls the start field under the header", () => {
    // Room 100 - 56 = 44, although the field's bottom needs 77.
    expect(clearance({ top: 0, bottom: 0 }, { top: 100, bottom: 492 }, view, 48, 48).scroll).toBe(44);
  });
});

describe("sideFor", () => {
  const field = { top: 300, bottom: 340 };
  it("below when the calendar fits below in the visual viewport", () => {
    expect(sideFor(field, 336, { top: 0, bottom: 700 }, "above")).toBe("below");
  });

  it("below when it fits once the container scrolls the field up by its room", () => {
    const low = { top: 400, bottom: 440 };
    expect(sideFor(low, 336, { top: 0, bottom: 600 }, null)).toBe("above");
    expect(sideFor(low, 336, { top: 0, bottom: 600 }, null, 200)).toBe("below");
  });

  it("above when it fits only there", () => {
    expect(sideFor({ top: 400, bottom: 440 }, 336, view, "below")).toBe("above");
  });

  it("the previous side when it fits on neither, null without one", () => {
    expect(sideFor(field, 336, { top: 0, bottom: 423 }, "below")).toBe("below");
    expect(sideFor(field, 336, { top: 0, bottom: 423 }, "above")).toBe("above");
    expect(sideFor(field, 336, { top: 0, bottom: 423 }, null)).toBeNull();
  });

  it("in the layout viewport (a desktop) it is flatpickr's choice", () => {
    // flatpickr 4.6 (positionCalendar): above when the room below is less
    // than the calendar and the room above more, else below.
    const flatpickr = (f: { top: number; bottom: number }, h: number, innerHeight: number): Side =>
      innerHeight - f.bottom < h && f.top > h ? "above" : "below";
    for (const top of [60, 200, 380, 420, 500, 700, 740]) {
      const f = { top, bottom: top + 40 };
      expect(sideFor(f, 336, { top: 0, bottom: 783 }, null) ?? "below", String(top)).toBe(flatpickr(f, 336, 783));
    }
  });
});

describe("covers", () => {
  const box = (left: number, top: number, width: number, height: number) => ({ left, top, right: left + width, bottom: top + height });
  // The Pixel 7 numbers of #205: Until at x 211..389, the 288 px calendar.
  const until = box(211, 300, 178, 40);

  it("is true for boxes that share an area", () => {
    expect(covers(box(62, 330, 288, 336), until)).toBe(true);
    // One pixel of overlap in each direction is enough.
    expect(covers(box(388, 339, 288, 336), until)).toBe(true);
    // The field inside the calendar.
    expect(covers(box(0, 0, 412, 800), until)).toBe(true);
  });

  it("is false for touching edges, boxes side by side or apart, and empty boxes", () => {
    // Touching below and to the right.
    expect(covers(box(62, 340, 288, 336), until)).toBe(false);
    expect(covers(box(389, 300, 288, 336), until)).toBe(false);
    // Above, side by side.
    expect(covers(box(62, -40, 288, 336), until)).toBe(false);
    expect(covers(box(0, 300, 100, 40), until)).toBe(false);
    // Empty boxes (a hidden or unmeasured element).
    expect(covers(box(250, 310, 0, 0), until)).toBe(false);
    expect(covers(box(62, 330, 288, 336), box(250, 310, 0, 0))).toBe(false);
  });
});

/** A visual viewport: an event target with a height the test sets. */
class Viewport extends EventTarget {
  height: number;
  offsetTop = 0;
  constructor(height: number) {
    super();
    this.height = height;
  }
  set(height: number) {
    this.height = height;
    this.dispatchEvent(new Event("resize"));
  }
}

/**
 * The page: a scroller (clamped at `max`), the start field in it (its rect
 * moves with the scroll), a header, and the calendar in the body, which
 * flatpickr places under the field and the scroller does not move.
 */
function page(options: { max?: number; fieldTop?: number; above?: boolean; pageYOffset?: number; whole?: boolean } = {}) {
  const offset = options.pageYOffset ?? 0;
  const max = options.max ?? 1000;
  const header = document.createElement("div");
  header.className = "cds--header";
  header.getBoundingClientRect = () => ({ top: 0, bottom: 48 }) as DOMRect;
  const scroller = document.createElement("div");
  scroller.style.overflowY = "auto";
  let top = 0;
  Object.defineProperty(scroller, "scrollTop", {
    get: () => top,
    set: (v: number) => {
      // `whole`: the scroll kept in whole pixels, rounded down (WebKit).
      top = Math.max(0, Math.min(max, options.whole ? Math.floor(v) : v));
    },
  });
  const scrollHeight = vi.fn(() => 2000);
  Object.defineProperty(scroller, "scrollHeight", { get: scrollHeight });
  scroller.getBoundingClientRect = () => ({ top: 48, bottom: 783 }) as DOMRect;
  const field = document.createElement("input");
  const fieldTop = options.fieldTop ?? 100;
  field.getBoundingClientRect = () => ({ top: fieldTop - scroller.scrollTop, bottom: fieldTop + 40 - scroller.scrollTop }) as DOMRect;
  scroller.append(field);
  const calendarEl = document.createElement("div");
  calendarEl.getBoundingClientRect = () => {
    // style.top is in document coordinates, the rect in viewport coordinates.
    const t = parseFloat(calendarEl.style.top) - offset;
    return { top: t, bottom: t + 336, height: 336 } as DOMRect;
  };
  document.body.append(header, scroller, calendarEl);
  const fp = {
    isOpen: true,
    calendarContainer: calendarEl,
    // flatpickr's placement: under the field (or above it), in document coordinates.
    _positionCalendar: vi.fn(() => {
      const f = field.getBoundingClientRect();
      calendarEl.style.top = `${(options.above ? f.top - 336 - 2 : f.bottom + 2) + offset}px`;
    }),
  };
  fp._positionCalendar();
  return { scroller, field, calendar: calendarEl, fp, scrollHeight, header };
}

let frames: FrameRequestCallback[] = [];
const flushFrames = () => {
  const now = frames;
  frames = [];
  for (const f of now) f(0);
};
const setViewport = (vv: unknown) => Object.defineProperty(window, "visualViewport", { configurable: true, value: vv });

beforeEach(() => {
  frames = [];
  vi.stubGlobal("requestAnimationFrame", (f: FrameRequestCallback) => frames.push(f));
  vi.stubGlobal("cancelAnimationFrame", () => {
    frames = [];
  });
  vi.stubGlobal("innerHeight", 783);
});
afterEach(() => {
  document.body.replaceChildren();
  document.documentElement.removeAttribute("style");
  setViewport(undefined);
  vi.unstubAllGlobals();
});

describe("keepCalendarClear", () => {
  it("on a visual viewport resize scrolls the container and moves the calendar by what scrolled plus the lift", () => {
    const vv = new Viewport(783);
    setViewport(vv);
    const p = page();
    const stop = keepCalendarClear(p.fp, p.field);
    flushFrames();
    // No keyboard: nothing covered, nothing moves.
    expect(p.scroller.scrollTop).toBe(0);
    expect(p.calendar.style.top).toBe("142px");
    vv.set(423);
    // Scrolled to the limit under the header (44), lifted by the rest (19).
    expect(p.scroller.scrollTop).toBe(44);
    expect(parseFloat(p.calendar.style.top)).toBe(142 - 44 - 19);
    expect(p.calendar.getBoundingClientRect().bottom).toBe(423 - 8);
    stop();
  });

  it("fits by scrolling: the calendar stays directly under the moved field", () => {
    const vv = new Viewport(783);
    setViewport(vv);
    const p = page({ fieldTop: 400 });
    keepCalendarClear(p.fp, p.field);
    flushFrames();
    vv.set(600);
    expect(p.scroller.scrollTop).toBeGreaterThan(0);
    expect(p.calendar.getBoundingClientRect().top - p.field.getBoundingClientRect().bottom).toBe(2);
    expect(p.calendar.getBoundingClientRect().bottom).toBeLessThanOrEqual(600 - 8);
  });

  it("measures the calendar without the slide of its opening animation", () => {
    vi.stubGlobal("DOMMatrix", class { m42 = -20; });
    const vv = new Viewport(783);
    setViewport(vv);
    const p = page();
    // Mid-animation: the rect is 20 px above where the calendar is laid out.
    const rect = p.calendar.getBoundingClientRect;
    p.calendar.getBoundingClientRect = () => {
      const r = rect();
      return { ...r, top: r.top - 20, bottom: r.bottom - 20 } as DOMRect;
    };
    p.calendar.style.transform = "translate3d(0px, -20px, 0px)";
    keepCalendarClear(p.fp, p.field);
    flushFrames();
    // Laid out 142..478: covered by 63 in a view of 423, not by 43.
    vv.set(423);
    expect(p.scroller.scrollTop).toBe(44);
  });

  it("a panned visual viewport (offsetTop > 0, as iOS pans on focus): the field is not scrolled above the view's top", () => {
    const vv = new Viewport(783);
    setViewport(vv);
    const p = page();
    keepCalendarClear(p.fp, p.field);
    flushFrames();
    vv.offsetTop = 100;
    vv.set(300);
    // View 100..400: the field (100) is already at the view's top plus the
    // gap's reach, so nothing scrolls (a view taken from 0 would scroll 44);
    // the calendar alone does not fit and is held at the view's top plus the gap.
    expect(p.scroller.scrollTop).toBe(0);
    expect(p.calendar.getBoundingClientRect().top).toBe(108);
    expect(document.documentElement.style.getPropertyValue("--app-keyboard-inset")).toBe("383px");
  });

  it("writes the inset only when it changes", () => {
    const vv = new Viewport(783);
    setViewport(vv);
    const p = page();
    const set = vi.spyOn(document.documentElement.style, "setProperty");
    keepCalendarClear(p.fp, p.field);
    flushFrames();
    vv.set(423);
    vv.dispatchEvent(new Event("scroll"));
    vv.dispatchEvent(new Event("resize"));
    expect(set.mock.calls.filter(([n]) => n === "--app-keyboard-inset").map(([, v]) => v)).toEqual(["0px", "360px"]);
  });

  it("a second run with nothing covered changes nothing", () => {
    const vv = new Viewport(783);
    setViewport(vv);
    const p = page();
    keepCalendarClear(p.fp, p.field);
    flushFrames();
    vv.set(423);
    const [scroll, top] = [p.scroller.scrollTop, p.calendar.style.top];
    vv.dispatchEvent(new Event("scroll"));
    vv.dispatchEvent(new Event("resize"));
    expect([p.scroller.scrollTop, p.calendar.style.top]).toEqual([scroll, top]);
  });

  it("a container clamped at its end (a short page) leaves the rest to the lift", () => {
    const vv = new Viewport(783);
    setViewport(vv);
    const p = page({ max: 10 });
    keepCalendarClear(p.fp, p.field);
    flushFrames();
    vv.set(423);
    expect(p.scroller.scrollTop).toBe(10);
    // Covered 63, scrolled 10: the calendar sits under the field and is lifted by 53.
    expect(p.calendar.getBoundingClientRect().bottom).toBe(423 - 8);
  });

  it("sets --app-keyboard-inset and lays out before it measures", () => {
    const vv = new Viewport(783);
    setViewport(vv);
    const p = page();
    const seen: string[] = [];
    p.scrollHeight.mockImplementation(() => {
      seen.push(document.documentElement.style.getPropertyValue("--app-keyboard-inset"));
      return 2000;
    });
    const stop = keepCalendarClear(p.fp, p.field);
    flushFrames();
    vv.set(423);
    expect(seen.at(-1)).toBe("360px");
    expect(document.documentElement.style.getPropertyValue("--app-keyboard-inset")).toBe("360px");
    stop();
    expect(document.documentElement.style.getPropertyValue("--app-keyboard-inset")).toBe("");
  });

  it("after the cleanup a later resize does nothing", () => {
    const vv = new Viewport(783);
    setViewport(vv);
    const p = page();
    const stop = keepCalendarClear(p.fp, p.field);
    flushFrames();
    stop();
    vv.set(423);
    vv.dispatchEvent(new Event("scroll"));
    expect(p.scroller.scrollTop).toBe(0);
    expect(p.calendar.style.top).toBe("142px");
  });

  it("does nothing while the calendar is closed", () => {
    const vv = new Viewport(423);
    setViewport(vv);
    const p = page();
    p.fp.isOpen = false;
    keepCalendarClear(p.fp, p.field);
    flushFrames();
    vv.set(300);
    expect(p.scroller.scrollTop).toBe(0);
  });

  it("flatpickr putting the calendar back under the field (its window resize) is corrected, once", async () => {
    const vv = new Viewport(423);
    setViewport(vv);
    const p = page();
    keepCalendarClear(p.fp, p.field);
    flushFrames();
    await Promise.resolve();
    const settled = p.calendar.style.top;
    // flatpickr's resize handler: back under the (scrolled) field, covered again.
    p.calendar.style.top = `${parseFloat(p.calendar.style.top) + 100}px`;
    await Promise.resolve();
    await Promise.resolve();
    expect(p.calendar.style.top).toBe(settled);
    // Our own write did not start another run.
    const calls = p.fp._positionCalendar.mock.calls.length;
    await Promise.resolve();
    await Promise.resolve();
    expect(p.fp._positionCalendar.mock.calls.length).toBe(calls);
  });

  it("the keyboard going away puts the calendar back under the field", () => {
    const vv = new Viewport(423);
    setViewport(vv);
    const p = page();
    keepCalendarClear(p.fp, p.field);
    flushFrames();
    expect(p.calendar.getBoundingClientRect().bottom).toBe(423 - 8);
    vv.set(783);
    expect(p.calendar.getBoundingClientRect().top - p.field.getBoundingClientRect().bottom).toBe(2);
  });

  it("works without a scroll container (a popover): only the lift moves the calendar", () => {
    const vv = new Viewport(783);
    setViewport(vv);
    const p = page();
    // The field is moved out of the scroller.
    document.body.append(p.field);
    keepCalendarClear(p.fp, p.field);
    flushFrames();
    vv.set(423);
    expect(p.scroller.scrollTop).toBe(0);
    expect(p.calendar.getBoundingClientRect().bottom).toBe(423 - 8);
  });

  it("a calendar above a low field in a panned view (the filter popover, #150): moved down to the view's top plus the gap", () => {
    const vv = new Viewport(783);
    setViewport(vv);
    const p = page({ fieldTop: 516, above: true });
    document.body.append(p.field);
    keepCalendarClear(p.fp, p.field);
    flushFrames();
    // flatpickr puts it above the field: 178..514, clear of the keyboard.
    expect(p.calendar.getBoundingClientRect().top).toBe(178);
    // The browser pans the view to the focused field: 189..548.
    vv.offsetTop = 189;
    vv.set(359);
    const r = p.calendar.getBoundingClientRect();
    expect(r.top).toBe(197);
    expect(r.bottom).toBeLessThanOrEqual(548 - 8);
    expect(p.scroller.scrollTop).toBe(0);
    // A second run changes nothing.
    vv.set(359);
    expect(p.calendar.getBoundingClientRect().top).toBe(197);
    // The keyboard going away puts the calendar back above the field.
    vv.offsetTop = 0;
    vv.set(783);
    expect(p.calendar.getBoundingClientRect().top).toBe(178);
  });

  it("writes the drop relative to a scrolled document (style.top is in document coordinates)", () => {
    const vv = new Viewport(783);
    setViewport(vv);
    const p = page({ fieldTop: 516, above: true, pageYOffset: 300 });
    document.body.append(p.field);
    keepCalendarClear(p.fp, p.field);
    flushFrames();
    expect(p.calendar.style.top).toBe("478px");
    vv.offsetTop = 189;
    vv.set(359);
    expect(p.calendar.style.top).toBe("497px");
    expect(p.calendar.getBoundingClientRect().top).toBe(197);
  });

  it("does not fit and is covered at the bottom with its top above the view: the top still lands at the view's top plus the gap", () => {
    const vv = new Viewport(783);
    setViewport(vv);
    // Calendar -10..326 above a field at 328.
    const p = page({ fieldTop: 328, above: true });
    document.body.append(p.field);
    expect(p.calendar.getBoundingClientRect().top).toBe(-10);
    keepCalendarClear(p.fp, p.field);
    flushFrames();
    vv.set(300);
    // View 0..300: covered at the bottom, but liftFor keeps the top where it is.
    expect(p.calendar.getBoundingClientRect().top).toBe(8);
  });

  it("calls onPlaced after every run: the first frame, a viewport resize or scroll, and flatpickr's own placement (#205)", async () => {
    const vv = new Viewport(783);
    setViewport(vv);
    const p = page();
    const placed = vi.fn();
    const stop = keepCalendarClear(p.fp, p.field, 8, placed);
    expect(placed).not.toHaveBeenCalled();
    flushFrames();
    expect(placed).toHaveBeenCalledTimes(1);
    vv.set(423);
    expect(placed).toHaveBeenCalledTimes(2);
    vv.dispatchEvent(new Event("scroll"));
    expect(placed).toHaveBeenCalledTimes(3);
    // flatpickr's resize handler writes the top: the observer's run.
    await Promise.resolve();
    const before = placed.mock.calls.length;
    p.calendar.style.top = `${parseFloat(p.calendar.style.top) + 100}px`;
    await Promise.resolve();
    await Promise.resolve();
    expect(placed.mock.calls.length).toBeGreaterThan(before);
    stop();
    const after = placed.mock.calls.length;
    vv.set(300);
    expect(placed).toHaveBeenCalledTimes(after);
  });

  it("a reopen keeps --app-keyboard-inset for the next run, a close removes it (pklnx/archivum#227)", () => {
    const vv = new Viewport(423);
    setViewport(vv);
    const p = page();
    const inset = () => document.documentElement.style.getPropertyValue("--app-keyboard-inset");
    const first = keepCalendarClear(p.fp, p.field);
    flushFrames();
    expect(inset()).toBe("360px");
    first({ reopen: true });
    expect(inset()).toBe("360px");
    const second = keepCalendarClear(p.fp, p.field);
    flushFrames();
    second();
    expect(inset()).toBe("");
  });

  it("puts the calendar above the field when the keyboard leaves no room below, and only above fits", () => {
    const vv = new Viewport(783);
    setViewport(vv);
    // A popover: no scroll container.
    const p = page({ fieldTop: 380 });
    document.body.append(p.field);
    keepCalendarClear(p.fp, p.field);
    flushFrames();
    expect(p.calendar.getBoundingClientRect().top).toBe(422);
    vv.set(423);
    // flatpickr keeps it below (its window is still 783 high): moved above.
    expect(p.calendar.getBoundingClientRect().top).toBe(380 - 336 - 2);
    // The keyboard goes away: below again.
    vv.set(783);
    expect(p.calendar.getBoundingClientRect().top).toBe(422);
  });

  it("keeps the side of the first tap on a second tap (a new run with the same side) where neither fits, and forgets it after a close", () => {
    const vv = new Viewport(783);
    setViewport(vv);
    const o = { fieldTop: 200, above: false };
    const p = page(o);
    document.body.append(p.field);
    const side = { current: null as Side | null };
    const first = keepCalendarClear(p.fp, p.field, 8, undefined, { side });
    flushFrames();
    expect(side.current).toBe("below");
    // View 0..500: the calendar fits neither under the field (240 + 336)
    // nor above it (200 - 336).
    vv.set(500);
    first({ reopen: true });
    // flatpickr now chooses above (the field moved in its window).
    o.above = true;
    p.fp._positionCalendar();
    const second = keepCalendarClear(p.fp, p.field, 8, undefined, { side });
    flushFrames();
    // Below, lifted until its bottom is the gap inside the view: 242 - 86.
    expect(p.calendar.getBoundingClientRect().top).toBe(156);
    second();
    // A close forgets the side: flatpickr's choice stays, moved down to the view's top plus the gap.
    side.current = null;
    p.fp._positionCalendar();
    keepCalendarClear(p.fp, p.field, 8, undefined, { side });
    flushFrames();
    expect(p.calendar.getBoundingClientRect().top).toBe(8);
    expect(side.current).toBe("above");
  });

  it("scrolls by whole pixels, rounded up: a container that keeps whole pixels still leaves the gap", () => {
    const vv = new Viewport(783);
    setViewport(vv);
    // Under the field at 442.4..778.4; in a view of 600 the calendar needs
    // 186.4 px (pklnx/archivum#227, WebKit).
    const p = page({ fieldTop: 400.4, whole: true });
    keepCalendarClear(p.fp, p.field);
    flushFrames();
    vv.set(600);
    expect(p.scroller.scrollTop).toBe(187);
    expect(p.calendar.getBoundingClientRect().bottom).toBeLessThanOrEqual(600 - 8);
    expect(p.field.getBoundingClientRect().bottom).toBeLessThanOrEqual(600 - 8);
  });

  it("without a keyboard (a desktop) keeps flatpickr's side: above stays above, though scrolling would make room below", () => {
    const vv = new Viewport(783);
    setViewport(vv);
    // flatpickr: 640 + 336 > 783 and 600 > 336, so above.
    const p = page({ fieldTop: 600, above: true });
    const side = { current: null as Side | null };
    keepCalendarClear(p.fp, p.field, 8, undefined, { side });
    flushFrames();
    expect(p.calendar.getBoundingClientRect().top).toBe(600 - 336 - 2);
    expect(p.scroller.scrollTop).toBe(0);
    expect(side.current).toBe("above");
  });

  it("keeps the end field above the keyboard when it lies under the start field (stacked, 320 px) and has the focus", () => {
    const vv = new Viewport(783);
    setViewport(vv);
    // flatpickr puts the calendar above the start field (380..420): 42..378.
    const p = page({ fieldTop: 380, above: true });
    const picker = document.createElement("div");
    picker.className = "cds--date-picker";
    const end = document.createElement("input");
    // Stacked: the end field 8 px under the start field, 428..468.
    end.getBoundingClientRect = () => ({ top: 428 - p.scroller.scrollTop, bottom: 468 - p.scroller.scrollTop }) as DOMRect;
    picker.append(p.field, end);
    p.scroller.append(picker);
    end.focus();
    keepCalendarClear(p.fp, p.field);
    flushFrames();
    // A view of 420: the calendar stays above (no room below even by
    // scrolling); the end field needs 468 + 8 - 420 = 56, the start field 8.
    vv.set(420);
    expect(p.scroller.scrollTop).toBe(56);
    expect(end.getBoundingClientRect().bottom).toBe(420 - 8);
    expect(p.calendar.getBoundingClientRect().bottom).toBeLessThanOrEqual(p.field.getBoundingClientRect().bottom);
  });

  it("without a visual viewport it does nothing and does not throw", () => {
    setViewport(undefined);
    const p = page();
    const stop = keepCalendarClear(p.fp, p.field);
    flushFrames();
    expect(() => stop()).not.toThrow();
    expect(p.scroller.scrollTop).toBe(0);
  });
});
