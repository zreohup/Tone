import { AlertModalSlot } from './components/alert-modal'
import { GlassEnvProvider } from './components/controls-gate'
import { GlassToaster } from './components/liquid-glass/glass-toast'
import { LockScreen } from './components/lock-screen'
import { AppShell } from './components/shell'
import { isDesktopTarget } from './lib/bridge'
import { useVoxStore, VoxStoreProvider } from './lib/store'
import { BootstrapPage } from './pages/auth/bootstrap'
import { ConnectPage } from './pages/auth/connect'
import { LoginPage } from './pages/auth/login'
import { CallsPage } from './pages/admin/calls'
import { DevicesPage } from './pages/admin/devices'
import { RoutesPage } from './pages/admin/routes'
import { SchemasPage } from './pages/admin/schemas'
import { SpeechPage } from './pages/admin/speech'
import { UsersPage } from './pages/admin/users'
import { LicensesPage } from './pages/ops/licenses'
import { TenantsPage } from './pages/ops/tenants'
import { TrunksPage } from './pages/ops/trunks'
import { CollabPage } from './pages/work/collab'
import { PhonePage } from './pages/work/phone'

function VoxRouter() {
  const { route, session, locked } = useVoxStore()

  // L-Lock unmounts all business DOM while preserving root audio/WS lifecycle in provider
  if (locked && session) {
    return <LockScreen />
  }

  if (!session) {
    if (route === '/login') return <LoginPage />
    if (route === '/bootstrap') return <BootstrapPage mode="bootstrap" />
    return <ConnectPage />
  }

  if (route === '/force-password' || session.scope === 'pwd_reset_only' || session.mustChangePwd) {
    return <BootstrapPage mode="force-password" />
  }

  const renderPage = () => {
    switch (route) {
      case '/workspace/phone':
        return isDesktopTarget() ? <PhonePage /> : <CollabPage />
      case '/workspace/collab':
        return <CollabPage />
      case '/admin/users':
        return <UsersPage />
      case '/admin/devices':
        return <DevicesPage />
      case '/admin/routes':
        return <RoutesPage />
      case '/admin/speech':
        return <SpeechPage />
      case '/admin/schemas':
        return <SchemasPage />
      case '/admin/calls':
        return <CallsPage />
      case '/ops/tenants':
        return !isDesktopTarget() ? <TenantsPage /> : <UsersPage />
      case '/ops/trunks':
        return !isDesktopTarget() ? <TrunksPage /> : <UsersPage />
      case '/ops/licenses':
        return !isDesktopTarget() ? <LicensesPage /> : <UsersPage />
      default:
        return <UsersPage />
    }
  }

  return (
    <AppShell>
      {renderPage()}
      <AlertModalSlot />
    </AppShell>
  )
}

export function App() {
  return (
    <GlassEnvProvider>
      <VoxStoreProvider>
        <VoxRouter />
        <GlassToaster maxVisible={1} gather={false} />
      </VoxStoreProvider>
    </GlassEnvProvider>
  )
}

export default App
