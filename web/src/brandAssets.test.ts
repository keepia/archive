// @vitest-environment node
// The archivum marks, lockups and app icons (pklnx/archivum#168) are copied
// unchanged from pklnx/design-system; brand-assets.json records the release,
// the source and the checksum of each, and every copy must equal its source in
// the installed @pklnx/design-system package. BRAND-ASSETS.md holds their
// terms; LICENSE is the official PolyForm Strict 1.0.0 text, and NOTICE holds
// the copyright line, the brand exception and the boundary to earlier versions.
import { createHash } from "node:crypto";
import { existsSync, readFileSync, readdirSync } from "node:fs";
import { createRequire } from "node:module";
import { dirname, extname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";

const repo = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
const read = (path: string) => readFileSync(resolve(repo, path));
const text = (path: string) => readFileSync(resolve(repo, path), "utf8");
const sha256 = (data: Buffer | string) => createHash("sha256").update(data).digest("hex");
// The installed package (web/node_modules), the same version docs/ pins.
const require = createRequire(import.meta.url);
const pkgDir = dirname(require.resolve("@pklnx/design-system/package.json"));
// The brand files' folder in the package, and the prefix of their names there.
const brandPrefix = "project/assets/Logos/products/archivum-";

interface BrandAssets {
  repository: string;
  version: string;
  files: { path: string; source: string; sha256: string }[];
}
const assets = JSON.parse(text("brand-assets.json")) as BrandAssets;
const listed = assets.files.map((f) => f.path).sort();
const sourceOf = (path: string) => assets.files.find((f) => f.path === path)?.source;

/** Files in dir (relative to the repository) whose extension is in exts. */
function filesIn(dir: string, exts: string[]): string[] {
  return readdirSync(resolve(repo, dir), { withFileTypes: true })
    .filter((e) => e.isFile() && exts.includes(extname(e.name)))
    .map((e) => `${dir}/${e.name}`);
}

/** Width and height from a PNG's IHDR chunk. */
function pngSize(data: Buffer): [number, number] {
  expect(data.subarray(1, 4).toString("latin1")).toBe("PNG");
  expect(data.subarray(12, 16).toString("latin1")).toBe("IHDR");
  return [data.readUInt32BE(16), data.readUInt32BE(20)];
}

describe("brand assets", () => {
  it("names the design-system release both package.json files pin", () => {
    expect(assets.repository).toBe("https://github.com/pklnx/design-system");
    expect(Object.keys(assets).sort()).toEqual(["files", "repository", "version"]);
    expect(assets.version).toMatch(/^\d+\.\d+\.\d+$/);
    const pins = ["web/package.json", "docs/package.json"].map((p) => {
      const pkg = JSON.parse(text(p)) as { dependencies?: Record<string, string>; devDependencies?: Record<string, string> };
      return { ...pkg.dependencies, ...pkg.devDependencies }["@pklnx/design-system"];
    });
    expect(pins).toEqual([assets.version, assets.version]);
    const installed = JSON.parse(readFileSync(resolve(pkgDir, "package.json"), "utf8")) as { name: string; version: string };
    expect(installed).toMatchObject({ name: "@pklnx/design-system", version: assets.version });
  });

  it("are unchanged copies: every listed file has its recorded sha256", () => {
    expect(assets.files.length).toBeGreaterThan(0);
    for (const f of assets.files) {
      expect(f.source.startsWith(brandPrefix) && /^[a-z0-9.-]+$/.test(f.source.slice(brandPrefix.length)), `${f.path}: ${f.source}`).toBe(true);
      expect(f.sha256, f.path).toMatch(/^[0-9a-f]{64}$/);
      expect(existsSync(resolve(repo, f.path)), f.path).toBe(true);
      expect(sha256(read(f.path)), f.path).toBe(f.sha256);
    }
  });

  it("are unchanged copies: every listed file equals its source in the installed package", () => {
    for (const f of assets.files) {
      const source = resolve(pkgDir, f.source);
      expect(existsSync(source), `${f.path}: ${f.source} is not in @pklnx/design-system`).toBe(true);
      expect(sha256(readFileSync(source)), `${f.path} differs from ${f.source}`).toBe(sha256(read(f.path)));
      // The same file through the package's export ./brand/archivum/*.
      const exported = require.resolve(`@pklnx/design-system/brand/archivum/${f.source.slice(brandPrefix.length)}`);
      expect(sha256(readFileSync(exported)), `${f.path} differs from its export`).toBe(sha256(read(f.path)));
    }
  });

  it("lists every brand file, so none is added without a row", () => {
    const present = [
      ...filesIn("web/src/brand", [".svg", ".png"]),
      ...filesIn("web/public", [".png", ".svg"]),
      ...filesIn("docs/public", [".svg", ".png"]),
    ].sort();
    // web/src/brand holds only brand files.
    expect(readdirSync(resolve(repo, "web/src/brand")).map((n) => `web/src/brand/${n}`).sort()).toEqual(
      listed.filter((p) => p.startsWith("web/src/brand/")),
    );
    expect(present).toEqual(listed);
  });

  it("BRAND-ASSETS.md lists exactly these files and states the terms", () => {
    const md = text("BRAND-ASSETS.md");
    const section = md.split(/^## Files$/m)[1]?.split(/^## /m)[0];
    expect(section, "no Files section").toBeDefined();
    const paths = [...section!.matchAll(/^- `([^`]+)`$/gm)].map((m) => m[1]!).sort();
    expect(paths).toEqual(listed);
    const flat = md.replace(/\s+/g, " ");
    expect(flat).toContain("They are brand assets of pklnx.space,");
    // The copyright line of pklnx/design-system's BRAND-ASSETS.md.
    expect(md).toContain("\nCopyright (c) 2026 Patrick Klein. All rights reserved.\n");
    // Maintainer decision M4 of #672: no redistribution right of their own.
    expect(flat).toContain("They may be used only as part of the unmodified software, within its licence in [LICENSE](LICENSE).");
    expect(flat).not.toContain("redistribute");
    expect(flat).toContain("not covered by the licence in [LICENSE](LICENSE),");
    expect(md).toContain("](README.md)");
  });

  it("LICENSE is the official PolyForm Strict 1.0.0 text", () => {
    // Byte for byte the plain text of
    // https://polyformproject.org/licenses/strict/1.0.0.txt (#672): nothing
    // added, the copyright line and the brand exception live in NOTICE. Line
    // endings are normalised, so the checkout does not matter (the official
    // text has LF endings). The line checks come first, so a failure names
    // what differs.
    const license = text("LICENSE").replace(/\r\n?/g, "\n");
    const lines = license.split("\n");
    expect(lines[0]).toBe("# PolyForm Strict License 1.0.0");
    expect(lines[2]).toBe("<https://polyformproject.org/licenses/strict/1.0.0>");
    // A deliberate change to LICENSE updates this pin in the same PR.
    expect(sha256(license)).toBe("e2361f52ad5be22b937a6e983c824a534c5cffa454b6c34af2f8ce0c2cdf7c1a");
  });

  it("NOTICE holds the copyright line, the brand exception and the boundary to earlier versions", () => {
    const notice = text("NOTICE").replace(/\r\n?/g, "\n");
    const flat = notice.replace(/\s+/g, " ");
    // The licensor line of the MIT LICENSE up to 1.7.1, unchanged.
    expect(notice).toContain("\nCopyright (c) 2026 Patrick Klein\n");
    // The product name, lower case also at the start (pklnx/archivum#164, D1).
    expect(notice.split("\n")[0]).toBe("archivum");
    expect(flat).toContain(
      "archivum is licensed under the PolyForm Strict License 1.0.0, in the file LICENSE, except the files listed in BRAND-ASSETS.md",
    );
    expect(flat).toContain(
      "Versions up to and including 1.7.1 were released under the MIT License, and whoever received them under it keeps those rights. Versions after 1.7.1 are licensed under the PolyForm Strict License 1.0.0.",
    );
    // Every line that names the earlier licence also names 1.7.1 (the licence
    // check of #672 leaves out exactly those lines).
    for (const line of notice.split("\n").filter((l) => /\bMIT\b/.test(l))) {
      expect(line).toContain("1.7.1");
    }
    expect(flat).toContain("For other uses, open an issue: https://github.com/pklnx/archivum/issues");
  });

  it("BRAND-ASSETS.md names the package version, and the source and checksum of each file", () => {
    const md = text("BRAND-ASSETS.md");
    expect(md.replace(/\s+/g, " ")).toContain(`copied here unchanged from its package \`@pklnx/design-system\` ${assets.version};`);
    const sources = md.split(/^## Sources$/m)[1]?.split(/^## /m)[0];
    expect(sources, "no Sources section").toBeDefined();
    const sourceRows = [...sources!.matchAll(/^\| `([^`]+)` \| `(project\/[^`]+)` \|$/gm)].map((m) => [m[1], m[2]]);
    expect(sourceRows).toEqual(assets.files.map((f) => [f.path, f.source]));
    const section = md.split(/^## Checksums$/m)[1];
    expect(section, "no Checksums section").toBeDefined();
    const rows = [...section!.matchAll(/^\| `([^`]+)` \| `([0-9a-f]{64})` \|$/gm)].map((m) => [m[1], m[2]]);
    expect(rows).toEqual(assets.files.map((f) => [f.path, f.sha256]));
  });

  it("keeps the roles apart: the marks in the app, the favicon and app icons for tabs and home screens, the lockups in the docs", () => {
    // web/src/brand holds the favicon and the two variants of the mark, each
    // in its light and dark file.
    expect(readdirSync(resolve(repo, "web/src/brand")).sort()).toEqual([
      "archivum-favicon.svg",
      "archivum-mark-dark.svg",
      "archivum-mark-light.svg",
      "archivum-mark-small-dark.svg",
      "archivum-mark-small-light.svg",
    ]);
    for (const f of assets.files.filter((f) => f.path.startsWith("web/src/brand/"))) {
      expect(f.source, f.path).toBe(`${brandPrefix}${f.path.slice("web/src/brand/archivum-".length)}`);
    }
    for (const icon of filesIn("web/public", [".png", ".svg"])) {
      expect(sourceOf(icon), icon).toBe(`${brandPrefix}${icon.slice("web/public/".length)}`);
    }
    for (const f of assets.files.filter((f) => f.path.startsWith("docs/public/"))) {
      expect(f.source, f.path).toBe(`${brandPrefix}${f.path.slice("docs/public/archivum-".length)}`);
    }
    // The favicon is linked only from index.html, the marks only from ProductMark.
    const imports = [...text("web/src/ProductMark.tsx").matchAll(/^import \w+ from "(\.\/brand\/[^"]+)";$/gm)].map((m) => m[1]).sort();
    expect(imports).toEqual([
      "./brand/archivum-mark-dark.svg",
      "./brand/archivum-mark-light.svg",
      "./brand/archivum-mark-small-dark.svg",
      "./brand/archivum-mark-small-light.svg",
    ]);
    expect(text("web/index.html")).not.toContain("archivum-mark");
  });

  it("NOTICE and BRAND-ASSETS.md point image operators to the design system's terms (pklnx/archivum#168)", () => {
    const path = `/usr/share/doc/archivum/licenses/npm/@pklnx/design-system@${assets.version}/`;
    const notice = text("NOTICE").replace(/\s+/g, " ");
    expect(notice).toContain("except the files listed in BRAND-ASSETS.md (the archivum marks, lockups and app icons), which are not covered by that licence.");
    expect(notice).toContain(`its BRAND-ASSETS.md states their terms, and the container image holds it under ${path}.`);
    const md = text("BRAND-ASSETS.md").replace(/\s+/g, " ");
    expect(md).toContain(`\`${path}BRAND-ASSETS.md\``);
    // The grant as the design system states it (its BRAND-ASSETS.md, "In the package").
    expect(md).toContain("its web interface, its documentation and its container image, as distributed by pklnx.space or built unchanged from archivum's published source;");
    const grant = readFileSync(resolve(pkgDir, "BRAND-ASSETS.md"), "utf8").replace(/\s+/g, " ");
    expect(grant).toContain("in its web interface, its documentation and its container image, as distributed by pklnx.space or built unchanged from archivum's published source.");
    expect(grant).toContain("Any other use, and any change to them, needs permission.");
  });

  it("README.md links BRAND-ASSETS.md and shows the archivum lockup", () => {
    const readme = text("README.md");
    expect(readme).toContain("](BRAND-ASSETS.md)");
    expect(readme).toContain('srcset="docs/public/archivum-lockup-dark.svg"');
    expect(readme).toContain('src="docs/public/archivum-lockup-light.svg" alt="archivum"');
  });

  it("the web app manifest names existing icons of the stated sizes and white colours", () => {
    const manifest = JSON.parse(text("web/public/manifest.webmanifest")) as {
      background_color: string;
      theme_color: string;
      icons: { src: string; sizes: string; type: string; purpose: string }[];
    };
    expect(manifest.background_color).toBe("#ffffff");
    expect(manifest.theme_color).toBe("#ffffff");
    for (const icon of manifest.icons) {
      const file = `web/public${icon.src}`;
      expect(existsSync(resolve(repo, file)), icon.src).toBe(true);
      const [w, h] = pngSize(read(file));
      expect(`${w}x${h}`, icon.src).toBe(icon.sizes);
    }
    expect(manifest.icons.filter((i) => i.purpose === "maskable")).toHaveLength(1);
  });

  it("index.html links the PNG and SVG favicons, the manifest and the touch icon", () => {
    const html = text("web/index.html");
    expect(html).toContain('<link rel="icon" type="image/png" sizes="32x32" href="/favicon-32.png" />');
    expect(html).toContain('<link rel="icon" type="image/svg+xml" href="/src/brand/archivum-favicon.svg" />');
    expect(html).toContain('<link rel="manifest" href="/manifest.webmanifest" />');
    expect(html).toContain('<link rel="apple-touch-icon" href="/apple-touch-icon.png" />');
    expect(pngSize(read("web/public/favicon-32.png"))).toEqual([32, 32]);
  });
});
