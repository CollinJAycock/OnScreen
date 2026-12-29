// How a long description is shortened (LongText). Biographies come from
// TheAudioDB, and some have 37,000 characters.

/** Four lines beside a picture, or seven on a phone. */
const SHORT = 300;
/** A text that is only this much longer isn't shortened. */
const SLACK = 150;

/** The beginning of a long text, up to the end of a paragraph or at least a
 *  word, or null if it is short enough. */
export function beginning(text: string): string | null {
  const whole = text.trim();
  if (whole.length <= SHORT + SLACK) return null;
  const cut = whole.slice(0, SHORT + 1);
  const paragraph = cut.lastIndexOf('\n');
  if (paragraph > SHORT / 2) return whole.slice(0, paragraph).trimEnd();
  const word = cut.search(/\s+\S*$/);
  // Chinese and Japanese have no spaces. Half of an emoji would be left otherwise.
  const end = word > SHORT / 2 ? word : SHORT - (/[\uD800-\uDBFF]/.test(whole[SHORT - 1]) ? 1 : 0);
  return whole.slice(0, end).replace(/[\s,;:\u2013\u2014-]+$/, '') + '…';
}
