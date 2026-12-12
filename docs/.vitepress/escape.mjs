// The docs are authored for github.com and use angle-bracket placeholder
// notation everywhere (`<path>`, `<port>`, `<provider>`, `<path|git-url>`).
// markdown-it emits some of these as raw inline HTML, and VitePress's Vue
// compiler then chokes on them (invalid/duplicate attributes, unknown tags).
// Escape any raw HTML token whose tag is NOT a genuine HTML element, so
// placeholders render as literal text while real markup (<br/>, <details>,
// <img>, ...) is preserved.
export const REAL_HTML_TAG =
  /^<\/?(a|abbr|b|blockquote|br|caption|code|col|colgroup|dd|details|div|dl|dt|em|figcaption|figure|h[1-6]|hr|i|img|kbd|li|mark|ol|p|picture|pre|q|s|samp|section|small|source|span|strong|sub|summary|sup|table|tbody|td|tfoot|th|thead|tr|u|ul|var|wbr)(\s|\/|>|$)/i

// CHANGELOG_TAG is the only markup the changelog page keeps: the why fold
// release-it writes, as literalChangelogProse rewrites it (`<details v-pre>`),
// bare — a details or summary tag carrying any other attribute is text.
export const CHANGELOG_TAG = /^<(?:details(?: v-pre)?|\/details|summary|\/summary)>$/i

// CHANGELOG_FOLD is the one token on the changelog page whose tags are
// markup: the fold as literalChangelogProse writes it, on one line.
export const CHANGELOG_FOLD = /^<details v-pre><summary>why<\/summary>[^<>]*<\/details>$/i

// PROSE_TAG is what a details block keeps on every other page: its
// details and summary tags, attributes included (feature-matrix.md's
// `<details class=…>`), which authors write.
export const PROSE_TAG = /^<\/?(details|summary)[\s/>]/i

export function escapeAngles(md) {
  const escape = (raw) => raw.replace(/</g, '&lt;').replace(/>/g, '&gt;')
  // Tag-by-tag, not token-by-token: an html_block that opens with a real tag
  // (<details>...) swallows following lines up to the next blank line, so a
  // whole prose block rides inside one token and any tag-looking fragment in
  // it (<run>, <tbody>, <Route ...>) would reach the Vue compiler raw. The
  // changelog page is prose only — its sole real markup is the bare fold
  // (CHANGELOG_TAG) — and a blank line in a body splits the block into
  // sibling tokens, so the rule keys on the page, not on the token.
  // Elsewhere, a details block gets the prose treatment (PROSE_TAG) and the
  // REAL_HTML_TAG contract holds for every other token.
  for (const rule of ['html_inline', 'html_block']) {
    md.renderer.rules[rule] = (tokens, idx, _options, env) => {
      const content = tokens[idx].content
      const changelog = isChangelogPage(env?.relativePath)
      const fold = changelog && CHANGELOG_FOLD.test(content.trim())
      const prose = changelog || /^<details[\s>]/i.test(content.trim())
      return content.replace(/<\/?[a-zA-Z][^<>]*>/g, (m) => {
        // On the changelog page a tag outside the fold is text, a closing
        // one included: an orphan </details> fails the page's compilation.
        if (changelog) return fold && CHANGELOG_TAG.test(m) ? m : escape(m)
        if (prose) return PROSE_TAG.test(m) ? m : escape(m)
        return REAL_HTML_TAG.test(m) ? m : escape(m)
      })
    }
  }
}

// isChangelogPage reports the pages rendered from CHANGELOG.md and its
// archived majors: commit text, where no markup but the fold is trusted.
export function isChangelogPage(page) {
  return page === 'changelog.md' || /^changelog\/v[0-9]+\.md$/.test(page || '')
}

// ATTRS are the markdown.attrs options: markdown-it-attrs off. Its `{…}`
// after an element sets any attribute — `{onmouseover=…}` on a changelog
// entry is stored XSS, and `{:title="$emit.constructor(…)()"}` a Vue
// binding the docs build evaluates during SSR. No page uses it.
export const ATTRS = { disable: true }

// noChangelogSnippets turns VitePress's snippet import (`<<< path`, which
// inlines a file of the build machine) off on the changelog pages.
export function noChangelogSnippets(md) {
  const rule = md.block.ruler.__rules__.find((r) => r.name === 'snippet')
  if (!rule) throw new Error('VitePress registers no snippet rule: noChangelogSnippets has nothing to guard')
  const snippet = rule.fn
  md.block.ruler.at('snippet', (state, ...rest) =>
    isChangelogPage(state.env?.relativePath) ? false : snippet(state, ...rest))
}

// DSL template syntax (`{{input.field}}`, `{{vars.name}}`) fills these docs, in
// prose and in inline code. VitePress compiles page markdown as a Vue template,
// so a contiguous `{{ ... }}` is evaluated as an expression (breaking the build,
// or rendering empty). Neutralize the delimiters to HTML entities in prose text
// and inline-code tokens — the browser shows literal `{{ }}`. Fenced blocks are
// left alone: Shiki splits `{{` across separate spans, so Vue never sees a
// contiguous mustache there. This is scoped to markdown content and never
// touches the theme (unlike a global `vue.compilerOptions.delimiters`, which
// breaks VPHero/VPButton/nav).
export function escapeBraces(md) {
  const neutralize = (html) =>
    html.replace(/\{\{/g, '&#123;&#123;').replace(/\}\}/g, '&#125;&#125;')
  const wrap = (rule, fallback) => {
    const prev = md.renderer.rules[rule] || fallback
    md.renderer.rules[rule] = (tokens, idx, options, env, self) =>
      neutralize(prev(tokens, idx, options, env, self))
  }
  wrap('text', (t, i) => md.utils.escapeHtml(t[i].content))
  wrap('code_inline', (t, i) => `<code>${md.utils.escapeHtml(t[i].content)}</code>`)
  // html_inline/html_block carry `{{ }}` too once escapeAngles passes a real
  // tag's block through raw; the use chain wraps escapeAngles' renderers.
  wrap('html_inline', (t, i) => t[i].content)
  wrap('html_block', (t, i) => t[i].content)
}
