// The setup, pairing, password and invitation pages had a card with a fixed
// dark background under text in the theme's color: right in dark mode, black
// on black in light mode. So these pages take their colors from the theme.
const sources = import.meta.glob<string>(
  '/src/routes/{login,setup,pair,forgot-password,reset-password,invite}/+page.svelte',
  { query: '?raw', import: 'default', eager: true },
);

describe('pages around signing in', () => {
  it('are found', () => {
    expect(Object.keys(sources)).toHaveLength(6);
  });

  it.each(Object.entries(sources))('%s has no fixed background or text color', (_path, source) => {
    const fixed: string[] = [];
    for (const [, selector, body] of source.slice(source.indexOf('<style>')).matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
      if (selector.includes('.btn-primary')) continue; // white on the accent color, in both modes
      for (const [decl] of body.matchAll(/(?<![\w-])(?:background(?:-color)?|color):[^;]*#[^;]*/g)) fixed.push(`${selector.trim()}: ${decl}`);
    }
    expect(fixed).toEqual([]);
  });
});
