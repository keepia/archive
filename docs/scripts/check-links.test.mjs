import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import { anchorsOf, checkTree, slug } from "./check-links.mjs";

const here = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(here, "..", "..");
const script = path.join(here, "check-links.mjs");

// tree({ "docs/a.md": "…" }): a temporary repository root with these files.
function tree(files) {
	const root = mkdtempSync(path.join(tmpdir(), "check-links-"));
	for (const [name, content] of Object.entries(files)) {
		const p = path.join(root, name);
		mkdirSync(path.dirname(p), { recursive: true });
		writeFileSync(p, content);
	}
	return root;
}

// problems(files): "file:line: target…" strings for a fixture tree.
function problems(files) {
	const root = tree(files);
	try {
		return checkTree(root).map((p) => `${p.file}:${p.line}: ${p.message}`);
	} finally {
		rmSync(root, { recursive: true, force: true });
	}
}

test("a link to a missing file is reported with file and line", () => {
	const out = problems({
		"docs/a.md": "# A\n\ntext\n\nsee [b](./b.md)\n",
		"docs/c.md": "# C\n",
	});
	assert.equal(out.length, 1);
	assert.match(out[0], /^docs\/a\.md:5: \.\/b\.md: no such file/);
});

test("a link to an existing file and to a directory passes", () => {
	assert.deepEqual(problems({ "docs/a.md": "[b](./b.md) [d](./dir/)\n", "docs/b.md": "# B\n", "docs/dir/x.md": "x\n" }), []);
});

test("a link to a missing anchor in another file is reported", () => {
	const out = problems({
		"docs/a.md": "[b](./b.md#old-name)\n",
		"docs/b.md": "# B\n\n## New name\n",
	});
	assert.equal(out.length, 1);
	assert.match(out[0], /^docs\/a\.md:1: .*"old-name" in docs\/b\.md/);
	assert.deepEqual(problems({ "docs/a.md": "[b](./b.md#new-name)\n", "docs/b.md": "# B\n\n## New name\n" }), []);
});

test("a same-page anchor is checked against the file's own headings", () => {
	const out = problems({ "docs/a.md": "# A\n\n## Real one\n\n[x](#nope) [y](#real-one)\n" });
	assert.equal(out.length, 1);
	assert.match(out[0], /^docs\/a\.md:5: #nope/);
});

test("GitHub slugs: punctuation, leading digits, underscores, code spans", () => {
	assert.equal(slug("What's new? (1.7)"), "whats-new-17");
	assert.deepEqual([...anchorsOf("## What's new? (1.7)\n")], ["whats-new-17"]);
	assert.deepEqual([...anchorsOf("## `./archivum migrate`\n")], ["archivum-migrate"]);
	assert.deepEqual([...anchorsOf("## 12. Issues and plans\n")], ["12-issues-and-plans"]);
	assert.deepEqual([...anchorsOf("## Keys and a [link](x.md) in _it_\n")], ["keys-and-a-link-in-it"]);
	assert.deepEqual([...anchorsOf("## snake_case name\n")], ["snake_case-name"]);
	// VitePress would keep a leading underscore of a heading's slug; GitHub's
	// slug of "_12. Issues" has none, so this link must fail.
	const out = problems({ "docs/a.md": "[x](./b.md#_12-issues)\n", "docs/b.md": "## 12. Issues\n" });
	assert.equal(out.length, 1);
});

test("HTML entities in a heading are decoded once", () => {
	// GitHub's slug of "a &amp;lt; b" is "a-lt-b": "&amp;" is decoded last.
	assert.deepEqual([...anchorsOf("## a &amp;lt; b\n")], ["a-lt-b"]);
	assert.deepEqual([...anchorsOf("## a &lt; b &amp; c\n")], ["a--b--c"]);
});

test("HTML tags in a heading are dropped, nested and stray ones too", () => {
	assert.deepEqual([...anchorsOf("## <em>Kept</em> text\n")], ["kept-text"]);
	// "<<b>" is one span; the "i>" left behind loses its stray ">".
	assert.deepEqual([...anchorsOf("## A <<b>i> c\n")], ["a-i-c"]);
	// Removing "<scr<script>" must not leave a new "<…>" behind.
	assert.deepEqual([...anchorsOf("## x <scr<script>ipt> y\n")], ["x-ipt-y"]);
	// A "<" with no ">" after it is dropped on its own.
	assert.deepEqual([...anchorsOf("## open <tag\n")], ["open-tag"]);
});

test("repeated headings get -1, -2", () => {
	assert.deepEqual([...anchorsOf("## Same\n\n## Same\n\n## Same\n")].sort(), ["same", "same-1", "same-2"]);
	assert.deepEqual(
		problems({ "docs/a.md": "[a](./b.md#same-2) [b](./b.md#same-3)\n", "docs/b.md": "## Same\n## Same\n## Same\n" }).length,
		1,
	);
});

test("explicit <a id> and <a name> anchors pass", () => {
	const b = '# B\n\n<a id="the-x"></a>\n\n<a name="other"></a>\n';
	assert.deepEqual(problems({ "docs/a.md": "[x](./b.md#the-x) [y](./b.md#other)\n", "docs/b.md": b }), []);
	assert.equal(problems({ "docs/a.md": "[x](./b.md#third)\n", "docs/b.md": b }).length, 1);
});

test("root-absolute images and links fail, Markdown and HTML", () => {
	const out = problems({
		"docs/a.md": '![s](/screenshots/x.png)\n\n<img src="/screenshots/y.png" alt="y">\n\n[l](/guide/b)\n',
	});
	assert.equal(out.length, 3);
	assert.match(out[0], /^docs\/a\.md:1: \/screenshots\/x\.png: root-absolute image path/);
	assert.match(out[1], /^docs\/a\.md:3: \/screenshots\/y\.png: root-absolute image path/);
	assert.match(out[2], /^docs\/a\.md:5: \/guide\/b: root-absolute link/);
});

test("a relative image passes, a missing image file fails", () => {
	const files = {
		"docs/guide/a.md": '![s](../public/screenshots/x.png)\n<img src="../public/screenshots/x.png">\n',
		"docs/public/screenshots/x.png": "png",
	};
	assert.deepEqual(problems(files), []);
	delete files["docs/public/screenshots/x.png"];
	assert.equal(problems(files).length, 2);
});

test("code, comments, front matter, external targets are not checked", () => {
	const text = [
		"---",
		"title: [x](./front.md)",
		"---",
		"# A",
		"",
		"```md",
		"[fenced](./nope.md) ![x](/abs.png)",
		"```",
		"",
		"`[inline](./nope.md)` and <!-- [c](./nope.md) -->",
		"",
		"<!--",
		"[multi](./nope.md)",
		"-->",
		"",
		"[ext](https://example.com/nope.md#x) [mail](mailto:a@example.com) [net](//example.com/x)",
		"",
	].join("\n");
	assert.deepEqual(problems({ "docs/a.md": text }), []);
});

test("headings inside code fences are not anchors", () => {
	assert.equal(problems({ "docs/a.md": "```sh\n# not a heading\n```\n\n[x](#not-a-heading)\n" }).length, 1);
});

test("a fragment into a non-Markdown file is not checked", () => {
	assert.deepEqual(problems({ "docs/a.md": "[x](../src.go#L10)\n", "src.go": "package x\n" }), []);
});

test("README.md is checked too; node_modules and .vitepress are not", () => {
	const out = problems({
		"README.md": "![s](docs/public/screenshots/x.png) [d](docs/missing.md)\n",
		"docs/public/screenshots/x.png": "png",
		"docs/node_modules/p/README.md": "[x](./nope.md)\n",
		"docs/.vitepress/x.md": "[x](./nope.md)\n",
	});
	assert.equal(out.length, 1);
	assert.match(out[0], /^README\.md:1: docs\/missing\.md: no such file/);
});

test("CLI: exit 1 and file:line lines on a broken tree, 0 on a clean one", () => {
	const bad = tree({ "docs/a.md": "# A\n[b](./b.md)\n" });
	const good = tree({ "docs/a.md": "# A\n[a](#a)\n" });
	try {
		const r = spawnSync(process.execPath, [script, bad], { encoding: "utf8" });
		assert.equal(r.status, 1);
		assert.match(r.stdout, /^docs\/a\.md:2: \.\/b\.md: no such file/m);
		const ok = spawnSync(process.execPath, [script, good], { encoding: "utf8" });
		assert.equal(ok.status, 0);
	} finally {
		rmSync(bad, { recursive: true, force: true });
		rmSync(good, { recursive: true, force: true });
	}
});

test("the repository's own README.md and docs/ have no link problems", () => {
	assert.deepEqual(
		checkTree(repoRoot).map((p) => `${p.file}:${p.line}: ${p.message}`),
		[],
	);
});

test("the CLI default root is the repository root", () => {
	assert.doesNotThrow(() => execFileSync(process.execPath, [script], { encoding: "utf8" }));
});
