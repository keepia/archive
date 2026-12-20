// Which brand file an <img> shows (#599). The build inlines the marks as
// data: URIs (Vite's assetsInlineLimit), with single quotes and percent
// escapes, so the src is decoded and compared with the copy in src/brand
// after the same quote change, not by name.
import { readFileSync } from "node:fs";
import type { Locator } from "@playwright/test";

export type BrandFile =
  | "archivum-mark-light.svg"
  | "archivum-mark-dark.svg"
  | "archivum-mark-small-light.svg"
  | "archivum-mark-small-dark.svg"
  | "archivum-favicon.svg";

const normalize = (svg: string) => svg.trim().replace(/>\s+</g, "><").replaceAll("'", '"');

/** The SVG text an <img src> holds, for a data: URI; null for anything else. */
function svgOf(src: string): string | null {
  const m = /^data:image\/svg\+xml(;base64)?,(.*)$/s.exec(src);
  if (!m) return null;
  return m[1] ? Buffer.from(m[2]!, "base64").toString("utf8") : decodeURIComponent(m[2]!);
}

/** The brand file the image shows, or null if it is none of them. */
export async function brandFileOf(img: Locator): Promise<BrandFile | null> {
  const src = (await img.getAttribute("src")) ?? "";
  const svg = svgOf(src);
  if (svg === null) return null;
  const files: BrandFile[] = [
    "archivum-mark-light.svg",
    "archivum-mark-dark.svg",
    "archivum-mark-small-light.svg",
    "archivum-mark-small-dark.svg",
    "archivum-favicon.svg",
  ];
  return (
    files.find((f) => normalize(readFileSync(new URL(`../src/brand/${f}`, import.meta.url), "utf8")) === normalize(svg)) ??
    null
  );
}
