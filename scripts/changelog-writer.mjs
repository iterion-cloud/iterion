// Shared changelog rendering, imported by BOTH consumers so a regenerated
// section is byte-identical to one produced at release time:
//   - `.release-it.mjs`         → every release prepends one section
//   - `scripts/changelog-gen.mjs` → backfill / re-split of the whole history
//
// The preamble lives in HEADER, not in the file body: the release-it plugin
// strips the configured header with a literal String.replace and re-emits it
// on top, so anything else at the top of CHANGELOG.md would be pushed BELOW
// the newest release at the next run.
import { execFileSync } from 'node:child_process'
import createPreset from 'conventional-changelog-conventionalcommits'

// Absolute, because this header is read from three places with different link
// bases: the repo-root file, the /changelog page of the docs site, and the
// GitHub release notes (where relative links do not resolve at all).
export const HEADER = `# Changelog

Generated from Conventional Commits at each release. Older majors are archived
under [docs/changelog/](https://github.com/iterion-cloud/iterion/tree/main/docs/changelog).`

// Longest "why" excerpt kept under a release entry, in characters.
const MAX_PROSE = 500

// Hygiene, not a guarantee: a section has no size bound — merged commits
// cannot be shortened, so scripts/ci/releaseflow cuts a section too long
// for a Release body there and CHANGELOG.md keeps it whole. These keep one
// commit's share of a section in proportion to what it says: a subject,
// header or note is cut at MAX_LINE (after the preset linked its
// references), a scope at MAX_SCOPE, a type heading at MAX_TYPE, a why at
// MAX_PROSE; a reference whose owner, repository and issue run past
// MAX_REFERENCE is no issue reference (the released history's longest is
// a misparsed doc anchor), and an entry lists MAX_REFERENCES of them; a
// commit lists MAX_NOTES notes and links the rest. None of these cuts
// anything of the released history.
const MAX_LINE = 2000
const MAX_SCOPE = 100
const MAX_TYPE = 40
const MAX_REFERENCE = 40
const MAX_REFERENCES = 50
const MAX_NOTES = 3

// Owners whose repositories no longer resolve on GitHub. This repository
// moved from SocialGouv to iterion-cloud, and the organisation that held
// that name keeps its repositories private: a link under it opens nothing.
export const RETIRED_OWNERS = ['socialgouv']

const lower = value => String(value ?? '').toLowerCase()

// ownReference reports whether a parsed reference names this repository:
// one with no repository (`#12`, and `353/#355`, a word the parser read as
// an owner), one with this repository's name and no owner, this owner or a
// retired one (`iterion#12`, `SocialGouv/iterion#12`), and a word prefix the
// parser read as a repository (`pre-#12`).
function ownReference(reference, context) {
  const owner = lower(reference.owner)
  const repository = lower(reference.repository)
  if (!repository) return true
  if (!owner && repository.endsWith('-')) return true
  if (repository !== lower(context?.repository)) return false
  return !owner || owner === lower(context?.owner) || RETIRED_OWNERS.includes(owner)
}

// normalizeReferences gives each reference the target GitHub resolves:
// a reference to this repository loses its owner and repository, so it
// renders `#12` and links here; one to another repository with no owner, or
// under a retired owner, has no target and is marked unlinked, so it renders
// as text. Each issue is then listed once: a commit that closes it does not
// also reference it.
export function normalizeReferences(references, context) {
  const normalized = references.map(reference => {
    if (ownReference(reference, context)) return { ...reference, owner: null, repository: null }
    const unlinked = !reference.owner || RETIRED_OWNERS.includes(lower(reference.owner))
    return unlinked ? { ...reference, unlinked: true } : reference
  })
  const identity = r => `${lower(r.owner)}/${lower(r.repository)}${r.prefix || '#'}${r.issue}`
  const closed = new Set(normalized.filter(r => r.action).map(identity))
  const seen = new Set()
  return normalized.filter(r => {
    const id = `${r.action ? 'closes' : 'references'} ${identity(r)}`
    if (seen.has(id) || (!r.action && closed.has(identity(r)))) return false
    seen.add(id)
    return true
  })
}

// renderReferences writes an entry's reference tail as the preset does —
// `, closes A B` then `, references C D`, each a link to its issue — with
// an unlinked reference as its text.
export function renderReferences(context, references) {
  const label = r => `${r.owner ? `${r.owner}/` : ''}${r.repository ?? ''}${r.prefix || '#'}${r.issue}`
  const base = r =>
    !context?.repository
      ? context?.repoUrl || ''
      : r.repository
        ? joinUrl(context.host, r.owner, r.repository)
        : joinUrl(context.host, context.owner, context.repository)
  const render = r =>
    context?.linkReferences && !r.unlinked ? `[${label(r)}](${joinUrl(base(r), context.issue || 'issues', r.issue)})` : label(r)
  const group = list => list.map(render).join(' ')
  const closing = group(references.filter(r => r.action))
  const other = group(references.filter(r => !r.action))
  return `${closing ? `, closes ${closing}` : ''}${other ? `, references ${other}` : ''}`
}

// joinUrl joins URL segments as the preset's template does: empty segments
// dropped, slashes around each trimmed.
function joinUrl(...parts) {
  return parts
    .filter(part => typeof part === 'number' || part)
    .map(part => String(part).replace(/^\/+|\/+$/g, ''))
    .join('/')
}

// Trailer lines the parser leaves in the body (it routes most of them to
// `footer`, but a squashed PR can carry them mid-body).
const TRAILER =
  /^(co-authored-by|signed-off-by|generated with|updated-dependencies|release-as|refs|closes|fixes|adversarial-rounds|adversarial-model)\b/i

// A paragraph that is a bullet list: the per-commit summary GitHub writes into
// a squashed PR body (32% of v3 entries). It restates the subjects we already
// render, so skip past it to the first real prose paragraph.
const BULLETS = /^\s*[-*]\s+\S/

// Markup a "why" excerpt never carries: the excerpt is wrapped in the one
// fold the release flow accepts (scripts/ci/releaseflow refuses any other
// details or summary line, and any HTML comment — VitePress reads
// `<!--@include: …-->` as a directive that inlines a file).
const FOLD_MARKUP = /<\/?(?:details|summary)\b|<!--|-->/i

// neutralize keeps in commit text, as text, what the release flow refuses
// as markup or the docs build reads as a directive:
//   - an HTML comment opener, everywhere — VitePress's `<!--@include: …-->`
//     inlines a file and its pattern ignores code spans;
//   - `<details` or `<summary` outside a code span, a longer tag name such
//     as `<SummaryCard>` included — only the writer's own why fold is
//     markup; quoted in backticks it is already text and stays as written;
//   - a line opening with `<<<` (VitePress's snippet import), `>` (a
//     blockquote), a fence or a container, or a heading (a section carries
//     one, its release heading, and the why fold renders none), and an image
//     `![` or a `[[toc]]` anywhere. "Opening" allows any leading whitespace,
//     a no-break space included: the preset trims each piece of an entry,
//     which exposes what follows;
//   - a C0 or C1 control character other than newline and tab, the line and
//     paragraph separators U+2028 and U+2029, and the bidirectional marks,
//     embeddings, overrides and isolates, each of which becomes a space
//     first. The release flow refuses a section with a control character,
//     so one commit message would block every release; a carriage return or
//     a separator ends a line for a reader that no escape below sees (the
//     docs renderer, changelog-gen.mjs's release split); a bidirectional
//     control reorders what a Release body shows. The parser leaves a header
//     with a carriage return unparsed, and the preset renders that raw
//     header.
// Each escape renders the same characters on GitHub and in the docs, and
// opens nothing.
const CODE_SPAN = /(``(?:[^`]|`[^`])+``|`[^`]+`)/

const CONTROL = /[\x00-\x08\x0b-\x1f\x7f-\x9f\u061c\u200e\u200f\u2028\u2029\u202a-\u202e\u2066-\u2069]/g

export function neutralize(text) {
  return text
    .replace(CONTROL, ' ')
    .replaceAll('<!--', '&lt;!--')
    .split(CODE_SPAN)
    .map((part, i) => (i % 2 === 1 ? part : part.replace(/<(\/?)(details|summary)/gi, '&lt;$1$2')))
    .join('')
    .replace(/^([^\S\n]*)<<</gm, '$1&lt;<<')
    .replace(/^([^\S\n]*(?:(?:[*+-]|\d+[.)])[^\S\n]+)*)(>|```|~~~|:::)/gm, '$1\\$2')
    .replace(/^([^\S\n]*)(#{1,6})(?=[^\S\n]|$)/gm, '$1\\$2')
    .replaceAll('![', '!\\[')
    .replaceAll('[[toc]]', '[\\[toc]]')
}

// oneLine collapses a note to one line, as firstProse does a why: a note's
// line breaks would open blocks — a fence, a quote — under its list item.
function oneLine(text) {
  return text.split('\n').map(l => l.trim()).filter(Boolean).join(' ')
}

function isProse(paragraph) {
  const lines = paragraph.split('\n').map(l => l.trim()).filter(Boolean)
  if (!lines.length) return false
  // A paragraph carrying fold or comment markup is dropped, not rendered:
  // inside the fold it would open, close or hide it.
  if (FOLD_MARKUP.test(paragraph)) return false
  if (BULLETS.test(lines[0])) return false
  // The `---------` rule GitHub appends under a squashed PR's bullet list:
  // a paragraph carrying no letters or digits says nothing.
  if (!/[a-zA-Z0-9]/.test(paragraph)) return false
  return lines.some(l => !TRAILER.test(l))
}

function truncate(text, max = MAX_PROSE) {
  if (text.length <= max) return text
  // A cut between the two halves of a surrogate pair would leave a lone
  // high surrogate, which no encoder writes as the character.
  const cut = /[\uD800-\uDBFF]$/.test(text.slice(0, max)) ? text.slice(0, max - 1) : text.slice(0, max)
  const boundary = cut.lastIndexOf(' ')
  return `${(boundary > max * 0.6 ? cut.slice(0, boundary) : cut).trimEnd()}…`
}

// `commit.body` is NOT the commit's body: conventional-commits-parser cuts
// body from footer at the first line matching `^(?:BREAKING CHANGE|[\w-]+):\s`
// and routes everything from there on into `footer`. That shape is hardcoded
// (getFooterTokenRegex, conventional-commits-parser@7 dist/regex.js) — no
// parser option narrows it. Bodies here are hard-wrapped at ~72 columns, so a
// continuation line opening `word: ` reads as a git trailer and truncates the
// paragraph mid-sentence.
//
// Rejoining body + footer cannot recover it: the blank line that would say
// whether the split was a real paragraph break is consumed either way. So read
// the message from git, keyed by hash — the exact source, once per process.
let bodies = null

function bodyOf(commit) {
  const hash = typeof commit?.hash === 'string' ? commit.hash : ''
  if (!hash) return ''

  if (!bodies) {
    // Unit separator between hash and body, record separator between commits:
    // neither occurs in a commit message.
    const log = execFileSync('git', ['log', '--format=%H%x1f%b%x1e'], {
      encoding: 'utf8',
      maxBuffer: 1 << 28
    })
    bodies = new Map()
    for (const record of log.split('\x1e')) {
      const sep = record.indexOf('\x1f')
      if (sep !== -1) bodies.set(record.slice(0, sep).trim(), record.slice(sep + 1))
    }
  }

  // A hash outside the log is a shallow clone, not a failure: fall back to the
  // parser's narrower view, which is what this used to read anyway.
  return bodies.get(hash) ?? (typeof commit.body === 'string' ? commit.body : '')
}

/**
 * First paragraph of real prose from a commit body — the "why" the author
 * wrote. Returns '' when the commit has nothing but a subject.
 */
export function firstProse(commit) {
  const body = bodyOf(commit)
  if (!body.trim()) return ''

  const paragraph = body.split(/\n\s*\n/).find(isProse)
  if (!paragraph) return ''

  const text = paragraph
    .split('\n')
    .map(l => l.trim())
    .filter(l => l && !TRAILER.test(l))
    .join(' ')
    .replace(/\s+/g, ' ')
    .trim()

  return text ? truncate(text) : ''
}

const preset = createPreset()
const basePartial = preset.writer.commitPartial

// The preset's own partial renders the canonical entry (bold scope, subject
// with its issue links, commit link). We call it rather than re-implement it,
// write the reference tail with renderReferences, which keeps an unlinked
// reference as text, and append the collapsed excerpt. The blank line and
// 2-space indent keep the <details> inside the list item the writer wraps
// this in.
function commitPartial(context, commit) {
  const references = Array.isArray(commit.references) ? commit.references : []
  const entry = neutralize(basePartial(context, { ...commit, references: [] }) + renderReferences(context, references))
  const why = neutralize(firstProse(commit))
  if (!why) return entry

  return `${entry}\n\n  <details><summary>why</summary>\n\n  ${why}\n\n  </details>\n`
}

// transform is the preset's, with the notes (a BREAKING CHANGE text) and
// the scope neutralized as the entries are: a note renders under its own
// heading, outside commitPartial, prefixed with its commit's scope. The
// subject, the header (the entry when the header does not parse) and each
// note are cut at MAX_LINE, the scope at MAX_SCOPE, the references at
// MAX_REFERENCES and the notes at MAX_NOTES.
// finalizeContext is left to the writer, whose default computes the version
// heading's compare link.
const baseTransform = preset.writer.transform

// commitLink names a commit as the preset's entries do: its short hash,
// linked to the commit when the repository is known.
function commitLink(context, commit) {
  const hash = typeof commit.hash === 'string' ? commit.hash : ''
  const short = hash.slice(0, 7)
  return context?.repoUrl && hash ? `[${short}](${context.repoUrl}/commit/${hash})` : short || 'its commit'
}

function transform(commit, context) {
  const out = baseTransform(commit, context)
  // A backtick in the scope becomes a quote: the scope and the note it
  // prefixes are neutralized apart, so a code span must not pair across
  // the join, which the release flow reads as one line.
  if (!out) return out
  if (typeof out.scope === 'string') {
    out.scope = neutralize(truncate(out.scope.replaceAll('`', "'"), MAX_SCOPE))
  }
  if (typeof out.subject === 'string') {
    out.subject = truncate(out.subject, MAX_LINE)
  }
  if (typeof commit.header === 'string') {
    out.header = truncate(commit.header, MAX_LINE)
  }
  // An unknown type that carries a note groups the entry under its own word.
  if (typeof out.type === 'string') {
    out.type = truncate(out.type, MAX_TYPE)
  }
  if (Array.isArray(out.references)) {
    out.references = normalizeReferences(
      out.references.filter(r => `${r.owner ?? ''}${r.repository ?? ''}${r.issue ?? ''}`.length <= MAX_REFERENCE),
      context,
    ).slice(0, MAX_REFERENCES)
  }
  if (Array.isArray(out.notes)) {
    const dropped = out.notes.length - MAX_NOTES
    out.notes = out.notes.slice(0, MAX_NOTES).map(note => (typeof note.text === 'string' ? { ...note, text: neutralize(truncate(oneLine(note.text), MAX_LINE)) } : note))
    const last = out.notes[out.notes.length - 1]
    if (dropped > 0 && typeof last?.text === 'string') {
      last.text += ` (+${dropped} more in ${commitLink(context, commit)})`
    }
  }
  return out
}

/** writerOpts enabling the "why" excerpts. Omit for plain one-line entries. */
export const writerOpts = { commitPartial, transform }
