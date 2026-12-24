import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type CompositionEventHandler,
  type FocusEventHandler,
  type InputEventHandler,
  type KeyboardEventHandler,
} from "react";

/**
 * How long the repeat waits, in ms: nothing in the page says when VoiceOver
 * has read the refused field's own text. In Safari 27.3 that came mostly
 * within 0.1 s of the press, and the repeat about 0.2 s after it; at 100 ms
 * the gap was at times only 10 ms (pklnx/archivum#268).
 */
export const speakDelay = 250;

/**
 * How long nothing is said again after a key, in ms: about 1 s after the
 * last key VoiceOver in Safari 27.3 says the word typed, over whatever it is
 * saying then, also when Enter has sent the form and moved the focus
 * (pklnx/archivum#241).
 */
export const typingPause = 2000;

let typedAt = -Infinity;
// Only typing is an InputEvent: a calendar, a checkbox and a select send a plain Event.
document.addEventListener("input", (e) => {
  if (e instanceof InputEvent) typedAt = performance.now();
}, true);
// An IME composition ends without a key of its own in some browsers.
document.addEventListener("compositionend", () => (typedAt = performance.now()), true);
/** What is left of typingPause, in ms; 0 or less when it is over. */
const pauseLeft = () => typedAt + typingPause - performance.now();

/** The quiet of the form or field that spoke last: only one of them says something. */
let last: (() => void) | undefined;

/** For tests with a fake clock: forgets the last key, whose time is of another clock. */
export function resetTyping() {
  typedAt = -Infinity;
}

/**
 * Says a form's error once more after the focus has moved to a text field.
 * When the caret comes from another text field, VoiceOver in Safari reads the
 * text of the field it lands in, within about 10 ms over the error it had
 * begun to say, whether that is the field's description or an alert
 * (pklnx/archivum#268). A repeat after that text stays.
 *
 * region goes into the form and stays there, empty, so it is in place before
 * its text; it has no role, so it is no second alert or status. speak(text)
 * empties it and fills it after speakDelay, or typingPause after the last key
 * if that is later, so the same error twice is said twice; call it after the
 * focus has moved. It ends what another form or field was saying. A function
 * is asked for the text when the wait is over. quiet() empties the region and
 * drops a text still waiting; call it wherever the error is cleared. empty()
 * empties it only.
 */
export function useSpokenError() {
  const [text, setText] = useState("");
  const timer = useRef<number | undefined>(undefined);
  const quiet = useCallback(() => {
    window.clearTimeout(timer.current);
    setText("");
  }, []);
  const speak = useCallback(
    (error: string | (() => string)) => {
      if (last !== quiet) last?.();
      last = quiet;
      quiet();
      timer.current = window.setTimeout(() => setText(typeof error === "string" ? error : error()), Math.max(speakDelay, pauseLeft()));
    },
    [quiet],
  );
  useEffect(() => () => window.clearTimeout(timer.current), []);
  const region = (
    <p aria-live="assertive" className="cds--visually-hidden">
      {text}
    </p>
  );
  const empty = useCallback(() => setText(""), []);
  return { speak, quiet, empty, region };
}

export interface Handlers<E> {
  onInput?: InputEventHandler<E>;
  onCompositionEnd?: CompositionEventHandler<E>;
  onKeyDown?: KeyboardEventHandler<E>;
  onFocus?: FocusEventHandler<E>;
  onBlur?: FocusEventHandler<E>;
}

/**
 * Says the error of the field that has the focus where VoiceOver in Safari
 * leaves it out (pklnx/archivum#241). VoiceOver reads a focused field again
 * when its error appears, so that alone needs nothing. But the word typed,
 * said about 1 s after the last key, cuts it off, and Enter with the same
 * error still there says nothing.
 *
 * shown is the error the field shows, "" for none. It is said again
 * - after typing, once per error, when typingPause is over;
 * - after Enter, each time, unless the error changed by then;
 * - when the focus arrives within typingPause.
 * Leaving the field, or another error or none, empties the region. Nothing is
 * said into an IME composition; the wait starts at its end.
 *
 * caller holds the field's own handlers, which are called first; the returned
 * ones replace them. region goes next to the field, inside the form: outside
 * an open modal dialog it may not be said.
 */
export function useStandingError<E>(caller: Handlers<E>, shown: string) {
  const { speak, quiet, empty, region } = useSpokenError();
  const error = useRef("");
  const said = useRef(false);
  // A layout effect: the error is there when flushSync returns, before the focus.
  useLayoutEffect(() => {
    error.current = shown;
    said.current = false;
    // Within the pause the wait after typing goes on, for the new error.
    if (pauseLeft() > 0) empty();
    else quiet();
  }, [shown, quiet, empty]);
  const say = () => {
    said.current = error.current !== "";
    return error.current;
  };
  const sayOnce = () => (said.current ? "" : say());
  const handlers: Required<Handlers<E>> = {
    onInput: (e) => {
      caller.onInput?.(e);
      // Nothing into a running composition: the wait starts at its end.
      if ((e.nativeEvent as InputEvent).isComposing) quiet();
      else speak(sayOnce);
    },
    onCompositionEnd: (e) => {
      caller.onCompositionEnd?.(e);
      speak(sayOnce);
    },
    onKeyDown: (e) => {
      caller.onKeyDown?.(e);
      if (e.key === "Enter" && !e.nativeEvent.isComposing && e.keyCode !== 229 && error.current !== "") speak(say);
    },
    onFocus: (e) => {
      caller.onFocus?.(e);
      if (error.current !== "" && pauseLeft() > 0) speak(say);
    },
    onBlur: (e) => {
      caller.onBlur?.(e);
      quiet();
    },
  };
  return { handlers, region };
}
