import { forwardRef, useImperativeHandle, useLayoutEffect, useRef } from "react";
import { Select as CarbonSelect, type SelectProps } from "@carbon/react";
import { useUntouched } from "./fields";

// Carbon's Select for a `required` select: an untouched empty one is not
// read as invalid (useUntouched in fields.tsx, pklnx/archivum#255). A file of
// its own, because fields.tsx is in the initial bundle and Carbon's Select is
// not. fields.test.tsx guards that no view gives `required` to Carbon's.
export const Select = forwardRef<HTMLSelectElement, SelectProps>(function Select(props, ref) {
  const own = useRef<HTMLSelectElement>(null);
  useImperativeHandle(ref, () => own.current!, []);
  const { "aria-invalid": state, ...rest } = useUntouched(props);
  // Carbon writes aria-invalid after the caller's props, so it is set on the
  // element, after each render; while `invalid` is set it is Carbon's.
  useLayoutEffect(() => {
    if (props.invalid) return;
    if (state === false) own.current?.setAttribute("aria-invalid", "false");
    else own.current?.removeAttribute("aria-invalid");
  });
  return <CarbonSelect ref={own} {...rest} />;
});
