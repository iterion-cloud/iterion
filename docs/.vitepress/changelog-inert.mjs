// The changelog pages render CHANGELOG.md and its archived majors: text the
// release flow writes from commit subjects and bodies, which contributors
// control. That text never enters the VitePress pipeline — its markdown-it
// plugins, the Vue template compiler, Vite's asset transforms — where every
// directive, binding or import is a way to run code at build time or in a
// reader's browser. It is rendered here instead, by a markdown-it instance
// with raw HTML, linkify, the typographer and every plugin off, whose
// renderer emits a fixed set of tags with a fixed set of attributes. The site
// stores the result as page data (config.ts transformPageData) and the theme
// mounts it with v-html, which Vue never compiles.
//
// docs/scripts/changelog-inert.build.test.mjs holds the guarantee on a real
// `vitepress build` of a hostile changelog.
import { randomUUID } from 'node:crypto'
import { existsSync, readFileSync } from 'node:fs'
import { join, relative, sep } from 'node:path'
import MarkdownIt from 'markdown-it'
import { githubSlug } from './github-slug.mjs'

// isChangelogPage reports the pages rendered from CHANGELOG.md and its
// archived majors. Their sources are never VitePress pages themselves:
// changelog.md and changelog/vN.md are frontmatter-only stubs.
export function isChangelogPage(relativePath) {
  return relativePath === 'changelog.md' || /^changelog\/v[0-9]+\.md$/.test(relativePath || '')
}

// changelogSourcePath maps a changelog page to the file it renders, from the
// page path alone: changelog.md is the repository's CHANGELOG.md, and
// changelog/vN.md is changelog/archive/vN.md (out of srcExclude's reach).
export function changelogSourcePath(srcDir, relativePath) {
  if (relativePath === 'changelog.md') return join(srcDir, '..', 'CHANGELOG.md')
  const archive = /^changelog\/(v[0-9]+)\.md$/.exec(relativePath || '')
  if (archive) return join(srcDir, 'changelog', 'archive', `${archive[1]}.md`)
  throw new Error(`changelogSourcePath: ${JSON.stringify(relativePath)} is not a changelog page`)
}

// readChangelogSource reads the source of a changelog page; a missing source
// fails the build rather than publish an empty page.
export function readChangelogSource(srcDir, relativePath) {
  const path = changelogSourcePath(srcDir, relativePath)
  if (!existsSync(path)) {
    throw new Error(`changelog page ${relativePath} renders ${path}, which does not exist`)
  }
  return readFileSync(path, 'utf8')
}

// The why fold scripts/changelog-writer.mjs writes under an entry: its open
// and close lines, each alone on its line (indented under the list item).
const FOLD_OPEN = '<details><summary>why</summary>'
const FOLD_CLOSE = '</details>'

const LINK_REL = 'noopener noreferrer nofollow'

const md = new MarkdownIt({ html: false, linkify: false, typographer: false })
const escapeHtml = md.utils.escapeHtml

const lineText = (state, line) => state.src.slice(state.bMarks[line] + state.tShift[line], state.eMarks[line])

// whyFold recognises the writer's fold and nothing looser: the open line, an
// optional blank line, one paragraph of prose, an optional blank line, the
// close line — every line at the block's indent or deeper. The prose is an
// inline token, rendered by this same renderer.
function whyFold(state, startLine, endLine, silent) {
  if (state.sCount[startLine] - state.blkIndent >= 4) return false
  if (lineText(state, startLine).trimEnd() !== FOLD_OPEN) return false
  let line = startLine + 1
  if (line < endLine && state.isEmpty(line)) line++
  const prose = []
  while (line < endLine && !state.isEmpty(line) && lineText(state, line).trimEnd() !== FOLD_CLOSE) {
    if (state.sCount[line] < state.blkIndent) return false
    prose.push(lineText(state, line).trim())
    line++
  }
  if (prose.length === 0) return false
  if (line < endLine && state.isEmpty(line)) line++
  if (line >= endLine || lineText(state, line).trimEnd() !== FOLD_CLOSE) return false
  if (state.sCount[line] < state.blkIndent || state.sCount[line] - state.blkIndent >= 4) return false
  if (silent) return true

  const open = state.push('why_fold_open', 'details', 1)
  open.map = [startLine, line + 1]
  const inline = state.push('inline', '', 0)
  inline.content = prose.join('\n')
  inline.map = [startLine + 1, line]
  inline.children = []
  state.push('why_fold_close', 'details', -1)
  state.line = line + 1
  return true
}
md.block.ruler.before('paragraph', 'why_fold', whyFold)

// Heading ids follow GitHub's slug (github-slug.mjs) and its de-duplication
// (`-1`, `-2`, … on repeats), so a `#fragment` written for github.com lands
// on the same heading here. The rule runs after text_join, so an escaped
// character (`\_`) or an entity (`&amp;`) counts as the character it stands
// for, as on GitHub.
md.core.ruler.after('text_join', 'changelog_heading_ids', (state) => {
  const seen = new Map()
  for (let i = 0; i < state.tokens.length; i++) {
    const token = state.tokens[i]
    if (token.type !== 'heading_open') continue
    const inline = state.tokens[i + 1]
    const text = (inline.children || [])
      .filter((t) => t.type === 'text' || t.type === 'code_inline')
      .map((t) => t.content)
      .join('')
    let slug = githubSlug(text)
    const count = seen.get(slug) || 0
    seen.set(slug, count + 1)
    if (count > 0) slug = `${slug}-${count}`
    token.meta = { slug, text }
  }
})

// Links pair by nesting, not by proximity: markdown-it nests an autolink
// inside a link's text (`[<https://a>](https://b)`), and a close paired with
// the nearest open would leave the outer <a> open over the rest of the page.
// A link inside another renders as its text alone.
md.core.ruler.after('changelog_heading_ids', 'changelog_link_pairs', (state) => {
  for (const block of state.tokens) {
    if (block.type !== 'inline' || !block.children) continue
    const open = []
    for (const token of block.children) {
      if (token.type === 'link_open') {
        token.meta = { ...token.meta, nested: open.length > 0 }
        open.push(token)
      } else if (token.type === 'link_close') {
        const pair = open.pop()
        if (!pair) throw new Error('changelog-inert: a link_close without its link_open')
        token.meta = { ...token.meta, open: pair }
      }
    }
    if (open.length) throw new Error('changelog-inert: a link_open without its link_close')
  }
})

const rules = md.renderer.rules
// The renderer writes every attribute itself and renderAttrs emits none, so
// a token attribute markdown-it sets (a link title, a table cell style, a
// fence language class) never reaches the page. The vocabulary it can emit
// is pinned by docs/scripts/changelog-allowlist.mjs.
md.renderer.renderAttrs = () => ''

rules.heading_open = (tokens, idx) => {
  const { slug } = tokens[idx].meta
  return slug ? `<${tokens[idx].tag} id="${escapeHtml(slug)}">` : `<${tokens[idx].tag}>`
}
rules.heading_close = (tokens, idx) => `</${tokens[idx].tag}>\n`

// These repositories lived under github.com/SocialGouv, an owner name that
// now belongs to an unrelated organisation, where a repository of the same
// name would take over every old link. A link into one of them points where
// what it names lives now, under the repository's canonical name: iterion was
// transferred to iterion-cloud with its issues and pull requests; the
// history of claw-code-go and buildkit-operator stayed in the renamed
// organisation SocialGouv-historique. The link text stays as written, and the
// owner's other repositories are left alone.
const MOVED_REPOS = {
  'iterion': 'iterion-cloud/iterion',
  'claw-code-go': 'SocialGouv-historique/claw-code-go',
  'buildkit-operator': 'SocialGouv-historique/buildkit-operator',
}
const MOVED_REPO = new RegExp(`^https://github\\.com/socialgouv/(${Object.keys(MOVED_REPOS).join('|')})(?=[/#?]|$)`, 'i')
const movedRepoHref = (href) => href.replace(MOVED_REPO, (_m, repo) => `https://github.com/${MOVED_REPOS[repo.toLowerCase()]}`)

// A link keeps its target only when it is an absolute https URL; any other
// href — http, relative, a fragment, mailto:, javascript:, protocol-relative
// — leaves the link text alone.
const keptHref = (token) => {
  const href = token.attrGet('href') || ''
  return /^https:\/\/[^/]/i.test(href) ? movedRepoHref(href) : null
}
const linkHref = (open) => (open.meta?.nested ? null : keptHref(open))
rules.link_open = (tokens, idx) => {
  const href = linkHref(tokens[idx])
  return href ? `<a href="${escapeHtml(href)}" rel="${LINK_REL}">` : ''
}
rules.link_close = (tokens, idx) => {
  const open = tokens[idx].meta?.open
  if (!open) throw new Error('changelog-inert: a link_close the pairing rule did not pair')
  return linkHref(open) ? '</a>' : ''
}

// An image is its alt text: nothing on the page loads.
rules.image = (tokens, idx, options, env, self) =>
  escapeHtml(self.renderInlineAsText(tokens[idx].children, options, env))

// Code renders as escaped text, with no language class for a highlighter or
// the mermaid plugin to pick up.
rules.fence = (tokens, idx) => `<pre><code>${escapeHtml(tokens[idx].content)}</code></pre>\n`
rules.code_block = rules.fence

const align = (token) => {
  const m = /^text-align:(left|right|center)$/.exec(token.attrGet('style') || '')
  return m ? ` align="${m[1]}"` : ''
}
rules.th_open = (tokens, idx) => `<th${align(tokens[idx])}>`
rules.td_open = (tokens, idx) => `<td${align(tokens[idx])}>`
rules.ordered_list_open = (tokens, idx) => {
  const start = tokens[idx].attrGet('start')
  return /^[0-9]+$/.test(start || '') ? `<ol start="${start}">\n` : '<ol>\n'
}

rules.why_fold_open = () => '<details><summary>why</summary>\n<p>'
rules.why_fold_close = () => '</p>\n</details>\n'

// MAX_LINE_DEPTH caps the containers one line may open. markdown-it stops
// parsing a document at maxNesting (100) levels without an error, so a
// subject such as `- - - … x` (49 markers) under the writer's `* ` would drop
// every later entry and release. Raising maxNesting instead trades the
// truncation for a stack overflow. Past the cap, the next marker is
// backslash-escaped and the rest of the line is text.
const MAX_LINE_DEPTH = 8
const CONTAINER_MARKER = /^(?:[-+*]|[0-9]{1,9}[.)])(?=[ \t]|$)|^>/

// normalizeNewlines turns CRLF and a lone CR into LF, as markdown-it does
// before it parses: capLineDepth then sees the lines the parser sees.
const normalizeNewlines = (src) => src.replace(/\r\n?/g, '\n')

// prepareSource is the source both renderers parse.
const prepareSource = (src) => capLineDepth(normalizeNewlines(src))

// capLineDepth escapes, on each line, the first container marker past
// MAX_LINE_DEPTH.
export function capLineDepth(src) {
  return src
    .split('\n')
    .map((line) => {
      let pos = line.length - line.trimStart().length
      for (let depth = 0; ; depth++) {
        const m = CONTAINER_MARKER.exec(line.slice(pos))
        if (!m) return line
        if (depth === MAX_LINE_DEPTH) {
          const marker = m[0]
          const at = /^[0-9]/.test(marker) ? pos + marker.length - 1 : pos
          return `${line.slice(0, at)}\\${line.slice(at)}`
        }
        pos += m[0].length
        pos += line.slice(pos).length - line.slice(pos).trimStart().length
      }
    })
    .join('\n')
}

// renderChangelog renders changelog markdown to inert HTML. A per-render
// nonce closes the source as its own paragraph: an output that does not end
// with it lost the source's tail — truncated by the parser, or swallowed by
// a block the source leaves open — and the render fails rather than publish
// a partial history.
export function renderChangelog(src) {
  if (typeof src !== 'string') throw new TypeError(`renderChangelog: want a string source, got ${typeof src}`)
  const nonce = `changelog-end-${randomUUID()}`
  const html = md.render(`${prepareSource(src)}\n\n${nonce}\n`, {})
  const tail = `<p>${nonce}</p>\n`
  if (!html.endsWith(tail)) {
    throw new Error(`changelog render truncated: the output does not end with the closing nonce ${nonce} (${html.includes(nonce) ? 'an open block swallowed it' : 'the parser dropped the tail'})`)
  }
  return html.slice(0, -tail.length)
}

// SEARCH_TEXT is the whole alphabet the search index receives from a
// changelog page. The index is a JavaScript module of the bundle, where
// bundler placeholders (`__VITE_ASSET__…__`, `!~{001}~`) are rewritten;
// these characters cannot spell one.
const SEARCH_TEXT = /[^0-9A-Za-z.() -]/g
const SEARCH_SLUG = /^[0-9a-z-]+$/

// renderChangelogSearch is what the local-search index reads for a changelog
// page: the top-level release headings (`##` outside any container) only,
// each as a section titled and filled with its SEARCH_TEXT characters and
// anchored on the heading's page id. Entries, fold prose and any other
// heading are not indexed.
export function renderChangelogSearch(src) {
  if (typeof src !== 'string') throw new TypeError(`renderChangelogSearch: want a string source, got ${typeof src}`)
  const tokens = md.parse(prepareSource(src), {})
  let out = ''
  for (const token of tokens) {
    if (token.type !== 'heading_open' || token.tag !== 'h2' || token.level !== 0) continue
    const { slug, text } = token.meta
    const title = text.replace(SEARCH_TEXT, '').trim()
    if (!title || !SEARCH_SLUG.test(slug)) continue
    out += `<h2 id="${slug}">${title}<a class="header-anchor" href="#${slug}">&ZeroWidthSpace;</a></h2>\n<p>${title}</p>\n`
  }
  return out
}

// refuseChangelogSources makes the VitePress markdown renderer refuse the
// changelog sources: `vitepress dev` compiles any .md it is asked for,
// srcExclude or not, and these render through changelog-inert.mjs only.
export function refuseChangelogSources(vpMd) {
  vpMd.core.ruler.before('normalize', 'refuse_changelog_sources', (state) => {
    const page = state.env?.relativePath
    if (typeof page === 'string' && (page.startsWith('changelog/archive/') || page.startsWith('../'))) {
      throw new Error(`${page} renders through changelog-inert.mjs only, never through the VitePress markdown pipeline`)
    }
  })
}

// LEAN_PAYLOAD matches the changelog body in a page chunk's page data: the
// JSON key and its base64 value, the quotes bare or backslash-escaped as the
// minifier writes the JSON string.
const LEAN_PAYLOAD = /(\\?")changelogHtmlBase64\1:\1[A-Za-z0-9+/=]*\1/g

// leanChangelogChunks is the Vite plugin that drops the changelog body from
// the lean chunk of each changelog page. VitePress loads a page's lean chunk
// (`<page>.lean.js`, written in its generateBundle) on the first visit only,
// to hydrate the server-rendered HTML, which already holds the body; every
// later visit loads the full chunk. The lean chunk carries
// `changelogHtmlBase64: null` instead, and the theme reads the body from the
// server-rendered container. The plugin runs after VitePress's own
// generateBundle (enforce: 'post') and fails the build when a changelog lean
// chunk does not carry exactly one body, or when none is found.
export function leanChangelogChunks(srcDir) {
  let ssr = false
  return {
    name: 'iterion:lean-changelog-chunks',
    enforce: 'post',
    configResolved(config) {
      ssr = !!config.build.ssr
    },
    generateBundle(_options, bundle) {
      if (ssr) return
      let stripped = 0
      for (const chunk of Object.values(bundle)) {
        if (chunk.type !== 'chunk' || !chunk.fileName.endsWith('.lean.js') || !chunk.facadeModuleId) continue
        const page = relative(srcDir, chunk.facadeModuleId).split(sep).join('/')
        if (!isChangelogPage(page)) continue
        const found = chunk.code.match(LEAN_PAYLOAD) || []
        if (found.length !== 1) {
          throw new Error(`lean chunk ${chunk.fileName} of ${page}: want one changelogHtmlBase64 entry, found ${found.length}`)
        }
        chunk.code = chunk.code.replace(LEAN_PAYLOAD, (_m, q) => `${q}changelogHtmlBase64${q}:null`)
        stripped++
      }
      if (stripped === 0) throw new Error('no changelog lean chunk in the client bundle: VitePress no longer names its lean chunks as this plugin expects')
    },
  }
}
