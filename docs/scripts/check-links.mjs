// Checks the links, images and anchors of README.md and docs/**/*.md.
//
// The docs are not published as a site; they are read as files in the
// repository on github.com, so links must work there. VitePress fails a build
// on a dead page link, but it does not check anchors, and it slugs headings
// differently from GitHub in some cases. This check uses GitHub's rules:
//
//   - a root-absolute target (/screenshots/x.png) fails: GitHub resolves it
//     against the repository root, not against docs/public/;
//   - a relative target must exist (a file or a directory);
//   - a fragment on a .md target, and a bare #fragment (the file's own
//     headings), must be a heading slug of that file or an explicit
//     <a id="..."> / <a name="..."> anchor.
//
// Skipped: front matter, fenced code, inline code, HTML comments, external
// targets (scheme: or //), and fragments into files that are not Markdown.
//
// Usage: node scripts/check-links.mjs [repository root]
//   Prints "file:line: problem" for each problem; exits 1 if there are any.

import { existsSync, readdirSync, readFileSync, statSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const SKIP_DIRS = new Set(["node_modules", ".vitepress", ".git"]);

// Replaces everything that is not prose by spaces (newlines stay, so that
// offsets and line numbers match the original): front matter, fenced code,
// HTML comments, inline code spans.
export function stripNonProse(text) {
  const blank = (s) => s.replace(/[^\n]/g, " ");
  let out = text;
  const fm = /^---\r?\n[\s\S]*?\r?\n---[ \t]*(?:\r?\n|$)/.exec(out);
  if (fm) out = blank(fm[0]) + out.slice(fm[0].length);
  // Fenced code blocks, line by line (a fence closes with the same character
  // and at least as many of them).
  const lines = out.split("\n");
  let fence = null;
  for (let i = 0; i < lines.length; i++) {
    const m = /^ {0,3}(`{3,}|~{3,})/.exec(lines[i]);
    if (fence) {
      if (m && m[1][0] === fence[0] && m[1].length >= fence.length && /^ {0,3}[`~]+\s*$/.test(lines[i])) fence = null;
      lines[i] = blank(lines[i]);
    } else if (m) {
      fence = m[1];
      lines[i] = blank(lines[i]);
    }
  }
  out = lines.join("\n");
  out = out.replace(/<!--[\s\S]*?-->/g, blank);
  // Inline code spans: a run of N backticks up to the next run of N.
  out = out.replace(/(`+)([\s\S]*?[^`])\1(?!`)/g, blank);
  return out;
}

function decodeEntities(s) {
  return s
    .replace(/&lt;/g, "<")
    .replace(/&gt;/g, ">")
    .replace(/&quot;/g, '"')
    .replace(/&#39;|&apos;/g, "'")
    .replace(/&amp;/g, "&"); // last: "&amp;lt;" must stay "&lt;", not become "<"
}

// Drops every "<…>" span (from a "<" to the next ">") and every stray "<" or
// ">". A plain scan, not a regex replacement: no "<" or ">" can be left over
// or formed by the removal, whatever the nesting ("<<b>i>" gives "i").
function stripTags(s) {
  let out = "";
  for (let i = 0; i < s.length; i++) {
    const c = s[i];
    if (c === "<") {
      const end = s.indexOf(">", i + 1);
      if (end >= 0) i = end;
    } else if (c !== ">") {
      out += c;
    }
  }
  return out;
}

// The text of a heading as GitHub renders it: inline Markdown reduced to its
// text. Code spans keep their content (the caller passes the original line).
function headingText(raw) {
  let t = raw.replace(/\s+#+\s*$/, "").trim();
  t = t.replace(/!\[([^\]]*)\]\([^)]*\)/g, "$1");
  t = t.replace(/\[([^\]]*)\]\([^)]*\)/g, "$1");
  t = t.replace(/\[([^\]]*)\]\[[^\]]*\]/g, "$1");
  t = t.replace(/(`+)([\s\S]*?[^`])\1(?!`)/g, "$2");
  t = stripTags(t);
  t = decodeEntities(t);
  t = t.replace(/\*+/g, "");
  // _emphasis_ at word boundaries; underscores inside words stay.
  t = t.replace(/(^|[^\p{L}\p{N}_])_+([^_]+?)_+(?![\p{L}\p{N}_])/gu, "$1$2");
  return t.trim();
}

// GitHub's heading slug: lowercase; every character that is not a letter,
// mark, number, underscore, hyphen or space is dropped; spaces become hyphens.
export function slug(text) {
  return text
    .toLowerCase()
    .replace(/[^\p{L}\p{M}\p{N}_\- ]/gu, "")
    .replace(/ /g, "-");
}

// The anchors of a Markdown file: Set of heading slugs (the n-th repeat of a
// slug gets -n) and explicit <a id> / <a name> anchors.
export function anchorsOf(text) {
  const anchors = new Set();
  const seen = new Map();
  const prose = stripNonProse(text);
  const originalLines = text.split("\n");
  prose.split("\n").forEach((line, i) => {
    const m = /^ {0,3}#{1,6}[ \t]+(.*)$/.exec(line);
    if (!m) return;
    // Code spans were blanked in `prose`; read the heading from the original.
    const orig = /^ {0,3}#{1,6}[ \t]+(.*)$/.exec(originalLines[i]);
    const s = slug(headingText((orig ?? m)[1]));
    const n = seen.get(s) ?? 0;
    seen.set(s, n + 1);
    anchors.add(n === 0 ? s : `${s}-${n}`);
  });
  for (const m of prose.matchAll(/<a\s[^>]*?\b(?:id|name)\s*=\s*(?:"([^"]*)"|'([^']*)')/gi)) {
    anchors.add(m[1] ?? m[2]);
  }
  return anchors;
}

// All link-like targets of a prose text: { target, offset, image }.
export function targetsOf(prose) {
  const found = [];
  // [text](target) and ![alt](target); the target ends at the matching ")".
  for (const m of prose.matchAll(/\]\(/g)) {
    let i = m.index + 2;
    while (prose[i] === " " || prose[i] === "\t") i++;
    let target;
    if (prose[i] === "<") {
      const end = prose.indexOf(">", i);
      if (end < 0) continue;
      target = prose.slice(i + 1, end);
    } else {
      let depth = 0;
      let j = i;
      for (; j < prose.length; j++) {
        const c = prose[j];
        if (c === "(") depth++;
        else if (c === ")") {
          if (depth === 0) break;
          depth--;
        } else if (c === "\n" || c === " " || c === "\t") break;
      }
      target = prose.slice(i, j);
    }
    // The "![" before the "[...]" that this "](" closes is not tracked
    // exactly; whether it is an image only changes the wording of a message.
    const open = prose.lastIndexOf("[", m.index);
    found.push({ target, offset: i, image: open > 0 && prose[open - 1] === "!" });
  }
  // Reference definitions: [label]: target
  for (const m of prose.matchAll(/^ {0,3}\[[^\]\n]+\]:[ \t]*<?([^\s>]+)>?/gm)) {
    found.push({ target: m[1], offset: m.index + m[0].indexOf(m[1]), image: false });
  }
  // HTML: <img src="…"> and <a href="…">
  for (const m of prose.matchAll(/<(img|a)\s[^>]*?\b(src|href)\s*=\s*(?:"([^"]*)"|'([^']*)')/gi)) {
    const t = m[3] ?? m[4];
    found.push({ target: t, offset: m.index + m[0].lastIndexOf(t), image: m[1].toLowerCase() === "img" });
  }
  return found.filter((f) => f.target !== "");
}

function lineOf(text, offset) {
  let n = 1;
  for (let i = 0; i < offset; i++) if (text.charCodeAt(i) === 10) n++;
  return n;
}

function markdownFiles(root) {
  const files = [];
  if (existsSync(path.join(root, "README.md"))) files.push(path.join(root, "README.md"));
  const walk = (dir) => {
    for (const e of readdirSync(dir, { withFileTypes: true }).sort((a, b) => a.name.localeCompare(b.name))) {
      if (SKIP_DIRS.has(e.name)) continue;
      const p = path.join(dir, e.name);
      if (e.isDirectory()) walk(p);
      else if (e.name.endsWith(".md")) files.push(p);
    }
  };
  if (existsSync(path.join(root, "docs"))) walk(path.join(root, "docs"));
  return files;
}

// Returns [{ file, line, message }] for the tree at `root` (relative file
// names, forward slashes).
export function checkTree(root) {
  const problems = [];
  const anchorCache = new Map();
  const anchorsFor = (file) => {
    if (!anchorCache.has(file)) anchorCache.set(file, anchorsOf(readFileSync(file, "utf8")));
    return anchorCache.get(file);
  };
  const rel = (f) => path.relative(root, f).split(path.sep).join("/");

  for (const file of markdownFiles(root)) {
    const text = readFileSync(file, "utf8");
    const prose = stripNonProse(text);
    for (const { target, offset, image } of targetsOf(prose)) {
      if (/^[a-z][a-z0-9+.-]*:/i.test(target) || target.startsWith("//")) continue;
      const line = lineOf(text, offset);
      const report = (message) => problems.push({ file: rel(file), line, message });
      const hash = target.indexOf("#");
      const rawPath = hash < 0 ? target : target.slice(0, hash);
      const rawFrag = hash < 0 ? null : target.slice(hash + 1);
      let p = rawPath;
      let frag = rawFrag;
      try {
        p = decodeURIComponent(rawPath);
        if (rawFrag !== null) frag = decodeURIComponent(rawFrag);
      } catch {
        report(`${target}: malformed escape in the link`);
        continue;
      }
      let targetFile = file;
      if (p.startsWith("/")) {
        report(
          `${target}: root-absolute ${image ? "image path" : "link"}; GitHub resolves it against the repository root (use a relative path)`,
        );
        continue;
      }
      if (p !== "") {
        targetFile = path.resolve(path.dirname(file), p);
        if (!existsSync(targetFile)) {
          report(`${target}: no such file`);
          continue;
        }
      }
      if (frag && frag !== "" && targetFile.endsWith(".md") && statSync(targetFile).isFile()) {
        if (!anchorsFor(targetFile).has(frag)) {
          report(`${target}: no heading or <a id> "${frag}" in ${rel(targetFile)}`);
        }
      }
    }
  }
  return problems.sort((a, b) => (a.file < b.file ? -1 : a.file > b.file ? 1 : a.line - b.line));
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const root = path.resolve(process.argv[2] ?? path.join(path.dirname(fileURLToPath(import.meta.url)), "..", ".."));
  const problems = checkTree(root);
  for (const p of problems) console.log(`${p.file}:${p.line}: ${p.message}`);
  if (problems.length > 0) {
    console.error(`${problems.length} link problem${problems.length === 1 ? "" : "s"}`);
    process.exit(1);
  }
  console.log("links ok");
}
