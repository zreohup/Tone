// @vitest-environment node
import { describe, expect, it } from 'vitest'
import viteConfig from '../../vite.config'
import { supported } from '../dsbot-bridge/empty-map'
import { StaticAvatar } from '../dsbot-bridge/static-avatar'
import { WidgetView } from '../dsbot-bridge/widget-card'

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
})
