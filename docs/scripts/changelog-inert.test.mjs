import assert from 'node:assert/strict'
import test from 'node:test'
import { JSDOM } from 'jsdom'
import MarkdownIt from 'markdown-it'
import {
  capLineDepth,
  changelogSourcePath,
  isChangelogPage,
  refuseChangelogSources,
  renderChangelog,
  renderChangelogSearch,
} from '../.vitepress/changelog-inert.mjs'
import { allowlistViolations, anchorBalanceViolations, fuzzLines } from './changelog-allowlist.mjs'

// The renderer's rules, one by one, on renderChangelog itself; the build-level
// guarantee is changelog-inert.build.test.mjs.
const render = (src) => {
  const html = renderChangelog(src)
  assert.deepEqual(anchorBalanceViolations(html), [])
  return JSDOM.fragment(html)
}

const assertAllowed = (fragment) => assert.deepEqual(allowlistViolations(fragment), [])

test('raw HTML is text', () => {
  const src = '<script>alert(1)</script>\n\n* <b>bold</b> <img src=x onerror=alert(1)> <iframe src=x></iframe>\n'
  const fragment = render(src)
  assertAllowed(fragment)
  assert.equal(fragment.querySelectorAll('script, b, img, iframe').length, 0)
  assert.ok(fragment.textContent.includes('<script>alert(1)</script>'))
  assert.ok(fragment.textContent.includes('<img src=x onerror=alert(1)>'))
})

test('an image renders its alt text and loads nothing', () => {
  const fragment = render('![the *alt* text](../secret?raw "t") and ![x](https://example.org/i.png)\n')
  assertAllowed(fragment)
  assert.equal(fragment.querySelectorAll('img').length, 0)
  assert.equal(fragment.textContent.trim(), 'the alt text and x')
})

test('a link keeps its href only for an absolute https URL', () => {
  const kept = render('[ok](https://example.org/a?b=1#c)\n').querySelector('a')
  assert.equal(kept.getAttribute('href'), 'https://example.org/a?b=1#c')
  assert.equal(kept.getAttribute('rel'), 'noopener noreferrer nofollow')
  assert.equal(kept.textContent, 'ok')
  for (const href of ['http://example.org', '../x.md', '#frag', 'mailto:a@b.c', 'javascript:alert(1)',
    'JaVaScRiPt:alert(1)', '//evil.example/x', 'data:text/html;base64,PHNjcmlwdD4=', 'vbscript:x', '/abs/path']) {
    const fragment = render(`[text](${href}) <${href}>\n`)
    assertAllowed(fragment)
    assert.equal(fragment.querySelectorAll('a').length, 0, href)
    assert.ok(fragment.textContent.includes('text'), href)
  }
})

test('a fence and an indented block render escaped, with no language class', () => {
  for (const src of ['```mermaid\ngraph TD\n  click A call alert(1)\n<b>x</b>\n```\n', '    <b>x</b>\n']) {
    const fragment = render(src)
    assertAllowed(fragment)
    const code = fragment.querySelector('pre > code')
    assert.ok(code, src)
    assert.equal(code.attributes.length, 0, src)
    assert.ok(code.textContent.includes('<b>x</b>'), src)
  }
})

test('headings carry GitHub slugs, de-duplicated as GitHub does', () => {
  const fragment = render('## [7.55.0](https://example.org) (2026-12-07)\n\n### Features\n\n### Features\n\n### Bug `Fixes`\n\n### Features\n')
  assertAllowed(fragment)
  assert.deepEqual([...fragment.querySelectorAll('h2, h3')].map((h) => h.id),
    ['7550-2026-12-07', 'features', 'features-1', 'bug-fixes', 'features-2'])
})

test('table cells carry align, never style', () => {
  const fragment = render('| a | b |\n|:-|-:|\n| 1 | 2 |\n')
  assertAllowed(fragment)
  assert.deepEqual([...fragment.querySelectorAll('th, td')].map((c) => c.getAttribute('align')),
    ['left', 'right', 'left', 'right'])
})

const fold = (prose, { indent = '  ', blank = '\n' } = {}) =>
  `* entry\n\n${indent}<details><summary>why</summary>\n${blank}${indent}${prose}\n${blank}${indent}</details>\n`

for (const blank of ['\n', '']) {
  for (const eol of ['\n', '\r\n']) {
    test(`the writer's fold renders as a disclosure (blank=${!!blank}, CRLF=${eol.length === 2})`, () => {
      const prose = 'The <tbody> and `<uuid>` and {{input.*}}, & "quotes" and &lt;/details&gt; as text.'
      const fragment = render(fold(prose, { blank }).replaceAll('\n', eol))
      assertAllowed(fragment)
      const details = fragment.querySelectorAll('details')
      assert.equal(details.length, 1)
      assert.equal(details[0].querySelector('summary').textContent, 'why')
      assert.equal(details[0].querySelector('p').textContent,
        'The <tbody> and <uuid> and {{input.*}}, & "quotes" and </details> as text.')
    })
  }
}

test('the fold four spaces deep, as CHANGELOG.md writes it, renders', () => {
  assert.equal(render(fold('why prose', { indent: '    ' })).querySelectorAll('li details').length, 1)
})

const nearMisses = {
  'an attribute on details': '  <details open><summary>why</summary>\n\n  prose\n\n  </details>\n',
  'another summary': '  <details><summary>how</summary>\n\n  prose\n\n  </details>\n',
  'an attribute on summary': '  <details><summary onclick="x()">why</summary>\n\n  prose\n\n  </details>\n',
  'text after the open line': '  <details><summary>why</summary> more\n\n  prose\n\n  </details>\n',
  'no close line': '  <details><summary>why</summary>\n\n  prose\n',
  'text after the close line': '  <details><summary>why</summary>\n\n  prose\n\n  </details> more\n',
  'two prose paragraphs': '  <details><summary>why</summary>\n\n  one\n\n  two\n\n  </details>\n',
  'two blank lines': '  <details><summary>why</summary>\n\n\n  prose\n\n  </details>\n',
  'no prose': '  <details><summary>why</summary>\n\n  </details>\n',
  'the open line split': '  <details>\n  <summary>why</summary>\n\n  prose\n\n  </details>\n',
  'upper case': '  <DETAILS><SUMMARY>why</SUMMARY>\n\n  prose\n\n  </DETAILS>\n',
}
for (const [name, body] of Object.entries(nearMisses)) {
  test(`a fold with ${name} is text`, () => {
    const fragment = render(`* entry\n\n${body}`)
    assertAllowed(fragment)
    assert.equal(fragment.querySelectorAll('details, summary').length, 0)
    assert.match(fragment.textContent, /<summary/i)
  })
}

test('the search index reads top-level release headings only, in a placeholder-free alphabet', () => {
  const src = [
    '# Changelog',
    '',
    '## [7.55.0](https://example.org) (2026-12-07)',
    '',
    '### Features',
    '',
    '* **x:** a__VITE_ASSET__deadbeef__b entry',
    '* ## nested a__VITE_PRELOAD__b heading',
    '',
    '  <details><summary>why</summary>',
    '',
    '  prose !~{001}~ here',
    '',
    '  </details>',
    '',
    '## a__VITE_IS_MODERN__b !~{002}~ (2026-01-01)',
    '',
    '## x !~{001}~ "y" (2026-01-01)',
    '',
    '> ## quoted heading',
    '',
  ].join('\n')
  const html = renderChangelogSearch(src)
  assert.equal(html,
    '<h2 id="7550-2026-12-07">7.55.0 (2026-12-07)<a class="header-anchor" href="#7550-2026-12-07">&ZeroWidthSpace;</a></h2>\n' +
    '<p>7.55.0 (2026-12-07)</p>\n' +
    '<h2 id="x-001-y-2026-01-01">x 001 y (2026-01-01)<a class="header-anchor" href="#x-001-y-2026-01-01">&ZeroWidthSpace;</a></h2>\n' +
    '<p>x 001 y (2026-01-01)</p>\n')
})

for (const [name, eol] of [['a lone CR', '\r'], ['CRLF', '\r\n']]) {
  test(`a line broken by ${name} opens at most eight containers too`, () => {
    const src = `* **docs:** a${eol}- ${'- '.repeat(60)}x${eol}${eol}## [0.0.1](https://example.org) (2020-01-01)${eol}${eol}* tail entry${eol}`
    const fragment = render(src)
    assertAllowed(fragment)
    assert.ok(fragment.textContent.includes('tail entry'))
    assert.match(renderChangelogSearch(src), /id="001-2020-01-01"/)
  })
}

test('a link into a repository that left SocialGouv points where its history lives', () => {
  const cases = [
    ['https://github.com/SocialGouv/iterion/commit/abc', 'https://github.com/iterion-cloud/iterion/commit/abc'], // rename-module:keep
    ['https://github.com/SocialGouv/iterion', 'https://github.com/iterion-cloud/iterion'], // rename-module:keep
    ['https://github.com/SocialGouv/iterion/', 'https://github.com/iterion-cloud/iterion/'], // rename-module:keep
    ['https://github.com/socialgouv/iterion#x', 'https://github.com/iterion-cloud/iterion#x'], // rename-module:keep
    ['https://github.com/SOCIALGOUV/iterion?a=1', 'https://github.com/iterion-cloud/iterion?a=1'], // rename-module:keep
    ['https://github.com/SocialGouv/Iterion/pull/2', 'https://github.com/iterion-cloud/iterion/pull/2'], // rename-module:keep
    ['https://github.com/SocialGouv/claw-code-go/issues/16', 'https://github.com/SocialGouv-historique/claw-code-go/issues/16'],
    ['https://github.com/socialgouv/Claw-Code-Go', 'https://github.com/SocialGouv-historique/claw-code-go'],
    ['https://github.com/socialgouv/buildkit-operator/issues/6', 'https://github.com/SocialGouv-historique/buildkit-operator/issues/6'],
    ['https://github.com/SocialGouv/BUILDKIT-OPERATOR#readme', 'https://github.com/SocialGouv-historique/buildkit-operator#readme'],
    ['https://github.com/SocialGouv/iterion-foo/x', 'https://github.com/SocialGouv/iterion-foo/x'], // rename-module:keep
    ['https://github.com/SocialGouv/claw-code-go-x/y', 'https://github.com/SocialGouv/claw-code-go-x/y'],
    ['https://github.com/SocialGouv/ultra11y/issues/223', 'https://github.com/SocialGouv/ultra11y/issues/223'],
    ['https://github.com/SocialGouv/other/iterion', 'https://github.com/SocialGouv/other/iterion'],
    ['https://example.org/SocialGouv/iterion', 'https://example.org/SocialGouv/iterion'],
  ]
  for (const [href, want] of cases) {
    const a = render(`[the text](${href})\n`).querySelector('a')
    assert.equal(a.getAttribute('href'), want, href)
    assert.equal(a.textContent, 'the text', href)
  }
  const auto = render('<https://github.com/SocialGouv/iterion/issues/1>\n').querySelector('a') // rename-module:keep
  assert.equal(auto.getAttribute('href'), 'https://github.com/iterion-cloud/iterion/issues/1')
  assert.equal(auto.textContent, 'https://github.com/SocialGouv/iterion/issues/1') // rename-module:keep
})

test('a line opens at most eight containers; the next marker is text', () => {
  const bomb = `* ${'- '.repeat(60)}x`
  assert.equal(capLineDepth(bomb), `* ${'- '.repeat(7)}\\${'- '.repeat(53)}x`)
  assert.equal(capLineDepth('> > 1. 2) + * > - - - x'), '> > 1. 2) + * > - \\- - x')
  assert.equal(capLineDepth('1. 2. 3. 4. 5. 6. 7. 8. 9. x'), '1. 2. 3. 4. 5. 6. 7. 8. 9\\. x')
  assert.equal(capLineDepth('* a - b'), '* a - b')
  const fragment = render(`* ${'- '.repeat(60)}x\n\n## [0.0.1](https://example.org) (2020-01-01)\n\n* tail entry\n`)
  assertAllowed(fragment)
  assert.ok(fragment.textContent.includes('tail entry'))
  assert.equal(fragment.querySelectorAll('h2').length, 1)
})

test('a render whose tail the parser drops throws', () => {
  // Nesting by indentation, one marker per line, is past the per-line cap.
  const lines = Array.from({ length: 60 }, (_, i) => `${'  '.repeat(i)}* level ${i}`)
  assert.throws(() => renderChangelog(`${lines.join('\n')}\n\n* tail\n`), /changelog render truncated/)
})

test('a source ending inside an open fence throws', () => {
  assert.throws(() => renderChangelog('* x\n\n```\nopen fence\n'), /changelog render truncated.*open block/)
})

test('a link inside a link renders as text, and every <a> closes', () => {
  const fragment = render('* [<https://inner.example>](https://outer.example) then [ok](https://ok.example)\n* next\n')
  assertAllowed(fragment)
  assert.deepEqual([...fragment.querySelectorAll('a')].map((a) => [a.getAttribute('href'), a.textContent]),
    [['https://outer.example', 'https://inner.example'], ['https://ok.example', 'ok']])
  assert.equal(fragment.querySelectorAll('li')[1].querySelectorAll('a').length, 0)
})

test('escapes and entities count in a slug as the characters they stand for', () => {
  const fragment = render('### snake\\_case &amp; more\n\n### a &lt;b&gt; c\n')
  assert.deepEqual([...fragment.querySelectorAll('h3')].map((h) => h.id), ['snake_case--more', 'a-b-c'])
})

test('the VitePress renderer refuses the changelog sources', () => {
  const vp = new MarkdownIt().use(refuseChangelogSources)
  for (const page of ['changelog/archive/v0.md', '../CHANGELOG.md']) {
    assert.throws(() => vp.render('# x', { relativePath: page }), /renders through changelog-inert\.mjs only/, page)
  }
  for (const page of ['changelog/v0.md', 'changelog.md', 'guide.md', undefined]) {
    assert.equal(vp.render('# x', { relativePath: page }), '<h1>x</h1>\n', String(page))
  }
})

test('seeded fuzz stays inside the allowlist', () => {
  for (const seed of [1, 42, 4242, 0xdeadbeef]) {
    const src = fuzzLines(seed, 400).join('\n')
    assertAllowed(render(src))
  }
})

test('the changelog pages and their sources', () => {
  for (const page of ['changelog.md', 'changelog/v0.md', 'changelog/v12.md']) assert.ok(isChangelogPage(page), page)
  for (const page of ['changelog/archive/v0.md', 'changelog/v0.md.md', 'xchangelog.md', 'changelog/README.md', '', undefined]) {
    assert.ok(!isChangelogPage(page), String(page))
  }
  assert.equal(changelogSourcePath('/d/docs', 'changelog.md'), '/d/CHANGELOG.md')
  assert.equal(changelogSourcePath('/d/docs', 'changelog/v3.md'), '/d/docs/changelog/archive/v3.md')
  assert.throws(() => changelogSourcePath('/d/docs', 'guide.md'), /not a changelog page/)
})
