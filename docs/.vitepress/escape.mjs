// The docs are authored for github.com and use angle-bracket placeholder
// notation everywhere (`<path>`, `<port>`, `<provider>`, `<path|git-url>`).
// markdown-it emits some of these as raw inline HTML, and VitePress's Vue
// compiler then chokes on them (invalid/duplicate attributes, unknown tags).
// Escape any raw HTML token whose tag is NOT a genuine HTML element, so
// placeholders render as literal text while real markup (<br/>, <details>,
// <img>, ...) is preserved.
export const REAL_HTML_TAG =
  /^<\/?(a|abbr|b|blockquote|br|caption|code|col|colgroup|dd|details|div|dl|dt|em|figcaption|figure|h[1-6]|hr|i|img|kbd|li|mark|ol|p|picture|pre|q|s|samp|section|small|source|span|strong|sub|summary|sup|table|tbody|td|tfoot|th|thead|tr|u|ul|var|wbr)(\s|\/|>|$)/i

// PROSE_TAG is what a details block keeps: its details and summary tags,
// attributes included (feature-matrix.md's `<details class=…>`), which
// authors write.
export const PROSE_TAG = /^<\/?(details|summary)[\s/>]/i

export function escapeAngles(md) {
  const escape = (raw) => raw.replace(/</g, '&lt;').replace(/>/g, '&gt;')
  // Tag-by-tag, not token-by-token: an html_block that opens with a real tag
  // (<details>...) swallows following lines up to the next blank line, so a
  // whole prose block rides inside one token and any tag-looking fragment in
  // it (<run>, <tbody>, <Route ...>) would reach the Vue compiler raw. A
  // details block gets the prose treatment (PROSE_TAG) and the REAL_HTML_TAG
  // contract holds for every other token. The changelog pages never come
  // through here: changelog-inert.mjs renders them.
  for (const rule of ['html_inline', 'html_block']) {
    md.renderer.rules[rule] = (tokens, idx) => {
      const content = tokens[idx].content
      const prose = /^<details[\s>]/i.test(content.trim())
      return content.replace(/<\/?[a-zA-Z][^<>]*>/g, (m) => {
        if (prose) return PROSE_TAG.test(m) ? m : escape(m)
        return REAL_HTML_TAG.test(m) ? m : escape(m)
      })
    }
  }
}

// ATTRS are the markdown.attrs options: markdown-it-attrs off. Its `{…}`
// after an element sets any attribute — `{onmouseover=…}` is stored XSS, and
// `{:title="$emit.constructor(…)()"}` a Vue binding the docs build evaluates
// during SSR. No page uses it.
export const ATTRS = { disable: true }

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
