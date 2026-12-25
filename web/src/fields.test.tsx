// The error of a TextInput or PasswordInput is in its aria-describedby while
// Carbon shows it (pklnx/archivum#234): Safari with VoiceOver does not read
// aria-errormessage, the only link Carbon sets. Counter-proof for the
// behaviour: fields.tsx re-exporting Carbon's components unchanged; the
// invalid cases resolve to the helper or nothing and fail. The guards below
// keep every view on these wrappers and off an invalid TextArea.
//
// Also: an untouched empty required field is not reported as invalid
// (pklnx/archivum#255), here and for the Select of selectField.tsx. The
// counter-proofs stand at the tests.
//
// And: the error is said again where the typed word cuts it off or nothing
// says it (pklnx/archivum#241): in the DOM, a live region next to the field.
import { readFileSync, readdirSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { SelectItem } from "@carbon/react";
import { act, cleanup, fireEvent, render } from "@testing-library/react";
import { useState, type ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { PasswordInput, TextInput } from "./fields";
import { Select } from "./selectField";
import { resetTyping, speakDelay, typingPause } from "./spokenError";

afterEach(cleanup);

/** The texts the field's aria-describedby names, in order. */
const described = (id: string) =>
  (document.getElementById(id)!.getAttribute("aria-describedby") ?? "")
    .split(/\s+/)
    .filter(Boolean)
    .map((x) => document.getElementById(x)?.textContent ?? `(missing ${x})`);

const fields = [
  ["TextInput", TextInput],
  ["PasswordInput", PasswordInput],
] as const;

describe.each(fields)("%s", (_name, Field) => {
  const caller = () => (
    <p id="note" hidden>
      Note
    </p>
  );

  it("invalid: the caller's description, then the error; no helper (Carbon shows the error instead)", () => {
    render(
      <>
        {caller()}
        <Field id="f" labelText="Name" helperText="Help" aria-describedby="note" invalid invalidText="Wrong" />
      </>,
    );
    expect(described("f")).toEqual(["Note", "Wrong"]);
    expect(document.getElementById("f")!.getAttribute("aria-errormessage")).toBe("f-error-msg");
  });

  it("invalid without a description of the caller: the error alone, once", () => {
    render(<Field id="f" labelText="Name" helperText="Help" aria-describedby="f-error-msg" invalid invalidText="Wrong" />);
    expect(described("f")).toEqual(["Wrong"]);
  });

  it("valid: unchanged, the helper", () => {
    render(<Field id="f" labelText="Name" helperText="Help" />);
    expect(described("f")).toEqual(["Help"]);
  });

  it("valid with a description of the caller: unchanged, the caller's", () => {
    render(
      <>
        {caller()}
        <Field id="f" labelText="Name" aria-describedby="note" />
      </>,
    );
    expect(described("f")).toEqual(["Note"]);
  });

  it.each([["disabled"], ["readOnly"]])("invalid but %s: Carbon shows no error, and none is linked", (prop) => {
    render(<Field id="f" labelText="Name" invalid invalidText="Wrong" {...{ [prop]: true }} />);
    expect(described("f")).toEqual([]);
  });

  it("invalid without a text: nothing to read, none is linked", () => {
    render(<Field id="f" labelText="Name" invalid invalidText="" />);
    expect(described("f")).toEqual([]);
  });

  it("forwards the ref to the input", () => {
    const ref = { current: null as HTMLInputElement | null };
    render(<Field ref={ref} id="f" labelText="Name" />);
    expect(ref.current).toBe(document.getElementById("f"));
  });
});

interface State {
  value: string;
  required?: boolean;
  invalid?: boolean;
  onInvalid?: () => void;
}
const onChange = () => {};
const checked: [string, (p: State) => ReactNode][] = [
  ["TextInput", (p) => <TextInput id="f" labelText="Name" invalidText="Wrong" onChange={onChange} {...p} />],
  ["PasswordInput", (p) => <PasswordInput id="f" labelText="Name" invalidText="Wrong" onChange={onChange} {...p} />],
  [
    "Select",
    (p) => (
      <Select id="f" labelText="Name" invalidText="Wrong" onChange={onChange} {...p}>
        <SelectItem value="" text="Choose" />
        <SelectItem value="a" text="A" />
      </Select>
    ),
  ],
];

describe.each(checked)("%s: the validity of an empty required field", (name, field) => {
  /** The field in a form, and a way to render it with another state. */
  function show(p: State) {
    const ui = (s: State) => <form onSubmit={(e) => e.preventDefault()}>{field(s)}</form>;
    const { rerender } = render(ui(p));
    const input = () => document.getElementById("f") as HTMLInputElement;
    return { input, state: () => input().getAttribute("aria-invalid"), submit: () => input().form!.requestSubmit(), change: (s: State) => rerender(ui(s)) };
  }

  // Counter-proof: useUntouched returns the props unchanged.
  it("untouched: not invalid, still required, and the browser still refuses it", () => {
    const { input, state } = show({ value: "", required: true });
    expect(state()).toBe("false");
    expect(input().required).toBe(true);
    expect(input().validity.valueMissing).toBe(true);
  });

  // Counter-proof: useUntouched without its onInvalid.
  it("after a refused submit the browser's own validity counts, and the caller hears of it", async () => {
    const onInvalid = vi.fn();
    const { submit, state } = show({ value: "", required: true, onInvalid });
    submit();
    await vi.waitFor(() => expect(state()).toBeNull());
    expect(onInvalid).toHaveBeenCalledTimes(1);
  });

  // Refused first: without that, it would pass without the reset too.
  // Counter-proof: useUntouched without setRefused(false).
  it("refused, filled, then emptied: untouched again", async () => {
    const { submit, state, change } = show({ value: "", required: true });
    submit();
    await vi.waitFor(() => expect(state()).toBeNull());
    change({ value: "a", required: true });
    expect(state()).toBeNull();
    change({ value: "", required: true });
    expect(state()).toBe("false");
  });

  // Counter-proofs: Select's effect without its check for `invalid`; the
  // text fields without `invalid` in the props passed on.
  it("the caller's invalid wins, and goes back to not invalid", () => {
    const { state, change } = show({ value: "", required: true, invalid: true });
    expect(state()).toBe("true");
    if (name !== "Select") expect(described("f")).toEqual(["Wrong"]);
    change({ value: "", required: true });
    expect(state()).toBe("false");
    change({ value: "", required: true, invalid: true });
    expect(state()).toBe("true");
  });

  // Counter-proof: useUntouched without its condition.
  it("filled or not required: no attribute, the browser's validity counts", () => {
    const { state, change } = show({ value: "a", required: true });
    expect(state()).toBeNull();
    change({ value: "" });
    expect(state()).toBeNull();
  });
});

// Counter-proof: selectField.tsx without useImperativeHandle.
it("Select forwards the ref to the select", () => {
  const ref = { current: null as HTMLSelectElement | null };
  render(<Select ref={ref} id="f" labelText="Name" />);
  expect(ref.current).toBeInstanceOf(HTMLSelectElement);
  expect(ref.current).toBe(document.getElementById("f"));
});

// The error in the field's live region (useStandingError in spokenError.tsx,
// pklnx/archivum#241). Fake timers: the pause is moved on, never waited for.
describe("the error said again", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    resetTyping();
  });
  // The fields go while the clock is still the fake one.
  afterEach(() => {
    cleanup();
    vi.useRealTimers();
  });

  const pass = (ms: number) => act(() => void vi.advanceTimersByTime(ms));
  const field = (id = "f") => document.getElementById(id) as HTMLInputElement;
  /** Our regions; Carbon's fields have a live region of their own for a counter, a span. */
  const regions = () => [...document.querySelectorAll("p[aria-live=assertive]")];
  /** What they say. */
  const said = () => regions().map((r) => r.textContent).filter(Boolean);
  const focus = (id = "f") => act(() => field(id).focus());
  const typeInto = (value: string, id = "f") => fireEvent.input(field(id), { target: { value } });
  const enter = (init: object = {}) => fireEvent.keyDown(field(), { key: "Enter", keyCode: 13, ...init });

  /** The field with the error "Wrong" for every value but "" and "ok", next to a plain field. */
  function Typed({ Field = TextInput }: { Field?: typeof TextInput }) {
    const [value, setValue] = useState("");
    return (
      <>
        <Field id="f" labelText="Name" value={value} invalid={value !== "" && value !== "ok"} invalidText="Wrong" onChange={(e) => setValue(e.target.value)} />
        <input id="other" />
      </>
    );
  }
  /** Each wrapper with an error the test sets, as an answer of the server or a refused submit does. */
  const kinds: [string, (error: string) => ReactNode][] = [
    ["TextInput", (error) => <TextInput id="f" labelText="Name" invalid={error !== ""} invalidText={error} />],
    [
      "Select",
      (error) => (
        <Select id="f" labelText="Name" invalid={error !== ""} invalidText={error}>
          <SelectItem value="" text="Choose" />
        </Select>
      ),
    ],
  ];
  const showWith = (ui: (error: string) => ReactNode, first = "") => {
    const all = (error: string) => (
      <>
        {ui(error)}
        <input id="other" />
      </>
    );
    const { rerender } = render(all(first));
    return (error: string) => rerender(all(error));
  };

  describe.each(kinds)("%s", (_name, ui) => {
    // Counter-proof: render the region only while there is an error.
    it("the region is there and empty from the first render, and stays the same element", () => {
      const change = showWith(ui);
      const [region] = regions();
      expect(region?.textContent).toBe("");
      expect(region?.getAttribute("role")).toBeNull();
      focus();
      change("Wrong");
      enter();
      pass(speakDelay);
      expect(said()).toEqual(["Wrong"]);
      expect(regions()).toEqual([region]);
    });

    // Counter-proofs: drop the onKeyDown handler; for Select, pass it as
    // onKeyDown, which Carbon overwrites.
    it("Enter with the same error: emptied, then said, each time", () => {
      showWith(ui, "Wrong");
      focus();
      pass(speakDelay);
      expect(said()).toEqual([]);
      for (let i = 0; i < 2; i++) {
        enter();
        expect(said()).toEqual([]);
        pass(speakDelay);
        expect(said()).toEqual(["Wrong"]);
      }
    });

    // VoiceOver reads the field again when its error changes. Counter-proof:
    // the effect empties the region but keeps the wait.
    it("Enter that brings another error: not repeated", () => {
      const change = showWith(ui, "Wrong");
      focus();
      enter();
      pass(speakDelay - 1);
      change("Also wrong");
      pass(typingPause);
      expect(said()).toEqual([]);
    });

    // Typed in one field, Enter, and the form moves the focus to this one.
    // Counter-proof: drop the onFocus handler.
    it("the focus arrives within the pause: said when it is over", () => {
      const change = showWith(ui);
      focus("other");
      typeInto("neu", "other");
      pass(500);
      change("Wrong");
      focus();
      pass(typingPause - 501);
      expect(said()).toEqual([]);
      pass(1);
      expect(said()).toEqual(["Wrong"]);
    });

    // Counter-proof: drop the pause in onFocus's condition.
    it("the focus arrives after the pause: VoiceOver reads the field, nothing is added", () => {
      const change = showWith(ui);
      focus("other");
      typeInto("neu", "other");
      pass(typingPause);
      change("Wrong");
      focus();
      pass(typingPause);
      expect(said()).toEqual([]);
    });
  });

  // Counter-proof: a region and handlers also without invalidText.
  it("without invalidText there is no region", () => {
    render(
      <>
        <TextInput id="f" labelText="Name" />
        <PasswordInput id="p" labelText="Password" />
        <Select id="s" labelText="Choice" />
      </>,
    );
    expect(regions()).toEqual([]);
  });

  // Counter-proof for each: drop its {...handlers} in fields.tsx.
  it.each(fields)("%s: an error that appears while typing is said once, after the pause", (_name, Field) => {
    render(<Typed Field={Field as typeof TextInput} />);
    focus();
    typeInto("a");
    pass(typingPause - 1);
    typeInto("ab");
    pass(typingPause - 1);
    expect(said()).toEqual([]);
    pass(1);
    expect(said()).toEqual(["Wrong"]);
    // Counter-proof: sayOnce without the mark.
    typeInto("abc");
    expect(said()).toEqual([]);
    pass(typingPause);
    expect(said()).toEqual([]);
    // Corrected, then wrong again: a new error.
    typeInto("ok");
    typeInto("okay");
    pass(typingPause);
    expect(said()).toEqual(["Wrong"]);
  });

  // Counter-proof: quiet instead of empty within the pause in the effect.
  it("typed, Enter at once, the server's error within the pause: said when it is over", () => {
    const change = showWith(kinds[0]![1]);
    focus();
    typeInto("nobody");
    enter();
    pass(400);
    change("No such user");
    pass(typingPause - 401);
    expect(said()).toEqual([]);
    pass(1);
    expect(said()).toEqual(["No such user"]);
  });

  // Counter-proof: a wait that starts at the error (speak in the effect).
  it("typed, Enter at once, the server's error after the pause: nothing is added", () => {
    const change = showWith(kinds[0]![1]);
    focus();
    typeInto("nobody");
    enter();
    pass(typingPause + 1);
    change("No such user");
    pass(2 * typingPause);
    expect(said()).toEqual([]);
  });

  // Counter-proof: drop the quiet in onBlur.
  it.each([["waiting", typingPause - 1], ["said", typingPause]])("leaving the field ends it (%s)", (_when, ms) => {
    render(<Typed />);
    focus();
    typeInto("a");
    pass(ms);
    focus("other");
    expect(said()).toEqual([]);
    pass(typingPause);
    expect(said()).toEqual([]);
  });

  // Counter-proof: the effect without its dependency on the error.
  it("a corrected error is not said, and one that is said goes with it", () => {
    render(<Typed />);
    focus();
    typeInto("a");
    pass(typingPause - 1);
    typeInto("ok");
    pass(typingPause);
    expect(said()).toEqual([]);
    typeInto("a");
    pass(typingPause);
    expect(said()).toEqual(["Wrong"]);
    // Without an event of the field, as a form that is reset.
    cleanup();
    const change = showWith(kinds[0]![1], "Wrong");
    focus();
    enter();
    pass(speakDelay);
    expect(said()).toEqual(["Wrong"]);
    change("");
    expect(said()).toEqual([]);
  });

  // Safari sends the confirming Enter after the composition, with keyCode 229.
  // Counter-proofs: drop the isComposing check; drop the keyCode check.
  it.each([["isComposing", { isComposing: true }], ["keyCode 229", { keyCode: 229 }]])("Enter that confirms an IME composition (%s) says nothing", (_name, init) => {
    showWith(kinds[0]![1], "Wrong");
    focus();
    enter(init);
    pass(typingPause);
    expect(said()).toEqual([]);
  });

  // Counter-proof: treat an input event of a composition as typing.
  it("an error during an IME composition: silent while it runs, said when the pause after its end is over", () => {
    render(<Typed />);
    focus();
    fireEvent.compositionStart(field());
    act(() => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(field(), "k");
      field().dispatchEvent(new InputEvent("input", { bubbles: true, data: "k", isComposing: true, inputType: "insertCompositionText" }));
    });
    expect(field().getAttribute("aria-invalid")).toBe("true");
    pass(3 * typingPause);
    expect(said()).toEqual([]);
    fireEvent.compositionEnd(field());
    pass(typingPause - 1);
    expect(said()).toEqual([]);
    pass(1);
    expect(said()).toEqual(["Wrong"]);
  });

  // Counter-proof: String(invalidText) in useErrorSaid.
  it("an error that is not a string: the region stays empty", () => {
    render(<TextInput id="f" labelText="Name" invalid invalidText={<b>Wrong</b>} />);
    focus();
    enter();
    pass(speakDelay);
    expect(said()).toEqual([]);
  });

  // Counter-proof: useStandingError without the calls of caller's handlers.
  it("the caller's own handlers are still called", () => {
    const own = { onInput: vi.fn(), onCompositionEnd: vi.fn(), onKeyDown: vi.fn(), onFocus: vi.fn(), onBlur: vi.fn() };
    render(
      <>
        <TextInput id="f" labelText="Name" invalidText="Wrong" {...own} />
        <input id="other" />
      </>,
    );
    focus();
    typeInto("a");
    fireEvent.compositionEnd(field());
    enter();
    focus("other");
    for (const [name, fn] of Object.entries(own)) expect(fn, name).toHaveBeenCalledTimes(1);
  });
});

const src = dirname(fileURLToPath(import.meta.url));
const sources = () =>
  readdirSync(src, { recursive: true, encoding: "utf8" })
    .filter((f) => /\.tsx?$/.test(f) && !/\.test\.tsx?$/.test(f) && !f.startsWith("vendor/"))
    .map((f) => ({ file: f, code: readFileSync(resolve(src, f), "utf8") }));

/** The names a file imports from @carbon/react (single- and multi-line imports). */
export function carbonImports(code: string): string[] {
  const names: string[] = [];
  for (const m of code.matchAll(/import\s+(?:type\s+)?\{([^}]*)\}\s*from\s*["']@carbon\/react["']/g)) {
    for (const part of m[1]!.split(",")) {
      const name = part.trim().replace(/^type\s+/, "").split(/\s+as\s+/)[0]!;
      if (name) names.push(name);
    }
  }
  return names;
}

/**
 * Imports that could reach Carbon's TextInput or PasswordInput past the
 * named-import check: a namespace or default import of @carbon/react, or
 * any import from a path inside it.
 */
export function wideCarbonImports(code: string): string[] {
  const wide = [...code.matchAll(/import\s+(?:type\s+)?(?:\*\s+as\s+\w+|\w+)(?:\s*,\s*\{[^}]*\})?\s+from\s*["']@carbon\/react["']/g)].map((m) => m[0]);
  const deep = [...code.matchAll(/(?:from|import\s*\(|require\s*\(|import)\s*["']@carbon\/react\/[^"']*["']/g)].map((m) => m[0]);
  return [...wide, ...deep];
}

/** The element's source from its "<" at start to the end of its props: up to its closing ">" outside braces. */
function propsAt(code: string, start: number): string {
  let depth = 0;
  let end = start;
  for (; end < code.length; end++) {
    const c = code[end];
    if (c === "{") depth++;
    else if (c === "}") depth--;
    else if (c === ">" && depth === 0 && code[end - 1] !== "=") break;
  }
  return code.slice(start, end);
}

/** The lines of a file where a Select from @carbon/react, under any local name, carries required, as "line: text". */
export function requiredCarbonSelects(code: string): string[] {
  const bad: string[] = [];
  for (const m of code.matchAll(/import\s+\{([^}]*)\}\s*from\s*["']@carbon\/react["']/g)) {
    for (const part of m[1]!.split(",")) {
      const [name, local = name] = part.trim().split(/\s+as\s+/);
      if (name !== "Select") continue;
      for (const el of code.matchAll(new RegExp(`<${local}\\b`, "g"))) {
        // Only the props' names: without texts and, from the inside out, expressions.
        let props = propsAt(code, el.index!).replace(/"[^"]*"/g, "");
        while (/\{[^{}]*\}/.test(props)) props = props.replace(/\{[^{}]*\}/g, "");
        if (!/(?<![\w-])required\b/.test(props)) continue;
        const line = code.slice(0, el.index).split("\n").length;
        bad.push(`${line}: ${code.split("\n")[line - 1]!.trim()}`);
      }
    }
  }
  return bad;
}

/** The lines of a file where a <TextArea carries invalid or invalidText, as "line: text". */
export function invalidTextAreas(code: string): string[] {
  const bad: string[] = [];
  for (const m of code.matchAll(/<TextArea\b/g)) {
    if (/\binvalid(?:Text)?\b/.test(propsAt(code, m.index!).replace(/\{[^{}]*\}/g, (b) => b.replace(/\binvalid/g, "_")))) {
      const line = code.slice(0, m.index).split("\n").length;
      bad.push(`${line}: ${code.split("\n")[line - 1]!.trim()}`);
    }
  }
  return bad;
}

describe("guards", () => {
  it("finds the names of single- and multi-line imports", () => {
    expect(carbonImports(`import { Button, TextInput } from "@carbon/react";`)).toEqual(["Button", "TextInput"]);
    expect(carbonImports(`import {\n  Tag,\n  PasswordInput as P,\n  type TextInputProps,\n} from "@carbon/react";`)).toEqual(["Tag", "PasswordInput", "TextInputProps"]);
  });

  it("finds invalid on a TextArea, also after an arrow function in its props", () => {
    expect(invalidTextAreas(`<TextArea id="a" onChange={(e) => set(e.target.value)} invalid />`)).toHaveLength(1);
    expect(invalidTextAreas(`<TextArea\n  id="a"\n  onChange={(e) => set(e.target.value)}\n  invalidText={x}\n/>`)).toHaveLength(1);
    expect(invalidTextAreas(`<TextArea id="a" onChange={(e) => set(e.target.value)} />\n<TextInput invalid />`)).toEqual([]);
    expect(invalidTextAreas(`<TextArea id="a" value={invalid ? "x" : "y"} />`)).toEqual([]);
  });

  // Counter-proof: TextInput back in one view's @carbon/react import.
  it("no view imports TextInput or PasswordInput from @carbon/react: they come from fields.tsx", () => {
    const bad = sources()
      .filter(({ file }) => file !== "fields.tsx")
      .flatMap(({ file, code }) => carbonImports(code).filter((n) => n === "TextInput" || n === "PasswordInput").map((n) => `${file}: ${n}`));
    expect(bad).toEqual([]);
  });

  it("finds namespace, default and deep imports of @carbon/react", () => {
    expect(wideCarbonImports(`import * as C from "@carbon/react";`)).toHaveLength(1);
    expect(wideCarbonImports(`import Carbon from "@carbon/react";`)).toHaveLength(1);
    expect(wideCarbonImports(`import { TextInput } from "@carbon/react/lib/components/TextInput";`)).toHaveLength(1);
    expect(wideCarbonImports(`const m = await import("@carbon/react/es/components/TextInput/PasswordInput.js");`)).toHaveLength(1);
    expect(wideCarbonImports(`import { Button } from "@carbon/react";\nimport { Add } from "@carbon/icons-react";`)).toEqual([]);
  });

  // Counter-proof: import * as Carbon from "@carbon/react" in one view.
  it("no view imports @carbon/react as a namespace, a default or by a path inside it", () => {
    const bad = sources()
      .filter(({ file }) => file !== "fields.tsx")
      .flatMap(({ file, code }) => wideCarbonImports(code).map((i) => `${file}: ${i}`));
    expect(bad).toEqual([]);
  });

  it("finds required on Carbon's Select, also under another name and after an arrow function in its props", () => {
    const carbon = `import { Button, Select } from "@carbon/react";\n`;
    expect(requiredCarbonSelects(`${carbon}<Select id="a" onChange={(e) => { set(e.target.value); }} required>`)).toEqual([`2: <Select id="a" onChange={(e) => { set(e.target.value); }} required>`]);
    expect(requiredCarbonSelects(`import {\n  Select as S,\n} from "@carbon/react";\n<S\n  id="a"\n  required={x}\n>`)).toHaveLength(1);
    expect(requiredCarbonSelects(`${carbon}<Select id="a" labelText="required" helperText={t.required}>\n<SelectItem required />`)).toEqual([]);
    expect(requiredCarbonSelects(`import { Select } from "./selectField";\n<Select id="a" required>`)).toEqual([]);
  });

  // Counter-proof: Select back in UsersPage's @carbon/react import.
  it("no view gives required to a Select from @carbon/react: that one comes from selectField.tsx", () => {
    const bad = sources().flatMap(({ file, code }) => requiredCarbonSelects(code).map((l) => `${file}:${l}`));
    expect(bad).toEqual([]);
  });

  // Carbon's TextArea links its error only through aria-errormessage and
  // writes its own aria-describedby after the caller's props, so an error on
  // it cannot be read with VoiceOver in Safari (pklnx/archivum#234): show
  // the error another way. Counter-proof: invalid on RetentionPage's TextArea.
  it("no TextArea carries invalid or invalidText", () => {
    const bad = sources().flatMap(({ file, code }) => invalidTextAreas(code).map((l) => `${file}:${l}`));
    expect(bad).toEqual([]);
  });
});
