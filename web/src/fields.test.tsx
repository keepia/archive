// The error of a TextInput or PasswordInput is in its aria-describedby while
// Carbon shows it (pklnx/archivum#234): Safari with VoiceOver does not read
// aria-errormessage, the only link Carbon sets. Counter-proof for the
// behaviour: fields.tsx re-exporting Carbon's components unchanged; the
// invalid cases resolve to the helper or nothing and fail. The guards below
// keep every view on these wrappers and off an invalid TextArea.
import { readFileSync, readdirSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { cleanup, render } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import { PasswordInput, TextInput } from "./fields";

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

/** The lines of a file where a <TextArea carries invalid or invalidText, as "line: text". */
export function invalidTextAreas(code: string): string[] {
  const bad: string[] = [];
  for (const m of code.matchAll(/<TextArea\b/g)) {
    // The element's props up to its closing ">" outside braces.
    let depth = 0;
    let end = m.index! + m[0].length;
    for (; end < code.length; end++) {
      const c = code[end];
      if (c === "{") depth++;
      else if (c === "}") depth--;
      else if (c === ">" && depth === 0 && code[end - 1] !== "=") break;
    }
    if (/\binvalid(?:Text)?\b/.test(code.slice(m.index!, end).replace(/\{[^{}]*\}/g, (b) => b.replace(/\binvalid/g, "_")))) {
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

  // Carbon's TextArea links its error only through aria-errormessage and
  // writes its own aria-describedby after the caller's props, so an error on
  // it cannot be read with VoiceOver in Safari (pklnx/archivum#234): show
  // the error another way. Counter-proof: invalid on RetentionPage's TextArea.
  it("no TextArea carries invalid or invalidText", () => {
    const bad = sources().flatMap(({ file, code }) => invalidTextAreas(code).map((l) => `${file}:${l}`));
    expect(bad).toEqual([]);
  });
});
