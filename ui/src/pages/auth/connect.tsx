import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useGlassEnv } from '../../components/controls-env'
import { DotMatrixCheck, type DotCheckItem, type DotCheckStatus } from '../../components/dot-check'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassBadge } from '../../components/liquid-glass/glass-badge'
import { GlassInput, GlassInputError } from '../../components/liquid-glass/glass-input'
import { ToneLockup, ToneMark, type ToneMarkStatus } from '../../components/tone-mark'
import { formatUserError } from '../../err/auth-err'
import {
  discoverMeta,
  getDevicePubKey,
  getWailsBridge,
  isDesktopTarget,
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
  const { fallbackActive } = useGlassEnv()
  const [serverAddr, setServerAddr] = useState(meta?.serverUrl ?? 'https://127.0.0.1:8443')
  const [spaceCode, setSpaceCode] = useState('')
  const [errMsg, setErrMsg] = useState('')
  const [lanNodes, setLanNodes] = useState<LanNodeInfo[]>([])
  const [probingLan, setProbingLan] = useState(false)
  const [connecting, setConnecting] = useState(false)
  const [connectingUrl, setConnectingUrl] = useState('')
  const [connectLatencyMs, setConnectLatencyMs] = useState<number | null>(null)
  const [keyProbe, setKeyProbe] = useState<{ status: DotCheckStatus; detail: string }>({
    status: 'checking',
    detail: '正在检测本机签名密钥',
  })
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

  useEffect(() => {
    if (insecureBrowserHttp) {
      setKeyProbe({ status: 'err', detail: '非加密环境已禁用本机密钥' })
      return
    }
    let cancelled = false
    setKeyProbe({ status: 'checking', detail: '正在检测本机签名密钥' })
    void getDevicePubKey()
      .then((info) => {
        if (cancelled || !mountedRef.current) return
        const prefix = info.fp_sha256_hex ? info.fp_sha256_hex.slice(0, 8).toUpperCase() : ''
        const label = isDesktopTarget() ? '硬件密钥就绪' : '会话密钥就绪'
        setKeyProbe({
          status: 'ok',
          detail: prefix ? `${label} · ${prefix}` : label,
        })
      })
      .catch(() => {
        if (cancelled || !mountedRef.current) return
        setKeyProbe({
          status: 'warn',
          detail: isDesktopTarget() ? '待登录后初始化硬件密钥' : '待登录后签发网页密钥',
        })
      })
    return () => {
      cancelled = true
    }
  }, [insecureBrowserHttp])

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
    setConnecting(true)
    setConnectingUrl(node.endpoint)
    const startedAt = typeof performance !== 'undefined' ? performance.now() : Date.now()
    try {
      const result = await selectLanEndpoint(node.endpoint, node.tlsCertSha256)
      const elapsed = Math.max(
        1,
        Math.round((typeof performance !== 'undefined' ? performance.now() : Date.now()) - startedAt),
      )
      if (mountedRef.current) setConnectLatencyMs(node.latencyMs || elapsed)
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
      if (mountedRef.current) {
        setConnecting(false)
        setConnectingUrl('')
      }
    }
  }

  const handleConnect = async () => {
    setErrMsg('')
    setConnecting(true)
    const startedAt = typeof performance !== 'undefined' ? performance.now() : Date.now()
    try {
      const result = await discoverMeta(spaceCode.trim() || serverAddr.trim())
      const elapsed = Math.max(
        1,
        Math.round((typeof performance !== 'undefined' ? performance.now() : Date.now()) - startedAt),
      )
      if (mountedRef.current) setConnectLatencyMs(elapsed)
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
    } finally {
      if (mountedRef.current) setConnecting(false)
    }
  }

  const bestLanNode = lanNodes[0] ?? null
  const isProbing = probingLan || connecting
  const nodeReady = Boolean(bestLanNode || meta?.certPinned)
  const effectiveEdition = bestLanNode?.edition ?? meta?.edition ?? (isDesktopTarget() ? 'onprem' : 'cloud')

  const markStatus: ToneMarkStatus =
    insecureBrowserHttp || Boolean(errMsg)
      ? 'offline'
      : nodeReady
        ? 'ready'
        : 'offline'

  const checkItems = useMemo<DotCheckItem[]>(() => {
    const certFp = bestLanNode?.tlsCertSha256 || meta?.certFingerprint || ''
    const certStatus: DotCheckStatus = isProbing
      ? 'checking'
      : insecureBrowserHttp || errMsg.includes('证书')
        ? 'err'
        : nodeReady
          ? 'ok'
          : 'warn'
    const certDetail = insecureBrowserHttp
      ? '非加密访问未启用证书固定'
      : errMsg.includes('证书')
        ? '证书指纹核验未通过'
        : certFp
          ? `指纹 ${certFp.slice(0, 12)}`
          : '待核验服务端证书指纹'

    const signalLatency = bestLanNode?.latencyMs ?? connectLatencyMs ?? undefined
    const signalStatus: DotCheckStatus = isProbing
      ? 'checking'
      : errMsg
        ? 'err'
        : nodeReady
          ? 'ok'
          : 'idle'
    const signalDetail = isProbing
      ? '正在探测服务端连通性'
      : errMsg
        ? '服务节点连接异常'
        : bestLanNode
          ? '局域网服务节点已联通'
          : meta?.certPinned
            ? '加密信令通道已就绪'
            : '等待接入服务节点'

    const voiceStatus: DotCheckStatus = isProbing ? 'checking' : nodeReady ? 'ok' : 'idle'
    const voiceDetail = nodeReady
      ? effectiveEdition === 'onprem'
        ? '内网全模态声学链路待命'
        : '云端声学引擎链路待命'
      : '接入节点后核验声学引擎'

    const trunkStatus: DotCheckStatus = isProbing ? 'checking' : nodeReady ? 'ok' : 'idle'
    const trunkDetail = nodeReady ? '外线网关与呼入保底待命' : '接入节点后检测中继槽位'

    const seatStatus: DotCheckStatus = isProbing ? 'checking' : nodeReady ? 'ok' : 'idle'
    const seatDetail = nodeReady
      ? isDesktopTarget()
        ? '桌面坐席终端已就绪'
        : '网页管理终端已就绪'
      : '登录后激活当班席位'

    return [
      { id: 'cert', label: '节点证书', detail: certDetail, status: certStatus },
      { id: 'signal', label: '信令通道', detail: signalDetail, status: signalStatus, latencyMs: signalLatency },
      { id: 'key', label: '本机密钥', detail: keyProbe.detail, status: keyProbe.status },
      { id: 'voice', label: '语音引擎', detail: voiceDetail, status: voiceStatus },
      { id: 'trunk', label: '中继线路', detail: trunkDetail, status: trunkStatus },
      { id: 'seat', label: '当班席位', detail: seatDetail, status: seatStatus },
    ]
  }, [
    bestLanNode,
    connectLatencyMs,
    effectiveEdition,
    errMsg,
    insecureBrowserHttp,
    isProbing,
    keyProbe.detail,
    keyProbe.status,
    meta?.certFingerprint,
    meta?.certPinned,
    nodeReady,
  ])

  return (
    <div data-testid="page-p1-connect" className="flex min-h-screen flex-col items-center justify-center gap-6 bg-[#0a0a0a] px-4 py-6">
      <div className="w-full max-w-xl glow-frame rounded-[10px] p-7">
        <div className="mb-5 space-y-3">
          <div className="flex items-center justify-between gap-3">
            <ToneLockup size={36} variant="dark" />
            <GlassBadge tint={0.5}>{meta?.certPinned ? '已核验' : '直连'}</GlassBadge>
          </div>
          <div className="flex items-center gap-2.5">
            <ToneMark size={24} status={markStatus} variant="lime-on-dark" />
            <div>
              <h1 className="text-lg font-semibold text-white">机构空间连接与发现</h1>
              <p className="text-xs text-[#9b9b9b]">
                {meta?.brandName ?? 'Tone 企业语音协同工作台'} · 自动探测局域网服务节点并校验安全证书指纹
              </p>
            </div>
          </div>
        </div>

        <DotMatrixCheck
          variant="compact"
          liteMode={fallbackActive}
          items={checkItems}
          className="mb-4"
        />

        {insecureBrowserHttp && (
          <div
            data-testid="insecure-context-warning"
            role="alert"
            className="mb-4 space-y-1.5 rounded-xl border border-amber-400/40 bg-amber-500/15 p-3 text-xs leading-relaxed text-amber-200"
          >
            <div>
              当前连接未加密，请切换至{' '}
              <span className="font-mono text-white">https://{httpsHintHost}:8443</span> 或使用桌面客户端。
            </div>
            <div>
              <a
                href="/api/v1/public/ca.crt"
                className="text-[#81ff07] underline hover:text-[#c4c4c4]"
              >
                下载内网安全根证书
              </a>
            </div>
          </div>
        )}

        <div className="mb-4 space-y-2 rounded-xl border border-white/[0.09] bg-white/[0.04] p-3">
          <div className="flex items-center justify-between">
            <span className="text-xs font-medium text-white/85">局域网主动发现</span>
            <button
              type="button"
              disabled={probingLan}
              onClick={() => void scanLan()}
              className="text-[11px] text-[#81ff07] hover:underline disabled:opacity-40"
            >
              {probingLan ? '正在探测网段...' : '重新扫描'}
            </button>
          </div>

          {lanNodes.length > 0 ? (
            <div className="space-y-2">
              {lanNodes.map((node) => (
                <div
                  key={`${node.endpoint}-${node.tlsCertSha256}`}
                  className="flex items-center justify-between gap-2 rounded-lg border border-[#81ff07]/40 bg-[#81ff07]/10 px-3 py-2 text-xs"
                >
                  <div className="min-w-0">
                    <div className="truncate font-medium text-white">
                      检测到内网服务节点：{node.brandName || node.tenantCode || '默认机构'}
                    </div>
                    <div className="truncate font-mono text-[11px] text-[#c4c4c4]">
                      {node.endpoint} · {node.latencyMs} 毫秒
                    </div>
                    {node.tlsCertSha256 && (
                      <div className="truncate font-mono text-[10px] text-[#9b9b9b]">
                        证书指纹：{node.tlsCertSha256.slice(0, 16)}
                      </div>
                    )}
                  </div>
                  <button
                    type="button"
                    disabled={connectingUrl === node.endpoint}
                    onClick={() => void handleSelectLanNode(node)}
                    className="shrink-0 rounded-lg bg-[#81ff07] px-3 py-1.5 text-[11px] font-medium text-black font-semibold hover:brightness-105 disabled:opacity-50"
                  >
                    {connectingUrl === node.endpoint ? '连接中' : '一键连接'}
                  </button>
                </div>
              ))}
            </div>
          ) : (
            <div className="text-[11px] text-[#9b9b9b]">
              {probingLan
                ? '正在扫描当前局域网内的语音服务节点...'
                : '未发现局域网节点，请手动输入地址。'}
            </div>
          )}
        </div>

        <div className="space-y-4">
          <Field className="flex flex-col gap-1.5">
            <FieldLabel className="text-xs font-medium text-[#c4c4c4]">服务端接入地址</FieldLabel>
            <input
              aria-label="服务端接入地址"
              value={serverAddr}
              onChange={(e) => setServerAddr(e.target.value)}
              className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3.5 text-sm text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
            />
            <span className="text-[11px] text-[#9b9b9b]">输入内网地址或域名</span>
          </Field>

          <Field invalid={Boolean(errMsg)} className="flex flex-col gap-1.5">
            <FieldLabel className="text-xs font-medium text-[#c4c4c4]">机构空间短码（选填）</FieldLabel>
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

          <div className="rounded-xl border border-white/[0.09] bg-white/[0.04] p-3 text-[11px] text-[#9b9b9b]">
            <div>连接方式：{SOURCE_LABELS[meta?.discoverySource ?? 'manual'] ?? '手工输入地址'}</div>
            <div className="truncate font-mono text-[#c4c4c4]">
              证书指纹：{meta?.certFingerprint || '未固定'}
            </div>
          </div>

          <div className="flex items-center justify-between pt-2">
            <button
              type="button"
              onClick={() => navigate('/bootstrap')}
              className="text-xs text-[#9b9b9b] hover:text-[#81ff07]"
            >
              首次启用系统引导
            </button>

            <GlassActionButton
              size="md"
              material="tinted"
              className="bg-[#81ff07] font-semibold text-black"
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
      <footer className="text-center text-[11px] text-[#737373]">
        版权所有 浙江星瀚云科技有限公司
      </footer>
    </div>
  )
}
