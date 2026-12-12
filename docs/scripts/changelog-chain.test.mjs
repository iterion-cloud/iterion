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
