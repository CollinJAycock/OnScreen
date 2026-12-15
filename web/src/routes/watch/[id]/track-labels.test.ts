import { describe, expect, it } from 'vitest';
import { distinctLabels, formatName, isCommentary, languageName, orderTracks } from './track-labels';

describe('languageName', () => {
  it('names ISO 639-2 and 639-1 codes in the UI language', () => {
    expect(languageName('eng', 'en')).toBe('English');
    expect(languageName('en', 'en')).toBe('English');
    expect(languageName('spa', 'en')).toBe('Spanish');
    expect(languageName('fre', 'en')).toBe('French'); // bibliographic code
    expect(languageName('ger', 'en')).toBe('German');
    expect(languageName('dan', 'en')).toBe('Danish');
    expect(languageName('bul', 'en')).toBe('Bulgarian'); // not in the 639-2 map: Intl knows it
    expect(languageName('pt-BR', 'en')).toBe('Portuguese');
  });
  it('capitalizes in the UI language', () => {
    expect(languageName('eng', 'es')).toBe('Inglés');
    expect(languageName('eng', 'zh-Hans')).toBe('英语');
  });
  it('keeps what it cannot name', () => {
    expect(languageName('', 'en')).toBe('');
    expect(languageName(undefined, 'en')).toBe('');
    expect(languageName('qaa', 'en')).toBe('qaa');
    expect(languageName('not a tag!', 'en')).toBe('not a tag!');
  });
});

describe('distinctLabels', () => {
  it('leaves distinct labels alone', () => {
    expect(distinctLabels([{ label: 'English' }, { label: 'Spanish' }])).toEqual(['English', 'Spanish']);
  });
  it('tells clashing tracks apart by format first', () => {
    expect(distinctLabels([
      { label: 'English', format: 'SRT' },
      { label: 'English', format: 'PGS' },
      { label: 'French', format: 'PGS' },
    ])).toEqual(['English · SRT', 'English · PGS', 'French']);
  });
  it('numbers clashes the format cannot settle', () => {
    expect(distinctLabels([
      { label: 'English', format: 'PGS' },
      { label: 'English', format: 'PGS' },
      { label: 'Spanish', format: 'PGS' },
      { label: 'Spanish', format: 'PGS' },
      { label: 'Spanish', format: 'PGS' },
    ])).toEqual(['English', 'English 2', 'Spanish', 'Spanish 2', 'Spanish 3']);
  });
  it('mixes both: formats, then numbers within a format', () => {
    expect(distinctLabels([
      { label: 'English', format: 'SRT' },
      { label: 'English', format: 'PGS' },
      { label: 'English', format: 'PGS' },
    ])).toEqual(['English · SRT', 'English · PGS', 'English · PGS 2']);
  });
  it('does not count what the menu already shows as a clash', () => {
    expect(distinctLabels([
      { label: 'English', shown: 'forced', format: 'PGS' },
      { label: 'English', shown: '', format: 'PGS' },
      { label: 'English', shown: '6ch', format: 'AC3' },
      { label: 'English', shown: '2ch', format: 'AC3' },
    ])).toEqual(['English', 'English', 'English', 'English']);
  });
});

describe('formatName', () => {
  it('shortens codecs', () => {
    expect(formatName('hdmv_pgs_subtitle')).toBe('PGS');
    expect(formatName('subrip')).toBe('SRT');
    expect(formatName('dvd_subtitle')).toBe('VobSub');
    expect(formatName('eac3')).toBe('E-AC3');
    expect(formatName('weird')).toBe('WEIRD');
    expect(formatName(undefined)).toBe('');
  });
});

describe('orderTracks', () => {
  const tr = (language: string, title = '') => ({ language, title });
  const lang = (x: { language: string }) => x.language;
  const title = (x: { title: string }) => x.title;
  it('puts the preferred language first, commentary last, file order otherwise', () => {
    const tracks = [
      tr('ara'), tr('ara', 'Arabic (Commentary)'), tr('bul'), tr('eng', 'English (SDH)'),
      tr('eng'), tr('eng', 'English (Commentary)'), tr('fre'),
    ];
    expect(orderTracks(tracks, lang, title, 'en').map((x) => `${x.language}:${x.title}`)).toEqual([
      'eng:English (SDH)', 'eng:', 'ara:', 'bul:', 'fre:', 'ara:Arabic (Commentary)', 'eng:English (Commentary)',
    ]);
  });
  it('only sinks commentary without a preference', () => {
    const tracks = [tr('eng', 'Commentary'), tr('spa'), tr('eng')];
    expect(orderTracks(tracks, lang, title, null).map((x) => x.language)).toEqual(['spa', 'eng', 'eng']);
  });
  it('leaves the input alone', () => {
    const tracks = [tr('spa'), tr('eng')];
    orderTracks(tracks, lang, title, 'en');
    expect(tracks.map((x) => x.language)).toEqual(['spa', 'eng']);
  });
});

describe('isCommentary', () => {
  it('spots commentary titles in several languages', () => {
    for (const t of ['Commentary', 'Director’s commentary', 'Commentaire', 'Commento', 'Comentarios', 'Kommentar']) {
      expect(isCommentary(t)).toBe(true);
    }
    for (const t of ['English', 'SDH', 'Documentary', '', undefined]) expect(isCommentary(t)).toBe(false);
  });
});
