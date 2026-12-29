import { expect, it } from 'vitest';

const sources = import.meta.glob('../**/*.svelte', { query: '?raw', import: 'default', eager: true }) as Record<string, string>;

// A recovery code has letters, so a field that takes one must not open the
// digits-only keypad of a phone: there the code could only be pasted. Two fields
// take digits only: the code that confirms a new authenticator app, and the PIN
// of a TV on /pair.
it('opens the digits-only keypad only where no recovery code goes', () => {
  const fields = Object.entries(sources).flatMap(([file, source]) =>
    (source.match(/<input\b[^>]*autocomplete="one-time-code"[^>]*>/g) ?? []).map((tag) => ({ file, tag })));
  expect(fields.length).toBeGreaterThanOrEqual(8);
  const numeric = fields.filter(({ tag }) => tag.includes('inputmode="numeric"')).map(({ file }) => file);
  expect(numeric.sort()).toEqual(['../routes/pair/+page.svelte', './components/TwoFactor.svelte']);
});

// Authenticator apps show "123 456". Cut to six characters, the right code is a
// wrong one. The server counts the digits, and only the PIN on /pair has no gap.
it('has room for a code with a gap', () => {
  const cut = Object.entries(sources).flatMap(([file, source]) =>
    (source.match(/<input\b[^>]*autocomplete="one-time-code"[^>]*>/g) ?? []).filter((tag) => tag.includes('maxlength')).map(() => file));
  expect(cut).toEqual(['../routes/pair/+page.svelte']);
});
