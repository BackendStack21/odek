// Markdown → HTML via a small hand-written tokenizer (zero deps).
//
// CommonMark-ish + the GFM bits models actually emit (tables, quotes,
// task lists, underscore emphasis, autolinks). No marked / highlight.js /
// CDN — syntax stays monochrome. Streaming-safe: an unterminated fenced
// code block renders its collected lines as a code block anyway (EOF acts
// as the fence close), while unterminated INLINE constructs (`**bold`,
// `` `code ``, `~~strike~~`) render as literal text — never as broken
// markup. All input is HTML-escaped by default; content inside code spans
// and fences is escaped but never re-processed. The copy button carries
// no inline handler — clicks are delegated on #messages in render.js.
// Images never become <img> (CSP + tracking): a safe URL is a caption link.
import { escapeHtml, escapeAttr } from './escape.js';
import { icon } from './icons.js';

// Code-block copy button label; render.js restores it after a copy.
export const CODE_COPY_LABEL = icon('copy') + '<span>Copy</span>';
export const CODE_COPIED_LABEL = icon('check') + '<span>Copied</span>';

// Link allowlist: http(s), mailto, #, ./, ../, and same-origin paths.
// Protocol-relative (//evil), javascript:/data:/blob:/vbscript:,
// backslashes, /api/*, and ?token= are rejected — render as plain text.
function hrefLooksInternal(u) {
  if (/[?&]token=/i.test(u)) return true;
  if (/^(?:https?:\/\/|mailto:)/i.test(u)) return false;
  const path = String(u || '').split(/[?#]/)[0];
  return /(^|\/)api(?:\/|$)/i.test(path);
}

export function isSafeHref(url) {
  const u = String(url || '').trim();
  if (!u || /[\s\\\x00-\x1F]/.test(u)) return false;
  const lower = u.toLowerCase();
  if (lower.startsWith('javascript:') || lower.startsWith('data:') ||
      lower.startsWith('vbscript:') || lower.startsWith('blob:')) return false;
  if (u.startsWith('//')) return false;
  if (/^[a-z][a-z0-9+.-]*:/i.test(u) && !/^(https?:\/\/|mailto:)/i.test(u)) return false;
  if (hrefLooksInternal(u)) return false;
  if (/%[0-9a-f]{2}/i.test(u)) {
    try {
      if (hrefLooksInternal(decodeURIComponent(u))) return false;
    } catch {
      return false;
    }
  }
  return /^(https?:\/\/|mailto:|#|\.\/|\.\.\/|\/)/i.test(u);
}

const WORD_CHAR = /[A-Za-z0-9]/;
const TASK_ITEM = /^\[([ xX])\]\s+(.+)$/;
// Autolink candidates are matched in place (sticky) and capped: an unbounded
// [^>\s]+ run rescans to the end of the line at every rejected '<' or 'h', which
// is quadratic on hostile text. A candidate longer than the cap is not a link.
const AUTOLINK_MAX = 2048;
const ANGLE_AUTO = new RegExp('<((?:https?:|mailto:)[^>\\s]{1,' + AUTOLINK_MAX + '})>', 'iy');
const BARE_URL = new RegExp('(https?:\\/\\/[^\\s<>]{1,' + AUTOLINK_MAX + '})(?![^\\s<>])', 'iy');
const TRAIL_PUNCT = /[),.;:!?]+$/;

export function markdownToHtml(text) {
  if (!text) return '';
  return parseBlocks(text.split('\n'));
}

// Quote nesting beyond this depth renders its remaining '>' markers as
// text instead of recursing, so hostile input cannot exhaust the stack.
const MAX_QUOTE_DEPTH = 32;

function parseBlocks(lines, depth = 0) {
  const out = [];
  let i = 0;

  const fenceOpen = (l) => /^```(\w*)\s*$/.exec(l);
  const isFenceClose = (l) => /^```\s*$/.test(l);
  const headerMatch = (l) => /^(#{1,4})\s+(.+)$/.exec(l);
  const isHr = (l) => THEMATIC_BREAK.test(l);
  // Detection and parsing share listMarker, so a line that starts a list
  // is always one parseList can read.
  const ulItem = (l) => { const m = listMarker(l); return m && !m.ordered ? m : null; };
  const olItem = (l) => { const m = listMarker(l); return m && m.ordered ? m : null; };
  const isQuote = (l) => /^>\s?/.test(l);
  const isTableAt = (idx) =>
    idx + 1 < lines.length && isTableRow(lines[idx]) && isTableSep(lines[idx + 1]);
  const isBlockStart = (l, idx) =>
    !!fenceOpen(l) || !!headerMatch(l) || isHr(l) || !!ulItem(l) || !!olItem(l) ||
    isQuote(l) || isTableAt(idx);

  while (i < lines.length) {
    const line = lines[i];

    if (line.trim() === '') { i++; continue; }

    // Fenced code block. An unterminated fence is closed by EOF so partial
    // code still renders as a block while streaming.
    const fence = fenceOpen(line);
    if (fence) {
      const lang = fence[1] || 'code';
      const buf = [];
      i++;
      while (i < lines.length && !isFenceClose(lines[i])) { buf.push(lines[i]); i++; }
      if (i < lines.length) i++; // consume the closing fence
      out.push(codeBlockHtml(lang, buf.length ? buf.join('\n') + '\n' : ''));
      continue;
    }

    const header = headerMatch(line);
    if (header) {
      const level = header[1].length;
      out.push('<h' + level + '>' + inlineHtml(header[2]) + '</h' + level + '>');
      i++;
      continue;
    }

    if (isHr(line)) { out.push('<hr>'); i++; continue; }

    if (isQuote(line)) {
      const inner = [];
      while (i < lines.length) {
        if (isQuote(lines[i])) {
          inner.push(lines[i].replace(/^>\s?/, ''));
          i++;
          continue;
        }
        // A blank line between quoted lines stays inside the quote.
        if (lines[i].trim() === '' && i + 1 < lines.length && isQuote(lines[i + 1])) {
          inner.push('');
          i++;
          continue;
        }
        break;
      }
      out.push('<blockquote>' + (depth < MAX_QUOTE_DEPTH
        ? parseBlocks(inner, depth + 1)
        : '<p>' + inner.map(inlineHtml).join('<br>') + '</p>') + '</blockquote>');
      continue;
    }

    if (isTableAt(i)) {
      const rendered = renderTable(lines, i);
      out.push(rendered.html);
      i = rendered.next;
      continue;
    }

    if (ulItem(line) || olItem(line)) {
      const list = parseList(lines, i, isBlockStart);
      out.push(list.html);
      i = list.next;
      continue;
    }

    // Paragraph — consecutive lines up to a blank line or the next block.
    const para = [];
    while (i < lines.length && lines[i].trim() !== '' && !isBlockStart(lines[i], i)) {
      para.push(lines[i]);
      i++;
    }
    out.push('<p>' + para.map(inlineHtml).join('<br>') + '</p>');
  }

  return out.join('\n');
}

// List item marker: indentation width (tabs count as 4), ordered flag, the
// ordinal for ordered items, and the item text.
function listMarker(line) {
  if (THEMATIC_BREAK.test(line || '')) return null; // '* * *' is a rule, not an item
  const m = /^([ \t]*)(?:([-*+])|(\d{1,9})[.)])\s+(.+)$/.exec(line || '');
  if (!m) return null;
  const indent = m[1].replace(/\t/g, '    ').length;
  return { indent, ordered: !m[2], start: m[3] ? Number(m[3]) : 1, text: m[4] };
}

// A thematic break: three or more of the same -, * or _ with optional
// spaces between them (CommonMark), e.g. '---' or '* * *'.
const THEMATIC_BREAK = /^ {0,3}([-*_])(?:[ \t]*\1){2,}[ \t]*$/;

const INDENTED_FENCE = /^([ \t]+)```(\w*)\s*$/;

// Nesting beyond this depth continues at the deepest level instead of
// recursing, so hostile input cannot exhaust the stack.
const MAX_LIST_DEPTH = 32;

// One list level starting at lines[start]. Deeper-indented markers open a
// nested list inside the previous item; a marker of the other kind at the
// same depth, a marker at or above the parent's indent, or any non-list line
// ends the level. A marker indented between the parent and this level joins
// this level, so uneven indentation never splits one list in two. A single
// blank line between items keeps the list going.
function parseList(lines, start, isBlockStart, depth = 0, parentIndent = -1) {
  const first = listMarker(lines[start]);
  const base = first.indent;
  const items = [];
  let tasks = 0;
  let i = start;
  while (i < lines.length) {
    const m = listMarker(lines[i]);
    if (!m) {
      const next = listMarker(lines[i + 1]);
      if (lines[i].trim() === '' && next && next.indent > parentIndent && items.length) { i++; continue; }
      // An indented fence belongs to the item above it (a blank line may
      // separate them); its lines are dedented by the fence's indent.
      if (items.length && lines[i].trim() === '' && INDENTED_FENCE.test(lines[i + 1] || '')) { i++; continue; }
      const fence = items.length && INDENTED_FENCE.exec(lines[i]);
      if (fence) {
        const indent = fence[1].length;
        const buf = [];
        i++;
        while (i < lines.length && !/^\s*```\s*$/.test(lines[i])) {
          const lead = /^[ \t]*/.exec(lines[i])[0].length;
          buf.push(lines[i].slice(Math.min(indent, lead)));
          i++;
        }
        if (i < lines.length) i++; // closing fence
        else while (buf.length && buf[buf.length - 1].trim() === '') buf.pop(); // EOF closes while streaming
        items[items.length - 1].children += codeBlockHtml(fence[2] || 'code', buf.length ? buf.join('\n') + '\n' : '');
        continue;
      }
      // An indented non-blank line straight after an item that opens no other
      // block continues that item. Unindented text ends the list: models
      // write it meaning a new paragraph.
      if (/^[ \t]+\S/.test(lines[i]) && items.length && lines[i - 1].trim() !== '' && !isBlockStart(lines[i], i)) {
        items[items.length - 1].body += '<br>' + inlineHtml(lines[i].trim());
        i++;
        continue;
      }
      break;
    }
    if (m.indent <= parentIndent) break;
    if (m.indent > base && items.length && depth < MAX_LIST_DEPTH) {
      const sub = parseList(lines, i, isBlockStart, depth + 1, base);
      items[items.length - 1].children += sub.html;
      i = sub.next;
      continue;
    }
    if (m.ordered !== first.ordered) break;
    const task = !m.ordered && TASK_ITEM.exec(m.text);
    if (task) {
      tasks++;
      const on = task[1] !== ' ';
      items.push({
        open: '<li class="task">',
        body: '<span class="task-mark' + (on ? ' on' : '') + '" aria-hidden="true">' +
          (on ? '☑' : '☐') + '</span>' + inlineHtml(task[2]),
        children: '',
      });
    } else {
      items.push({ open: '<li>', body: inlineHtml(m.text), children: '' });
    }
    i++;
  }
  const lis = items.map((it) => it.open + it.body + it.children + '</li>').join('');
  if (first.ordered) {
    const startAttr = first.start !== 1 ? ' start="' + first.start + '"' : '';
    return { html: '<ol' + startAttr + '>' + lis + '</ol>', next: i };
  }
  return { html: '<' + (tasks ? 'ul class="task-list"' : 'ul') + '>' + lis + '</ul>', next: i };
}

function splitRow(line) {
  let s = String(line || '').trim();
  if (s.startsWith('|')) s = s.slice(1);
  if (s.endsWith('|')) s = s.slice(0, -1);
  const cells = [];
  let cur = '';
  for (let i = 0; i < s.length; i++) {
    if (s[i] === '\\' && s[i + 1] === '|') { cur += '|'; i++; continue; }
    if (s[i] === '|') { cells.push(cur.trim()); cur = ''; continue; }
    cur += s[i];
  }
  cells.push(cur.trim());
  return cells;
}

function isTableRow(line) {
  const s = String(line || '').trim();
  if (!s.includes('|')) return false;
  if (/^[-*+]\s/.test(s) || /^\d+\.\s/.test(s) || /^>\s?/.test(s)) return false;
  return splitRow(s).length >= 2;
}

function isTableSep(line) {
  const cells = splitRow(line);
  if (cells.length < 2) return false;
  return cells.every((c) => /^:?-+:?$/.test(c.replace(/\s+/g, '')));
}

function cellAlign(spec) {
  const s = spec.replace(/\s+/g, '');
  const left = s.startsWith(':');
  const right = s.endsWith(':');
  if (left && right) return 'ta-c';
  if (right) return 'ta-r';
  if (left) return 'ta-l';
  return '';
}

function renderTable(lines, start) {
  const head = splitRow(lines[start]);
  const aligns = splitRow(lines[start + 1]).map(cellAlign);
  let i = start + 2;
  const body = [];
  while (i < lines.length && isTableRow(lines[i]) && !isTableSep(lines[i])) {
    body.push(splitRow(lines[i]));
    i++;
  }
  const cell = (tag, text, col) => {
    const a = aligns[col];
    const attr = a === 'ta-c' ? ' class="ta-c"' : a === 'ta-r' ? ' class="ta-r"' : a === 'ta-l' ? ' class="ta-l"' : '';
    return '<' + tag + attr + '>' + inlineHtml(text) + '</' + tag + '>';
  };
  let html = '<div class="md-table-wrap"><table><thead><tr>';
  head.forEach((c, col) => { html += cell('th', c, col); });
  html += '</tr></thead><tbody>';
  body.forEach((row) => {
    html += '<tr>';
    for (let col = 0; col < head.length; col++) html += cell('td', row[col] || '', col);
    html += '</tr>';
  });
  html += '</tbody></table></div>';
  return { html, next: i };
}

function codeBlockHtml(lang, code) {
  return '<div class="code-block">' +
    '<div class="cb-header">' +
      '<span class="cb-lang">' + escapeHtml(lang) + '</span>' +
      '<button class="cb-copy" type="button" aria-label="Copy code">' + CODE_COPY_LABEL + '</button>' +
    '</div>' +
    '<pre><code>' + escapeHtml(code) + '</code></pre>' +
  '</div>';
}

function anchorHtml(url, inner, extraClass) {
  return '<a href="' + escapeAttr(url) +
    '" target="_blank" rel="noopener noreferrer"' +
    (extraClass ? ' class="' + extraClass + '"' : '') + '>' + inner + '</a>';
}

// memoFind answers "first position >= from where scan succeeds" and remembers
// the answer per key. A later query from a position at or before a cached hit
// (or after a cached miss) is answered without rescanning, so repeated failed
// or repeated identical searches across one inline run cost linear time overall.
function memoFind(memo, key, from, scan) {
  const c = memo.get(key);
  if (c && c.from <= from && (c.pos < 0 || c.pos >= from)) return c.pos;
  const pos = scan(from);
  memo.set(key, { from, pos });
  return pos;
}

function takeEmphasis(text, i, delim, tag, memo) {
  const n = delim.length;
  const prev = i > 0 ? text[i - 1] : '';
  if (n === 1 && WORD_CHAR.test(prev)) return null;
  if (text.slice(i, i + n) !== delim) return null;
  // A closer's validity does not depend on the opener, so the first valid
  // closer is memoised per delimiter.
  const closer = (from) => memoFind(memo, 'e' + delim, from, (start) => {
    for (let j = text.indexOf(delim, start); j >= 0; j = text.indexOf(delim, j + 1)) {
      if (n === 1 && text[j + 1] === delim) continue; // leave ** / __ to the pair arm
      if (n === 1 && WORD_CHAR.test(j + n < text.length ? text[j + n] : '')) continue;
      return j;
    }
    return -1;
  });
  let end = closer(i + n);
  if (end === i + n) end = closer(i + n + 1); // empty span
  if (end < 0) return null;
  return {
    html: '<' + tag + '>' + inlineHtml(text.slice(i + n, end)) + '</' + tag + '>',
    next: end + n,
  };
}

// Inline tokenizer: scans left to right, emitting literal runs through
// escapeHtml. Every construct requires a closing delimiter; otherwise the
// opener is emitted literally and scanning continues after it.
function inlineHtml(text) {
  let out = '';
  let lit = '';
  const flush = () => { if (lit) { out += escapeHtml(lit); lit = ''; } };
  let i = 0;
  const memo = new Map();
  const find = (str, from) => memoFind(memo, str, from, (start) => text.indexOf(str, start));

  while (i < text.length) {
    const ch = text[i];

    // Inline code — content is escaped, never re-processed.
    if (ch === '`') {
      const end = find('`', i + 1);
      if (end > i + 1) {
        flush();
        out += '<code>' + escapeHtml(text.slice(i + 1, end)) + '</code>';
        i = end + 1;
        continue;
      }
      lit += ch; i++; continue;
    }

    if (ch === '*' && text[i + 1] === '*') {
      const hit = takeEmphasis(text, i, '**', 'strong', memo);
      if (hit) { flush(); out += hit.html; i = hit.next; continue; }
      lit += '**'; i += 2; continue;
    }

    if (ch === '_' && text[i + 1] === '_') {
      const hit = takeEmphasis(text, i, '__', 'strong', memo);
      if (hit) { flush(); out += hit.html; i = hit.next; continue; }
      lit += '__'; i += 2; continue;
    }

    if (ch === '~' && text[i + 1] === '~') {
      const end = find('~~', i + 2);
      if (end > i + 2) {
        flush();
        out += '<s>' + inlineHtml(text.slice(i + 2, end)) + '</s>';
        i = end + 2;
        continue;
      }
      lit += '~~'; i += 2; continue;
    }

    if (ch === '*') {
      const hit = takeEmphasis(text, i, '*', 'em', memo);
      if (hit) { flush(); out += hit.html; i = hit.next; continue; }
      lit += ch; i++; continue;
    }

    if (ch === '_') {
      const hit = takeEmphasis(text, i, '_', 'em', memo);
      if (hit) { flush(); out += hit.html; i = hit.next; continue; }
      lit += ch; i++; continue;
    }

    // Images — caption link only, never <img> (CSP + no remote fetch).
    if (ch === '!' && text[i + 1] === '[') {
      const close = find('](', i + 2);
      if (close > i + 1) {
        const end = find(')', close + 2);
        if (end > close + 2) {
          const label = text.slice(i + 2, close);
          const url = text.slice(close + 2, end).trim();
          flush();
          const inner = inlineHtml(label) || escapeHtml(url);
          out += isSafeHref(url) ? anchorHtml(url, inner, 'md-img') : inner;
          i = end + 1;
          continue;
        }
      }
      lit += ch; i++; continue;
    }

    // Links — [text](url) with a scheme allowlist.
    if (ch === '[') {
      const close = find('](', i + 1);
      if (close > i + 1) {
        const end = find(')', close + 2);
        if (end > close + 2) {
          const label = text.slice(i + 1, close);
          const url = text.slice(close + 2, end).trim();
          flush();
          out += isSafeHref(url) ? anchorHtml(url, inlineHtml(label)) : escapeHtml(label);
          i = end + 1;
          continue;
        }
      }
      lit += ch; i++; continue;
    }

    if (ch === '<') {
      ANGLE_AUTO.lastIndex = i;
      const m = ANGLE_AUTO.exec(text);
      if (m && isSafeHref(m[1])) {
        flush();
        out += anchorHtml(m[1], escapeHtml(m[1]));
        i += m[0].length;
        continue;
      }
    }

    BARE_URL.lastIndex = i;
    const bare = (ch === 'h' || ch === 'H') ? BARE_URL.exec(text) : null;
    if (bare) {
      const m = bare;
      let url = m[1];
      const trail = (url.match(TRAIL_PUNCT) || [''])[0];
      if (trail) url = url.slice(0, -trail.length);
      if (isSafeHref(url)) {
        flush();
        out += anchorHtml(url, escapeHtml(url));
        i += url.length;
        continue;
      }
    }

    lit += ch; i++;
  }

  flush();
  return out;
}
