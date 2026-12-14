#!/usr/bin/env node
// Repoint the links of the committed changelog — CHANGELOG.md and the
// archived majors under docs/changelog/archive/ — to the targets
// scripts/changelog-writer.mjs writes, so the released history and a new
// release link alike:
//   - every link under this repository's former address moves to its
//     address with the same path: issues, pull requests and commits kept
//     their numbers and hashes in the move. The former address:
//     https://github.com/SocialGouv/iterion (rename-module:keep);
//   - each entry's reference tail (`, closes …, references …`) goes through
//     the writer's own normalizeReferences and renderReferences: a reference
//     to this repository renders `#12` and links here, one with no target
//     renders as text, and each issue is listed once.
// It reads and writes text only, and is idempotent. A file still holding a
// dead link once rewritten is an error, named with its lines: the script
// writes nothing then.
//
// Usage: node scripts/org-move/repoint-changelog.mjs [--check]
//   --check  writes nothing, and exits 1 if any file would change.
import { readFile, readdir, writeFile } from 'node:fs/promises'
import { dirname, join, relative } from 'node:path'
import { fileURLToPath } from 'node:url'
import { normalizeReferences, renderReferences } from '../changelog-writer.mjs'

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..', '..')

export const CONTEXT = {
  host: 'https://github.com',
  owner: 'iterion-cloud',
  repository: 'iterion',
  repoUrl: 'https://github.com/iterion-cloud/iterion',
  issue: 'issues',
  linkReferences: true,
}

const FORMER_URL = /https:\/\/github\.com\/socialgouv\/iterion(?=[/)#])/gi // rename-module:keep

// A reference tail follows an entry's commit link, at the end of its line.
const COMMIT_LINK = /\/commit\/[0-9a-f]{40}\)\)/g
const TOKEN = String.raw`(?:\[[^\]\s]+\]\([^)\s]+\)|[^\s\[\](),]+)`
const TAIL = new RegExp(String.raw`^(?:, closes (${TOKEN}(?: ${TOKEN})*))?(?:, references (${TOKEN}(?: ${TOKEN})*))?$`)
const LINK = /^\[([^\]\s]+)\]\([^)\s]+\)$/
const LABEL = /^(?:([^/#\s]*)\/)?([^/#\s]*?)#([^\s#/]+)$/

// Dead link forms: an issue or pull link under one path segment (the
// parser's owner-less reference), and any link under a retired owner.
const DEAD = /\]\(https:\/\/github\.com\/(?:[^/)\s]+\/(?:issues|pull)\/|socialgouv\/)/i

function referencesOf(group, action) {
  if (!group) return []
  return group.split(' ').map(token => {
    const label = token.match(LINK)?.[1] ?? token
    const m = label.match(LABEL)
    if (!m) throw new Error(`unparsable reference ${JSON.stringify(token)}`)
    return { action, owner: m[1] || null, repository: m[2] || null, issue: m[3], prefix: '#' }
  })
}

function repointLine(line) {
  const ends = [...line.matchAll(COMMIT_LINK)]
  if (ends.length === 0) return line
  const cut = ends[ends.length - 1].index + ends[ends.length - 1][0].length
  const tail = line.slice(cut)
  if (!tail) return line
  const m = tail.match(TAIL)
  if (!m) return line
  const references = [...referencesOf(m[1], 'closes'), ...referencesOf(m[2], null)]
  return line.slice(0, cut) + renderReferences(CONTEXT, normalizeReferences(references, CONTEXT))
}

// repoint returns the text with its links repointed, and the lines (1-based)
// that still hold a dead link.
export function repoint(text) {
  const lines = text.replace(FORMER_URL, CONTEXT.repoUrl).split('\n').map(repointLine)
  const dead = lines.flatMap((line, i) => (DEAD.test(line) ? [i + 1] : []))
  return { text: lines.join('\n'), dead }
}

export async function changelogFiles(root = ROOT) {
  const archive = join(root, 'docs', 'changelog', 'archive')
  const archived = (await readdir(archive)).filter(f => /^v\d+\.md$/.test(f)).sort()
  return [join(root, 'CHANGELOG.md'), ...archived.map(f => join(archive, f))]
}

async function main() {
  const check = process.argv.includes('--check')
  const extra = process.argv.slice(2).filter(a => a !== '--check')
  if (extra.length) {
    console.error('usage: node scripts/org-move/repoint-changelog.mjs [--check]')
    process.exit(2)
  }
  const pending = []
  let failed = false
  for (const file of await changelogFiles()) {
    const before = await readFile(file, 'utf8')
    const { text, dead } = repoint(before)
    const name = relative(ROOT, file)
    if (dead.length) {
      console.error(`${name}: a dead link remains on line(s) ${dead.join(', ')}`)
      failed = true
    }
    if (text !== before) pending.push({ file, name, text })
  }
  if (failed) process.exit(1)
  if (check) {
    for (const { name } of pending) console.error(`${name}: links to repoint`)
    process.exit(pending.length ? 1 : 0)
  }
  for (const { file, name, text } of pending) {
    await writeFile(file, text)
    console.log(`repointed ${name}`)
  }
  if (!pending.length) console.log('nothing to repoint')
}

if (process.argv[1] === fileURLToPath(import.meta.url)) await main()
