import assert from 'node:assert/strict'
import test from 'node:test'
import { JSDOM } from 'jsdom'
import { createMarkdownRenderer } from 'vitepress'
import { compileTemplate } from 'vue/compiler-sfc'
import { literalChangelogProse } from '../.vitepress/changelog-prose.mjs'
import { readFileSync } from 'node:fs'
import { ATTRS, escapeAngles, escapeBraces, noChangelogSnippets } from '../.vitepress/escape.mjs'

// The whole chain config.ts runs — literalChangelogProse, escapeAngles,
// escapeBraces — through Vue's template compiler: the changelog page keeps
// the bare fold only, every other tag-looking text and every mustache is
// text, and the result compiles; other pages keep authored details
// attributes (comparisons/feature-matrix.md's `<details class=…>`). Its own
// file: VitePress keeps one markdown renderer per process.
const chain = await createMarkdownRenderer(process.cwd(), {
  attrs: ATTRS,
  config: (renderer) => renderer.use(literalChangelogProse).use(noChangelogSnippets).use(escapeAngles).use(escapeBraces),
})

const compiles = (html) => {
  const { errors } = compileTemplate({ source: html, filename: 'page.vue', id: 'page' })
  assert.deepEqual(errors, [])
}

test('the changelog page keeps the bare fold and nothing else, and compiles', () => {
  const source = [
    '## [7.56.0](https://example.invalid) (2026-12-12)',
    '',
    '### Bug Fixes',
    '',
    '* **xss:** <img src=x onerror=alert(1)> <svg/onload=alert(2)> {{ constructor.constructor(\'alert(6)\')() }} <details open ontoggle="alert(7)"> <summary onclick="x()">s</summary>',
    '',
    '  <details><summary>why</summary>',
    '',
    '  The why prose with <b>tags</b>, {{ braces }} and </details> quoted.',
    '',
    '  </details>',
    '',
  ].join('\n')
  const html = chain.render(source, { relativePath: 'changelog.md' })
  compiles(html)
  const fragment = JSDOM.fragment(html)
  assert.equal(fragment.querySelectorAll('img, svg').length, 0)
  assert.equal(fragment.querySelectorAll('details').length, 1)
  assert.equal(fragment.querySelector('details').hasAttribute('open'), false)
  assert.equal(fragment.querySelectorAll('[ontoggle], [onclick], [onerror]').length, 0)
  assert.ok(!html.includes('{{'))
})

test('another page keeps authored details attributes, and compiles', () => {
  const source = '<details class="matrix-legend"><summary>Legend</summary>\n\nA <strong>table</strong> of <placeholder>.\n\n</details>\n'
  const html = chain.render(source, { relativePath: 'comparisons/feature-matrix.md' })
  compiles(html)
  const fragment = JSDOM.fragment(html)
  assert.equal(fragment.querySelector('details').getAttribute('class'), 'matrix-legend')
})

for (const page of ['changelog.md', 'changelog/v7.md']) {
  test(`${page}: attributes, bindings and snippet imports stay text`, () => {
    const source = [
      '## [7.56.0](https://example.invalid) (2026-12-12)',
      '',
      '### Bug Fixes',
      '',
      '* **attrs:** *x*{onclick="alert(1)"} and *y*{:title="$emit.constructor(\'return process\')()"}',
      '* **fold:** a fold <details open><summary>x</summary> left open',
      '',
      '<<< /etc/hostname',
      '',
    ].join('\n')
    const html = chain.render(source, { relativePath: page })
    compiles(html)
    const fragment = JSDOM.fragment(html)
    assert.equal(fragment.querySelectorAll('[onclick], [title], [\\:title]').length, 0)
    assert.equal(fragment.querySelectorAll('details').length, 0)
    assert.ok(html.includes('{onclick='), html)
    const hostname = readFileSync('/etc/hostname', 'utf8').trim()
    assert.ok(hostname && !source.includes(hostname))
    assert.ok(!html.includes(hostname), 'the snippet import inlined /etc/hostname')
    assert.ok(html.includes('&lt;&lt;&lt; /etc/hostname'), html)
  })
}
