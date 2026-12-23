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
import { readFileSync, readdirSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { SelectItem } from "@carbon/react";
import { cleanup, render } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { PasswordInput, TextInput } from "./fields";
import { Select } from "./selectField";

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
