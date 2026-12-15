// @vitest-environment node
import { describe, expect, it } from 'vitest'
import viteConfig from '../../vite.config'
import { supported } from '../dsbot-bridge/empty-map'
import { StaticAvatar } from '../dsbot-bridge/static-avatar'
import { WidgetView } from '../dsbot-bridge/widget-card'
import { getWailsBridge, parseApiErrorPayload, signInSession } from '../lib/bridge'

describe('dsbot-bridge & vite resolveId intercepts', () => {
  it('short-circuits maplibre-gl and avatar WebGL sources', () => {
    expect(supported()).toBe(false)
    expect(typeof StaticAvatar).toBe('function')
    expect(typeof WidgetView).toBe('function')
  })

  it('registers enforce:pre resolveId bridge plugin and disables sourcemaps', () => {
    expect(viteConfig.build?.sourcemap).toBe(false)
    expect(viteConfig.resolve?.dedupe).toEqual(['react', 'react-dom'])
    const plugins = (viteConfig.plugins ?? []).flat() as Array<{
      name?: string
      enforce?: string
      resolveId?: (id: string) => unknown
    }>
    const bridge = plugins.find((p) => p?.name === 'vox-target-and-dsbot-bridge')
    expect(bridge).toBeTruthy()
    expect(bridge?.enforce).toBe('pre')

    expect(String(bridge?.resolveId?.('maplibre-gl'))).toContain('empty-map.ts')
    expect(String(bridge?.resolveId?.('ds-bot/ds-bot/src/client/avatar/live.js'))).toContain('static-avatar.tsx')
    expect(String(bridge?.resolveId?.('ds-bot/ds-bot/src/client/avatar/engine.js'))).toContain('static-avatar.tsx')
    expect(String(bridge?.resolveId?.('ds-bot/ds-bot/src/client/widget-cell.js'))).toContain('widget-card.tsx')
    expect(String(bridge?.resolveId?.('ds-bot/ds-bot/src/client/api.js'))).toContain('api.ts')
    expect(String(bridge?.resolveId?.('ds-bot/ds-bot/src/client/dsh-primitives.js'))).toContain('primitives.tsx')
    expect(String(bridge?.resolveId?.('ds-bot/ds-bot/src/client/ui/controls.js'))).toContain('primitives.tsx')
  })

  it('prefers window.go.main.Bridge, parses nested error envelopes, and sends snake_case SignIn', async () => {
    const parsedNested = parseApiErrorPayload(
      JSON.stringify({ error: { code: 'seat_limit_reached', message: 'concurrent seat limit reached' } }),
      429,
    )
    expect(parsedNested.code).toBe('seat_limit_reached')
    expect(parsedNested.message).toBe('concurrent seat limit reached')

    const parsedFlat = parseApiErrorPayload(JSON.stringify({ code: 'forbidden', message: 'denied' }), 403)
    expect(parsedFlat.code).toBe('forbidden')
    expect(parsedFlat.message).toBe('denied')

    let capturedReq: unknown = null
    const mainBridge = {
      DiscoverAndMeta: async () => ({}),
      SignIn: async (req: unknown) => {
        capturedReq = req
        return {
          authenticated: true,
          user: { id: 'u1', tenant_id: 'local', role: 'agent', login: 'a01', display_name: '专席甲' },
          device_id: 'd1',
          device_kind: 'physical',
          seat_state: 'active_ready',
        }
      },
      CallAPI: async () => ({ status: 200, body: '{}' }),
      FetchAudioChunk: async () => new Uint8Array(),
      StashLockDraft: async () => {},
      PopLockDraft: async () => '',
      PopEmergencyTop: async () => {},
    }
    const g = globalThis as unknown as { window?: { go?: Record<string, unknown> } }
    const prevWindow = g.window
    g.window = {
      go: {
        main: { Bridge: mainBridge },
        voxapp: { Bridge: { ...mainBridge, SignIn: async () => { throw new Error('should not hit voxapp') } } },
      },
    }
    try {
      expect(getWailsBridge()).toBe(mainBridge)
      const session = await signInSession({
        tenantCode: 'HD01',
        login: 'a01',
        password: 'pw',
        totpCode: '123456',
        unlockPin: '9988',
        endpoint: 'https://vox.local:8080',
      })
      expect(session.userId).toBe('u1')
      expect(session.seatState).toBe('active_ready')
      expect(capturedReq).toEqual({
        tenant_code: 'HD01',
        login: 'a01',
        password_or_sso_code: 'pw',
        totp_code: '123456',
        shift_pin_optional: '9988',
        endpoint: 'https://vox.local:8080',
      })
    } finally {
      g.window = prevWindow
    }
  })
})
