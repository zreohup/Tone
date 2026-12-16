import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useCallback, useEffect, useRef, useState } from 'react'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassBadge } from '../../components/liquid-glass/glass-badge'
import { GlassInput, GlassInputError } from '../../components/liquid-glass/glass-input'
import { formatUserError } from '../../err/auth-err'
import {
  discoverMeta,
  getWailsBridge,
  probeLanNodes,
  selectLanEndpoint,
} from '../../lib/bridge'
import { useAppStore } from '../../lib/store'
import type { LanNodeInfo } from '../../lib/types'

const SOURCE_LABELS: Record<string, string> = {
  endpoint_json: '本机预置配置',
  srv: '企业域名记录',
  short_code: '机构短码解析',
  mdns: '局域网自动发现',
  manual: '手工输入地址',
}

export function ConnectPage() {
  const { meta, setMeta, navigate, notify } = useAppStore()
  const [serverAddr, setServerAddr] = useState(meta?.serverUrl ?? 'https://127.0.0.1:8443')
  const [spaceCode, setSpaceCode] = useState('')
  const [errMsg, setErrMsg] = useState('')
  const [lanNodes, setLanNodes] = useState<LanNodeInfo[]>([])
  const [probingLan, setProbingLan] = useState(false)
  const [connectingUrl, setConnectingUrl] = useState('')
  const mountedRef = useRef(true)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
    }
  }, [])

  const insecureBrowserHttp =
    typeof window !== 'undefined' && !getWailsBridge() && window.isSecureContext === false
  const httpsHintHost = typeof window !== 'undefined' ? window.location.hostname || '127.0.0.1' : '127.0.0.1'

  const scanLan = useCallback(async () => {
    setProbingLan(true)
    try {
      const nodes = await probeLanNodes()
      if (mountedRef.current) setLanNodes(nodes)
    } catch {
      if (mountedRef.current) setLanNodes([])
    } finally {
      if (mountedRef.current) setProbingLan(false)
    }
  }, [])

  useEffect(() => {
    void scanLan()
  }, [scanLan])

  const handleSelectLanNode = async (node: LanNodeInfo) => {
    setErrMsg('')
    setConnectingUrl(node.endpoint)
    try {
      const result = await selectLanEndpoint(node.endpoint, node.tlsCertSha256)
      setMeta(result)
      notify(
        '已连接内网服务节点',
        `${result.brandName} · ${result.edition === 'onprem' ? '私有化部署' : '云端托管'}`,
        'success',
      )
      navigate('/login')
    } catch (err) {
      setErrMsg(formatUserError(err, '连接该内网节点失败，请核对网络连通性后重试'))
    } finally {
      setConnectingUrl('')
    }
  }

  const handleConnect = async () => {
    setErrMsg('')
    try {
      const result = await discoverMeta(spaceCode.trim() || serverAddr.trim())
      if (!result.certPinned) {
        setErrMsg('服务端证书指纹核验未通过，已阻断连接以保障通信安全')
        return
      }
      if (result.clientMajor < result.minClientMajor) {
        setErrMsg(`当前客户端版本较低（当前 v${result.clientMajor}，要求不低于 v${result.minClientMajor}），请更新安装包后重试`)
        return
      }
      setMeta(result)
      notify(
        '已接入机构服务节点',
        `${result.brandName} · ${result.edition === 'onprem' ? '私有化部署' : '云端托管'}`,
        'success',
      )
      navigate('/login')
    } catch (err) {
      setErrMsg(formatUserError(err, '无法连接到指定服务节点，请检查服务地址与网络连通性'))
    }
  }

  return (
    <div data-testid="page-p1-connect" className="flex min-h-screen items-center justify-center bg-[#080C14] px-4 py-6">
      <div className="w-full max-w-md rounded-2xl border border-white/10 bg-[#0d1424] p-7 shadow-2xl">
        <div className="mb-5 flex items-center justify-between">
          <div>
            <h1 className="text-lg font-semibold text-white">机构空间连接与发现</h1>
            <p className="text-xs text-slate-400">自动探测局域网服务节点并校验安全证书指纹</p>
          </div>
          <GlassBadge tint={0.5}>{meta?.certPinned ? '已核验' : '直连'}</GlassBadge>
        </div>

        {insecureBrowserHttp && (
          <div
            data-testid="insecure-context-warning"
            role="alert"
            className="mb-4 space-y-1.5 rounded-xl border border-amber-400/40 bg-amber-500/15 p-3 text-xs leading-relaxed text-amber-200"
          >
            <div>
              当前为非加密网页访问，浏览器已禁用本机密钥签名与麦克风采集。请切换至{' '}
              <span className="font-mono text-white">https://{httpsHintHost}:8443</span> 或使用桌面客户端。
            </div>
            <div>
              <a
                href="/api/v1/public/ca.crt"
                className="text-sky-300 underline hover:text-sky-200"
              >
                下载内网安全根证书
              </a>
            </div>
          </div>
        )}

        <div className="mb-4 space-y-2 rounded-xl border border-white/10 bg-slate-950/60 p-3">
          <div className="flex items-center justify-between">
            <span className="text-xs font-medium text-slate-200">局域网主动发现</span>
            <button
              type="button"
              disabled={probingLan}
              onClick={() => void scanLan()}
              className="text-[11px] text-sky-300 hover:underline disabled:opacity-40"
            >
              {probingLan ? '正在探测网段...' : '重新扫描'}
            </button>
          </div>

          {lanNodes.length > 0 ? (
            <div className="space-y-2">
              {lanNodes.map((node) => (
                <div
                  key={`${node.endpoint}-${node.tlsCertSha256}`}
                  className="flex items-center justify-between gap-2 rounded-lg border border-sky-400/25 bg-sky-500/10 px-3 py-2 text-xs"
                >
                  <div className="min-w-0">
                    <div className="truncate font-medium text-white">
                      检测到内网服务节点：{node.brandName || node.tenantCode || '默认机构'}
                    </div>
                    <div className="truncate font-mono text-[11px] text-slate-300">
                      {node.endpoint} · {node.latencyMs} 毫秒
                    </div>
                    {node.tlsCertSha256 && (
                      <div className="truncate font-mono text-[10px] text-slate-400">
                        证书指纹：{node.tlsCertSha256.slice(0, 16)}
                      </div>
                    )}
                  </div>
                  <button
                    type="button"
                    disabled={connectingUrl === node.endpoint}
                    onClick={() => void handleSelectLanNode(node)}
                    className="shrink-0 rounded-lg bg-sky-600 px-3 py-1.5 text-[11px] font-medium text-white hover:bg-sky-500 disabled:opacity-50"
                  >
                    {connectingUrl === node.endpoint ? '连接中' : '一键连接'}
                  </button>
                </div>
              ))}
            </div>
          ) : (
            <div className="text-[11px] text-slate-400">
              {probingLan
                ? '正在扫描当前局域网内的语音服务节点...'
                : '暂未自动发现局域网节点，可在下方手工输入服务端地址或机构短码。'}
            </div>
          )}
        </div>

        <div className="space-y-4">
          <Field className="flex flex-col gap-1.5">
            <FieldLabel className="text-xs font-medium text-slate-300">服务端接入地址</FieldLabel>
            <input
              aria-label="服务端接入地址"
              value={serverAddr}
              onChange={(e) => setServerAddr(e.target.value)}
              className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 text-sm text-white outline-none focus:border-sky-400"
            />
            <span className="text-[11px] text-slate-400">支持内网加密地址（如 https://192.168.1.10:8443）或云端域名</span>
          </Field>

          <Field invalid={Boolean(errMsg)} className="flex flex-col gap-1.5">
            <FieldLabel className="text-xs font-medium text-slate-300">机构空间短码（选填）</FieldLabel>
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
            <div>连接方式：{SOURCE_LABELS[meta?.discoverySource ?? 'manual'] ?? '手工输入地址'}</div>
            <div className="truncate font-mono text-slate-300">
              证书指纹：{meta?.certFingerprint || '未固定'}
            </div>
          </div>

          <div className="flex items-center justify-between pt-2">
            <button
              type="button"
              onClick={() => navigate('/bootstrap')}
              className="text-xs text-slate-400 hover:text-sky-300"
            >
              首次启用系统引导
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
