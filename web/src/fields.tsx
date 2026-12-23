import { forwardRef, type ReactNode } from "react";
import { PasswordInput as CarbonPasswordInput, TextInput as CarbonTextInput, type PasswordInputProps, type TextInputProps } from "@carbon/react";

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

/** The props with the error's id appended to aria-describedby while Carbon shows the error. */
export function describedByError<P extends Described>(props: P): P {
  const { id, invalid, invalidText, disabled, readOnly } = props;
  const shown = invalid && !disabled && !readOnly && invalidText !== undefined && invalidText !== null && invalidText !== "" && invalidText !== false;
  if (!shown) return props;
  const ids = (props["aria-describedby"] ?? "").split(/\s+/).filter(Boolean);
  const error = `${id}-error-msg`;
  if (!ids.includes(error)) ids.push(error);
  return { ...props, "aria-describedby": ids.join(" ") };
}

export const TextInput = forwardRef<HTMLInputElement, TextInputProps>(function TextInput(props, ref) {
  return <CarbonTextInput ref={ref} {...describedByError(props)} />;
});

export const PasswordInput = forwardRef<HTMLInputElement, PasswordInputProps>(function PasswordInput(props, ref) {
  return <CarbonPasswordInput ref={ref} {...describedByError(props)} />;
});
