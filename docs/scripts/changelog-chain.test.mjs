import assert from 'node:assert/strict'
import test from 'node:test'
import { fileURLToPath } from 'node:url'
import { JSDOM } from 'jsdom'
import { createMarkdownRenderer, resolveConfig } from 'vitepress'
import { compileTemplate } from 'vue/compiler-sfc'
import { HEADER, writerOpts } from '../../scripts/changelog-writer.mjs'
import { renderChangelog } from '../.vitepress/changelog-inert.mjs'
import { allowlistViolations } from './changelog-allowlist.mjs'

// The producer and the consumer end to end: scripts/changelog-writer.mjs
// writes an entry the way a release writes it into CHANGELOG.md, and
// changelog-inert.mjs renders the section. A hash outside this repository's
// log makes the writer read the commit's own body.
const context = {
  host: 'https://github.com',
  owner: 'iterion-cloud',
  repository: 'iterion',
  repoUrl: 'https://github.com/iterion-cloud/iterion',
  commit: 'commit',
  issue: 'issues',
  linkReferences: true,
}

const commit = (subject, body) => ({
  hash: 'f'.repeat(40),
  shortHash: 'fffffff',
  type: 'fix',
  scope: 'docs',
  subject,
  body,
  notes: [],
  references: [],
})

// section lays the entries out as the conventionalcommits preset's main
// template does: the release heading, the group heading, one bullet each.
const section = (entries) =>
  `${HEADER}\n\n## [7.56.0](https://github.com/iterion-cloud/iterion/compare/v7.55.0...v7.56.0) (2026-12-12)\n\n### Bug Fixes\n\n${entries.map((e) => `* ${e}`).join('\n')}\n`

test('a written entry with a why renders its fold as a disclosure', () => {
  const why = 'The excerpt names <tbody>, `{{input.x}}` and a [link](https://example.org/why).'
  const entry = writerOpts.commitPartial(context, commit('keep the page inert', why))
  const fragment = JSDOM.fragment(renderChangelog(section([entry])))
  assert.deepEqual(allowlistViolations(fragment), [])
  const details = fragment.querySelectorAll('li details')
  assert.equal(details.length, 1)
  assert.equal(details[0].querySelector('summary').textContent, 'why')
  assert.equal(details[0].querySelector('p').textContent, 'The excerpt names <tbody>, {{input.x}} and a link.')
  assert.equal(details[0].querySelector('a').getAttribute('href'), 'https://example.org/why')
  assert.equal(fragment.querySelector('h2').id, '7560-2026-12-12')
})

test('a written entry carrying directives renders them as text', () => {
  const subject = 'a <img src=x onerror=alert(1)> subject {{ $emit.constructor(1) }}'
  const body = [
    'A why with <details open><summary>x</summary> and <!--@include: ../../x--> inside.',
    '',
    '<<< /etc/hostname',
  ].join('\n')
  const entry = writerOpts.commitPartial(context, commit(subject, body))
  const fragment = JSDOM.fragment(renderChangelog(section([entry])))
  assert.deepEqual(allowlistViolations(fragment), [])
  const li = fragment.querySelector('li')
  assert.ok(li.textContent.includes('<img src=x onerror=alert(1)>'), li.textContent)
  assert.ok(li.textContent.includes('{{ $emit.constructor(1) }}'), li.textContent)
  // The writer drops the paragraph carrying fold markup and keeps the next.
  assert.equal(li.querySelector('details p').textContent, '<<< /etc/hostname')
})

test('a written entry, note and scope carry no control character but newline and tab', () => {
  const controls = [...Array(0x20).keys(), 0x7f].filter((c) => c !== 0x0a && c !== 0x09).map((c) => String.fromCharCode(c))
  const control = /[\x00-\x08\x0b-\x1f\x7f]/
  for (const c of controls) {
    const code = c.charCodeAt(0).toString(16)
    const parsed = { ...commit(`a${c}b`, `The why${c}rings.`), scope: `s${c}c`, header: `fix(s${c}c): a${c}b` }
    const entry = writerOpts.commitPartial(context, parsed)
    assert.ok(!control.test(entry), `0x${code}: ${JSON.stringify(entry)}`)
    assert.ok(entry.includes('**s c:** a b') && entry.includes('The why rings.'), `0x${code}: ${JSON.stringify(entry)}`)
    // An unparsed header: no subject, and the preset renders the header.
    const raw = writerOpts.commitPartial(context, { ...parsed, scope: null, subject: null, header: `fix: a${c}b` })
    assert.ok(raw.includes('fix: a b'), `0x${code}: ${JSON.stringify(raw)}`)
    const out = writerOpts.transform({ ...parsed, notes: [{ title: 'BREAKING CHANGE', text: `x${c}y` }] }, context)
    assert.equal(out.scope, 's c', `0x${code}`)
    assert.deepEqual(out.notes.map((n) => n.text), ['x y'], `0x${code}`)
  }
})

test('a written subject, header, scope, note, note list and reference list are bounded', () => {
  const long = 'migrate the config '.repeat(640)
  const references = Array.from({ length: 300 }, (_, i) => ({ action: 'closes', issue: String(i + 1), prefix: '#', raw: `#${i + 1}` }))
  const out = writerOpts.transform({ ...commit(long, ''), scope: long, header: `fix: ${long}`, references, notes: [{ title: 'BREAKING CHANGE', text: long }] }, context)
  for (const [name, text] of [['subject', out.subject], ['header', out.header], ['scope', out.scope], ['note', out.notes[0].text]]) {
    assert.ok(text.length <= (name === 'scope' ? 101 : 2001) && text.endsWith('…'), `${name}: ${text.length} characters`)
  }
  assert.equal(out.references.length, 50)
  const many = writerOpts.transform({ ...commit('x', ''), notes: Array.from({ length: 105 }, () => ({ title: 'BREAKING CHANGE', text: long })) }, context)
  assert.equal(many.notes.length, 3)
  assert.ok(many.notes[2].text.endsWith(` (+102 more in [fffffff](${context.repoUrl}/commit/${'f'.repeat(40)}))`), many.notes[2].text.slice(-120))
  const word = 'r'.repeat(1000)
  const odd = writerOpts.transform({ ...commit('x', ''), type: 't'.repeat(300), references: [{ action: null, issue: `${word}1`, prefix: '#', raw: `#${word}1` }, { action: null, issue: '42', prefix: '#', raw: '#42' }], notes: [{ title: 'BREAKING CHANGE', text: 'x' }] }, context)
  assert.deepEqual(odd.references.map((r) => r.issue), ['42'])
  assert.ok(odd.type.length <= 41, `type: ${odd.type.length} characters`)
  // A cut that would split a surrogate pair keeps the pair whole or drops it.
  const astral = writerOpts.transform({ ...commit(`${'a'.repeat(1999)}\u{1F600}${'b'.repeat(10)}`, ''), notes: [] }, context)
  assert.ok(!/[\uD800-\uDBFF](?![\uDC00-\uDFFF])/.test(astral.subject), JSON.stringify(astral.subject.slice(-4)))
  assert.ok(writerOpts.commitPartial(context, out).length < 2 * 2000 + 50 * 120, 'the entry is bounded')
})

// The site's own markdown renderer, built from the real config.ts the way
// VitePress builds it. Its own file: VitePress keeps one markdown renderer
// per process.
const docsDir = fileURLToPath(new URL('..', import.meta.url))
const siteConfig = await resolveConfig(docsDir, 'build', 'production')
const chain = await createMarkdownRenderer(siteConfig.srcDir, siteConfig.markdown, siteConfig.site.base, siteConfig.logger)

test('the site renderer refuses the changelog sources and renders a page', () => {
  for (const relativePath of ['changelog/archive/v0.md', '../CHANGELOG.md']) {
    assert.throws(() => chain.render('# Changelog\n\n* entry\n', { relativePath }),
      /renders through changelog-inert\.mjs only/, relativePath)
  }
  const html = chain.render('# A page\n\nSome text.\n', { relativePath: 'guide.md' })
  assert.match(html, /<h1 id="a-page"[^>]*>A page/)
})

// Every other page keeps VitePress's chain (escapeAngles, escapeBraces): an
// authored details block keeps its attributes and the page compiles.

test('another page keeps authored details attributes, and compiles', () => {
  const source = '<details class="matrix-legend"><summary>Legend</summary>\n\nA <strong>table</strong> of <placeholder> and {{ braces }}.\n\n</details>\n'
  const html = chain.render(source, { relativePath: 'comparisons/feature-matrix.md' })
  const { errors } = compileTemplate({ source: html, filename: 'page.vue', id: 'page' })
  assert.deepEqual(errors, [])
  const fragment = JSDOM.fragment(html)
  assert.equal(fragment.querySelector('details').getAttribute('class'), 'matrix-legend')
  assert.equal(fragment.querySelectorAll('placeholder').length, 0)
})
