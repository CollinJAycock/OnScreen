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

const withoutComments = (source: string) => source.replace(/(?<!\S)\/\*.*?\*\//gs, '');
const components = Object.fromEntries(
  Object.entries(import.meta.glob<string>('/src/**/*.svelte', { query: '?raw', import: 'default', eager: true })).map(([path, source]) => [path, withoutComments(source)]),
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
    const [, block] = withoutComments(layout.slice(layout.indexOf(selector))).match(/\{([^}]*)\}/)!;
    return Object.fromEntries([...block.matchAll(/--([\w-]+):\s*([^;]+);/g)].map(([, name, value]) => [name, value]));
  };
  const themes = { light: theme(':global([data-theme="light"])'), dark: theme(':global(:root)') };

  // [r, g, b, opacity]
  const parse = (value: string) => {
    if (!value.startsWith('#')) return value.match(/[\d.]+/g)!.map(Number).concat(1);
    const hex = value.length === 4 ? value.replace(/\w/g, '$&$&') : value;
    return [1, 3, 5].map((i) => parseInt(hex.slice(i, i + 2), 16)).concat(1);
  };
  const over = (top: number[], under: number[]) => [0, 1, 2].map((i) => top[i] * top[3] + under[i] * (1 - top[3])).concat(1);
  const luminance = (color: number[]) => {
    const [r, g, b] = color.map((v) => (v / 255 <= 0.04045 ? v / 255 / 12.92 : ((v / 255 + 0.055) / 1.055) ** 2.4));
    return 0.2126 * r + 0.7152 * g + 0.0722 * b;
  };
  const contrast = (a: number[], b: number[]) => {
    const [dark, light] = [luminance(a), luminance(b)].sort((x, y) => x - y);
    return (light + 0.05) / (dark + 0.05);
  };

  // Text and what it stands on. See-through backgrounds lie on a card or on the page.
  const pairs = [
    ['text-primary', 'bg-elevated'],
    ['text-secondary', 'bg-elevated'],
    ['text-secondary', 'bg-primary'],
    ['text-secondary', 'bg-secondary'],
    ['text-primary', 'input-bg'],
    ['text-secondary', 'input-bg'],
    ['text-hint', 'input-bg'],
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
    for (const under of ['bg-elevated', 'bg-primary']) {
      const on = over(parse(colors[surface]), parse(colors[under]));
      expect(contrast(parse(colors[text]), on)).toBeGreaterThanOrEqual(4.5);
    }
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

  // The player, photos and what lies on a poster are dark in both modes.
  const filesWith = (found: (source: string) => boolean) => Object.keys(components).filter((path) => found(components[path])).sort();

  it('fixed light text is only in files with such dark places', () => {
    const page = parse(themes.light['bg-primary']);
    const fades = ([, color]: RegExpMatchArray) => !/^#(fff){1,2}$/i.test(color) && contrast(over(parse(color), page), page) < 4.5;
    expect(filesWith((source) => [...source.matchAll(/(?<![\w-])color:\s*(#(?:[\da-f]{3}){1,2}\b|rgba?\((?!255, ?255, ?255)[^)]*\))/gi)].some(fades))).toEqual([
      '/src/lib/components/FranchiseShelf.svelte',
      '/src/lib/components/PlayOnButton.svelte',
      '/src/routes/collections/[id]/+page.svelte',
      '/src/routes/libraries/[id]/+page.svelte',
      '/src/routes/photos/[id]/+page.svelte',
      '/src/routes/watch/[id]/+page.svelte',
    ]);
  });

  it('see-through white is only in files with such dark places', () => {
    expect(filesWith((source) => /(?<!var\([^()]*)rgba\(255, ?255, ?255/.test(source))).toEqual([
      '/src/lib/components/PlayOnButton.svelte',
      '/src/lib/components/ReportProblemButton.svelte',
      '/src/routes/+layout.svelte', // the dark theme itself
      '/src/routes/+page.svelte',
      '/src/routes/libraries/[id]/+page.svelte',
      '/src/routes/photos/[id]/+page.svelte',
      '/src/routes/watch/[id]/+page.svelte',
    ]);
  });

  it('every variable that is used exists', () => {
    const all = Object.values(components).join('\n');
    const set = new Set([...all.matchAll(/(?<![\w-])(--[\w-]+)\s*[:=]/g)].map(([, name]) => name));
    const used = new Set([...all.matchAll(/var\(\s*(--[\w-]+)/g)].map(([, name]) => name));
    expect([...used].filter((name) => !set.has(name))).toEqual([]);
  });

  // Dark mode keeps its switches faint on purpose.
  it.each(['bg-primary', 'bg-secondary', 'bg-elevated'])('light: a switch that is off can be seen on --%s, and its white knob on it', (surface) => {
    const off = parse(themes.light['switch-off']);
    expect(contrast(off, parse(themes.light[surface]))).toBeGreaterThanOrEqual(3);
    expect(contrast(parse('#ffffff'), off)).toBeGreaterThanOrEqual(3);
  });

  // Dark mode keeps its muted grey faint on purpose.
  it('light: the muted grey can be read on a tint over the page', () => {
    const { light } = themes;
    expect(contrast(parse(light['text-muted']), over(parse(light['bg-hover']), parse(light['bg-primary'])))).toBeGreaterThanOrEqual(4.5);
  });

  // Many tabs, links and small buttons only go one step further under the mouse.
  it('light: the three text colors stay apart', () => {
    const [muted, secondary, primary] = ['text-muted', 'text-secondary', 'text-primary'].map((name) => parse(themes.light[name]));
    expect(contrast(muted, secondary)).toBeGreaterThanOrEqual(1.6);
    expect(contrast(secondary, primary)).toBeGreaterThanOrEqual(1.6);
  });

  it('violet text and icons use --accent-ink, except on what is dark in both modes', () => {
    expect(filesWith((source) => /(?<![\w-])color:\s*var\(--accent[,)]/.test(source))).toEqual([
      '/src/routes/libraries/[id]/+page.svelte', // buttons on a poster
      '/src/routes/watch/[id]/+page.svelte', // the player
    ]);
  });

  it('pop-up messages bring their card along: a film or a photo can be behind them', () => {
    expect(toasts.match(/background: linear-gradient\(var\(--(success|error|info)-bg\), var\(--\1-bg\)\), var\(--bg-elevated\);/g)).toHaveLength(3);
  });
});
