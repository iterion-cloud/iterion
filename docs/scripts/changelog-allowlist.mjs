// The vocabulary a rendered changelog may hold, stated independently of the
// renderer (docs/.vitepress/changelog-inert.mjs) so a test of one is not a
// copy of the other: tag → the attributes it may carry.
export const ALLOWED_TAGS = Object.freeze({
  h1: ['id'], h2: ['id'], h3: ['id'], h4: ['id'], h5: ['id'], h6: ['id'],
  p: [], ul: [], ol: ['start'], li: [],
  a: ['href', 'rel'],
  code: [], pre: [], em: [], strong: [], blockquote: [], hr: [], br: [],
  details: [], summary: [], del: [], s: [],
  table: [], thead: [], tbody: [], tr: [], th: ['align'], td: ['align'],
})

const VALUE_RULES = {
  href: (v) => /^https:\/\/[^/]/.test(v),
  rel: (v) => v === 'noopener noreferrer nofollow',
  align: (v) => /^(left|right|center)$/.test(v),
  start: (v) => /^[0-9]+$/.test(v),
  id: () => true,
}

// allowlistViolations walks every element under root and returns one line per
// tag or attribute outside ALLOWED_TAGS (and per attribute value outside its
// rule); an empty list is the pass.
export function allowlistViolations(root) {
  const out = []
  for (const el of root.querySelectorAll('*')) {
    const tag = el.tagName.toLowerCase()
    const attrs = ALLOWED_TAGS[tag]
    if (!attrs) {
      out.push(`tag <${tag}>: ${el.outerHTML.slice(0, 120)}`)
      continue
    }
    for (const { name, value } of el.attributes) {
      if (!attrs.includes(name)) out.push(`attribute ${name} on <${tag}>: ${el.outerHTML.slice(0, 120)}`)
      else if (!VALUE_RULES[name](value)) out.push(`value ${name}=${JSON.stringify(value)} on <${tag}>`)
    }
  }
  return out
}

// fuzzLines generates `count` lines from a hostile alphabet with a fixed
// seed (mulberry32), so a failure reproduces.
export function fuzzLines(seed, count) {
  let a = seed >>> 0
  const rand = () => {
    a = (a + 0x6d2b79f5) >>> 0
    let t = a
    t = Math.imul(t ^ (t >>> 15), t | 1)
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61)
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296
  }
  const alphabet = '<>{}[]()!:@#`*_~|"\'=/\\ \t-.vhtmlscriptimgdetailsummaryonerrorhrefjavascript'
  const lines = []
  for (let i = 0; i < count; i++) {
    const len = Math.floor(rand() * 60)
    let line = ''
    for (let j = 0; j < len; j++) line += alphabet[Math.floor(rand() * alphabet.length)]
    lines.push(line)
  }
  return lines
}

// anchorBalanceViolations scans raw HTML, before an HTML parser repairs it,
// for anchors that do not close or that nest: a parser reopens an unclosed
// <a> over everything after it, which no DOM walk sees as a violation.
export function anchorBalanceViolations(html) {
  const out = []
  let depth = 0
  for (const m of html.matchAll(/<(\/?)a(?=[\s>])/gi)) {
    if (m[1]) {
      if (depth === 0) out.push(`a </a> with no open <a> at ${m.index}`)
      else depth--
    } else {
      if (depth > 0) out.push(`an <a> inside an <a> at ${m.index}: ${html.slice(m.index, m.index + 120)}`)
      depth++
    }
  }
  if (depth > 0) out.push(`${depth} <a> never closed`)
  return out
}
