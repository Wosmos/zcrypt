/**
 * URL #fragment parsers for public share/pad/send/folder links.
 *
 * The decryption key (and, for folder links, the per-file path manifest) travels
 * in the URL fragment: never sent to the server, not even in access logs. These
 * are the ONE place that reads them, folding the four `#key=…` clones and the
 * app/f-only `&paths=…` manifest reader. SSR-guarded (fragment is client-only).
 */

/** Extract the base64 key from the URL fragment (`#key=…`), or null if absent /
 *  server-side. Same regex the four page clones used. */
export function keyFromFragment(): string | null {
  if (typeof window === "undefined") return null;
  const match = window.location.hash.match(KEY_RE) ?? restoreEncodedFragment().match(KEY_RE);
  return match ? match[1] : null;
}

const KEY_RE = /key=([A-Za-z0-9+/=]+)/;

/** Some apps encode a link's "#" as %23, which sends the fragment, key
 *  included, to the server as part of the path or `?id=`. Move it back behind
 *  "#" so reloads stop sending it, and return it. Decoded by hand:
 *  URLSearchParams would turn "+" into a space. */
function restoreEncodedFragment(): string {
  const { pathname, search } = window.location;
  const raw = pathname + search;
  const at = raw.search(/%23/i);
  if (at < 0) return "";
  let fragment: string;
  try {
    fragment = decodeURIComponent(raw.slice(at + 3));
  } catch {
    return "";
  }
  window.history.replaceState(window.history.state, "", `${raw.slice(0, at)}#${fragment}`);
  return fragment;
}

/**
 * Read the optional per-file directory manifest from the URL fragment
 * (`&paths=<gzip+base64>`). Maps file_id -> relative directory so a folder
 * link's "Download all" can rebuild the exact tree. Entirely client-side.
 * Returns {} when absent, server-side, or unreadable (callers then fall back to
 * a flat zip).
 *
 * NOTE: async and returns Record<string,string> to be behavior-identical to the
 * app/f `readPathManifest` it replaces (the `string[] | null` shape in the task
 * spec cannot represent this manifest and was treated as a typo).
 */
export async function pathManifestFromFragment(): Promise<Record<string, string>> {
  if (typeof window === "undefined") return {};
  const m = window.location.hash.match(/paths=([A-Za-z0-9+/=]+)/);
  if (!m) return {};
  try {
    const { gunzipSync, strFromU8 } = await import("fflate");
    const { fromBase64 } = await import("@/lib/crypto");
    const parsed = JSON.parse(strFromU8(gunzipSync(fromBase64(m[1]))));
    return parsed && typeof parsed === "object" ? (parsed as Record<string, string>) : {};
  } catch {
    return {};
  }
}
