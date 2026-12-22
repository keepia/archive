// The filter form in the filter popover (#286): its fields edit the prefix
// tokens of the search text as the inline panel did; the date range is a
// Carbon DatePicker with an inclusive end and presets. flatpickr runs in
// jsdom; the listener order of a real browser is covered by e2e/filters.spec.ts.
import { useRef, useState } from "react";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from "vitest";
import { FilterPanel } from "./FilterPanel";
import type { FocusRequest } from "./SearchFilters";
import { filterTextFor } from "./filterText";
import { applySettings, messagesFor } from "./i18n";
import { dayOfDate, shiftDay } from "./format";
import { parseQuery } from "./searchSyntax";
import { calendarOpen, cases, fieldsOf, focusOf, initialRange, run, runAsync, watch, type Range, type Step } from "./test/dateRangeCases";

const ft = filterTextFor("en");

beforeEach(() => {
  vi.stubEnv("TZ", "Europe/Berlin");
  applySettings({ language: "en", locale: "en-US" });
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllEnvs();
  applySettings({ language: "en", locale: "en" });
  document.querySelectorAll(".flatpickr-calendar").forEach((c) => c.remove());
});

interface Seen {
  queries: string[];
  groups: boolean[];
  calendarOpen?: { current: () => boolean };
}

/** The form with the search text and grouping as state, as App holds them. */
function Form({ start, group: startGroup = false, seen, focus, onFocused }: { start: string; group?: boolean; seen: Seen; focus?: FocusRequest; onFocused?: (n: number) => void }) {
  const [query, setQuery] = useState(start);
  const [group, setGroup] = useState(startGroup);
  const calendarOpen = useRef<() => boolean>(() => false);
  seen.calendarOpen = calendarOpen;
  return (
    <FilterPanel
      id="f"
      query={query}
      setQuery={(q) => {
        seen.queries.push(q);
        setQuery(q);
      }}
      group={group}
      setGroup={(on) => {
        seen.groups.push(on);
        setGroup(on);
      }}
      focus={focus}
      onFocused={onFocused}
      calendarOpen={calendarOpen}
    />
  );
}

function setup(start: string, group = false) {
  const seen: Seen = { queries: [], groups: [] };
  const view = render(<Form start={start} group={group} seen={seen} />);
  return { seen, view, last: () => seen.queries.at(-1) };
}

const since = () => screen.getByLabelText(ft.since) as HTMLInputElement;
const until = () => screen.getByLabelText(ft.until) as HTMLInputElement;
const radio = (name: string) => screen.getByRole("radio", { name }) as HTMLInputElement;
/** The flatpickr instance on the Since field (Carbon's range picker has one for both fields). */
const fp = () => (document.getElementById("f-after") as unknown as { _flatpickr: { setDate: (d: Date[], change: boolean) => void; clear: () => void; isOpen: boolean; open: () => void; jumpToDate: (d: Date, triggerChange: boolean) => void; calendarContainer: HTMLElement } })._flatpickr;

describe("FilterPanel fields", () => {
  it("switches yes/no filters in place: the attachment in the text, the grouping through setGroup", () => {
    const { seen, last } = setup("invoice");
    fireEvent.click(screen.getByRole("checkbox", { name: "Has attachment" }));
    expect(last()).toBe("invoice has:attachment");
    fireEvent.click(screen.getByRole("checkbox", { name: "Has attachment" }));
    expect(last()).toBe("invoice");
    fireEvent.click(screen.getByRole("checkbox", { name: "Group by conversation" }));
    expect(seen.groups).toEqual([true]);
  });

  it("shows the prefixes of the text in its fields and sets, changes and clears them", () => {
    const { last } = setup("from:sam invoice has:attachment", true);
    expect((screen.getByRole("textbox", { name: "From" }) as HTMLInputElement).value).toBe("sam");
    expect((screen.getByRole("checkbox", { name: "Has attachment" }) as HTMLInputElement).checked).toBe(true);
    expect((screen.getByRole("checkbox", { name: "Group by conversation" }) as HTMLInputElement).checked).toBe(true);
    fireEvent.change(screen.getByRole("textbox", { name: "To or Cc" }), { target: { value: "office" } });
    expect(last()).toBe("from:sam invoice has:attachment to:office");
    fireEvent.change(screen.getByRole("textbox", { name: "From" }), { target: { value: "anna" } });
    expect(last()).toBe("from:anna invoice has:attachment to:office");
    fireEvent.change(screen.getByRole("textbox", { name: "From" }), { target: { value: "" } });
    expect(last()).toBe("invoice has:attachment to:office");
  });
});

describe("FilterPanel date range", () => {
  it("shows after: and the day before before: as local days, in the user's format", () => {
    // West of UTC a Date of "YYYY-MM-DD" would be the day before.
    vi.stubEnv("TZ", "America/Los_Angeles");
    setup("after:2026-10-01 before:2026-10-11 tax");
    expect(since().value).toBe("10/01/2026");
    expect(until().value).toBe("10/10/2026");
    cleanup();
    applySettings({ language: "de", locale: "de" });
    render(<Form start="after:2026-10-01 before:2026-10-11" seen={{ queries: [], groups: [] }} />);
    expect((screen.getByLabelText("Ab") as HTMLInputElement).value).toBe("01.10.2026");
    expect((screen.getByLabelText("Bis") as HTMLInputElement).value).toBe("10.10.2026");
  });

  it("writes the picked start as after: and the inclusive end + 1 day as before:, also across the DST end", () => {
    const { last } = setup("tax");
    act(() => fp().setDate([new Date(2026, 9, 20), new Date(2026, 9, 25)], true));
    expect(last()).toBe("tax after:2026-10-20 before:2026-10-26");
    act(() => fp().setDate([new Date(2026, 9, 3), new Date(2026, 9, 3)], true));
    expect(last()).toBe("tax after:2026-10-03 before:2026-10-04");
    // Cleared: both go.
    act(() => fp().clear());
    expect(last()).toBe("tax");
    cleanup();
    // Only a start picked so far: an open end.
    const open = setup("tax");
    act(() => fp().setDate([new Date(2026, 9, 3)], true));
    expect(open.last()).toBe("tax after:2026-10-03");
  });

  it("shows the format in the placeholder and the helper text, per locale", () => {
    for (const [lang, locale, placeholder, helper] of [
      ["en", "en-US", "mm/dd/yyyy", "Format: mm/dd/yyyy"],
      ["en", "en-GB", "dd/mm/yyyy", "Format: dd/mm/yyyy"],
      ["de", "de", "TT.MM.JJJJ", "Format: TT.MM.JJJJ"],
    ] as const) {
      applySettings({ language: lang, locale });
      const t = filterTextFor(lang);
      render(<Form start="" seen={{ queries: [], groups: [] }} />);
      for (const label of [t.since, t.until]) {
        const input = screen.getByLabelText(label) as HTMLInputElement;
        expect(input.placeholder, locale).toBe(placeholder);
        const described = document.getElementById(input.getAttribute("aria-describedby") ?? "");
        expect(described?.textContent, locale).toBe(helper);
      }
      cleanup();
    }
  });

  it("reports the calendar's live state, and none once the form is gone", () => {
    const { seen, view } = setup("");
    expect(seen.calendarOpen!.current()).toBe(false);
    act(() => fp().open());
    expect(seen.calendarOpen!.current()).toBe(true);
    // Unmounted with the calendar open: flatpickr's destroy reports no close.
    view.unmount();
    expect(seen.calendarOpen!.current()).toBe(false);
  });

  it("closes an open calendar on the first Escape in its field and keeps that Escape from the popover", () => {
    setup("");
    act(() => fp().open());
    const outer = vi.fn((e: KeyboardEvent) => e.defaultPrevented);
    window.addEventListener("keydown", outer);
    try {
      fireEvent.keyDown(since(), { key: "Escape" });
      expect(fp().isOpen).toBe(false);
      expect(outer.mock.results[0]?.value).toBe(true);
      // The second one is not taken: the popover closes on it.
      fireEvent.keyDown(since(), { key: "Escape" });
      expect(outer.mock.results[1]?.value).toBe(false);
    } finally {
      window.removeEventListener("keydown", outer);
    }
  });
});

// The shared case table of DateRange (#385), in German, with each field
// left as a browser leaves it (test/dateRangeCases.ts): the fields show
// exactly the after: and before: of the search, before: the day after the
// end.
describe("FilterPanel date range: fields and search agree", () => {
  let watching: ReturnType<typeof watch>;
  beforeEach(() => {
    applySettings({ language: "de", locale: "de" });
    watching = watch();
    // flatpickr reads a missing year as this year (row U).
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date(2026, 9, 28, 12));
  });
  afterEach(() => watching.stop());

  const dt = filterTextFor("de");
  const ab = () => screen.getByLabelText(dt.since) as HTMLInputElement;
  const bis = () => screen.getByLabelText(dt.until) as HTMLInputElement;
  const other = () => screen.getByRole("textbox", { name: messagesFor("de").from });
  const picker = { from: ab, to: bis, other };
  /** The search text of a range, before: the day after its end. */
  const queryOf = (r: Range) => ["tax", r.start && `after:${r.start}`, r.end && `before:${shiftDay(r.end, 1)}`].filter(Boolean).join(" ");
  const rangeOf = (q: string): Range => {
    const p = parseQuery(q);
    return { start: p.after, end: p.before ? shiftDay(p.before, -1) : "" };
  };

  it.each(cases)("$name", async (c) => {
    const start = queryOf(initialRange[c.initial]);
    const { seen } = setup(start);
    await runAsync(picker, c.steps);
    expect(seen.queries, "setQuery calls").toHaveLength(c.edits);
    const applied = rangeOf(seen.queries.at(-1) ?? start);
    if (c.range) expect(applied).toEqual(c.range);
    expect([ab().value, bis().value]).toEqual(fieldsOf(applied));
    expect(document.activeElement).toBe(focusOf(picker, c.focus));
    expect(calendarOpen(picker), "calendar open").toBe(c.open ?? false);
    expect(watching.errors).toEqual([]);
  });

  it("Es4 a start typed and left, a preset, then Ab emptied and Escape: no dates, not the old range", () => {
    const { seen } = setup(queryOf(initialRange.both));
    run(picker, [["type", "from", "03.10.2026"], ["leave", "outside"]]);
    fireEvent.click(radio(dt.presets.last7));
    run(picker, [["type", "from", ""], ["escape"]]);
    expect(seen.queries).toEqual(["tax after:2026-10-03 before:2026-10-21", "tax after:2026-10-22", "tax"]);
    expect([ab().value, bis().value]).toEqual(["", ""]);
    expect(calendarOpen(picker)).toBe(false);
    expect(watching.errors).toEqual([]);
  });

  it("Enter that confirms an IME composition commits nothing; the next Enter does", () => {
    const { seen } = setup(queryOf(initialRange.both));
    run(picker, [["type", "to", "25.10.2026"]]);
    fireEvent.keyDown(bis(), { key: "Enter", keyCode: 229, isComposing: true });
    expect(seen.queries).toEqual([]);
    expect(bis().value).toBe("25.10.2026");
    run(picker, [["enter", "to"]]);
    expect(seen.queries).toEqual(["tax after:2026-10-01 before:2026-10-26"]);
    expect(watching.errors).toEqual([]);
  });

  it("P a range, then a preset with a start only: Bis is emptied", () => {
    const { last } = setup(queryOf(initialRange.both));
    fireEvent.click(radio(dt.presets.last7));
    expect(last()).toBe("tax after:2026-10-22");
    expect([ab().value, bis().value]).toEqual(["22.10.2026", ""]);
  });

  // An end alone (typed in the search) is a range open at the start (#205):
  // Bis shows it, and it is kept whatever is pressed.
  it.each([
    ["Ab focused, Enter", [["focus", "from"], ["enter", "from"]]],
    ["Ab focused, press outside", [["focus", "from"], ["leave", "outside"]]],
    ["Bis focused, press outside", [["focus", "to"], ["leave", "outside"]]],
    ["Bis focused, Enter", [["focus", "to"], ["enter", "to"]]],
  ] as [string, Step[]][])("Q before: alone, %s: shown in Bis, kept, nothing sent", (_, steps) => {
    const { seen } = setup("tax before:2026-10-11");
    run(picker, steps);
    expect(seen.queries).toEqual([]);
    expect([ab().value, bis().value]).toEqual(["", "10.10.2026"]);
    expect(watching.errors).toEqual([]);
  });

  /** The calendar's selected days. */
  const selected = () => (ab() as unknown as { _flatpickr: { selectedDates: Date[] } })._flatpickr.selectedDates.map(dayOfDate);
  /** Clicks a day of the open calendar, as flatpickr's day element receives it. */
  const clickDay = (day: string) => {
    const el = [...fp().calendarContainer.querySelectorAll<HTMLElement & { dateObj?: Date }>(".flatpickr-day")].find((d) => d.dateObj && dayOfDate(d.dateObj) === day && !d.classList.contains("prevMonthDay") && !d.classList.contains("nextMonthDay"));
    if (!el) throw new Error(`no day ${day} in the calendar`);
    fireEvent.mouseDown(el);
    fireEvent.click(el);
  };

  it("R the search text changes from a range to before: alone while the form is open: shown in Bis, the calendar holds the end, nothing sent", () => {
    const calls: string[] = [];
    let edit!: (q: string) => void;
    function Search() {
      const [query, setQuery] = useState(queryOf(initialRange.both));
      edit = setQuery;
      const calendarOpen = useRef<() => boolean>(() => false);
      return <FilterPanel id="f" query={query} setQuery={(q) => { calls.push(q); setQuery(q); }} group={false} setGroup={() => {}} calendarOpen={calendarOpen} />;
    }
    render(<Search />);
    act(() => edit("tax before:2026-10-11"));
    expect(calls).toEqual([]);
    expect([ab().value, bis().value]).toEqual(["", "10.10.2026"]);
    expect(selected()).toEqual(["2026-10-10"]);
    expect(watching.errors).toEqual([]);
  });

  /** Bis alone (20.10.2026), the calendar opened from a field, a day clicked: one setQuery call, the calendar closed. */
  const clickWithBisAlone = (field: "from" | "to", day: string, range: Range) => {
    const { seen } = setup("tax before:2026-10-21");
    run(picker, [["focus", field]]);
    expect(fp().isOpen).toBe(true);
    // The calendar opens on the end's month, the end marked.
    expect(fp().calendarContainer.querySelector(".flatpickr-day.selected")?.textContent).toBe("20");
    clickDay(day);
    expect(seen.queries).toHaveLength(1);
    expect(rangeOf(seen.queries[0]!)).toEqual(range);
    expect([ab().value, bis().value]).toEqual(fieldsOf(range));
    expect(calendarOpen(picker)).toBe(false);
    expect(watching.errors).toEqual([]);
  };

  // pklnx/archivum#220, superseding the sorted range of #205 from Bis.
  it.each([
    ["before it", "2026-10-05"],
    ["after it", "2026-10-25"],
  ])("a day clicked %s with Bis alone and Bis focused: the day replaces Bis, Von stays empty, the calendar closes", (_, day) => {
    clickWithBisAlone("to", day, { start: "", end: day });
  });

  it("a day clicked with Bis alone and Von focused: the sorted range, the calendar closes", () => {
    clickWithBisAlone("from", "2026-10-25", { start: "2026-10-20", end: "2026-10-25" });
  });

  // pklnx/archivum#227, the device check on iOS 27.3 Safari: in the filter
  // popover (no scroll container) Safari pans by scrolling the window
  // (offsetTop = pageTop = scrollY = 330, every rect moved by it), the
  // keyboard leaves 365 of 695 px, innerHeight reads 365. The calendar went
  // behind the keyboard (338..674); it must lie in the visible part, where a
  // day can be tapped. flatpickr places it itself, from the stubbed boxes.
  it("iOS 27.3 with the keyboard open (Safari's pan): the calendar lies in the visible part above the keyboard, and a day tapped there replaces Bis", () => {
    const frames: FrameRequestCallback[] = [];
    vi.stubGlobal("requestAnimationFrame", (f: FrameRequestCallback) => frames.push(f));
    vi.stubGlobal("cancelAnimationFrame", () => {});
    vi.stubGlobal("innerHeight", 365);
    const root = document.documentElement;
    const replace = (target: object, key: string, descriptor: PropertyDescriptor) => {
      const old = Object.getOwnPropertyDescriptor(target, key);
      Object.defineProperty(target, key, { configurable: true, ...descriptor });
      onTestFinished(() => void (old ? Object.defineProperty(target, key, old) : delete (target as Record<string, unknown>)[key]));
    };
    replace(root, "clientHeight", { value: 695 });
    replace(root, "getBoundingClientRect", { value: () => ({ top: -330, bottom: 1000 }) as DOMRect });
    replace(window, "scrollY", { value: 330 });
    replace(window, "pageYOffset", { value: 330 });
    replace(window, "visualViewport", { value: Object.assign(new EventTarget(), { offsetTop: 330, pageTop: 330, height: 365, scale: 1 }) });
    onTestFinished(() => {
      vi.unstubAllGlobals();
      root.style.removeProperty("--app-keyboard-inset");
    });
    const { seen } = setup("tax before:2026-10-21");
    // From and To side by side at 508..540 in the document: 178..210 after the pan (measured).
    for (const input of [ab(), bis()]) {
      input.getBoundingClientRect = () => ({ top: 178, bottom: 210, left: 16, right: 166, width: 150, height: 32, x: 16, y: 178 }) as DOMRect;
      replace(input, "offsetHeight", { value: 32 });
    }
    const calendar = fp().calendarContainer;
    // style.top is in document coordinates, the rect moved by the window's scroll.
    calendar.getBoundingClientRect = () => {
      const top = parseFloat(calendar.style.top) - 330;
      return { top, bottom: top + 336, left: 16, right: 304, width: 288, height: 336, x: 16, y: top } as DOMRect;
    };
    run(picker, [["focus", "to"]]);
    expect(fp().isOpen).toBe(true);
    act(() => {
      for (const f of frames.splice(0)) f(0);
    });
    const c = calendar.getBoundingClientRect();
    expect(c.top, "below the visible top").toBeGreaterThanOrEqual(8);
    expect(c.bottom, "above the keyboard").toBeLessThanOrEqual(365 - 8);
    expect(root.style.getPropertyValue("--app-keyboard-inset")).toBe("330px");
    clickDay("2026-10-25");
    expect(seen.queries.map(rangeOf)).toEqual([{ start: "", end: "2026-10-25" }]);
    expect(watching.errors).toEqual([]);
  });

  it("before: alone round trip: a Bis typed alone writes before: without after:, and reads back", () => {
    const { seen } = setup("tax");
    run(picker, [["type", "to", "05.10.2026"], ["enter", "to"]]);
    expect(seen.queries).toEqual(["tax before:2026-10-06"]);
    expect([ab().value, bis().value]).toEqual(["", "05.10.2026"]);
    cleanup();
    setup("tax before:2026-10-06");
    expect([ab().value, bis().value]).toEqual(["", "05.10.2026"]);
  });
});

// An open calendar that lies over the field the user types in hides while
// they type (#205). jsdom has no layout: the calendar's and the fields'
// boxes are stubbed, `overlap` decides whether the calendar covers them.
// fireEvent.input sends an InputEvent in jsdom (checked below), as a
// browser does for typing; flatpickr's own input event is a plain Event.
describe("FilterPanel date range: the calendar hides while typing under it", () => {
  let overlap: boolean;
  let frames: FrameRequestCallback[];
  let viewport: EventTarget & { height: number; offsetTop: number };
  const typing = () => fp().calendarContainer.classList.contains("app-calendar-typing");
  const box = (top: number) => ({ top, bottom: top + 40, left: 200, right: 380, width: 180, height: 40, x: 200, y: top }) as DOMRect;

  beforeEach(() => {
    overlap = true;
    frames = [];
    vi.stubGlobal("requestAnimationFrame", (f: FrameRequestCallback) => frames.push(f));
    vi.stubGlobal("cancelAnimationFrame", () => {});
    viewport = Object.assign(new EventTarget(), { height: 423, offsetTop: 0 });
    Object.defineProperty(window, "visualViewport", { configurable: true, value: viewport });
  });
  afterEach(() => {
    Object.defineProperty(window, "visualViewport", { configurable: true, value: undefined });
    vi.unstubAllGlobals();
  });

  /** The form with a Bis alone, its boxes stubbed: the calendar over both fields, or below them. */
  function form(query = "tax before:2026-10-21") {
    const view = setup(query);
    fp().calendarContainer.getBoundingClientRect = () => ({ top: overlap ? 100 : 400, bottom: overlap ? 436 : 736, left: 60, right: 348, width: 288, height: 336, x: 60, y: 0 }) as DOMRect;
    since().getBoundingClientRect = () => box(300);
    until().getBoundingClientRect = () => box(300);
    return view;
  }
  /** Typing in a field as a browser sends it. */
  const typeIn = (input: HTMLInputElement, value: string) => fireEvent.input(input, { target: { value } });
  /** The clearance's next placement (a visual viewport resize), which checks the cover again. */
  const placed = () => {
    for (const f of frames.splice(0)) f(0);
    viewport.dispatchEvent(new Event("resize"));
  };

  it("fireEvent.input sends an InputEvent, as typing does", () => {
    setup("tax");
    const seen: boolean[] = [];
    const listen = (e: Event) => seen.push(e instanceof InputEvent);
    document.addEventListener("input", listen, true);
    typeIn(until(), "1");
    document.removeEventListener("input", listen, true);
    expect(seen).toEqual([true]);
  });

  it("hides on typing in the focused Bis while the calendar covers it, and a click on the field shows it at once", () => {
    form();
    act(() => until().focus());
    expect(fp().isOpen).toBe(true);
    expect(typing()).toBe(false);
    typeIn(until(), "05.1");
    expect(typing()).toBe(true);
    // Still open: Escape, Enter and a press outside work as before.
    expect(fp().isOpen).toBe(true);
    // The range plugin opens the calendar again on a click: shown without a frame.
    fireEvent.click(until());
    expect(typing()).toBe(false);
    expect(frames.length).toBeGreaterThan(0);
  });

  it("does not hide when the calendar does not cover the field, nor for input in a field without focus", () => {
    overlap = false;
    form();
    act(() => until().focus());
    typeIn(until(), "05.1");
    expect(typing()).toBe(false);
    overlap = true;
    typeIn(since(), "05.1");
    expect(typing()).toBe(false);
  });

  it("shows again once a placement no longer covers the field (the keyboard went away)", () => {
    form();
    act(() => until().focus());
    typeIn(until(), "05.1");
    expect(typing()).toBe(true);
    overlap = false;
    placed();
    expect(typing()).toBe(false);
  });

  // The range plugin opens the calendar again on every click of a field,
  // with no close between: the new run keeps --app-keyboard-inset, so the
  // page never loses its room to scroll and the browser neither clamps nor
  // restores the scroll (pklnx/archivum#227).
  it("a click on the open calendar's field keeps the keyboard inset: never removed until the calendar closes", async () => {
    // The layout viewport's height (keyboardHeight, pklnx/archivum#227); jsdom has none.
    Object.defineProperty(document.documentElement, "clientHeight", { configurable: true, value: 783 });
    onTestFinished(() => void delete (document.documentElement as { clientHeight?: number }).clientHeight);
    form();
    const root = document.documentElement;
    const inset = () => root.style.getPropertyValue("--app-keyboard-inset");
    act(() => until().focus());
    placed();
    expect(inset(), "the keyboard's height under the 423 px view").toBe("360px");
    const seen: string[] = [];
    const observer = new MutationObserver(() => seen.push(inset()));
    observer.observe(root, { attributes: true, attributeFilter: ["style"] });
    fireEvent.click(until());
    expect(fp().isOpen).toBe(true);
    // At once, before the new run's frame.
    expect(inset()).toBe("360px");
    placed();
    await Promise.resolve();
    observer.disconnect();
    expect(seen.filter((v) => v !== "360px"), "the inset was removed on the way").toEqual([]);
    expect(inset()).toBe("360px");
    // A close removes it.
    fireEvent.keyDown(until(), { key: "Escape", code: "Escape", keyCode: 27 });
    expect(fp().isOpen).toBe(false);
    expect(inset()).toBe("");
  });

  it("closing the calendar shows it at once", () => {
    form();
    act(() => until().focus());
    typeIn(until(), "05.10.2026");
    expect(typing()).toBe(true);
    fireEvent.keyDown(until(), { key: "Enter", code: "Enter", keyCode: 13 });
    expect(fp().isOpen).toBe(false);
    expect(typing()).toBe(false);
  });

  it("flatpickr's own input event on the focused Ab (with each of its changes) never hides it, nor does a day click", () => {
    form("tax");
    act(() => since().focus());
    expect(fp().isOpen).toBe(true);
    const plain: boolean[] = [];
    // A plain Event while Ab has focus.
    const listen = (e: Event) => plain.push(!(e instanceof InputEvent) && document.activeElement === since());
    since().addEventListener("input", listen);
    // A change flatpickr makes (its setDate with a change event, as on a pick).
    act(() => fp().setDate([new Date(2026, 9, 5)], true));
    expect(plain).toEqual([true]);
    expect(fp().isOpen).toBe(true);
    expect(typing()).toBe(false);
    // A day clicked: flatpickr focuses the day, then sends its event on Ab.
    const day = [...fp().calendarContainer.querySelectorAll<HTMLElement>(".flatpickr-day:not(.prevMonthDay):not(.nextMonthDay)")][19]!;
    fireEvent.mouseDown(day);
    fireEvent.click(day);
    since().removeEventListener("input", listen);
    expect(typing()).toBe(false);
  });

  it("Tab in Bis shows it before Carbon focuses a day, and the typing is over", () => {
    form();
    act(() => until().focus());
    typeIn(until(), "05.1");
    expect(typing()).toBe(true);
    fireEvent.keyDown(until(), { key: "Tab", code: "Tab", keyCode: 9 });
    expect(typing()).toBe(false);
    // Carbon's Tab went on: a day of the calendar has focus.
    expect(fp().calendarContainer.contains(document.activeElement)).toBe(true);
    placed();
    expect(typing()).toBe(false);
  });

  it("shown again, the days' visibility transitions end at once, others run on (Tab focuses a day in the same task)", () => {
    form();
    act(() => until().focus());
    typeIn(until(), "05.1");
    expect(typing()).toBe(true);
    // jsdom runs no CSS transitions: stand-ins for the ones the browser starts
    // when the calendar's visibility changes (Carbon's days: transition all).
    const visibility = { transitionProperty: "visibility", finish: vi.fn() };
    const color = { transitionProperty: "background-color", finish: vi.fn() };
    const calendar = fp().calendarContainer;
    let classAtCall: boolean | undefined;
    Object.defineProperty(calendar, "getAnimations", {
      configurable: true,
      value: () => {
        classAtCall = calendar.classList.contains("app-calendar-typing");
        return [visibility, color];
      },
    });
    fireEvent.keyDown(until(), { key: "Tab", code: "Tab", keyCode: 9 });
    expect(classAtCall).toBe(false);
    expect(visibility.finish).toHaveBeenCalledTimes(1);
    expect(color.finish).not.toHaveBeenCalled();
    // A calendar that was not hidden: nothing to end.
    fireEvent.keyDown(until(), { key: "ArrowDown", code: "ArrowDown", keyCode: 40 });
    expect(visibility.finish).toHaveBeenCalledTimes(1);
    Reflect.deleteProperty(calendar, "getAnimations");
  });

  it("ArrowDown in Bis shows it, and a later placement does not hide it again", () => {
    form();
    act(() => until().focus());
    typeIn(until(), "05.1");
    expect(typing()).toBe(true);
    fireEvent.keyDown(until(), { key: "ArrowDown", code: "ArrowDown", keyCode: 40 });
    expect(typing()).toBe(false);
    expect(document.activeElement).toBe(until());
    placed();
    expect(typing()).toBe(false);
    // Typing again hides it again.
    typeIn(until(), "05.10");
    expect(typing()).toBe(true);
  });
});

describe("FilterPanel presets", () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date(2026, 9, 28, 12));
  });

  it("fills after: only, and Any time removes both dates", () => {
    const { last } = setup("tax before:2026-01-01");
    fireEvent.click(radio(ft.presets.last7));
    expect(last()).toBe("tax after:2026-10-22");
    expect(radio(ft.presets.last7).checked).toBe(true);
    fireEvent.click(radio(ft.presets.last30));
    expect(last()).toBe("tax after:2026-09-29");
    fireEvent.click(radio(ft.presets.year));
    expect(last()).toBe("tax after:2026-01-01");
    expect(since().value).toBe("01/01/2026");
    fireEvent.click(radio(ft.presets.any));
    expect(last()).toBe("tax");
    expect(radio(ft.presets.any).checked).toBe(true);
  });

  it("selects the preset of the search, Any time without dates and Custom for other dates", () => {
    setup("after:2026-10-22");
    expect(radio(ft.presets.last7).checked).toBe(true);
    cleanup();
    setup("invoice");
    expect(radio(ft.presets.any).checked).toBe(true);
    for (const q of ["before:2026-10-01", "after:2026-10-21", "after:2025-01-01", "after:2026-10-22 before:2026-10-29"]) {
      cleanup();
      setup(q);
      expect(radio(ft.presets.custom).checked, q).toBe(true);
    }
  });

  it("Custom keeps the dates and focuses Since", () => {
    const { seen } = setup("after:2026-10-22");
    fireEvent.click(radio(ft.presets.custom));
    expect(seen.queries).toEqual([]);
    expect(radio(ft.presets.custom).checked).toBe(true);
    expect(document.activeElement).toBe(since());
  });

  it("selects Custom after a hand edit of the range, also one that a preset would give", () => {
    const { last } = setup("");
    expect(radio(ft.presets.any).checked).toBe(true);
    // Exactly Last 7 days, but picked by hand.
    act(() => fp().setDate([new Date(2026, 9, 22)], true));
    expect(last()).toBe("after:2026-10-22");
    expect(radio(ft.presets.custom).checked).toBe(true);
    // A preset afterwards is selected again.
    fireEvent.click(radio(ft.presets.year));
    expect(radio(ft.presets.year).checked).toBe(true);
  });
});

describe("FilterPanel with a focus request", () => {
  const panel = (focus: FocusRequest | undefined, onFocused: (n: number) => void) => (
    <Form start="from:sam" seen={{ queries: [], groups: [] }} focus={focus} onFocused={onFocused} />
  );

  it.each([
    ["from", "From"],
    ["to", "To or Cc"],
    ["after", ft.since],
    ["before", ft.until],
    ["has", "Has attachment"],
    ["group", "Group by conversation"],
  ] as const)("focuses %s when it mounts and acknowledges once", (field, label) => {
    const onFocused = vi.fn();
    render(panel({ field, n: 1 }, onFocused));
    expect(document.activeElement).toBe(screen.getByLabelText(label));
    expect(onFocused.mock.calls).toEqual([[1]]);
  });

  it("takes no focus without a request", () => {
    const onFocused = vi.fn();
    render(panel(undefined, onFocused));
    expect(document.activeElement).toBe(document.body);
    expect(onFocused).not.toHaveBeenCalled();
  });

  it("focuses again on a new request while mounted, also for the same field", () => {
    const onFocused = vi.fn();
    const { rerender } = render(panel({ field: "from", n: 1 }, onFocused));
    const from = screen.getByRole("textbox", { name: "From" });
    from.blur();
    rerender(panel({ field: "from", n: 2 }, onFocused));
    expect(document.activeElement).toBe(from);
    rerender(panel({ field: "to", n: 3 }, onFocused));
    expect(document.activeElement).toBe(screen.getByRole("textbox", { name: "To or Cc" }));
    expect(onFocused.mock.calls).toEqual([[1], [2], [3]]);
  });
});

describe("FilterPanel in German", () => {
  it("speaks German, the presets and the calendar's labels included", () => {
    applySettings({ language: "de", locale: "de" });
    const de = messagesFor("de");
    const dt = filterTextFor("de");
    setup("");
    expect(screen.getByRole("group", { name: de.filters })).toBeTruthy();
    for (const name of Object.values(dt.presets)) expect(radio(name)).toBeTruthy();
    expect(screen.getByRole("group", { name: de.dateRange })).toBeTruthy();
    act(() => fp().open());
    const calendar = fp().calendarContainer;
    expect(calendar.getAttribute("aria-label")).toBe(dt.calendar);
    expect(calendar.querySelector(`[aria-label="${dt.nextMonth}"]`)).not.toBeNull();
    expect(calendar.querySelector(`[aria-label="${dt.previousMonth}"]`)).not.toBeNull();
    // flatpickr's German month names. The calendar opens on the current month, and
    // flatpickr reads "now" once at import, so jump to a fixed month first;
    // triggerChange lets Carbon's month plugin redraw the month name.
    act(() => fp().jumpToDate(new Date(2026, 9, 1), true));
    expect(calendar.textContent).toContain("Oktober");
    const html = document.body.innerHTML;
    for (const s of ["Any time", "Last 7 days", "Custom", "Since", "Until", "Format: mm", "Next month", "Previous month", "calendar-container"]) expect(html, s).not.toContain(s);
  });
});
