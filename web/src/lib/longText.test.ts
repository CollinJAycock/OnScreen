import { beginning } from './longText';

const words = (n: number) => Array.from({ length: n }, (_, i) => `word${i}`).join(' ');

describe('beginning', () => {
  it('leaves a text alone that is short enough', () => {
    expect(beginning('')).toBeNull();
    expect(beginning('A singer.')).toBeNull();
    expect(beginning('x'.repeat(450))).toBeNull();
    expect(beginning('  ' + 'x'.repeat(450) + '\n')).toBeNull();
    expect(beginning('x'.repeat(451))).not.toBeNull();
  });

  it('cuts a long one after a word', () => {
    const text = words(200);
    const got = beginning(text)!;
    expect(got.length).toBeGreaterThan(280);
    expect(got.length).toBeLessThanOrEqual(301);
    expect(got.endsWith('…')).toBe(true);
    // The next character of the text is a space: no word is cut in two.
    expect(text.startsWith(got.slice(0, -1) + ' ')).toBe(true);
  });

  it('keeps a word that ends where the cut is', () => {
    const text = 'x'.repeat(200) + ' ' + 'y'.repeat(99) + ' ' + 'z'.repeat(200);
    expect(beginning(text)).toBe('x'.repeat(200) + ' ' + 'y'.repeat(99) + '…');
  });

  it('ends with a paragraph if one ends there', () => {
    const first = words(30) + '.';
    expect(first.length).toBeGreaterThan(150);
    expect(beginning(first + '\r\n\r\n' + words(200))).toBe(first);
    expect(beginning('Short.\n\n' + words(200))).toMatch(/^Short\.\n\nword0 .*…$/s);
  });

  it('leaves no comma or dash at the end', () => {
    expect(beginning('x'.repeat(290) + ' —, ' + 'y'.repeat(300))).toBe('x'.repeat(290) + '…');
  });

  it('cuts a text without spaces, and no emoji in two', () => {
    expect(beginning('歌'.repeat(600))).toBe('歌'.repeat(300) + '…');
    expect(beginning('a' + '🎵'.repeat(400))).toBe('a' + '🎵'.repeat(149) + '…');
    // One long word after a few short ones.
    expect(beginning('An ' + 'x'.repeat(700))).toBe('An ' + 'x'.repeat(297) + '…');
  });
});
