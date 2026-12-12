// Validate every ```mermaid block in the docs parses cleanly.
//
// VitePress renders mermaid on the client, so a diagram with broken syntax
// (a common LLM failure mode — missing quotes, stray punctuation) builds fine
// and only fails in the reader's browser. This runs mermaid's own parser
// headlessly (jsdom provides the DOM mermaid's DOMPurify needs) so a broken
// diagram fails the build instead. Wired as the `build` prebuild step.
import { readFileSync, readdirSync, statSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { dirname, join, relative, sep } from 'node:path'
import { invokedDirectly } from './invoked-directly.mjs'

const docsRoot = join(dirname(fileURLToPath(import.meta.url)), '..')

// skipDir reports the directories under docsRoot whose markdown never renders
// as a site page: dependencies, build output, the scripts, and the archived
// changelogs (commit text rendered by changelog-inert.mjs, where a mermaid
// fence is code, never a diagram).
export function skipDir(root, path) {
  const rel = relative(root, path).split(sep).join('/')
  return /(^|\/)(node_modules|scripts)$/.test(rel) || /^\.vitepress\/(dist|cache)$/.test(rel) ||
    rel === 'changelog/archive'
}

// markdownFiles lists the .md files under root the check reads, sorted.
export function markdownFiles(root) {
  const files = []
  ;(function walk(d) {
    for (const e of readdirSync(d)) {
      const p = join(d, e)
      if (statSync(p).isDirectory()) {
        if (!skipDir(root, p)) walk(p)
      } else if (p.endsWith('.md')) {
        files.push(p)
      }
    }
  })(root)
  return files.sort()
}

async function main() {
  const { JSDOM } = await import('jsdom')
  const dom = new JSDOM('<!DOCTYPE html><body></body>', { pretendToBeVisual: true })
  globalThis.window = dom.window
  globalThis.document = dom.window.document
  globalThis.Element = dom.window.Element
  globalThis.SVGElement = dom.window.SVGElement
  const { default: mermaid } = await import('mermaid')

  const fence = /```mermaid\n([\s\S]*?)```/g
  let total = 0
  const broken = []
  for (const f of markdownFiles(docsRoot)) {
    const src = readFileSync(f, 'utf8')
    let m
    let idx = 0
    while ((m = fence.exec(src))) {
      idx++
      total++
      const line = src.slice(0, m.index).split('\n').length
      const rel = f.slice(docsRoot.length + 1)
      try {
        await mermaid.parse(m[1])
      } catch (e) {
        broken.push({ rel, line, idx, msg: String(e?.message || e) })
      }
    }
  }

  for (const b of broken) {
    console.error(`\n❌ ${b.rel}:${b.line} (mermaid #${b.idx})`)
    console.error('   ' + b.msg.split('\n').slice(0, 4).join('\n   '))
  }
  console.log(
    `\nmermaid: ${total} diagram(s) checked, ${broken.length} broken${broken.length ? '' : ' ✓'}`,
  )
  process.exit(broken.length ? 1 : 0)
}

if (invokedDirectly(import.meta.url)) await main()
