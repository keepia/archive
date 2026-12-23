import { useEffect, useLayoutEffect, useMemo, useRef, useState, type FormEvent, type MutableRefObject } from "react";
import { DatePicker, DatePickerInput } from "@carbon/react";
import { dateOfDay, dayOfDate } from "./format";
import { inputFormat, patternOf } from "./datePresets";
import { keepCalendarClear, typingCover, type ClearCalendar, type Side, type StopClear } from "./calendarClearance";
import { filterText } from "./filterText";
import { lang, locale } from "./i18n";

// One day in a field of its own, with Carbon's calendar (single mode), for
// the period of access by address (pklnx/archivum#128). Two of them, not
// the shared DateRange: a range picker sorts its two days, and a last day
// before the first would then move the first day earlier and widen the
// access. Here each field keeps exactly the day the user chose, and the
// form compares them itself (errPeriod). Only AddressAccess.tsx imports
// this module (the Accounts chunk).

/** Carbon's DatePicker ref: the flatpickr instance. */
export interface DayHandle {
  calendar?: { close: () => void; isOpen?: boolean; calendarContainer?: HTMLElement } | null;
}

/** The input format of the user's locale (as DateRange's) and its placeholder. */
export function dayFormat(): { format: string; placeholder: string } {
  return inputFormat(locale, filterText().letters);
}

/**
 * The day a field's text names in the input format ("d", "m", "Y" and
 * separators): "YYYY-MM-DD", "" for an empty field, null for text that is
 * no day of the calendar. Strict, so the day sent is the day shown.
 */
export function parseDay(text: string, format: string): string | null {
  const t = text.trim();
  if (!t) return "";
  const order: string[] = [];
  const source = format.replace(/[dmY]|[^dmY]+/g, (part) => {
    if (part === "d" || part === "m") {
      order.push(part);
      return "(\\d{1,2})";
    }
    if (part === "Y") {
      order.push(part);
      return "(\\d{4})";
    }
    return part.replace(/[.*+?^${}()|[\]\\/]/g, "\\$&");
  });
  const match = new RegExp(`^${source}$`).exec(t);
  if (!match) return null;
  const at = (k: string) => Number(match[order.indexOf(k) + 1]);
  const [y, m, d] = [at("Y"), at("m"), at("d")];
  const day = `${String(y).padStart(4, "0")}-${String(m).padStart(2, "0")}-${String(d).padStart(2, "0")}`;
  return m >= 1 && m <= 12 && d >= 1 && dayOfDate(dateOfDay(day)) === day ? day : null;
}

interface Props {
  id: string;
  label: string;
  /** "YYYY-MM-DD" or "" for none. */
  value: string;
  /** A day picked in the calendar or typed in full; "" when the field is emptied. */
  onChange: (day: string) => void;
  invalidText?: string;
  /** A hint under the field, which describes it (aria-describedby). */
  hint?: string;
  /** Marked invalid without a text of its own (the form's alert says why). */
  invalid?: boolean;
  pickerRef?: MutableRefObject<DayHandle | null>;
}

/** A day in one field with Carbon's calendar; the format is the user's locale's. */
export function DayField({ id, label, value, onChange, invalidText = "", invalid = false, hint = "", pickerRef }: Props) {
  const ft = filterText();
  const { format, placeholder } = dayFormat();
  const dates = useMemo(() => (value ? [dateOfDay(value)] : []), [value]);
  const own = useRef<DayHandle | null>(null);
  const handle = pickerRef ?? own;
  // On a phone the field and its open calendar stay above the soft keyboard,
  // in both pan models, as in DateRange (calendarClearance.ts,
  // pklnx/archivum#227): one run per open calendar, ended when it closes or
  // the field goes. flatpickr's single mode opens once per open (no reopen
  // on a tap, unlike the range plugin); a second onOpen still ends the
  // earlier run first and keeps the inset. The calendar's side of the field
  // is kept while it is open and forgotten when it closes.
  const clear = useRef<StopClear | null>(null);
  const stopClear = (reopen = false) => {
    clear.current?.({ reopen });
    clear.current = null;
  };
  const side = useRef<Side | null>(null);
  useEffect(() => () => stopClear(), []);
  // With the keyboard open the calendar can fit neither below nor above the
  // field and then lies over it: it hides while the user types, as in
  // DateRange (calendarClearance.ts, #205). A tap on the field, Tab or
  // ArrowDown shows it again; opening and closing reset it.
  const [cover] = useState(typingCover);
  const isField = (t: EventTarget | null) => !!t && t === document.getElementById(id);

  // Typed text is never committed by flatpickr or Carbon: on blur, on
  // Enter and on a press outside its open calendar they parse it leniently
  // and, for text that is no day, empty the field (an open end where a last
  // day was meant) or move it to another day (02/30 → 02/01). Their
  // listeners are pre-empted in the capture phase, as DateRange does; the
  // text stays as typed, and the form reads it strictly when it is sent
  // (readPeriod). A day picked in the calendar still goes through onChange,
  // and a day typed in full through onInput.
  useEffect(() => {
    const input = document.getElementById(id);
    const picker = input?.closest(".cds--date-picker");
    if (!input || !picker) return;
    const inCalendar = (t: EventTarget | null) => t instanceof Node && !!handle.current?.calendar?.calendarContainer?.contains(t);
    const blur = (e: Event) => {
      if (e.target !== input) return;
      e.stopPropagation();
      // Into the calendar: still choosing; elsewhere the calendar closes.
      if (!inCalendar((e as FocusEvent).relatedTarget)) handle.current?.calendar?.close();
    };
    const typed = (e: Event) => cover.input(e, handle.current?.calendar, isField);
    // A tap or click on the field shows a calendar hidden while typing. On
    // the click, as the range plugin's reopen does in DateRange: shown on
    // the touch or press already, the calendar would take the rest of the
    // tap where it lies over the field.
    const tap = (e: Event) => {
      if (e.target === input) cover.show(handle.current?.calendar);
    };
    const key = (e: Event) => {
      const k = e as KeyboardEvent;
      cover.key(k, handle.current?.calendar, isField);
      if (k.target !== input || (k.key !== "Enter" && k.code !== "Enter")) return;
      // Enter that confirms an IME composition (Chrome: key "Process",
      // isComposing; Safari: keyCode 229 after compositionend) is the IME's:
      // no commit, also not Carbon's (its fixEventsPlugin matches the code).
      if (k.isComposing || k.keyCode === 229) return e.stopPropagation();
      // Not preventDefault: Enter still sends the form.
      e.stopPropagation();
      handle.current?.calendar?.close();
    };
    // flatpickr's own press handler (document, bubble phase) commits too:
    // close the calendar first, which it then leaves alone.
    const press = (e: Event) => {
      const fp = handle.current?.calendar;
      if (!fp?.isOpen || picker.contains(e.target as Node) || inCalendar(e.target)) return;
      fp.close();
    };
    picker.addEventListener("blur", blur, true);
    picker.addEventListener("keydown", key, true);
    picker.addEventListener("input", typed, { capture: true, passive: true });
    picker.addEventListener("click", tap, true);
    document.addEventListener("mousedown", press, true);
    document.addEventListener("touchstart", press, { capture: true, passive: true });
    return () => {
      picker.removeEventListener("blur", blur, true);
      picker.removeEventListener("keydown", key, true);
      picker.removeEventListener("input", typed, true);
      picker.removeEventListener("click", tap, true);
      document.removeEventListener("mousedown", press, true);
      document.removeEventListener("touchstart", press, true);
    };
  }, [id, handle]);

  // The hint describes the field next to Carbon's own description (the
  // format or the error), which Carbon sets on every render of the input:
  // added after each render.
  const hintId = `${id}-hint`;
  useLayoutEffect(() => {
    const input = document.getElementById(id);
    if (!input) return;
    const ids = (input.getAttribute("aria-describedby") ?? "").split(" ").filter((x) => x && x !== hintId);
    if (hint) ids.push(hintId);
    if (ids.length) input.setAttribute("aria-describedby", ids.join(" "));
    else input.removeAttribute("aria-describedby");
  });

  return (
    <div className="address-access__day">
      <DatePicker
        ref={handle as never}
        datePickerType="single"
        dateFormat={format}
        locale={lang}
        value={dates}
        nextMonthAriaLabel={ft.nextMonth}
        prevMonthAriaLabel={ft.previousMonth}
        onOpen={(_dates: Date[], _str: string, fp: ClearCalendar) => {
          fp.calendarContainer?.setAttribute("aria-label", ft.calendar);
          cover.show(fp);
          stopClear(true);
          clear.current = keepCalendarClear(fp, document.getElementById(id), 8, () => cover.update(handle.current?.calendar, isField), { side });
        }}
        onClose={() => {
          cover.show(handle.current?.calendar);
          stopClear();
          side.current = null;
        }}
        onChange={(picked: Date[]) => onChange(picked[0] ? dayOfDate(picked[0]) : "")}
      >
        <DatePickerInput
          id={id}
          size="md"
          labelText={label}
          placeholder={placeholder}
          pattern={patternOf(format)}
          helperText={ft.format(placeholder)}
          invalid={invalid || !!invalidText}
          invalidText={invalidText}
          onInput={(e: FormEvent<HTMLInputElement>) => {
            // A day typed in full counts at once (the overlap warning); the
            // form reads the fields' text again when it is sent.
            const day = parseDay(e.currentTarget.value, format);
            if (day !== null) onChange(day);
          }}
        />
      </DatePicker>
      {hint && (
        <p id={hintId} className="app-text-secondary app-text-small address-access__hint">
          {hint}
        </p>
      )}
    </div>
  );
}
