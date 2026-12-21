/// <reference types="vitest/config" />
import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'
import { VitePWA } from 'vite-plugin-pwa'
import { execSync } from 'node:child_process'
import path from 'node:path'
import { deriveVercelOriginPattern } from './src/lib/previewOriginPattern'

// __BUILD_INFO__ — 前端构建身份（About 面板展示「前端版本」）。
// release CI 传 VITE_APP_VERSION / VITE_APP_CHANNEL（与后端二进制同源）；
// 本地构建回退到 git commit + 构建时刻，保证 DEV 构建也能展示具体版本。
function buildInfo() {
  const version = process.env.VITE_APP_VERSION || 'dev'
  const channel = process.env.VITE_APP_CHANNEL || ''
  let commit = 'unknown'
  try {
    commit = execSync('git rev-parse --short HEAD', { stdio: ['ignore', 'pipe', 'ignore'] })
      .toString()
      .trim()
      .slice(0, 12)
  } catch {
    // git unavailable (e.g. tarball build) — keep 'unknown'
  }
  return JSON.stringify({
    version,
    channel,
    commit,
    buildTime: new Date().toISOString(),
  })
}

// https://vite.dev/config/
export default defineConfig(({ mode }) => {
  const previewEnabled = process.env.VERCEL_ENV === 'preview' || process.env.XBOT_WEB_PREVIEW === '1'
  const base = process.env.XBOT_WEB_BASE_PATH || '/'
  if (!/^\/(?:[a-zA-Z0-9_-]+\/)*$/.test(base)) {
    throw new Error('XBOT_WEB_BASE_PATH must be an absolute path ending in /')
  }
  // dev 构建（--mode development）禁用 PWA：SW 会缓存 debug 产物导致
  // 拿旧代码，且未压缩的 ts.worker 超 workbox 大小限制。debug 场景下
  // 前端应走网络，SW 反而干扰。
  //
  // `XBOT_NO_PWA=1` 是**只关 PWA、不改 React 语义**的开关：用于
  // `vite build --minify false` 产出「函数名可读」的性能剖析构建 —— 必须保持
  // production 的 React（dev 模式的双重渲染/警告会污染 profile 数据）。
  const isDev = mode === 'development' || process.env.XBOT_NO_PWA === '1' || base !== '/' || previewEnabled
  const plugins = [
    react(),
    tailwindcss(),
  ]
  if (!isDev) {
    plugins.push(VitePWA({
      registerType: 'autoUpdate',
      injectRegister: false,
      // SW 文件名带版本：sw.js 曾被 server 无 Cache-Control地下发，浏览器
      // heuristic 缓存了旧 SW（24h fresh）→ 更新检查永不回源 → 新 SW 永不
      // 安装 → 用户永远跑旧 bundle。换 URL 绕开污染缓存（server 现已 no-store）。
      filename: 'sw2.js',
      includeAssets: ['favicon-48.png', 'icons.svg', 'apple-touch-icon.png', 'pwa-192.png', 'pwa-512.png'],
      manifest: {
        name: 'xbot',
        short_name: 'xbot',
        description: 'AI 智能对话助手',
        start_url: '/',
        scope: '/',
        display: 'standalone',
        background_color: '#1e1e1e',
        theme_color: '#1e1e1e',
        orientation: 'any',
        icons: [
          { src: '/pwa-192.png', sizes: '192x192', type: 'image/png' },
          { src: '/pwa-512.png', sizes: '512x512', type: 'image/png' },
          { src: '/pwa-512.png', sizes: '512x512', type: 'image/png', purpose: 'maskable' },
          { src: '/favicon.svg', sizes: 'any', type: 'image/svg+xml' },
        ],
      },
      workbox: {
        // 不 precache HTML —— SW 缓存旧 index.html 会导致版本倒退
        // （旧 HTML 引用旧 JS hash，SW 拦截导航返回旧 HTML → 加载旧 JS）。
        // HTML 始终走网络（NetworkFirst），JS/CSS/assets 走 precache。
        globPatterns: ['**/*.{js,css,svg,png,ico,woff2}'],
        // Exclude heavy lazy chunks (Monaco ~4MB, language workers ~9MB, Cytoscape,
        // Mermaid diagram chunks) from eager SW precache — they load on demand and
        // are cached via runtimeCaching below, shrinking SW install from ~23MB to <3MB.
        globIgnores: [
          '**/index.html',
          '**/vendor-monaco*',
          '**/vendor-xterm*',
          '**/*.worker-*.js',
          '**/*worker*.js',
          '**/cytoscape*',
          '**/*Diagram-*.js',
        ],
        // WebPush handler (push / notificationclick) — plain script, imported
        // by the generated Workbox SW.
        importScripts: ['/push-sw.js'],
        // 禁用 Workbox 的 NavigationRoute（createHandlerBoundToURL）——
        // 它用 precache 的 index.html 拦截导航请求，导致版本倒退。
        // 导航请求由 runtimeCaching 的 NetworkFirst 处理。
        navigateFallback: null,
        // Auto-activate new SW without waiting for page message — breaks the
        // chicken-and-egg cycle where old SW caches old HTML that can't send
        // SKIP_WAITING. clientsClaim takes control of existing tabs immediately.
        skipWaiting: true,
        clientsClaim: true,
        // Cap precached single files at 2MB (lazy heavy assets use runtime CacheFirst)
        maximumFileSizeToCacheInBytes: 2 * 1024 * 1024,
        runtimeCaching: [
          // Lazy heavy JS/CSS chunks (Monaco, workers, Mermaid diagrams): CacheFirst on demand
          {
            urlPattern: ({ url }) => /\/assets\/(vendor-monaco|vendor-xterm|.*worker|cytoscape|.*Diagram)/.test(url.pathname),
            handler: 'CacheFirst',
            options: {
              cacheName: 'lazy-heavy-assets',
              expiration: { maxEntries: 40, maxAgeSeconds: 30 * 24 * 60 * 60 },
              cacheableResponse: { statuses: [0, 200] },
            },
          },
          // HTML (navigation): NetworkFirst —— 始终从服务器获取最新 index.html，
          // 网络失败时才用缓存。这防止 SW 缓存旧 HTML（引用旧 JS hash）导致
          // 版本倒退（用户报告：普通刷新后版本回退到旧 JS）。
          {
            urlPattern: ({ request }) => request.mode === 'navigate',
            handler: 'NetworkFirst',
            options: {
              cacheName: 'html-cache',
              networkTimeoutSeconds: 3,
              cacheableResponse: { statuses: [0, 200] },
            },
          },
          // API requests: network-first, fall back to cache for offline reads.
          // Exclude /api/sse — SSE is a streaming response that never
          // completes normally; caching it throws "Cache.put() network error"
          // when the connection drops (which is normal for long-lived SSE).
          // Exclude /api/files/ — file/image downloads 302-redirect to
          // signed OSS URLs: the SW's fetch follows the cross-origin redirect
          // and the page CSP (connect-src 'self' ws: wss:) blocks the OSS
          // domain → no-response → broken images (user report: "图片粘贴了
          // 看不到"). Plain <img> loads without SW interception are governed
          // by img-src (which includes the OSS domain) and work fine.
          {
            urlPattern: ({ url }) =>
              url.pathname.startsWith('/api/') &&
              !url.pathname.startsWith('/api/sse') &&
              !url.pathname.startsWith('/api/files/') &&
              // Push config/registration is time-sensitive; never let a stale
              // api-cache answer "WebPush disabled" after the server changed.
              !url.pathname.startsWith('/api/push/'),
            handler: 'NetworkFirst',
            options: {
              cacheName: 'api-cache',
              networkTimeoutSeconds: 5,
              expiration: { maxEntries: 100, maxAgeSeconds: 300 },
              cacheableResponse: { statuses: [0, 200] },
            },
          },
          // Static assets (fonts, images): cache-first, long TTL.
          // MUST exclude /api/: <img src="/api/files/download?..."> has
          // request.destination === 'image' and would otherwise be swallowed
          // by this CacheFirst route — its 302-to-CDN fetch then fails inside
          // the SW (cross-origin CSP) and the image dies with
          // "workbox no-response" (user report: 图片全部加载失败).
          {
            urlPattern: ({ request, url }) =>
              (request.destination === 'font' ||
                request.destination === 'image' ||
                request.destination === 'style') &&
              !url.pathname.startsWith('/api/'),
            handler: 'CacheFirst',
            options: {
              cacheName: 'static-assets',
              expiration: { maxEntries: 60, maxAgeSeconds: 30 * 24 * 60 * 60 },
              cacheableResponse: { statuses: [0, 200] },
            },
          },
        ],
      },
      devOptions: {
        enabled: false,
      },
    }))
  }

  return {
    base,
    plugins,
    resolve: {
      alias: {
        '@': path.resolve(__dirname, './src'),
      },
    },
  test: {
    environment: 'jsdom',
    globals: true,
    include: ['src/**/*.{test,spec}.{ts,tsx}'],
    setupFiles: ['src/test-setup.ts'],
  },
  server: {
    host: '0.0.0.0',
    port: 5173,
    proxy: {
      '/api': {
        target: process.env.E2E_BACKEND_URL || 'http://127.0.0.1:8082',
        changeOrigin: true,
        secure: true,
      },
      '/ws': {
        target: (process.env.E2E_BACKEND_URL || 'http://127.0.0.1:8082').replace(/^http/, 'ws'),
        ws: true,
        changeOrigin: true,
        secure: true,
      },
    },
  },
  build: {
    // Chunk size warning limit: Monaco is a large single chunk (its
    // language workers are code-split, but the core + bundled language
    // contributions land together in vendor-monaco). It loads lazily behind
    // the FilePanel, so the raised limit is acceptable for that chunk.
    chunkSizeWarningLimit: 5000,
    modulePreload: {
      // Keep lazy-panel vendor chunks (monaco ~4.2MB, xterm ~340KB) OUT of
      // the entry HTML's <link rel="modulepreload"> chain. These chunks load
      // on demand (FilePanel / TerminalPanel / BackgroundPanel are lazy) —
      // preloading them on the entry page wastes ~5MB of first-load
      // bandwidth for panels the user may never open. The bundler hoists
      // lazy-chunk deps into the entry preload chain; filtering here is
      // purely a preload-hint removal (dynamic import() still fetches them
      // on demand — zero functional change).
      resolveDependencies(_filename: string, deps: string[]) {
        // Vite passes paths prefixed with "assets/" (e.g. "assets/vendor-monaco-xxx.js"),
        // so match both bare and directory-prefixed chunk paths.
        return deps.filter(
          (dep) =>
            !/(^|\/)vendor-monaco/.test(dep) &&
            !/(^|\/)vendor-xterm/.test(dep) &&
            !/(^|\/)vendor-tiptap/.test(dep),
        )
      },
    },
    rollupOptions: {
      output: {
        manualChunks(id) {
          if (id.includes('node_modules')) {
            if (id.includes('/react-dom/') || id.includes('/react/')) return 'vendor-react'
            if (id.includes('/monaco-editor/')) return 'vendor-monaco'
            if (id.includes('/react-markdown/') || id.includes('/remark-gfm/')) return 'vendor-markdown'
            if (id.includes('/highlight.js/')) return 'vendor-highlight'
            if (id.includes('/katex/')) return 'vendor-katex'
            // Split medium-sized libraries into their own chunks to reduce
            // the main entry chunk (was 4.4MB). These are loaded on demand
            // or are only needed for specific features.
            if (id.includes('/framer-motion/')) return 'vendor-framer-motion'
            if (id.includes('/dockview/')) return 'vendor-dockview'
            if (id.includes('/@tiptap/') || id.includes('/tiptap-markdown/')) return 'vendor-tiptap'
            if (id.includes('/i18next/') || id.includes('/react-i18next/')) return 'vendor-i18n'
            if (id.includes('/xterm/')) return 'vendor-xterm'
            if (id.includes('/sucrase/')) return 'vendor-sucrase'
          }
        },
      },
    },
  },
  // __BUILD_INFO__ — 前端构建身份（About 面板「前端版本」）。release CI 传
  // VITE_APP_VERSION/VITE_APP_CHANNEL（与后端二进制同源）；本地构建回退到
  // git commit + 构建时刻，保证 DEV 构建也能展示具体版本。
  define: {
    __BUILD_INFO__: buildInfo(),
    __PWA_ENABLED__: !isDev,
    __PREVIEW_ENABLED__: previewEnabled,
    // Project-wide `web.preview_origins` wildcard the preview gate suggests,
    // derived from Vercel's system env (deployment host + branch alias); '' when
    // unavailable, and the gate then suggests the exact page origin.
    __PREVIEW_ORIGIN_PATTERN__: JSON.stringify(previewEnabled
      ? deriveVercelOriginPattern(process.env.VERCEL_URL, process.env.VERCEL_BRANCH_URL)
      : ''),
  },
  }
})
