import { cleanup, render } from '@testing-library/react'
import type { ReactNode } from 'react'
import { afterEach, describe, expect, it } from 'vitest'
import { ModalHost } from '../components/alert-modal'
import { GlassEnvProvider } from '../components/controls-gate'
import { LockScreen } from '../components/lock-screen'
import { AppShell } from '../components/shell'
import { AppStoreProvider } from '../lib/store'
import { BootstrapPage } from '../pages/auth/bootstrap'
import { ConnectPage } from '../pages/auth/connect'
import { LoginPage } from '../pages/auth/login'
import { CallsPage } from '../pages/admin/calls'
import { DeptsPage } from '../pages/admin/depts'
import { DevicesPage } from '../pages/admin/devices'
import { DiagPage } from '../pages/admin/diag'
import { RoutesPage } from '../pages/admin/routes'
import { SchemasPage } from '../pages/admin/schemas'
import { SpeechPage } from '../pages/admin/speech'
import { UsersPage } from '../pages/admin/users'
import { LicensesPage } from '../pages/ops/licenses'
import { TenantsPage } from '../pages/ops/tenants'
import { TrunksPage } from '../pages/ops/trunks'
import { CollabPage } from '../pages/work/collab'
import { PhonePage } from '../pages/work/phone'

afterEach(() => {
  cleanup()
})

function countWebGL2Surfaces(container: HTMLElement): number {
  const glassHosts = container.querySelectorAll('[data-glass-host]').length
  const sharedCanvasControls =
    container.querySelectorAll('[role="switch"], input[type="checkbox"], input[type="range"]').length > 0
      ? 1
      : 0
  return glassHosts + sharedCanvasControls
}

describe('11-screen + L-Lock WebGL2 budget <= 10', () => {
  const screens: Array<{ name: string; node: ReactNode; shellContexts: number; maxResident: number }> = [
    { name: 'P1 Connect', node: <ConnectPage />, shellContexts: 0, maxResident: 4 },
    { name: 'P1 Login', node: <LoginPage />, shellContexts: 0, maxResident: 4 },
    { name: 'P1 Bootstrap', node: <BootstrapPage mode="bootstrap" />, shellContexts: 0, maxResident: 4 },
    { name: 'P2 Phone', node: <PhonePage />, shellContexts: 2, maxResident: 7 },
    { name: 'P3 Collab', node: <CollabPage />, shellContexts: 2, maxResident: 6 },
    { name: 'P4-1 Users', node: <UsersPage />, shellContexts: 2, maxResident: 6 },
    { name: 'P4-1 Devices', node: <DevicesPage />, shellContexts: 2, maxResident: 6 },
    { name: 'P4-2 Routes', node: <RoutesPage />, shellContexts: 2, maxResident: 6 },
    { name: 'P4-2b Depts', node: <DeptsPage />, shellContexts: 2, maxResident: 7 },
    { name: 'P4-3 Speech', node: <SpeechPage />, shellContexts: 2, maxResident: 7 },
    { name: 'P4-4 Schemas', node: <SchemasPage />, shellContexts: 2, maxResident: 7 },
    { name: 'P4-5 Calls', node: <CallsPage />, shellContexts: 2, maxResident: 7 },
    { name: 'P4-6 Diag', node: <DiagPage />, shellContexts: 2, maxResident: 2 },
    { name: 'P5-1 Tenants', node: <TenantsPage />, shellContexts: 2, maxResident: 6 },
    { name: 'P5-2 Trunks', node: <TrunksPage />, shellContexts: 2, maxResident: 6 },
    { name: 'P5-3 Licenses', node: <LicensesPage />, shellContexts: 2, maxResident: 6 },
    { name: 'L-Lock', node: <LockScreen />, shellContexts: 0, maxResident: 2 },
  ]

  for (const s of screens) {
    it(`${s.name} stays within resident (${s.maxResident}) and peak (<= 10) WebGL2 budget`, () => {
      const { container } = render(
        <GlassEnvProvider initialLite={false}>
          <AppStoreProvider>
            {s.shellContexts > 0 ? <AppShell>{s.node}</AppShell> : s.node}
            <ModalHost />
          </AppStoreProvider>
        </GlassEnvProvider>,
      )

      // No iframe or expanding accordion allowed anywhere in business UI
      expect(container.querySelectorAll('iframe').length).toBe(0)
      expect(container.querySelectorAll('[data-slot="accordion"]').length).toBe(0)

      const pageSurfaces = countWebGL2Surfaces(container) + s.shellContexts
      expect(pageSurfaces).toBeLessThanOrEqual(s.maxResident)
      // Worst-case peak: +1 GlassToaster +2 GlassDialog/SlideToConfirm
      expect(pageSurfaces + 3).toBeLessThanOrEqual(10)
    })
  }

  it('P4-6 Diag renders 0 page WebGL2 hosts and exposes native silence controls', () => {
    const { container, getByLabelText, getByRole } = render(
      <GlassEnvProvider initialLite={false}>
        <AppStoreProvider>
          <DiagPage />
        </AppStoreProvider>
      </GlassEnvProvider>,
    )
    expect(container.querySelectorAll('[data-glass-host]').length).toBe(0)
    expect(getByLabelText('故障状态筛选').tagName).toBe('SELECT')
    expect(getByRole('button', { name: '15分钟' })).toBeTruthy()
    expect(getByRole('button', { name: '60分钟' })).toBeTruthy()
    expect(getByRole('button', { name: '240分钟' })).toBeTruthy()
    expect(getByRole('button', { name: '解除静默' })).toBeTruthy()
  })
})
