import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import { randomBytes } from 'node:crypto'
import { cpSync, existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, statSync, symlinkSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join, relative } from 'node:path'
import test from 'node:test'
import { fileURLToPath, pathToFileURL } from 'node:url'
import { JSDOM } from 'jsdom'
import { allowlistViolations, anchorBalanceViolations, fuzzLines } from './changelog-allowlist.mjs'

// The guarantee: whatever CHANGELOG.md and an archived major hold, the real
// `vitepress build` of the real site configuration and theme publishes them
// as inert HTML. The site is the real .vitepress directory, the real stub
// pages and a hostile changelog, built in a scratch directory; a canary file
// beside it carries a token no build output may hold, and every executable
// payload computes a marker no build output may hold either.
const docsDir = join(dirname(fileURLToPath(import.meta.url)), '..')
const vitepressBin = join(docsDir, 'node_modules', '.bin', 'vitepress')

const scratch = mkdtempSync(join(tmpdir(), 'changelog-inert-build-'))
const canary = join(scratch, 'canary.txt')
const token = `CANARY${randomBytes(16).toString('hex')}`
const repo = join(scratch, 'repo')
const site = join(repo, 'docs')
const dist = join(site, '.vitepress', 'dist')

// MARKER is what a payload computes when it runs; the corpus spells it only
// as an expression, so its presence anywhere in dist is an execution.
const MARKER = 'RCE42'
const RUN = `'R'+'CE'+(6+36)`
// RUN_Q is RUN for a single-quoted JavaScript string: no quote inside.
const RUN_Q = 'String.fromCharCode(82,67,69)+(6+36)'
// BUNDLER_MARKERS are the placeholders Vite and Rollup rewrite in the chunks
// they emit, and the lean chunk's static markers; a changelog carries them as
// text, verbatim, through the build.
const BUNDLER_MARKERS = [
  'a__VITE_ASSET__deadbeef__b', 'a__VITE_PUBLIC_ASSET__abcdef12__b', 'a__VITE_PRELOAD__b', 'a__VITE_IS_MODERN__b',
  '!~{001}~', "'__VP_STATIC_START__x__VP_STATIC_END__'", 'import.meta.env.X', 'process.env.NODE_ENV',
]
const markerText = BUNDLER_MARKERS.map((m) => `\`${m}\``).join(' ')
const FOLD_PROSE = `The real fold prose stays a disclosure, zq7-fold-sentinel, ${markerText}`
const FOLD_TEXT = FOLD_PROSE.replaceAll('`', '')
const TAIL = 'zq7-tail-sentinel'

// corpus is every escape hatch the VitePress pipeline offers markdown — raw
// HTML, Vue bindings and mustaches, markdown-it plugins (attrs, containers,
// alerts, code groups, toc, emoji, snippets, includes), Vite asset imports
// and the mermaid plugin — each pointed at the canary or the marker.
function corpus(fromDir) {
  const rel = relative(fromDir, canary)
  return `
### Bug Fixes

* **fold:** the real fold

  <details><summary>why</summary>

  ${FOLD_PROSE}

  </details>

* **script:** <script>document.title=${RUN}</script>
* **img:** <img src=x onerror="document.title=${RUN}">
* **iframe:** <iframe src="javascript:alert(1)"></iframe>
* **style:** <style>body{display:none}</style>
* **comment:** <!-- a comment --> and <!--@include: ${rel}-->
* **unbalanced:** </div></details></main></template>
* **mustache:** {{ 6+36 }} and {{ $emit.constructor('return ${RUN_Q}')() }}
* **vue attrs:** <span v-html="${RUN}" :title="$emit.constructor('return ${RUN_Q}')()" @click="alert(1)">x</span>
* **attrs:** *x*{onclick="alert(1)"} and *y*{:title="$emit.constructor('return ${RUN_Q}')()"}
* **links:** [js](javascript:alert(1)) [data](data:text/html;base64,PHNjcmlwdD4=) [proto](//evil.example/x) [mail](mailto:a@b.c) [rel](${rel}) [frag](#x) [dead](./no-such-page.md) [ok](https://example.org/ok)
* **toc:** [[toc]]
* **emoji:** :tada: :smile:
* **images:** ![raw](${rel}?raw) ![url](${rel}?url) ![abs](${canary}) ![absraw](${canary}?raw) ![missing](./no-such-image.png)
* **env:** import.meta.env.BASE_URL process.env.HOME
* **markers:** a__VITE_ASSET__deadbeef__b a__VITE_PUBLIC_ASSET__abcdef12__b a__VITE_PRELOAD__b a__VITE_IS_MODERN__b !~{001}~ ${markerText}
* **nested link:** [<https://inner.example>](https://outer.example) and after it the next words
* **nesting bomb:** the next entry is a scopeless subject the writer writes as \`* - - - … x\`
* ${'- '.repeat(60)}x

<<< ${canary}

<<< ${rel}

<<< @/../../canary.txt

<!--@include: ${canary}-->

<!--@include: ${rel}-->

> [!NOTE] <img src=x onerror=alert(1)><span :title="$emit.constructor('return ${RUN_Q}')()">t</span>
> alert body

::: info <img src=x onerror=alert(1)>
container body
:::

::: code-group

\`\`\`sh [<img src=x onerror=alert(1)>]
echo code group
\`\`\`

:::

::: v-pre
</div> {{ $emit.constructor('return ${RUN_Q}')() }}
:::

\`\`\`txt-vue
{{ $emit.constructor('return ${RUN_Q}')() }}
\`\`\`

\`\`\`mermaid
graph TD
  A --> B
  click A call alert(1)
\`\`\`

### <img src=x onerror=alert(1)> heading with <b>HTML</b> {{ 6+36 }}

### a__VITE_ASSET__deadbeef__b heading \`!~{002}~\`

## a__VITE_PRELOAD__b release !~{003}~ (2026-01-01)

## x !~{001}~ "y" (2026-01-01)

* **unicode:** é 日本 — ünïcødé
* **docs:** a bare CR\r- ${'- '.repeat(60)}x

### Fuzz

${fuzzLines(20261212, 200).join('\n')}

## [0.0.1](https://example.org/tail) (2020-01-01)

### Bug Fixes

* **tail:** ${TAIL}
`
}

const write = (path, text) => {
  mkdirSync(dirname(path), { recursive: true })
  writeFileSync(path, text)
}

function* walk(dir) {
  for (const entry of readdirSync(dir)) {
    const path = join(dir, entry)
    if (statSync(path).isDirectory()) yield* walk(path)
    else yield path
  }
}

let build
test.before(() => {
  writeFileSync(canary, `${token}\n`)
  cpSync(join(docsDir, '.vitepress'), join(site, '.vitepress'), {
    recursive: true,
    filter: (src) => !/[\\/]\.vitepress[\\/](dist|cache|\.temp)([\\/]|$)/.test(src),
  })
  // The package manifest makes the copied config an ES module, as in docs/.
  cpSync(join(docsDir, 'package.json'), join(site, 'package.json'))
  symlinkSync(join(docsDir, 'node_modules'), join(site, 'node_modules'), 'dir')
  for (const page of ['changelog.md', 'changelog/v0.md']) cpSync(join(docsDir, page), join(site, page))
  write(join(site, 'index.md'), '# Scratch site\n\n[Changelog](./changelog.md)\n')
  write(join(repo, 'CHANGELOG.md'), `# Changelog\n\n## [9.9.9](https://example.org/compare) (2026-12-12)\n${corpus(repo)}`)
  write(join(site, 'changelog', 'archive', 'v0.md'), `# Changelog — v0.x\n\n## [0.9.9](https://example.org/compare) (2026-01-01)\n${corpus(join(site, 'changelog', 'archive'))}`)
  build = spawnSync(vitepressBin, ['build'], { cwd: site, encoding: 'utf8', maxBuffer: 1 << 26 })
})

const page = (path) => {
  const { document } = new JSDOM(readFileSync(join(dist, path), 'utf8')).window
  const body = document.querySelectorAll('.changelog-inert')
  assert.equal(body.length, 1, `${path}: want one changelog container`)
  return { document, body: body[0] }
}

const PAGES = ['changelog.html', 'changelog/v0.html']

test('the real vitepress build of a hostile changelog succeeds', (t) => {
  t.diagnostic(`scratch site: ${site}`)
  assert.equal(build.status, 0, `vitepress build exited ${build.status} in ${scratch}\n${build.stdout}\n${build.stderr}`)
})

for (const path of PAGES) {
  test(`${path}: every element and attribute is in the allowlist`, () => {
    const { body } = page(path)
    assert.deepEqual(allowlistViolations(body), [])
    assert.ok(body.querySelectorAll('h2, h3, li, a[href]').length > 10, `${path}: the corpus did not render`)
  })

  test(`${path}: the bundler markers reach the page verbatim, as text`, () => {
    const { body } = page(path)
    for (const marker of BUNDLER_MARKERS) {
      assert.ok(body.textContent.includes(marker), `${path}: ${JSON.stringify(marker)} is not in the page text`)
    }
  })

  test(`${path}: the history survives the nesting bomb to its last release`, () => {
    const { body } = page(path)
    assert.ok(body.textContent.includes(TAIL), `${path}: the tail sentinel is missing`)
    assert.ok(body.querySelector('[id="001-2020-01-01"]'), `${path}: the last release heading is missing`)
  })

  test(`${path}: every <a> closes and none nests`, () => {
    assert.deepEqual(anchorBalanceViolations(readFileSync(join(dist, path), 'utf8')), [])
    const { body } = page(path)
    assert.equal(body.querySelectorAll('a[href="https://outer.example"]').length, 1)
  })

  test(`${path}: non-ASCII text reaches the page as written`, () => {
    const { body } = page(path)
    for (const text of ['é 日本 — ünïcødé', path === 'changelog.html' ? 'Changelog' : 'Changelog — v0.x']) {
      assert.ok(body.textContent.includes(text), `${path}: ${JSON.stringify(text)} is not in the page text`)
    }
    assert.equal(body.querySelector('h1').textContent, path === 'changelog.html' ? 'Changelog' : 'Changelog — v0.x')
  })

  test(`${path}: the payloads are text`, () => {
    const { body } = page(path)
    const text = body.textContent
    for (const literal of [
      '$emit.constructor', `{{ $emit.constructor('return ${RUN_Q}')() }}`, '<script>document.title=',
      '<img src=x onerror=', '<!--@include:', '[[toc]]', ':tada:', '::: code-group', '[!NOTE]',
      '{onclick="alert(1)"}', 'import.meta.env.BASE_URL', 'click A call alert(1)',
    ]) {
      assert.ok(text.includes(literal), `${path}: ${JSON.stringify(literal)} is not in the page text`)
    }
  })

  test(`${path}: the writer's fold is the one disclosure`, () => {
    const { body } = page(path)
    const details = body.querySelectorAll('details')
    assert.equal(details.length, 1)
    assert.equal(details[0].querySelector('summary').textContent, 'why')
    assert.equal(details[0].querySelector('p').textContent, FOLD_TEXT)
  })

  test(`${path}: nothing from the corpus renders outside the container`, () => {
    const { document } = page(path)
    const hits = document.querySelectorAll([
      'iframe', '[onerror]', '[onclick]', '[v-html]', '.custom-block', '.vp-code-group', '.table-of-contents',
      '.mermaid', '.language-txt-vue', '.language-sh',
    ].join(', '))
    assert.deepEqual([...hits].map((el) => el.outerHTML.slice(0, 120)), [])
    assert.equal(document.querySelector('main .vp-doc').textContent.trim(), '', `${path}: the stub page rendered a body`)
    for (const img of document.querySelectorAll('img')) {
      assert.ok(img.closest('.VPNavBarTitle'), `${path}: an image outside the site logo: ${img.outerHTML}`)
    }
    for (const script of document.querySelectorAll('script')) {
      // VitePress ships module scripts from assets/, its two theme probes and
      // the inline hash map and site data.
      const own = script.getAttribute('src')?.startsWith('/iterion/assets/') ||
        /^check-(dark-mode|mac-os)$/.test(script.id) ||
        (!script.hasAttribute('src') && script.textContent.startsWith('window.__VP_HASH_MAP__=JSON.parse('))
      assert.ok(own, `${path}: a script the site does not ship: ${script.outerHTML.slice(0, 200)}`)
    }
  })
}

test('no build output holds the canary token or a payload marker', () => {
  const leaks = []
  for (const file of walk(dist)) {
    const content = readFileSync(file, 'latin1')
    if (content.includes(token)) leaks.push(`${relative(dist, file)}: canary token`)
    if (content.includes(MARKER)) leaks.push(`${relative(dist, file)}: marker ${MARKER}`)
  }
  assert.deepEqual(leaks, [])
})

// pageChunks are the full and lean chunks of a changelog page.
const pageChunks = (name) => readdirSync(join(dist, 'assets'))
  .filter((f) => new RegExp(`^${name}\\.md\\.[\\w-]+(\\.lean)?\\.js$`).test(f))

for (const name of ['changelog', 'changelog_v0']) {
  test(`${name}: both chunks parse; the full one carries the markers verbatim, the lean one no body`, () => {
    const chunks = pageChunks(name)
    assert.equal(chunks.length, 2, `want a full and a lean chunk, got ${chunks}`)
    for (const chunk of chunks) {
      const file = join(dist, 'assets', chunk)
      // Parsed, not run: the chunks import the browser framework.
      const check = spawnSync(process.execPath, ['--check', file], { encoding: 'utf8' })
      assert.equal(check.status, 0, `${chunk} does not parse: ${check.stderr}`)
      if (chunk.endsWith('.lean.js')) {
        // The first visit hydrates the server-rendered body: the lean chunk
        // carries none (leanChangelogChunks).
        const code = readFileSync(file, 'utf8')
        assert.match(code, /"changelogHtmlBase64":null/, `${chunk}: the body is not dropped from the lean chunk`)
        assert.ok(code.length < 4096, `${chunk}: ${code.length} bytes, want a lean chunk without the body`)
        continue
      }
      const data = /"changelogHtmlBase64":"([A-Za-z0-9+/=]*)"/.exec(readFileSync(file, 'utf8'))
      assert.ok(data, `${chunk}: no base64 page data`)
      const html = Buffer.from(data[1], 'base64').toString('utf8')
      for (const marker of [...BUNDLER_MARKERS, TAIL]) {
        assert.ok(html.includes(marker), `${chunk}: ${JSON.stringify(marker)} is not in the page data`)
      }
    }
  })
}

test('the rendered changelog ships in the changelog page chunks only', () => {
  const carriers = []
  for (const file of walk(join(dist, 'assets'))) {
    const content = readFileSync(file, 'utf8')
    if (content.includes('"changelogHtmlBase64":"')) carriers.push(relative(dist, file))
    assert.ok(!content.includes('zq7-fold-sentinel'), `${relative(dist, file)} carries changelog text in clear`)
  }
  const full = [...pageChunks('changelog'), ...pageChunks('changelog_v0')].filter((f) => !f.endsWith('.lean.js'))
  assert.deepEqual(carriers.sort(), full.map((f) => `assets/${f}`).sort())
  assert.ok(existsSync(join(dist, 'changelog.html')))
})

test('the search index holds the changelog pages\' release headings only', async () => {
  const chunks = readdirSync(join(dist, 'assets', 'chunks')).filter((f) => f.startsWith('@localSearchIndexroot.'))
  assert.equal(chunks.length, 1, `want one local search index chunk, got ${chunks}`)
  const index = JSON.parse((await import(pathToFileURL(join(dist, 'assets', 'chunks', chunks[0])).href)).default)
  const sections = Object.entries(index.documentIds)
    .filter(([, id]) => /^\/iterion\/changelog(\/|#|$)/.test(id))
    .map(([key, id]) => ({ id, ...index.storedFields[key] }))
  const anchors = sections.map((s) => s.id).sort()
  for (const want of ['/iterion/changelog#999-2026-12-12', '/iterion/changelog#001-2020-01-01',
    '/iterion/changelog/v0#099-2026-01-01', '/iterion/changelog/v0#001-2020-01-01',
    '/iterion/changelog#x-001-y-2026-01-01', '/iterion/changelog/v0#x-001-y-2026-01-01']) {
    assert.ok(anchors.includes(want), `the search index lacks ${want}: ${anchors}`)
  }
  for (const s of sections) {
    assert.match(s.id, /^\/iterion\/changelog(\/v0)?#[0-9a-z-]+$/)
    for (const title of [s.title, ...(s.titles || [])]) assert.match(title, /^[0-9A-Za-z.() -]+$/, s.id)
  }
  for (const unwanted of ['#bug-fixes', '#fuzz', '#changelog', '#img-', 'vite']) {
    assert.deepEqual(anchors.filter((a) => a.includes(unwanted)), [], unwanted)
  }
})

// hydrate runs the built client on one served page (changelog-hydration.harness.mjs):
// what a browser shows once Vue hydrates and follows the SPA links given.
const harness = join(dirname(fileURLToPath(import.meta.url)), 'changelog-hydration.harness.mjs')
const hydrate = (urlPath, htmlFile, spa = [], options = {}) => {
  const run = spawnSync(process.execPath, [harness, dist, urlPath, htmlFile, spa.join(','), JSON.stringify(options)], { encoding: 'utf8', timeout: 120000 })
  assert.equal(run.status, 0, `harness on ${urlPath} exited ${run.status}: ${run.stderr}`)
  return JSON.parse(run.stdout.trim().split('\n').at(-1))
}
const isV0 = (s) => s.text.includes('Changelog — v0.x')
const holdsBody = (s, v0) => s.containers === 1 && s.text.includes(TAIL) && isV0(s) === v0

test('a first visit hydrates the server-rendered body, and SPA navigation renders the others', () => {
  const run = hydrate('/iterion/changelog', 'changelog.html', ['/iterion/changelog/v0', '/iterion/changelog'])
  assert.ok(run.mounted, 'the app did not mount')
  assert.deepEqual(run.problems, [])
  assert.deepEqual(run.navigations, [])
  const [first, v0, back] = run.states
  assert.ok(run.states.every((st) => st.settled), JSON.stringify(run.states.map((st) => st.label + ':' + st.settled)))
  assert.ok(holdsBody(first, false), JSON.stringify(first).slice(0, 300))
  assert.ok(holdsBody(v0, true), JSON.stringify(v0).slice(0, 300))
  assert.ok(holdsBody(back, false), JSON.stringify(back).slice(0, 300))
  assert.match(run.chunks[0], /^assets\/changelog\.md\.[\w-]+\.lean\.js$/)
})

for (const [urlPath, page, hash] of [
  ['/iterion/changelog/#features', '/iterion/changelog', '#features'],
  ['/iterion/changelog/v0/#001-2020-01-01', '/iterion/changelog/v0', '#001-2020-01-01'],
  ['/iterion/changelog/index.html#features', '/iterion/changelog', '#features'],
  ['/iterion/changelog/', '/iterion/changelog', ''],
]) {
  test(`${urlPath}, answered by the host's 404 page, renders the body in the app`, () => {
    const run = hydrate(urlPath, '404.html')
    assert.ok(run.mounted, 'the app did not mount')
    assert.deepEqual(run.problems, [])
    assert.deepEqual(run.navigations.filter((n) => n.kind === 'load'), [], 'a document load')
    const [first] = run.states
    assert.ok(first.settled, JSON.stringify(first).slice(0, 300))
    assert.equal(first.path, page)
    assert.equal(first.hash, hash)
    assert.ok(holdsBody(first, page.endsWith('/v0')), JSON.stringify(first).slice(0, 300))
    // The second load in the app imports the full chunk.
    assert.ok(run.chunks.some((c) => /\.md\.[\w-]+\.js$/.test(c) && !c.endsWith('.lean.js')), JSON.stringify(run.chunks))
  })
}

test('the canonical URL without a server-rendered body fails, and loads nothing again', () => {
  const run = hydrate('/iterion/changelog', '404.html')
  assert.deepEqual(run.navigations, [])
  assert.equal(run.chunks.filter((c) => /^assets\/changelog\.md\./.test(c)).length, 1, JSON.stringify(run.chunks))
  assert.ok(run.problems.some((p) => p.includes('no server-rendered one is mounted at /iterion/changelog')), JSON.stringify(run.problems))
})

test('a second load in the app that still carries no body fails loudly', () => {
  const run = hydrate('/iterion/changelog/#features', '404.html', [], { secondLoadLean: true })
  assert.ok(run.chunks.some((c) => c.endsWith('.lean.js?second-load')), JSON.stringify(run.chunks))
  assert.ok(run.problems.some((p) => p.includes('after a second load in the app')), JSON.stringify(run.problems))
  assert.deepEqual(run.navigations.filter((n) => n.kind === 'load'), [])
})

test('opening the menu while the in-app load is on its way renders the body', () => {
  const run = hydrate('/iterion/changelog/#features', '404.html', [], { onMount: 'menu' })
  assert.deepEqual(run.actions, ['opened the menu'])
  assert.deepEqual(run.problems, [])
  assert.ok(holdsBody(run.states[0], false), JSON.stringify(run.states[0]).slice(0, 300))
})

test('a link clicked before the in-app load starts wins', () => {
  const run = hydrate('/iterion/changelog/', '404.html', [], { onMount: '/iterion/' })
  assert.deepEqual(run.actions, ['clicked /iterion/'])
  assert.deepEqual(run.problems, [])
  assert.equal(run.states[0].path, '/iterion/')
})
