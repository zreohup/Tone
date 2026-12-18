import { lazy, Suspense } from 'react'
import { GlassEnvProvider } from './components/controls-env'
import { AppStoreProvider, useAppStore } from './lib/store'

const GlassToaster = lazy(() => import('./components/liquid-glass/glass-toast').then((m) => ({ default: m.GlassToaster })))
const ModalHost = lazy(() => import('./components/alert-modal').then((m) => ({ default: m.ModalHost })))
const AuthRoutes = lazy(() => import('./components/auth-routes'))

const ConnectPage = lazy(() => import('./pages/auth/connect').then((m) => ({ default: m.ConnectPage })))
const LoginPage = lazy(() => import('./pages/auth/login').then((m) => ({ default: m.LoginPage })))
const BootstrapPage = lazy(() => import('./pages/auth/bootstrap').then((m) => ({ default: m.BootstrapPage })))

function PageFallback() {
  return (
    <div className="flex min-h-[40vh] items-center justify-center text-xs text-[#9b9b9b]">
      页面加载中...
    </div>
  )
}

function ToneRouter() {
  const { route, session, locked, topModal } = useAppStore()

  const modalSlot = topModal ? (
    <Suspense fallback={null}>
      <ModalHost />
    </Suspense>
  ) : null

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

  if (!locked && (route === '/force-password' || session.scope === 'pwd_reset_only' || session.mustChangePwd)) {
    return (
      <>
        <Suspense fallback={<PageFallback />}>
          <BootstrapPage mode="force-password" />
        </Suspense>
        {modalSlot}
      </>
    )
  }

  return (
    <>
      <Suspense fallback={<PageFallback />}>
        <AuthRoutes />
      </Suspense>
      {modalSlot}
    </>
  )
}

export function App() {
  return (
    <GlassEnvProvider>
      <AppStoreProvider>
        <ToneRouter />
        <Suspense fallback={null}>
          <GlassToaster maxVisible={1} gather={false} />
        </Suspense>
      </AppStoreProvider>
    </GlassEnvProvider>
  )
}

export default App
