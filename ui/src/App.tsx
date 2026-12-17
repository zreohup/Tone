import { lazy, Suspense } from 'react'
import { GlassEnvProvider } from './components/controls-env'
import { isDesktopTarget } from './lib/bridge'
import { AppStoreProvider, useAppStore } from './lib/store'

const GlassToaster = lazy(() => import('./components/liquid-glass/glass-toast').then((m) => ({ default: m.GlassToaster })))

const ModalHost = lazy(() => import('./components/alert-modal').then((m) => ({ default: m.ModalHost })))
const LockScreen = lazy(() => import('./components/lock-screen').then((m) => ({ default: m.LockScreen })))
const AppShell = lazy(() => import('./components/shell').then((m) => ({ default: m.AppShell })))

const ConnectPage = lazy(() => import('./pages/auth/connect').then((m) => ({ default: m.ConnectPage })))
const LoginPage = lazy(() => import('./pages/auth/login').then((m) => ({ default: m.LoginPage })))
const BootstrapPage = lazy(() => import('./pages/auth/bootstrap').then((m) => ({ default: m.BootstrapPage })))
const PhonePage = lazy(() => import('./pages/work/phone').then((m) => ({ default: m.PhonePage })))
const CollabPage = lazy(() => import('./pages/work/collab').then((m) => ({ default: m.CollabPage })))
const UsersPage = lazy(() => import('./pages/admin/users').then((m) => ({ default: m.UsersPage })))
const DevicesPage = lazy(() => import('./pages/admin/devices').then((m) => ({ default: m.DevicesPage })))
const RoutesPage = lazy(() => import('./pages/admin/routes').then((m) => ({ default: m.RoutesPage })))
const DeptsPage = lazy(() => import('./pages/admin/depts'))
const SpeechPage = lazy(() => import('./pages/admin/speech').then((m) => ({ default: m.SpeechPage })))
const SchemasPage = lazy(() => import('./pages/admin/schemas').then((m) => ({ default: m.SchemasPage })))
const CallsPage = lazy(() => import('./pages/admin/calls').then((m) => ({ default: m.CallsPage })))
const DiagPage = lazy(() => import('./pages/admin/diag').then((m) => ({ default: m.DiagPage })))
const TenantsPage = lazy(() => import('./pages/ops/tenants').then((m) => ({ default: m.TenantsPage })))
const TrunksPage = lazy(() => import('./pages/ops/trunks').then((m) => ({ default: m.TrunksPage })))
const LicensesPage = lazy(() => import('./pages/ops/licenses').then((m) => ({ default: m.LicensesPage })))

function PageFallback() {
  return (
    <div className="flex min-h-[40vh] items-center justify-center text-xs text-slate-400">
      页面加载中...
    </div>
  )
}

function VoxRouter() {
  const { route, session, locked, topModal } = useAppStore()

  const modalSlot = topModal ? (
    <Suspense fallback={null}>
      <ModalHost />
    </Suspense>
  ) : null

  // L-Lock unmounts all business DOM while preserving root audio/WS lifecycle in provider
  if (locked && session) {
    return (
      <>
        <Suspense fallback={<PageFallback />}>
          <LockScreen />
        </Suspense>
        {modalSlot}
      </>
    )
  }

  if (!session) {
    return (
      <>
        <Suspense fallback={<PageFallback />}>
          {route === '/login' ? (
            <LoginPage />
          ) : route === '/bootstrap' ? (
            <BootstrapPage mode="bootstrap" />
          ) : (
            <ConnectPage />
          )}
        </Suspense>
        {modalSlot}
      </>
    )
  }

  if (route === '/force-password' || session.scope === 'pwd_reset_only' || session.mustChangePwd) {
    return (
      <>
        <Suspense fallback={<PageFallback />}>
          <BootstrapPage mode="force-password" />
        </Suspense>
        {modalSlot}
      </>
    )
  }

  const renderPage = () => {
    switch (route as string) {
      case '/workspace/phone':
        return isDesktopTarget() ? <PhonePage /> : <CollabPage />
      case '/workspace/collab':
        return <CollabPage />
      case '/admin/users':
        return <UsersPage />
      case '/admin/devices':
        return <DevicesPage />
      case '/admin/depts':
        return <DeptsPage />
      case '/admin/routes':
        return <RoutesPage />
      case '/admin/speech':
        return <SpeechPage />
      case '/admin/schemas':
        return <SchemasPage />
      case '/admin/calls':
        return <CallsPage />
      case '/admin/diag':
        return <DiagPage />
      case '/ops/tenants':
        return <TenantsPage />
      case '/ops/trunks':
        return <TrunksPage />
      case '/ops/licenses':
        return <LicensesPage />
      default:
        return <UsersPage />
    }
  }

  return (
    <>
      <Suspense fallback={<PageFallback />}>
        <AppShell>
          <Suspense fallback={<PageFallback />}>{renderPage()}</Suspense>
        </AppShell>
      </Suspense>
      {modalSlot}
    </>
  )
}

export function App() {
  return (
    <GlassEnvProvider>
      <AppStoreProvider>
        <VoxRouter />
        <Suspense fallback={null}>
          <GlassToaster maxVisible={1} gather={false} />
        </Suspense>
      </AppStoreProvider>
    </GlassEnvProvider>
  )
}

export default App
