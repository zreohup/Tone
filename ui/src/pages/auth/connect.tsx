import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useState } from 'react'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassBadge } from '../../components/liquid-glass/glass-badge'
import { GlassInput, GlassInputError } from '../../components/liquid-glass/glass-input'
import { ApiError, discoverMeta, getWailsBridge } from '../../lib/bridge'
import { useAppStore } from '../../lib/store'

export function ConnectPage() {
  const { meta, setMeta, navigate, notify } = useAppStore()
  const [serverAddr, setServerAddr] = useState(meta?.serverUrl ?? 'https://127.0.0.1:8080')
  const [spaceCode, setSpaceCode] = useState('')
  const [errMsg, setErrMsg] = useState('')
  const insecureBrowserHttp =
    typeof window !== 'undefined' && !getWailsBridge() && window.isSecureContext === false
  const httpsHintHost = typeof window !== 'undefined' ? window.location.hostname || '127.0.0.1' : '127.0.0.1'

  const handleConnect = async () => {
    setErrMsg('')
    try {
      const result = await discoverMeta(spaceCode.trim() || serverAddr.trim())
      if (!result.certPinned) {
        setErrMsg('私有 CA 证书指纹失配，已阻断连接以防止中间人劫持')
        return
      }
      if (result.clientMajor < result.minClientMajor) {
        setErrMsg(`客户端主版本过低（当前 v${result.clientMajor}，要求 >= v${result.minClientMajor}），请下载离线安装包升级`)
        return
      }
      setMeta(result)
      notify('已接入机构服务节点', `${result.brandName} · ${result.edition}`, 'success')
      navigate('/login')
    } catch (err) {
      if (err instanceof ApiError && err.status === 429) {
        setErrMsg('短码连续输错次数过多，已触发 60 秒冷却保护')
      } else {
        setErrMsg(err instanceof Error ? err.message : 'DNS 解析或 TCP 端口连通失败')
      }
    }
  }

  return (
    <div data-testid="page-p1-connect" className="flex min-h-screen items-center justify-center bg-[#080C14] px-4">
      <div className="w-full max-w-md rounded-2xl border border-white/10 bg-[#0d1424] p-7 shadow-2xl">
        <div className="mb-6 flex items-center justify-between">
          <div>
            <h1 className="text-lg font-semibold text-white">机构空间连接与发现</h1>
            <p className="text-xs text-slate-400">四级跨网段发现 · 私有 CA 指纹固定</p>
          </div>
          <GlassBadge tint={0.5}>
            {meta?.certPinned ? 'TLS' : '直连'}
          </GlassBadge>
        </div>

        {insecureBrowserHttp && (
          <div
            data-testid="insecure-context-warning"
            role="alert"
            className="mb-4 rounded-xl border border-amber-400/40 bg-amber-500/15 p-3 text-xs leading-relaxed text-amber-200"
          >
            当前为明文 HTTP 访问，浏览器已屏蔽 WebCrypto 硬件级签名接口。请切换至{' '}
            <span className="font-mono text-white">https://{httpsHintHost}:8443</span> 或使用 Vox 桌面客户端登录。
          </div>
        )}

        <div className="space-y-4">
          <Field className="flex flex-col gap-1.5">
            <FieldLabel className="text-xs font-medium text-slate-300">服务端接入地址</FieldLabel>
            <input
              aria-label="服务端接入地址"
              value={serverAddr}
              onChange={(e) => setServerAddr(e.target.value)}
              className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 text-sm text-white outline-none focus:border-sky-400"
            />
          </Field>

          <Field invalid={Boolean(errMsg)} className="flex flex-col gap-1.5">
            <FieldLabel className="text-xs font-medium text-slate-300">机构空间短码</FieldLabel>
            <GlassInput
              size="md"
              clearable
              clearLabel="清空短码"
              aria-label="机构空间短码"
              value={spaceCode}
              onValueChange={setSpaceCode}
              className="w-full text-white"
            />
            {errMsg && <GlassInputError match>{errMsg}</GlassInputError>}
          </Field>

          <div className="rounded-xl border border-white/10 bg-slate-950/60 p-3 text-[11px] text-slate-400">
            <div>发现来源：{meta?.discoverySource ?? 'endpoint_json'}</div>
            <div className="truncate font-mono text-slate-300">
              指纹：{meta?.certFingerprint ?? '未固定'}
            </div>
          </div>

          <div className="flex items-center justify-between pt-2">
            <button
              type="button"
              onClick={() => navigate('/bootstrap')}
              className="text-xs text-slate-400 hover:text-sky-300"
            >
              首启零口令激活
            </button>

            <GlassActionButton
              size="md"
              material="tinted"
              className="bg-sky-600 text-white"
              pendingLabel="核验中"
              successLabel="已连接"
              sweep={{ change: () => navigate('/login'), from: 'center' }}
              onAction={handleConnect}
            >
              核验并连接
            </GlassActionButton>
          </div>
        </div>
      </div>
    </div>
  )
}
