import { describe, expect, it } from 'vitest';
import { artworkPath, logoArtworkPath, showsLogo } from './artwork';

describe('artworkPath', () => {
  it('has the version, so that a replaced picture has another address', () => {
    expect(artworkPath('Movies/Film (2020)/poster.jpg', 1767000000000, 400)).toBe(
      '/artwork/Movies/Film%20(2020)/poster.jpg?v=1767000000000&w=400',
    );
    expect(artworkPath('a.jpg', '2026-12-29T10:00:00+01:00', 400)).toBe('/artwork/a.jpg?v=2026-12-29T10%3A00%3A00%2B01%3A00&w=400');
  });

  it('has none if the server gave none: "undefined" would never change', () => {
    for (const none of [undefined, null, 0, '']) expect(artworkPath('a.jpg', none, 400)).toBe('/artwork/a.jpg?w=400');
  });

  it('encodes what an address would end at', () => {
    expect(artworkPath('Movies/#Alive? 100%/poster.jpg', 1, 400)).toBe('/artwork/Movies/%23Alive%3F%20100%25/poster.jpg?v=1&w=400');
  });

  it('is empty without a picture', () => {
    for (const none of [undefined, null, '']) expect(artworkPath(none, 1, 400)).toBe('');
  });
});

describe('The poster cards', () => {
  // A card without the version still shows a new poster, but the TV asks for
  // it again each time the page opens.
  it('all have the version of their poster', () => {
    const pages = import.meta.glob(['../**/*.svelte', '!../**/PosterCard.svelte'], { query: '?raw', import: 'default', eager: true }) as Record<string, string>;
    const cards = Object.entries(pages).flatMap(([page, text]) => (text.match(/<PosterCard\b[\s\S]*?\/>/g) ?? []).map((card) => ({ page, card })));
    const without = cards.filter(({ card }) => card.includes('posterPath=') && !card.includes('posterVersion=') && !card.includes('posterSrc='));
    expect(cards.length).toBeGreaterThan(10);
    expect(without).toEqual([]);
  });
});

describe('logoArtworkPath', () => {
  it('asks for the logo as stored, never resized (a resize re-encodes the PNG as JPEG)', () => {
    expect(logoArtworkPath('abc/logo.png')).toBe('/artwork/abc/logo.png');
    expect(logoArtworkPath('abc/logo.png')).not.toMatch(/[?&][wh]=/);
  });

  it('is empty without a logo', () => {
    expect(logoArtworkPath(undefined)).toBe('');
    expect(logoArtworkPath(null)).toBe('');
    expect(logoArtworkPath('  ')).toBe('');
  });
});

describe('showsLogo', () => {
  it('shows the logo for movies and shows only', () => {
    expect(showsLogo('movie')).toBe(true);
    expect(showsLogo('show')).toBe(true);
    expect(showsLogo('episode')).toBe(false);
    expect(showsLogo('artist')).toBe(false);
    expect(showsLogo(undefined)).toBe(false);
  });
});
