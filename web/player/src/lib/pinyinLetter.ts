const pinyin = new Intl.Collator('zh-Hans-u-co-pinyin-kn');
const initials = [...'ABCDEFGHIJKLMNOPQRSTUVWXYZ'].reverse();
const titleSpace = /^[ \t\n\r\f\v]+|[ \t\n\r\f\v]+$/g;
const han = /^[㐀-䶿一-鿿豈-﫿𠀀-𳑹]$/u;

// Match the database's ICU alphabet boundary for the visible-card indicator.
// Queries, availability, and navigation remain authoritative on the server.
export function pinyinLetter(title: string, sortTitle: string): string {
  const value = title.replace(titleSpace, '') || sortTitle.replace(titleSpace, '');
  const first = String.fromCodePoint(value.codePointAt(0) ?? 0);
  if (/^[A-Za-z]$/.test(first)) return first.toUpperCase();
  return han.test(first) ? initials.find((letter) => pinyin.compare(first, `﷐${letter}`) >= 0) ?? '#' : '#';
}
