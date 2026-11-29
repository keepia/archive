import mark from "./brand/keepia-mark.svg";

/**
 * The keepia mark (keepia design system, BRAND-ASSETS.md): the latch, white
 * on its Teal tile. One file serves every size (the tile reads from 16 px)
 * and both themes: Carbon's header and the pages it sits on are the G100
 * `background` or `layer-01`, where the design system allows the tile.
 * Decorative: the app name next to it, "keepia Archive", is the accessible
 * name. The file is used unchanged, never recoloured.
 */
export function ProductMark({ className, size }: { className?: string; size?: number }) {
  return (
    <img
      src={mark}
      alt=""
      width={size}
      height={size}
      className={["app-mark", className].filter(Boolean).join(" ")}
    />
  );
}
