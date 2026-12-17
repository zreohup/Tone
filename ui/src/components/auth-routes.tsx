import { lazy, Suspense } from 'react'
import { isDesktopTarget } from '../lib/bridge'
import { useAppStore } from '../lib/store'

const LockScreen = lazy(() => import('./lock-screen').then((m) => ({ default: m.LockScreen })))
const AppShell = lazy(() => import('./shell').then((m) => ({ default: m.AppShell })))

const PhonePage = lazy(() => import('../pages/work/phone').then((m) => ({ default: m.PhonePage })))
const CollabPage = lazy(() => import('../pages/work/collab').then((m) => ({ default: m.CollabPage })))
const UsersPage = lazy(() => import('../pages/admin/users').then((m) => ({ default: m.UsersPage })))
const DevicesPage = lazy(() => import('../pages/admin/devices').then((m) => ({ default: m.DevicesPage })))
const RoutesPage = lazy(() => import('../pages/admin/routes').then((m) => ({ default: m.RoutesPage })))
const DeptsPage = lazy(() => import('../pages/admin/depts'))
const SpeechPage = lazy(() => import('../pages/admin/speech').then((m) => ({ default: m.SpeechPage })))
const SchemasPage = lazy(() => import('../pages/admin/schemas').then((m) => ({ default: m.SchemasPage })))
const CallsPage = lazy(() => import('../pages/admin/calls').then((m) => ({ default: m.CallsPage })))
const DiagPage = lazy(() => import('../pages/admin/diag').then((m) => ({ default: m.DiagPage })))
const TenantsPage = lazy(() => import('../pages/ops/tenants').then((m) => ({ default: m.TenantsPage })))
const TrunksPage = lazy(() => import('../pages/ops/trunks').then((m) => ({ default: m.TrunksPage })))
const LicensesPage = lazy(() => import('../pages/ops/licenses').then((m) => ({ default: m.LicensesPage })))

function PageFallback() {
  return (
    <div className="flex min-h-[40vh] items-center justify-center text-xs text-[#9b9b9b]">
      页面加载中...
    </div>
  )
}

export function AuthRoutes() {
  const { route, locked } = useAppStore()

  // L-Lock unmounts all business DOM while preserving root audio and WS lifecycle in provider
  if (locked) {
    return (
      <Suspense fallback={<PageFallback />}>
        <LockScreen />
      </Suspense>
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
    <Suspense fallback={<PageFallback />}>
      <AppShell>
        <Suspense fallback={<PageFallback />}>{renderPage()}</Suspense>
      </AppShell>
    </Suspense>
  )
}

export default AuthRoutes
