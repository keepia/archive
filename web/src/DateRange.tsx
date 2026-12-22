import { useEffect, useEffectEvent, useLayoutEffect, useMemo, useRef, useState, type MutableRefObject } from "react";
import { DatePicker, DatePickerInput } from "@carbon/react";
import { dateOfDay, dayOfDate } from "./format";
import { inputFormat } from "./datePresets";
import { covers, keepCalendarClear, type ClearCalendar, type Side, type StopClear } from "./calendarClearance";
import { filterText } from "./filterText";
import { lang, locale } from "./i18n";

/** Carbon's DatePicker ref: the flatpickr instance (DatePicker.js useImperativeHandle). */
export interface PickerHandle {
  calendar?: Calendar | null;
}

/** The parts of the flatpickr instance DateRange uses. */
interface Calendar {
  isOpen: boolean;
  close: () => void;
  calendarContainer?: HTMLElement;
  selectedDates: Date[];
  config: { errorHandler: (e: Error) => void };
  parseDate: (text: string, format: string) => Date | undefined;
  formatDate: (date: Date, format: string) => string;
  setDate: (dates: Date[], change: boolean) => void;
  clear: () => void;
  set: (options: object) => void;
}

/** A native pattern for the input format: Carbon's default only fits m/d/Y. */
const patternOf = (format: string) =>
  format.replace(/[^dmY]/g, (c) => `\\${c}`).replace(/[dm]/g, "\\d{1,2}").replace("Y", "\\d{4}");

/** Inclusive ISO days, "" for none. */
interface Range {
  start: string;
  end: string;
}
const none: Range = { start: "", end: "" };
const same = (a: Range, b: Range) => a.start === b.start && a.end === b.end;
// Local days, never strings (flatpickr would parse them with the input format).
// An end alone is the calendar's one selected date, as a start alone is: it
// opens on that month, and the range plugin keeps the end field (it empties
// it 10 ms after a change that leaves no dates, #205).
const datesOf = (r: Range) => (r.start ? [dateOfDay(r.start), ...(r.end ? [dateOfDay(r.end)] : [])] : r.end ? [dateOfDay(r.end)] : []);
/** The class that hides an open calendar while the user types under it (layout.css, #205). */
const typingClass = "app-calendar-typing";

/**
 * Empties the calendar. Its change event makes the range plugin focus the
 * end field from a 0 ms timer when the end field was the last field focused
 * (rangePlugin.js onChange), also after focus left the picker: an emptied
 * Bis alone, then a press outside would take focus back to Bis and open the
 * calendar again (#205). This is no pick in the calendar, so with `endLast`
 * focus calls on the end field are skipped until the plugin's timer has
 * run; the own property is removed after it.
 */
function clearCalendar(fp: Calendar, end: HTMLInputElement, endLast: boolean) {
  if (!endLast) return fp.clear();
  end.focus = () => {};
  try {
    fp.clear();
  } finally {
    setTimeout(() => delete (end as { focus?: unknown }).focus, 0);
  }
}

interface Props {
  ids: { start: string; end: string };
  labels: { start: string; end: string };
  size?: "sm" | "md";
  /** The first day, "YYYY-MM-DD" or "". */
  start: string;
  /** The last day, inclusive, "YYYY-MM-DD" or "". */
  end: string;
  /** Called only on a real change, with inclusive ISO days. */
  onChange: (start: string, end: string) => void;
  pickerRef?: MutableRefObject<PickerHandle | null>;
  /**
   * An end alone is kept: the fields show it and `onChange` gets it. The
   * search filters and the Log page apply it with an open start
   * (pklnx/archivum#205); the grant dialog refuses it (pklnx/archivum#213).
   * Without it an empty start means no dates (#385), as in the grant
   * dialog's validity window.
   */
  openStart?: boolean;
  /**
   * A hint under the start field that marks it invalid (Carbon's warning
   * icon, outline, `aria-invalid` and description); empty or missing is
   * valid (pklnx/archivum#213).
   */
  startInvalid?: string;
}

/**
 * A date range in one Carbon DatePicker with an inclusive end, in the
 * user's date format (shown under the fields), shared by the search's
 * filter form and the Log page (#377), so the two cannot drift apart. Each
 * caller maps the inclusive ISO days to its own model. Both callers are
 * lazy, so this stays out of the initial bundle.
 *
 * Typed text is committed by one rule (#385), on Enter in a field, when
 * focus leaves a field for anything but the calendar, on a press outside
 * the picker and its calendar, and when the calendar closes: both fields
 * are read as one range. Both empty means no dates, a start alone an open
 * end, both a range (sorted); an end alone is kept with `openStart` (the
 * caller applies it as an open start, #205, or refuses it,
 * pklnx/archivum#213) and no dates without it. A field that holds no date
 * puts the committed range back. The fields then show exactly what is
 * applied. Carbon and flatpickr each commit one field on these events, so
 * their listeners are pre-empted in the capture phase.
 *
 * An open calendar that lies over the field the user types in hides while
 * they type (#205: on a phone no placement keeps both the whole calendar
 * and the field in view); it stays open, and a tap on a field, Tab,
 * ArrowDown, or a placement that no longer covers the field shows it again.
 */
export function DateRange({ ids, labels, size = "md", start, end, onChange, pickerRef, openStart = false, startInvalid = "" }: Props) {
  const ft = filterText();
  const { format, placeholder } = inputFormat(locale, ft.letters);
  const hint = ft.format(placeholder);
  /** The range as the fields show it: without a start only an open start keeps the end. */
  const shown = (r: Range) => (r.start || (openStart && r.end) ? r : none);
  const value = useMemo(() => datesOf(start || openStart ? { start, end } : none), [start, end, openStart]);
  const own = useRef<PickerHandle | null>(null);
  const handle = pickerRef ?? own;
  // What was applied last. Updated at once on a change: the props stay stale
  // until the caller renders again.
  const committed = useRef<Range>({ start, end });
  // Ends the keyboard clearance of the open calendar (#125); a reopen keeps
  // the page's room to scroll (pklnx/archivum#227).
  const clear = useRef<StopClear | null>(null);
  const stopClear = (reopen = false) => {
    clear.current?.({ reopen });
    clear.current = null;
  };
  // The calendar's side of the field: kept across the range plugin's reopen
  // on every tap, forgotten when it closes (sideFor, pklnx/archivum#227).
  const side = useRef<Side | null>(null);
  const fields = () => [document.getElementById(ids.start), document.getElementById(ids.end)] as (HTMLInputElement | null)[];

  /** Fields and calendar show a range, without a change event. */
  const show = (range: Range) => {
    const fp = handle.current?.calendar;
    const [from, to] = fields();
    if (!fp || !from || !to) return;
    const r = shown(range);
    const dates = datesOf(r);
    if (fp.selectedDates.map(dayOfDate).join() !== dates.map(dayOfDate).join()) {
      // clear() also makes the range plugin forget the old end; its change
      // event is no edit (emit).
      if (!dates.length) clearCalendar(fp, to, endLast.current);
      else fp.setDate(dates, false);
      // A whole range: the value hooks without a change event, so the range
      // plugin remembers it (a later calendar click keeps its end).
      if (dates.length === 2) fp.set({});
    }
    // setDate writes only the start field for one date (also for an end alone).
    from.value = r.start ? fp.formatDate(dateOfDay(r.start), format) : "";
    to.value = r.end ? fp.formatDate(dateOfDay(r.end), format) : "";
    // Carbon puts the start of the last change event back into an empty start
    // field when the calendar closes with a selected date, as it has with an
    // end alone: a change event lets it remember the empty start (#205).
    if (!r.start) from.dispatchEvent(new Event("change"));
  };

  /** Applies a range unless the fields showed it already. */
  const emit = (r: Range) => {
    if (same(shown(r), shown(committed.current))) return;
    committed.current = r;
    onChange(r.start, r.end);
  };

  /** The range in the fields' text, or null when a field holds no date. */
  const read = (): Range | null => {
    const fp = handle.current?.calendar;
    const [from, to] = fields();
    if (!fp || !from || !to) return null;
    const day = (text: string) => {
      if (!text.trim()) return "";
      // Muted as Carbon's handleInput does: unreadable text is no error here.
      const errorHandler = fp.config.errorHandler;
      fp.config.errorHandler = () => {};
      try {
        const d = fp.parseDate(text.trim(), format);
        return d && !Number.isNaN(d.getTime()) ? dayOfDate(d) : null;
      } finally {
        fp.config.errorHandler = errorHandler;
      }
    };
    const s = day(from.value);
    const e = day(to.value);
    if (s === null || e === null) return null;
    if (!s) return openStart && e ? { start: "", end: e } : none;
    if (!e || s <= e) return { start: s, end: e };
    return { start: e, end: s };
  };

  /** Applies the fields' range and shows what is applied. */
  const settle = () => {
    const r = read() ?? committed.current;
    emit(r);
    show(shown(r));
  };

  // Before Carbon's passive value effect, whose clear() fires a change event.
  useLayoutEffect(() => {
    committed.current = { start, end };
  }, [start, end]);
  // After Carbon's value effect (a child's effects run first), which leaves
  // the end field as it was for a start alone or no start. Carbon also
  // creates flatpickr again once its start field is registered (a second
  // render after the first) and when the month labels change, and flatpickr
  // then writes the selected dates into the start field, an end alone
  // included (#205): shown again after those.
  // A layout effect: its update joins Carbon's (set from a ref callback in
  // the same commit), so the range is shown again before the next paint.
  const [registered, setRegistered] = useState(false);
  useLayoutEffect(() => setRegistered(true), []);
  const showProps = useEffectEvent(() => show({ start, end }));
  useEffect(() => showProps(), [start, end, registered, ft.nextMonth, ft.previousMonth]);

  // Whether the end field was focused after the start field, as the range
  // plugin tracks it (clearCalendar).
  const endLast = useRef(false);
  const onFocusIn = useEffectEvent((e: FocusEvent) => {
    if (isField(e.target)) endLast.current = e.target === fields()[1];
  });
  // Whether the end field was focused last when a day in the calendar was
  // clicked or chosen with Enter (pklnx/archivum#220). Recorded before
  // flatpickr's handlers (bubble listeners on the calendar): a click that
  // completes the range focuses the start field before the change event.
  const pickFromEnd = useRef(false);
  const onPick = useEffectEvent((e: Event) => {
    if (inCalendar(e.target)) pickFromEnd.current = endLast.current;
  });
  // Whether the user typed in the focused field since the calendar opened or
  // was last shown again (#205).
  const typed = useRef(false);
  /** Shows a calendar hidden while typing, at once. */
  const unhide = () => {
    typed.current = false;
    const calendar = handle.current?.calendar?.calendarContainer;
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
  const updateHidden = () => {
    const fp = handle.current?.calendar;
    const calendar = fp?.calendarContainer;
    if (!fp || !calendar) return;
    const focused = document.activeElement;
    const hide = typed.current && fp.isOpen && isField(focused) && covers(calendar.getBoundingClientRect(), (focused as HTMLElement).getBoundingClientRect());
    calendar.classList.toggle(typingClass, hide);
  };
  // Only the user's typing: flatpickr sends a plain Event("input") on the
  // start field with each of its changes, a calendar click included.
  const onInput = useEffectEvent((e: Event) => {
    if (!(e instanceof InputEvent) || e.target !== document.activeElement || !isField(e.target)) return;
    typed.current = true;
    updateHidden();
  });

  const onKeyDown = useEffectEvent((e: KeyboardEvent) => {
    if (!isField(e.target)) return;
    // Tab and ArrowDown act on the calendar: Carbon's Tab focuses a day in it
    // (a hidden calendar takes no focus, Tab would be lost) and the event fix
    // plugin's ArrowDown opens it, which fires no onOpen while it is open.
    // Show it first; both listeners run after this capture one (#205).
    if ((e.key === "Tab" && !e.shiftKey) || e.key === "ArrowDown") unhide();
    // Shift+Tab out of the start field: before Carbon closes the calendar and
    // puts an emptied start back.
    if (e.key === "Tab" && e.shiftKey && e.target === fields()[0]) return settle();
    if (e.key !== "Enter") return;
    // Enter that confirms an IME composition is the IME's: no commit, also
    // not Carbon's or flatpickr's.
    if (e.isComposing || e.keyCode === 229) return e.stopPropagation();
    // Before Carbon's, flatpickr's and the range plugin's Enter, which commit
    // one field each (and throw on an emptied one); focus stays in the field.
    e.preventDefault();
    e.stopPropagation();
    settle();
    handle.current?.calendar?.close();
  });
  const onBlur = useEffectEvent((e: FocusEvent) => {
    if (!isField(e.target)) return;
    // Instead of flatpickr's and Carbon's blur, which read one field each.
    e.stopPropagation();
    // Into the calendar: still editing (a commit there would redraw it under
    // the focused day, and the range plugin would refocus the end field).
    if (inCalendar(e.relatedTarget)) return;
    settle();
    if (!inPicker(e.relatedTarget)) handle.current?.calendar?.close();
  });
  // Escape in a field closes the calendar (Carbon, flatpickr, FilterPanel's
  // capture), and Carbon then puts an emptied start back from an older
  // change: settle first, on the document, before React's capture listeners.
  const onEscape = useEffectEvent((e: KeyboardEvent) => {
    if (e.key === "Escape" && isField(e.target)) settle();
  });
  // flatpickr's documentClick (document mousedown or touchstart, bubble
  // phase) rewrites the start field before the blur: settle and close first.
  // A touch that starts a scroll settles too.
  const onPress = useEffectEvent((e: Event) => {
    const fp = handle.current?.calendar;
    if (!fp?.isOpen || inPicker(e.target) || inCalendar(e.target)) return;
    settle();
    fp.close();
  });
  const isField = (t: EventTarget | null) => !!t && fields().includes(t as HTMLInputElement);
  const inPicker = (t: EventTarget | null) => t instanceof Node && !!document.getElementById(ids.start)?.closest(".cds--date-picker")?.contains(t);
  const inCalendar = (t: EventTarget | null) => t instanceof Node && !!handle.current?.calendar?.calendarContainer?.contains(t);

  useEffect(() => {
    const picker = document.getElementById(ids.start)?.closest(".cds--date-picker");
    if (!picker) return;
    const key = (e: Event) => onKeyDown(e as KeyboardEvent);
    const blur = (e: Event) => onBlur(e as FocusEvent);
    const press = (e: Event) => onPress(e);
    const escape = (e: Event) => onEscape(e as KeyboardEvent);
    const input = (e: Event) => onInput(e);
    const focusIn = (e: Event) => onFocusIn(e as FocusEvent);
    const pick = (e: Event) => onPick(e);
    const passive = { capture: true, passive: true };
    picker.addEventListener("keydown", key, true);
    picker.addEventListener("input", input, passive);
    picker.addEventListener("focusin", focusIn, true);
    picker.addEventListener("blur", blur, true);
    document.addEventListener("mousedown", press, true);
    document.addEventListener("touchstart", press, passive);
    document.addEventListener("keydown", escape, true);
    document.addEventListener("click", pick, true);
    document.addEventListener("keydown", pick, true);
    return () => {
      stopClear();
      document.removeEventListener("keydown", escape, true);
      document.removeEventListener("click", pick, true);
      document.removeEventListener("keydown", pick, true);
      picker.removeEventListener("keydown", key, true);
      picker.removeEventListener("input", input, passive);
      picker.removeEventListener("focusin", focusIn, true);
      picker.removeEventListener("blur", blur, true);
      document.removeEventListener("mousedown", press, true);
      document.removeEventListener("touchstart", press, passive);
    };
  }, [ids.start]);

  return (
    <DatePicker
      ref={handle as never}
      // The phone layout of every date range (layout.css, pklnx/archivum#228);
      // longer dates stack there.
      className={placeholder.length > 10 ? "app-date-range app-date-range--long" : "app-date-range"}
      datePickerType="range"
      dateFormat={format}
      locale={lang}
      value={value}
      nextMonthAriaLabel={ft.nextMonth}
      prevMonthAriaLabel={ft.previousMonth}
      onOpen={(_dates: Date[], _str: string, fp: ClearCalendar) => {
        // A tap or click on a field opens it again: shown at once, not only
        // after the next placement (which waits for a frame).
        unhide();
        fp.calendarContainer?.setAttribute("aria-label", ft.calendar);
        // The range plugin opens again on every focus or click of either
        // field, with no close between: end the earlier run first, the new
        // one then restores what flatpickr's placement undid. The inset and
        // the side stay.
        stopClear(true);
        clear.current = keepCalendarClear(fp, document.getElementById(ids.start), 8, updateHidden, { side });
      }}
      // Tab into the calendar, then Escape or out of it: settled here.
      onClose={() => {
        unhide();
        stopClear();
        side.current = null;
        pickFromEnd.current = false;
        settle();
      }}
      onChange={(dates: Date[]) => {
        // Calendar clicks. Carbon clears the calendar itself when the caller
        // lost its dates, and show() clears it: no edit then (emit).
        const [first, last] = dates;
        // A day picked from the end field with no start: it becomes the end
        // and the start stays empty (pklnx/archivum#220). flatpickr counts a
        // single date as a start, so it would complete [old end, day] or put
        // the first day into the start field. The day is the one date, or the
        // one that is not the committed end. A second pick from the end field
        // replaces the end again.
        const c = committed.current;
        if (openStart && !c.start && pickFromEnd.current && first && (!last || c.end)) {
          const picked = !last || dayOfDate(first) !== c.end ? dayOfDate(first) : dayOfDate(last);
          const r = { start: "", end: picked };
          emit(r);
          show(r);
          return;
        }
        emit({ start: first ? dayOfDate(first) : "", end: last ? dayOfDate(last) : "" });
      }}
    >
      <DatePickerInput
        id={ids.start}
        size={size}
        labelText={labels.start}
        placeholder={placeholder}
        pattern={patternOf(format)}
        helperText={hint}
        invalid={!!startInvalid}
        invalidText={startInvalid}
      />
      <DatePickerInput id={ids.end} size={size} labelText={labels.end} placeholder={placeholder} pattern={patternOf(format)} helperText={hint} />
    </DatePicker>
  );
}
