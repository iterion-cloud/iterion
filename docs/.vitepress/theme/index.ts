import DefaultTheme from 'vitepress/theme'
import type { PageData, Theme } from 'vitepress'
import { h } from 'vue'
import { useData } from 'vitepress'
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

const changelogBody = (page: PageData & { changelogHtmlBase64?: unknown }) => {
  const base64 = page.changelogHtmlBase64
  if (base64 === undefined) return null
  if (typeof base64 !== 'string') {
    throw new Error(`page ${page.relativePath}: changelogHtmlBase64 is a ${typeof base64}, want a string`)
  }
  return h('div', { class: 'vp-doc changelog-inert', innerHTML: decodeBase64Utf8(base64) })
}

const Layout = () => {
  const { page } = useData()
  return page.value.isNotFound ? h(NotFound) : h(DefaultTheme.Layout, null, {
    'home-hero-actions-after': () => h(GitHubStar),
    'aside-bottom': () => h(GitHubStar),
    'doc-before': () => changelogBody(page.value),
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
