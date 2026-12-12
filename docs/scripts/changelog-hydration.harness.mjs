// Runs the BUILT client of a VitePress dist against one server-rendered page,
// without a browser: jsdom holds the page, Node imports the built app, theme
// and page chunks (`/iterion/…` resolves into dist), Vue hydrates, then the
// harness follows SPA links. changelog-inert.build.test.mjs spawns it, one
// process per scenario: the built modules and the DOM globals are
// process-wide.
//
// Usage: node changelog-hydration.harness.mjs <dist> <url path> <html file> [spa path,…] [options JSON]
// Prints one JSON line: { mounted, states, problems, navigations, chunks, actions }.
// Options:
//   secondLoadLean: the second import of a changelog page chunk gets the
//     lean chunk again, as a fresh module: a router that reloads the lean
//     chunk where VitePress 1.6 loads the full one.
//   onMount: 'menu' opens the mobile sidebar menu, a path clicks a link to
//     it, as soon as the app has mounted its doc.
// A navigation is { kind: 'load' | 'fragment-only', url }: a target that
// differs from the current URL by its fragment alone loads no document.
import { registerHooks } from 'node:module'
import { readFileSync, readdirSync } from 'node:fs'
import { join } from 'node:path'
import { pathToFileURL } from 'node:url'
import { JSDOM } from 'jsdom'

const BASE = '/iterion/'
const [dist, urlPath, htmlFile, spa = '', optionsJson = '{}'] = process.argv.slice(2)
if (!dist || !urlPath || !htmlFile) throw new Error('usage: changelog-hydration.harness.mjs <dist> <url path> <html file> [spa path,…] [options JSON]')
const options = JSON.parse(optionsJson)

const chunks = []
const CHANGELOG_CHUNK = /^assets\/changelog(?:_v[0-9]+)?\.md\.[\w-]+(?:\.lean)?\.js$/
let changelogImports = 0
registerHooks({
  resolve(specifier, context, next) {
    if (!specifier.startsWith(BASE)) return next(specifier, context)
    let rel = specifier.slice(BASE.length)
    let query = ''
    if (CHANGELOG_CHUNK.test(rel) && ++changelogImports === 2 && options.secondLoadLean) {
      rel = rel.replace(/(?:\.lean)?\.js$/, '.lean.js')
      query = '?second-load'
    }
    chunks.push(rel + query)
    return { url: pathToFileURL(join(dist, rel)).href + query, shortCircuit: true }
  },
})

const dom = new JSDOM(readFileSync(join(dist, htmlFile), 'utf8'), {
  url: `http://localhost${urlPath}`,
  runScripts: 'outside-only',
  pretendToBeVisual: true,
})
const { window } = dom

// A full page load is out of jsdom's reach: the harness records the URL a
// script asks for and stops there, telling a document load from a
// same-document fragment navigation as a browser does.
const navigations = []
const locationImpl = window.location[Object.getOwnPropertySymbols(window.location).find((s) => s.description === 'impl')]
if (!locationImpl) throw new Error('jsdom exposes no Location implementation to record navigations on')
const recordNavigation = (url) => {
  const target = new URL(url, window.location.href)
  const current = new URL(window.location.href)
  const sameDocument = target.hash !== '' && `${target.origin}${target.pathname}${target.search}` === `${current.origin}${current.pathname}${current.search}`
  navigations.push({ kind: sameDocument ? 'fragment-only' : 'load', url: target.href })
}
locationImpl.replace = recordNavigation
locationImpl.assign = recordNavigation

// What the theme touches and jsdom lacks.
const inert = class { observe() {} unobserve() {} disconnect() {} takeRecords() { return [] } }
window.matchMedia = (media) => ({ matches: false, media, onchange: null, addEventListener() {}, removeEventListener() {}, addListener() {}, removeListener() {}, dispatchEvent() { return false } })
window.IntersectionObserver = inert
window.ResizeObserver = inert
window.scrollTo = () => {}
window.HTMLElement.prototype.scrollIntoView = () => {}

// The page's inline scripts (hash map, site data, theme probes).
for (const script of window.document.querySelectorAll('script:not([src])')) window.eval(script.textContent)

// The built client reads browser globals off globalThis.
const own = ['window', 'document', 'location', 'history', 'navigator', 'localStorage', 'sessionStorage', 'getComputedStyle',
  'requestAnimationFrame', 'cancelAnimationFrame', 'matchMedia', 'IntersectionObserver', 'ResizeObserver', 'MutationObserver',
  'scrollTo', 'CSS', '__VP_HASH_MAP__', '__VP_SITE_DATA__']
for (const key of Object.getOwnPropertyNames(window)) {
  if (!own.includes(key) && key in globalThis) continue
  const descriptor = Object.getOwnPropertyDescriptor(globalThis, key)
  if (descriptor && !descriptor.configurable) continue
  Object.defineProperty(globalThis, key, { value: key === 'window' ? window : window[key], configurable: true, writable: true })
}

const problems = []
const report = console.log
console.error = (...a) => problems.push(`console.error: ${a.map((x) => x?.stack || String(x)).join(' ').split('\n')[0]}`)
console.warn = (...a) => problems.push(`console.warn: ${a.map(String).join(' ').split('\n')[0]}`)
process.on('unhandledRejection', (e) => problems.push(`unhandledRejection: ${e?.message || e}`))
window.addEventListener('error', (e) => problems.push(`window error: ${e.message}`))

const until = async (pred, ms = 15000) => {
  const end = Date.now() + ms
  while (Date.now() < end) {
    if (pred()) return true
    await new Promise((r) => setTimeout(r, 25))
  }
  return false
}
// settle waits until the page shows a changelog body other than `previous`
// (the body before an SPA click), reports a problem or asks for a document
// load; `settled: false` in a state says it never did.
const bodyText = () => window.document.querySelector('.changelog-inert')?.textContent
const settle = (previous) => until(() => (bodyText() !== undefined && bodyText() !== previous) || problems.length > 0 ||
  navigations.some((n) => n.kind === 'load'), 5000)
const state = (label, settled) => {
  const containers = window.document.querySelectorAll('.changelog-inert')
  return { label, settled, path: window.location.pathname, hash: window.location.hash, containers: containers.length, text: containers[0]?.textContent ?? '' }
}

const actions = []
if (options.onMount) {
  let done = false
  new window.MutationObserver(() => {
    if (done || !window.document.querySelector('#app')?.__vue_app__ || !window.document.querySelector('.VPDoc')) return
    done = true
    if (options.onMount === 'menu') {
      const menu = window.document.querySelector('.VPLocalNav .menu')
      if (!menu) throw new Error('no .VPLocalNav .menu to open')
      menu.click()
      actions.push('opened the menu')
    } else {
      const a = window.document.createElement('a')
      a.href = options.onMount
      window.document.body.appendChild(a)
      a.dispatchEvent(new window.MouseEvent('click', { bubbles: true, cancelable: true, button: 0 }))
      a.remove()
      actions.push(`clicked ${options.onMount}`)
    }
  }).observe(window.document, { subtree: true, childList: true })
}

const app = readdirSync(join(dist, 'assets')).find((f) => /^app\.[\w-]+\.js$/.test(f))
if (!app) throw new Error(`no app chunk in ${dist}/assets`)
await import(pathToFileURL(join(dist, 'assets', app)).href)
const mounted = await until(() => window.document.querySelector('#app')?.__vue_app__)
const states = [state(`first load ${urlPath}`, await settle())]

for (const path of spa.split(',').filter(Boolean)) {
  const previous = bodyText()
  const a = window.document.createElement('a')
  a.href = path
  window.document.body.appendChild(a)
  a.dispatchEvent(new window.MouseEvent('click', { bubbles: true, cancelable: true, button: 0 }))
  a.remove()
  const arrived = await until(() => window.location.pathname === path)
  states.push(state(`SPA to ${path}`, arrived && await settle(previous)))
}

report(JSON.stringify({ mounted: !!mounted, states, problems, navigations, chunks: chunks.filter((c) => /\.md\./.test(c)), actions }))
process.exit(0)
