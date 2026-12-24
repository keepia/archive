import { forwardRef, useState, type FormEvent, type ReactNode } from "react";
import { PasswordInput as CarbonPasswordInput, TextInput as CarbonTextInput, type PasswordInputProps, type TextInputProps } from "@carbon/react";
import { useStandingError, type Handlers } from "./spokenError";

// Carbon's TextInput and PasswordInput link their error text to the field
// only through aria-errormessage, which Safari with VoiceOver does not read
// (pklnx/archivum#234). These wrappers also put the error's id into
// aria-describedby while Carbon shows the error, so the error is read with
// the field. Select, NumberInput and DatePickerInput already do that
// themselves. Every view imports TextInput and PasswordInput from here,
// never from @carbon/react (fields.test.tsx guards it).
//
// Carbon renders the error, with the id `${id}-error-msg`, instead of the
// helper text while the field is invalid and neither disabled nor read-only
// (useNormalizedInputProps), and spreads the caller's props after its own
// aria-describedby, so the caller's value wins. Without an error the props
// pass through unchanged: Carbon's helper id, or the caller's ids.
//
// PasswordInput with `inline` and helperText keeps Carbon's helper id even
// while invalid (its hasHelper is applied after the caller's props); no view
// uses that combination.

interface Described {
  id: string;
  invalid?: boolean;
  invalidText?: ReactNode;
  disabled?: boolean;
  readOnly?: boolean;
  "aria-describedby"?: string;
}

/** Whether Carbon shows the error. */
function showsError({ invalid, invalidText, disabled, readOnly }: Described): boolean {
  return !!invalid && !disabled && !readOnly && invalidText !== undefined && invalidText !== null && invalidText !== "" && invalidText !== false;
}

/** The props with the error's id appended to aria-describedby while Carbon shows the error. */
export function describedByError<P extends Described>(props: P): P {
  if (!showsError(props)) return props;
  const ids = (props["aria-describedby"] ?? "").split(/\s+/).filter(Boolean);
  const error = `${props.id}-error-msg`;
  if (!ids.includes(error)) ids.push(error);
  return { ...props, "aria-describedby": ids.join(" ") };
}

interface Checked {
  required?: boolean;
  value?: unknown;
  onInvalid?: (e: FormEvent<never>) => void;
  "aria-invalid"?: unknown;
}

/**
 * The props with aria-invalid="false" while a required field is empty and
 * the browser has not refused it. Without the attribute, which Carbon sets
 * only while `invalid` is set, Safari reports the browser's own validity, and
 * VoiceOver reads an untouched empty required field as invalid
 * (pklnx/archivum#255). The browser's invalid event (a refused submit) ends
 * that, so its own state counts again; a value starts afresh. Carbon's
 * `invalid` and the caller's aria-invalid win.
 */
export function useUntouched<P extends Checked>(props: P): P {
  const [refused, setRefused] = useState(false);
  const empty = props.required === true && props.value === "";
  if (refused && !empty) setRefused(false);
  if (!empty) return props;
  return {
    ...props,
    "aria-invalid": props["aria-invalid"] ?? (refused ? undefined : false),
    onInvalid: (e: FormEvent<never>) => {
      setRefused(true);
      props.onInvalid?.(e);
    },
  };
}

/**
 * The handlers and the region that say the field's error (useStandingError,
 * pklnx/archivum#241), for a field with invalidText; without it there is no
 * error to say. The region is there before the error. Only a string is said,
 * as all our error texts are; for any other node the region stays empty.
 */
export function useErrorSaid<E>(props: Described & Handlers<E>): { handlers: Handlers<E>; region: ReactNode } {
  const { invalidText } = props;
  const { handlers, region } = useStandingError<E>(props, showsError(props) && typeof invalidText === "string" ? invalidText : "");
  return invalidText === undefined ? { handlers: {}, region: null } : { handlers, region };
}

export const TextInput = forwardRef<HTMLInputElement, TextInputProps>(function TextInput(props, ref) {
  const { handlers, region } = useErrorSaid<HTMLInputElement>(props);
  return (
    <>
      <CarbonTextInput ref={ref} {...describedByError(useUntouched(props))} {...handlers} />
      {region}
    </>
  );
});

export const PasswordInput = forwardRef<HTMLInputElement, PasswordInputProps>(function PasswordInput(props, ref) {
  const { handlers, region } = useErrorSaid<HTMLInputElement>(props);
  return (
    <>
      <CarbonPasswordInput ref={ref} {...describedByError(useUntouched(props))} {...handlers} />
      {region}
    </>
  );
});
