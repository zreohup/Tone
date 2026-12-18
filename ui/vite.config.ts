import path from 'node:path'
import { fileURLToPath } from 'node:url'
import tailwindcss from '@tailwindcss/vite'
import react from '@vitejs/plugin-react'
import { defineConfig, type Plugin } from 'vite'

const __dirname = path.dirname(fileURLToPath(import.meta.url))
const target = process.env.VITE_TARGET === 'web' ? 'web' : 'desktop'

function toneTargetAndBridgePlugin(): Plugin {
  const emptyRtcId = '\0tone-empty-rtc'

  const resolveBridge = (source: string): string | null => {
    const clean = source.replace(/\\/g, '/')
    if (clean === 'maplibre-gl' || clean.startsWith('maplibre-gl/')) {
      return path.resolve(__dirname, 'src/dsbot-bridge/empty-map.ts')
    }
    if (clean.endsWith('ds-bot/src/client/avatar/live.js') || clean.endsWith('ds-bot/src/client/avatar/engine.js')) {
      return path.resolve(__dirname, 'src/dsbot-bridge/static-avatar.tsx')
    }
    if (clean.endsWith('ds-bot/src/client/widget-cell.js')) {
      return path.resolve(__dirname, 'src/dsbot-bridge/widget-card.tsx')
    }
    if (clean.endsWith('ds-bot/src/client/api.js')) {
      return path.resolve(__dirname, 'src/dsbot-bridge/api.ts')
    }
    if (clean.endsWith('ds-bot/src/client/dsh-primitives.js') || clean.endsWith('ds-bot/src/client/ui/controls.js')) {
      return path.resolve(__dirname, 'src/dsbot-bridge/primitives.tsx')
    }
    return null
  }

  return {
    name: 'tone-target-and-dsbot-bridge',
    enforce: 'pre',
    resolveId(source, importer) {
      const bridgeHit = resolveBridge(source)
      if (bridgeHit) return bridgeHit

      const norm = source.replace(/\\/g, '/')
      if (target === 'web') {
        if (norm.includes('rtc/softphone') || norm.includes('rtc/offhook')) {
          return emptyRtcId
        }
      }
      if (importer && target === 'web') {
        const resolved = path.resolve(path.dirname(importer), source).replace(/\\/g, '/')
        if (resolved.endsWith('/src/rtc/softphone.ts') || resolved.endsWith('/src/rtc/offhook.ts')) {
          return emptyRtcId
        }
      }
      return null
    },
    load(id) {
      if (id === emptyRtcId) {
        return `
export const SOFTPHONE_AVAILABLE = false;
export function createSoftphoneController() {
  return {
    available: false,
    getSession: () => ({ registered: false, activeTarget: '', muted: false, held: false, gain: 72, dtmfHistory: [], incomingCall: null }),
    register: async () => ({ seatState: 'offline', expiresInSec: 0 }),
    unregister: async () => {},
    dial: async () => {},
    answerIncoming: async () => {},
    rejectIncoming: async () => {},
    hangup: async () => {},
    toggleMute: () => false,
    toggleHold: () => false,
    setGain: () => {},
    sendDtmf: () => {},
    subscribeDevices: () => () => {},
  };
}
export function claimRedlineCall() {
  return Promise.reject(new Error('desktop_client_required'));
}
export default null;
`
      }
      return null
    },
  }
}

export default defineConfig({
  define: {
    __TONE_TARGET__: JSON.stringify(target),
  },
  server: {
    proxy: {
      '/api': {
        target: process.env.TONE_DEV_API_ORIGIN || 'http://127.0.0.1:8080',
        changeOrigin: true,
        ws: true,
      },
    },
  },
  resolve: {
    dedupe: ['react', 'react-dom'],
    alias: {
      '@': path.resolve(__dirname, 'src'),
    },
  },
  build: {
    sourcemap: false,
    outDir: 'dist',
    emptyOutDir: true,
    minify: 'esbuild',
    modulePreload: false,
    rollupOptions: {
      output: {
        manualChunks(id) {
          const norm = id.replace(/\\/g, '/')
          if (norm.includes('/node_modules/react/') || norm.includes('/node_modules/react-dom/') || norm.includes('/node_modules/scheduler/')) {
            return 'vendor-react'
          }
          return undefined
        },
      },
    },
  },
  plugins: [toneTargetAndBridgePlugin(), tailwindcss(), react()],
})
