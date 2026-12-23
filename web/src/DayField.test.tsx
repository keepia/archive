// DayField and the soft keyboard on phones (pklnx/archivum#128, part 3;
// the rules of pklnx/archivum#227): the field being typed in and its open
// calendar stay in the visible part above the keyboard, in both pan models,
// with the numbers measured on iOS 27.3 Safari for the Log page (a scroll
// container under the 48 px header, the field at 416..456, the keyboard
// leaving 365 of 695 px). In the spec's model the browser pans the visual
// viewport (offsetTop grows, the rects stay); in Safari's it scrolls the
// window, reports the same value as offsetTop and pageTop, and every rect
// moves with it. flatpickr places the calendar itself, from the stubbed
// boxes. Counter-proof: DayField without keepCalendarClear (its onOpen only
// labels the calendar): the calendar stays at 458..794 in the document,
// behind the keyboard, and no inset is set.
//
// With the keyboard open 365 px stay visible: a 336 px calendar with its
// 8 px gaps and the 40 px field do not fit one above the other, and the
// calendar lies over the field. It hides while the user types there and
// shows again on a tap on the field, ArrowDown or Tab, and when it closes
// (typingCover, #205).
import { act, cleanup, fireEvent, render } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { covers } from "./calendarClearance";
import { DayField, type DayHandle } from "./DayField";
import { applySettings, storedSettings } from "./i18n";

type Model = "spec" | "ios";

class Visual extends EventTarget {
  height: number;
  offsetTop = 0;
  pageTop = 0;
  scale = 1;
  constructor(height: number) {
    super();
    this.height = height;
  }
}

let frames: FrameRequestCallback[] = [];
const flushFrames = () =>
  act(() => {
    for (const f of frames.splice(0)) f(0);
  });

/** jsdom's own properties replaced in a test, put back after it. */
let replaced: [object, string, PropertyDescriptor | undefined][] = [];
const replace = (target: object, key: string, descriptor: PropertyDescriptor) => {
  replaced.push([target, key, Object.getOwnPropertyDescriptor(target, key)]);
  Object.defineProperty(target, key, { configurable: true, ...descriptor });
};

beforeEach(() => {
  frames = [];
  vi.stubGlobal("requestAnimationFrame", (f: FrameRequestCallback) => frames.push(f));
  vi.stubGlobal("cancelAnimationFrame", () => {});
});
afterEach(() => {
  cleanup();
  for (const [target, key, descriptor] of replaced.reverse()) {
    if (descriptor) Object.defineProperty(target, key, descriptor);
    else delete (target as Record<string, unknown>)[key];
  }
  replaced = [];
  vi.unstubAllGlobals();
  document.documentElement.style.removeProperty("--app-keyboard-inset");
  document.querySelectorAll(".cds--header").forEach((h) => h.remove());
});

const layout = 695;
const fieldTop = 416;
const fieldHeight = 40;
const calendarHeight = 336;

function world(model: Model) {
  let winY = 0;
  const y = () => Math.round(winY);
  const vv = new Visual(layout);
  replace(window, "visualViewport", { value: vv });
  replace(window, "scrollY", { get: y });
  replace(window, "pageYOffset", { get: y });
  const root = document.documentElement;
  replace(root, "clientHeight", { value: layout });
  replace(root, "getBoundingClientRect", { value: () => ({ top: -y(), bottom: 2000 - y() }) as DOMRect });
  vi.stubGlobal("innerHeight", layout);
  const header = document.createElement("div");
  header.className = "cds--header";
  header.getBoundingClientRect = () => ({ top: -y(), bottom: 48 - y() }) as DOMRect;
  document.body.append(header);

  const handle: { current: DayHandle | null } = { current: null };
  const { container } = render(
    <div data-testid="scroller" style={{ overflowY: "auto" }}>
      <DayField id="day" label="Received until" value="" onChange={() => {}} pickerRef={handle} />
    </div>,
  );
  const scroller = container.firstElementChild as HTMLElement;
  let top = 0;
  replace(scroller, "scrollTop", { get: () => top, set: (v: number) => void (top = Math.max(0, Math.min(1000, v))) });
  scroller.getBoundingClientRect = () => ({ top: 48 - y(), bottom: layout - y() }) as DOMRect;
  const input = document.getElementById("day") as HTMLInputElement;
  input.getBoundingClientRect = () => {
    const t = fieldTop - top - y();
    return { top: t, bottom: t + fieldHeight, left: 16, right: 304, width: 288, height: fieldHeight, x: 16, y: t } as DOMRect;
  };
  replace(input, "offsetHeight", { value: fieldHeight });
  const fp = () => handle.current!.calendar as unknown as { isOpen: boolean; calendarContainer: HTMLElement; close: () => void };
  const calendar = fp().calendarContainer;
  // style.top is in document coordinates, the rect moved by the window's scroll.
  calendar.getBoundingClientRect = () => {
    const t = parseFloat(calendar.style.top) - y();
    return { top: t, bottom: t + calendarHeight, left: 16, right: 304, width: 288, height: calendarHeight, x: 16, y: t } as DOMRect;
  };
  return {
    input,
    calendar,
    fp,
    /** The keyboard: the visual viewport's height, innerHeight as Safari reports it then. */
    resize(height: number, inner = layout) {
      vv.height = height;
      vi.stubGlobal("innerHeight", inner);
      act(() => void vv.dispatchEvent(new Event("resize")));
    },
    /** The browser's pan to the focused field, in its model. */
    pan(p: number) {
      vv.offsetTop = p;
      if (model === "ios") {
        winY = p;
        vv.pageTop = p;
        act(() => void window.dispatchEvent(new Event("scroll")));
      } else vv.pageTop = y() + p;
      act(() => void vv.dispatchEvent(new Event("scroll")));
    },
    /** The visible part in rect coordinates, from the model itself. */
    view: () => (model === "ios" ? { top: vv.pageTop - y(), bottom: vv.pageTop - y() + vv.height } : { top: vv.offsetTop, bottom: vv.offsetTop + vv.height }),
  };
}

const inset = () => document.documentElement.style.getPropertyValue("--app-keyboard-inset");

describe.each<Model>(["spec", "ios"])("DayField above the soft keyboard, %s pan model", (model) => {
  it("the field and the open calendar end in the visible part above the keyboard", () => {
    const w = world(model);
    act(() => w.input.focus());
    fireEvent.click(w.input);
    expect(w.fp().isOpen, "calendar open").toBe(true);
    flushFrames();
    // Measured on the Log page: the pan comes before the keyboard's resize.
    w.pan(252.65625);
    w.resize(365, 442);
    flushFrames();
    const v = w.view();
    const f = w.input.getBoundingClientRect();
    const c = w.calendar.getBoundingClientRect();
    expect(f.top, "the field below the view's top").toBeGreaterThanOrEqual(v.top);
    expect(f.bottom, "the field above the keyboard").toBeLessThanOrEqual(v.bottom - 8 + 0.5);
    expect(c.top, "the calendar below the view's top").toBeGreaterThanOrEqual(v.top + 8 - 0.5);
    expect(c.bottom, "the calendar above the keyboard").toBeLessThanOrEqual(v.bottom - 8 + 0.5);
    expect(inset(), "room to scroll above the keyboard").toBe("330px");
  });

  it("closed, the run ends: the inset goes, a later resize moves nothing", () => {
    const w = world(model);
    act(() => w.input.focus());
    fireEvent.click(w.input);
    flushFrames();
    w.pan(252.65625);
    w.resize(365, 442);
    expect(inset()).toBe("330px");
    act(() => w.fp().close());
    expect(w.fp().isOpen).toBe(false);
    expect(inset(), "inset after close").toBe("");
    const top = w.calendar.style.top;
    w.resize(300);
    expect(w.calendar.style.top, "no run after close").toBe(top);
    expect(inset()).toBe("");
  });
});

describe.each<Model>(["spec", "ios"])("DayField hides its calendar while typing under it, %s pan model", (model) => {
  const hidden = (w: ReturnType<typeof world>) => w.calendar.classList.contains("app-calendar-typing");
  /** The field focused and tapped, the keyboard open: the calendar lies over the field. */
  function open() {
    const w = world(model);
    act(() => w.input.focus());
    fireEvent.click(w.input);
    flushFrames();
    w.pan(252.65625);
    w.resize(365, 442);
    flushFrames();
    expect(covers(w.calendar.getBoundingClientRect(), w.input.getBoundingClientRect()), "the calendar over the field").toBe(true);
    expect(hidden(w), "shown before typing").toBe(false);
    return w;
  }
  const typeIn = (w: ReturnType<typeof world>, value: string) => fireEvent.input(w.input, { target: { value } });

  it("typing hides it, the next placement keeps it hidden, a tap on the field shows it", () => {
    const w = open();
    typeIn(w, "12/3");
    expect(hidden(w), "hidden while typing").toBe(true);
    w.resize(366, 442);
    expect(hidden(w), "still hidden after a placement").toBe(true);
    // Not on the touch or the press: shown there, the calendar would take
    // the rest of the tap where it lies over the field.
    fireEvent.touchStart(w.input);
    fireEvent.mouseDown(w.input);
    expect(hidden(w), "still hidden during the tap").toBe(true);
    fireEvent.mouseUp(w.input);
    fireEvent.click(w.input);
    expect(hidden(w), "shown by the tap").toBe(false);
    expect(w.fp().isOpen).toBe(true);
    w.resize(365, 442);
    expect(hidden(w), "a placement alone does not hide it again").toBe(false);
  });

  it("a placement that no longer covers the field shows it: the keyboard closes", () => {
    const w = open();
    typeIn(w, "12/3");
    expect(hidden(w)).toBe(true);
    w.pan(0);
    w.resize(layout);
    expect(covers(w.calendar.getBoundingClientRect(), w.input.getBoundingClientRect()), "the calendar under the field again").toBe(false);
    expect(hidden(w), "shown once it no longer covers the field").toBe(false);
  });

  it.each([
    ["ArrowDown", {}],
    ["Tab", {}],
  ])("%s in the field shows it", (key) => {
    const w = open();
    typeIn(w, "12/3");
    expect(hidden(w)).toBe(true);
    fireEvent.keyDown(w.input, { key, code: key });
    expect(hidden(w), `shown by ${key}`).toBe(false);
  });

  it("closing resets it: open again, it shows until the user types", () => {
    const w = open();
    typeIn(w, "12/3");
    expect(hidden(w)).toBe(true);
    act(() => w.fp().close());
    expect(hidden(w), "shown after close").toBe(false);
    fireEvent.click(w.input);
    expect(w.fp().isOpen).toBe(true);
    flushFrames();
    w.resize(365, 442);
    expect(hidden(w), "not hidden again without typing").toBe(false);
  });
});

// pklnx/archivum#236: Carbon's DatePickerInput defaults its native pattern to
// m/d/Y, so a German day was :invalid and VoiceOver said "invalid data".
// DayField passes the pattern of the user's locale. Counter-proof: DayField
// without its pattern: "23.12.2026" is a patternMismatch.
describe("DayField's native pattern follows the locale", () => {
  afterEach(() => applySettings(storedSettings()));

  it("German: 23.12.2026 is valid, 12/31/2026 is not", () => {
    applySettings({ language: "de", locale: "de" });
    render(<DayField id="day" label="Empfangen ab" value="" onChange={() => {}} />);
    const input = document.getElementById("day") as HTMLInputElement;
    fireEvent.input(input, { target: { value: "23.12.2026" } });
    expect(input.validity.valid).toBe(true);
    fireEvent.input(input, { target: { value: "12/31/2026" } });
    expect(input.validity.patternMismatch).toBe(true);
  });
});
