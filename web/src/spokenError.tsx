import { useCallback, useEffect, useRef, useState } from "react";

/**
 * How long the repeat waits, in ms: nothing in the page says when VoiceOver
 * has read the refused field's own text. In Safari 27.3 that came mostly
 * within 0.1 s of the press, and the repeat about 0.2 s after it; at 100 ms
 * the gap was at times only 10 ms (pklnx/archivum#268).
 */
export const speakDelay = 250;

/**
 * Says a form's error once more after the focus has moved to a text field.
 * When the caret comes from another text field, VoiceOver in Safari reads the
 * text of the field it lands in, within about 10 ms over the error it had
 * begun to say, whether that is the field's description or an alert
 * (pklnx/archivum#268). A repeat after that text stays.
 *
 * region goes into the form and stays there, empty, so it is in place before
 * its text; it has no role, so it is no second alert or status. speak(text)
 * empties it and fills it after speakDelay, so the same error twice is said
 * twice; call it after the focus has moved. quiet() empties it and drops a
 * text still waiting; call it wherever the error is cleared.
 */
export function useSpokenError() {
  const [text, setText] = useState("");
  const timer = useRef<number | undefined>(undefined);
  const quiet = useCallback(() => {
    window.clearTimeout(timer.current);
    setText("");
  }, []);
  const speak = useCallback(
    (error: string) => {
      quiet();
      timer.current = window.setTimeout(() => setText(error), speakDelay);
    },
    [quiet],
  );
  useEffect(() => () => window.clearTimeout(timer.current), []);
  const region = (
    <p aria-live="assertive" className="cds--visually-hidden">
      {text}
    </p>
  );
  return { speak, quiet, region };
}
