import markDark from "./brand/archivum-mark-dark.svg";
import markLight from "./brand/archivum-mark-light.svg";
import smallDark from "./brand/archivum-mark-small-dark.svg";
import smallLight from "./brand/archivum-mark-small-light.svg";
import { useTheme } from "./theme";

/** The mark's files per variant and theme (BRAND-ASSETS.md). */
export const markFiles = {
  flat: { light: markLight, dark: markDark },
  small: { light: smallLight, dark: smallDark },
} as const;

/**
 * The archivum mark (pklnx design system, BRAND-ASSETS.md): the tray with
 * two letters, flat and transparent, in orchid on light grounds and in the
 * tile's light shade on dark ones. It follows the app's theme: both files of
 * a variant have the same box, so switching moves nothing. Below 48 px the
 * design system asks for the small variant (`small`, the header); from 48 px
 * the flat mark (login pages, the empty reader). Decorative: the app name next
 * to it, "archivum", is the accessible name. The files are used unchanged,
 * never recoloured.
 */
export function ProductMark({ className, size, small }: { className?: string; size?: number; small?: boolean }) {
  const theme = useTheme();
  return (
    <img
      src={markFiles[small ? "small" : "flat"][theme]}
      alt=""
      width={size}
      height={size}
      className={["app-mark", className].filter(Boolean).join(" ")}
    />
  );
}
