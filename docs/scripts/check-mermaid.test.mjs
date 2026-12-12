import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import { mkdirSync, mkdtempSync, symlinkSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join, relative } from 'node:path'
import test from 'node:test'
import { fileURLToPath, pathToFileURL } from 'node:url'
import { markdownFiles } from './check-mermaid.mjs'

const here = dirname(fileURLToPath(import.meta.url))
const node = (script) => spawnSync(process.execPath, [script], { encoding: 'utf8', timeout: 120000 })

// The walk check-mermaid.mjs reads, on a scratch tree: the archived
// changelogs are commit text whose mermaid fences never render, so they stay
// out; every page the site builds stays in.
test('the mermaid check reads the site pages and skips the changelog archive', () => {
  const root = mkdtempSync(join(tmpdir(), 'check-mermaid-'))
  const pages = ['index.md', 'guide/a.md', 'changelog/v0.md', 'changelog.md', 'archive/b.md', 'changelog/archives/c.md']
  const skipped = ['changelog/archive/v0.md', 'node_modules/x/README.md', 'scripts/notes.md', '.vitepress/dist/d.md', '.vitepress/cache/e.md']
  for (const rel of [...pages, ...skipped]) {
    mkdirSync(dirname(join(root, rel)), { recursive: true })
    writeFileSync(join(root, rel), '```mermaid\ngraph TD\n  A -->\n```\n')
  }
  assert.deepEqual(markdownFiles(root).map((f) => relative(root, f)), [...pages].sort())
})

// The gates run their main() only when node runs them, symlinked path
// included (invoked-directly.mjs); an importer, their tests among them, runs
// nothing.
test('invokedDirectly holds for the script node runs, through a symlink too, and not for an import', () => {
  const dir = mkdtempSync(join(tmpdir(), 'invoked-directly-'))
  const helper = pathToFileURL(join(here, 'invoked-directly.mjs')).href
  writeFileSync(join(dir, 'probe.mjs'), `import { invokedDirectly } from ${JSON.stringify(helper)}\nconsole.log(JSON.stringify(invokedDirectly(import.meta.url)))\n`)
  writeFileSync(join(dir, 'importer.mjs'), `import './probe.mjs'\n`)
  symlinkSync(join(dir, 'probe.mjs'), join(dir, 'link.mjs'))
  for (const [script, want] of [['probe.mjs', 'true'], ['link.mjs', 'true'], ['importer.mjs', 'false']]) {
    const run = node(join(dir, script))
    assert.equal(run.status, 0, run.stderr)
    assert.equal(run.stdout.trim(), want, script)
  }
})

test('check-mermaid run through a symlinked path checks the docs', () => {
  const link = join(mkdtempSync(join(tmpdir(), 'check-mermaid-link-')), 'check-mermaid.mjs')
  symlinkSync(join(here, 'check-mermaid.mjs'), link)
  const run = node(link)
  assert.equal(run.status, 0, run.stderr)
  assert.match(run.stdout, /mermaid: [1-9][0-9]* diagram\(s\) checked, 0 broken/)
})
