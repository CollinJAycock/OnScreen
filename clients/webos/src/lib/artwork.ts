// The addresses of pictures, which the server has under /artwork/. Pure;
// unit-tested.

/** The API path of a picture, `w` pixels wide, '' without one. `version` is
 *  the updated_at that the API gives with it: a picture that is replaced
 *  keeps its path but gets another version, so the TV can keep what it has
 *  of this address. Without one it asks the server each time whether the
 *  picture is still the same. */
export function artworkPath(path: string | null | undefined, version: number | string | null | undefined, w: number): string {
  if (!path) return '';
  const v = version ? `v=${encodeURIComponent(version)}&` : '';
  return `/artwork/${path.split('/').map(encodeURIComponent).join('/')}?${v}w=${w}`;
}

// Clear logos (v2.6): an item's logo_path is a transparent PNG served like its
// poster.

/** The types whose detail page shows the logo in place of the title. */
const LOGO_TYPES = new Set(['movie', 'show']);

/** The API path of an item's clear logo, '' without one. Never resized:
 *  ?w= / ?h= re-encode the image as JPEG, which loses the transparency and
 *  draws the logo on a black box. */
export function logoArtworkPath(logoPath: string | null | undefined): string {
  const p = (logoPath ?? '').trim();
  return p ? `/artwork/${p}` : '';
}

/** Whether a detail page (or the player) shows `type`'s logo in place of
 *  its title: movies and shows. */
export function showsLogo(type: string | null | undefined): boolean {
  return LOGO_TYPES.has(type ?? '');
}
