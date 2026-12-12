import DefaultTheme from 'vitepress/theme'
import type { PageData, Router, Theme } from 'vitepress'
import { h } from 'vue'
import { useData, useRouter, withBase } from 'vitepress'
import './style.css'
import { installMermaidZoom } from './mermaidZoom'
import NotFound from './NotFound.vue'
import GitHubStar from './GitHubStar.vue'

// The changelog pages carry their body as base64 page data (config.ts
// transformPageData, rendered by changelog-inert.mjs): decoded as UTF-8 and
// mounted with v-html, which Vue never compiles, inside the doc column so
// `.vp-doc` styles it and the outline reads its headings.
let decoded: { base64: string; html: string } | null = null
const decodeBase64Utf8 = (base64: string) => {
  if (decoded?.base64 !== base64) {
    const html = new TextDecoder('utf-8', { fatal: true }).decode(Uint8Array.from(atob(base64), (c) => c.charCodeAt(0)))
    decoded = { base64, html }
  }
  return decoded.html
}

// The lean chunk a first visit hydrates with carries the body as null
// (leanChangelogChunks in changelog-inert.mjs): the server-rendered
// container holds it, and is read once for that page.
//
// A first visit can also hydrate an HTML page that is not this page's
// server render: the host answers `/changelog/` or `/changelog/index.html`
// with its 404 page, which the router still resolves to the changelog page.
// The router then loads the page again, once, in the app: past the first
// load it imports the page's full chunk, which carries the body. A document
// load is no answer here: the router has already rewritten the address bar
// to the canonical URL and its fragment, so `location.replace` to it is a
// same-document fragment navigation that loads nothing, and a host that
// redirects `/changelog` to `/changelog/` would bounce it forever. A page
// whose second load still carries no body is an error, as is a missing body
// on the canonical URL itself. Until the second load lands, a re-render of
// the same page data renders nothing, and the load is dropped when the
// address has changed in the meantime: the reader navigated elsewhere. The
// URL the document was served at is read when this module loads, before the
// router starts.
let hydrated: { relativePath: string; html: string } | null = null
const reloadedInApp = new Map<string, PageData>()
const servedPath = typeof location === 'undefined' ? null : location.pathname
const canonicalPath = (page: PageData) => withBase(`/${page.relativePath.replace(/(?:(^|\/)index)?\.md$/, '$1')}`)
const serverRenderedBody = (page: PageData, router: Router) => {
  if (hydrated?.relativePath !== page.relativePath) {
    const container = typeof document === 'undefined' ? null : document.querySelector('.changelog-inert')
    if (!container) {
      const canonical = canonicalPath(page)
      const scheduledFor = reloadedInApp.get(page.relativePath)
      if (scheduledFor === page) return null
      if (servedPath !== null && servedPath !== canonical && !scheduledFor) {
        reloadedInApp.set(page.relativePath, page)
        const target = `${canonical}${location.hash}`
        const from = location.href
        setTimeout(() => {
          if (location.href === from) router.go(target)
        })
        return null
      }
      throw new Error(`page ${page.relativePath}: the page data holds no changelog body and no server-rendered one is mounted at ${canonical}${reloadedInApp.has(page.relativePath) ? ', after a second load in the app' : ''}`)
    }
    hydrated = { relativePath: page.relativePath, html: container.innerHTML }
  }
  return hydrated.html
}

const changelogBody = (page: PageData & { changelogHtmlBase64?: unknown }, router: Router) => {
  const base64 = page.changelogHtmlBase64
  if (base64 === undefined) return null
  if (base64 === null) {
    const html = serverRenderedBody(page, router)
    return html === null ? null : h('div', { class: 'vp-doc changelog-inert', innerHTML: html })
  }
  if (typeof base64 !== 'string') {
    throw new Error(`page ${page.relativePath}: changelogHtmlBase64 is a ${typeof base64}, want a string`)
  }
  return h('div', { class: 'vp-doc changelog-inert', innerHTML: decodeBase64Utf8(base64) })
}

const Layout = () => {
  const { page } = useData()
  const router = useRouter()
  return page.value.isNotFound ? h(NotFound) : h(DefaultTheme.Layout, null, {
    'home-hero-actions-after': () => h(GitHubStar),
    'aside-bottom': () => h(GitHubStar),
    'doc-before': () => changelogBody(page.value, router),
  })
}

export default {
  extends: DefaultTheme,
  Layout,
  NotFound,
  setup() {
    installMermaidZoom()
  },
} satisfies Theme
