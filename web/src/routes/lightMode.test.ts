// Some pages and boxes had a fixed dark background under text in the theme's
// color: right in dark mode, black on black in light mode. The first-run setup
// was one of them. Many labels and messages had the opposite: fixed light
// letters on a light page. So these take their colors from the theme, and the
// theme's colors have to be readable on each other in both modes.
const {
  '/src/routes/+layout.svelte': layout,
  '/src/lib/components/ToastContainer.svelte': toasts,
  ...sources
} = import.meta.glob<string>(
  [
    '/src/routes/+layout.svelte',
    '/src/routes/+error.svelte',
    '/src/routes/{login,setup,pair,forgot-password,reset-password,invite}/+page.svelte',
    '/src/lib/components/{ToastContainer,TrackInfo}.svelte',
  ],
  { query: '?raw', import: 'default', eager: true },
);

describe('pages and boxes that were dark in both modes', () => {
  it('are found', () => {
    expect(Object.keys(sources)).toHaveLength(8);
  });

  it.each(Object.entries(sources))('%s has no fixed background or text color', (_path, source) => {
    const fixed: string[] = [];
    for (const [, selector, body] of source.slice(source.indexOf('<style>')).matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
      if (/\.btn-primary|\.badge\.hires/.test(selector)) continue; // white on the accent color, black on gold: in both modes
      for (const [decl] of body.matchAll(/(?<![\w-])(?:background(?:-color)?|color):[^;]*#[^;]*/g)) fixed.push(`${selector.trim()}: ${decl}`);
    }
    expect(fixed).toEqual([]);
  });
});

describe('theme', () => {
  const theme = (selector: string) => {
    const [, block] = layout.slice(layout.indexOf(selector)).replace(/\/\*.*?\*\//gs, '').match(/\{([^}]*)\}/)!;
    return Object.fromEntries([...block.matchAll(/--([\w-]+):\s*([^;]+);/g)].map(([, name, value]) => [name, value]));
  };
  const themes = { light: theme(':global([data-theme="light"])'), dark: theme(':global(:root)') };

  // [r, g, b, opacity]
  const parse = (value: string) =>
    value.startsWith('#') ? [1, 3, 5].map((i) => parseInt(value.slice(i, i + 2), 16)).concat(1) : value.match(/[\d.]+/g)!.map(Number);
  const over = (top: number[], under: number[]) => [0, 1, 2].map((i) => top[i] * top[3] + under[i] * (1 - top[3])).concat(1);
  const luminance = (color: number[]) => {
    const [r, g, b] = color.map((v) => (v / 255 <= 0.04045 ? v / 255 / 12.92 : ((v / 255 + 0.055) / 1.055) ** 2.4));
    return 0.2126 * r + 0.7152 * g + 0.0722 * b;
  };
  const contrast = (a: number[], b: number[]) => {
    const [dark, light] = [luminance(a), luminance(b)].sort((x, y) => x - y);
    return (light + 0.05) / (dark + 0.05);
  };

  // Text and what it stands on. See-through backgrounds lie on a card.
  const pairs = [
    ['text-primary', 'bg-elevated'],
    ['text-secondary', 'bg-elevated'],
    ['text-secondary', 'bg-primary'],
    ['text-secondary', 'bg-secondary'],
    ['text-primary', 'input-bg'],
    ['text-secondary', 'input-bg'],
    ['text-secondary', 'accent-bg'],
    ['accent-text', 'bg-elevated'],
    ['accent-text', 'accent-bg'],
    ['success', 'bg-elevated'],
    ['success', 'success-bg'],
    ['error', 'error-bg'],
    ['info', 'info-bg'],
    ['warning', 'bg-elevated'],
    ['warning', 'warning-bg'],
    ['accent-ink', 'bg-elevated'],
    ['accent-ink', 'bg-primary'],
  ];
  const cases = Object.entries(themes).flatMap(([mode, colors]) => pairs.map(([text, surface]) => ({ mode, text, surface, colors })));

  it.each(cases)('$mode: --$text can be read on --$surface', ({ text, surface, colors }) => {
    const on = over(parse(colors[surface]), parse(colors['bg-elevated']));
    expect(contrast(parse(colors[text]), on)).toBeGreaterThanOrEqual(4.5);
  });

  it('both modes have the same variables', () => {
    expect(Object.keys(themes.light).sort()).toEqual(Object.keys(themes.dark).sort());
  });

  it.each(Object.entries(themes))('%s: the chart colors can be read as labels of a stream', (_mode, colors) => {
    const box = over([124, 106, 247, 0.07], parse(colors['bg-primary'])); // "Now playing" under Analytics
    for (const color of ['sky', 'blue', 'violet', 'orange', 'yellow', 'green']) {
      expect(contrast(parse(colors[`chart-${color}`]), box), color).toBeGreaterThanOrEqual(4.5);
    }
  });

  it('color-mix() changes nothing in dark mode and leaves little of a dark-mode color in light mode', () => {
    expect(themes.dark['dark-share']).toBe('100%');
    expect(parseInt(themes.light['dark-share'])).toBeLessThan(30); // from 30 % on, some labels fall below 4.5
  });

  it('pop-up messages bring their card along: a film or a photo can be behind them', () => {
    expect(toasts.match(/background: linear-gradient\(var\(--(success|error|info)-bg\), var\(--\1-bg\)\), var\(--bg-elevated\);/g)).toHaveLength(3);
  });
});
