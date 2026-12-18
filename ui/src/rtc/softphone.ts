import { apiFetch } from '../lib/bridge'
import { recordDiagEvent, reportDiag } from '../lib/diag'
import type { SeatState } from '../lib/types'
import { consumeClaimedRedlineCall } from './offhook'

export const SOFTPHONE_AVAILABLE = true
export const FAST_ICE_TIMEOUT_MS = 150
export const WSS_KEEPALIVE_MS = 25_000

export interface SoftphoneCreds {
  sip_uri: string
  sip_ws_url: string
  ephemeral_user: string
  ephemeral_pass: string
  ttl_sec: number
  turn_servers: string[]
}

export interface IncomingCallOffer {
  callId: string
  caller: string
  autoAnswered: boolean
}

export interface SoftphoneSessionState {
  registered: boolean
  activeTarget: string
  muted: boolean
  held: boolean
  gain: number
  dtmfHistory: string[]
  incomingCall: IncomingCallOffer | null
}

export interface SoftphoneController {
  available: boolean
  getSession: () => SoftphoneSessionState
  register: () => Promise<{ seatState: SeatState; expiresInSec: number }>
  unregister: () => Promise<void>
  dial: (target: string) => Promise<void>
  answerIncoming: () => Promise<void>
  rejectIncoming: () => Promise<void>
  hangup: () => Promise<void>
  toggleMute: () => boolean
  toggleHold: () => boolean
  setGain: (percent: number) => void
  sendDtmf: (digit: string) => void
  subscribeDevices: (onHotplug: (devices: MediaDeviceInfo[]) => void) => () => void
}

interface ParsedSipMessage {
  isResponse: boolean
  statusCode: number
  reason: string
  method: string
  headers: Record<string, string>
  headerList: Record<string, string[]>
  body: string
}

interface PendingInboundDialog {
  callId: string
  cseq: string
  from: string
  to: string
  localTag: string
  viaList: string[]
  recordRouteList: string[]
  contactUri: string
  caller: string
  sdpOffer: string
}

// Minimal RFC 1321 MD5 for SIP RFC 2617 Digest Authentication
function md5Hex(input: string): string {
  const bytes = new TextEncoder().encode(input)
  const bitLen = bytes.length * 8
  const padLen = ((56 - ((bytes.length + 1) % 64)) + 64) % 64
  const buf = new Uint8Array(bytes.length + 1 + padLen + 8)
  buf.set(bytes)
  buf[bytes.length] = 0x80
  const view = new DataView(buf.buffer)
  view.setUint32(buf.length - 8, bitLen >>> 0, true)
  view.setUint32(buf.length - 4, Math.floor(bitLen / 0x100000000) >>> 0, true)

  let a0 = 0x67452301
  let b0 = 0xefcdab89
  let c0 = 0x98badcfe
  let d0 = 0x10325476

  const s = [
    7, 12, 17, 22, 7, 12, 17, 22, 7, 12, 17, 22, 7, 12, 17, 22,
    5, 9, 14, 20, 5, 9, 14, 20, 5, 9, 14, 20, 5, 9, 14, 20,
    4, 11, 16, 23, 4, 11, 16, 23, 4, 11, 16, 23, 4, 11, 16, 23,
    6, 10, 15, 21, 6, 10, 15, 21, 6, 10, 15, 21, 6, 10, 15, 21,
  ]
  const k = new Uint32Array(64)
  for (let i = 0; i < 64; i += 1) {
    k[i] = Math.floor(Math.abs(Math.sin(i + 1)) * 0x100000000) >>> 0
  }

  for (let offset = 0; offset < buf.length; offset += 64) {
    const m = new Uint32Array(16)
    for (let j = 0; j < 16; j += 1) {
      m[j] = view.getUint32(offset + j * 4, true)
    }
    let a = a0
    let b = b0
    let c = c0
    let d = d0
    for (let i = 0; i < 64; i += 1) {
      let f = 0
      let g = 0
      if (i < 16) {
        f = (b & c) | (~b & d)
        g = i
      } else if (i < 32) {
        f = (d & b) | (~d & c)
        g = (5 * i + 1) % 16
      } else if (i < 48) {
        f = b ^ c ^ d
        g = (3 * i + 5) % 16
      } else {
        f = c ^ (b | ~d)
        g = (7 * i) % 16
      }
      const sum = (a + f + k[i] + m[g]) >>> 0
      a = d
      d = c
      c = b
      b = (b + ((sum << s[i]) | (sum >>> (32 - s[i])))) >>> 0
    }
    a0 = (a0 + a) >>> 0
    b0 = (b0 + b) >>> 0
    c0 = (c0 + c) >>> 0
    d0 = (d0 + d) >>> 0
  }

  const out = new Uint8Array(16)
  const outView = new DataView(out.buffer)
  outView.setUint32(0, a0, true)
  outView.setUint32(4, b0, true)
  outView.setUint32(8, c0, true)
  outView.setUint32(12, d0, true)
  return Array.from(out)
    .map((x) => x.toString(16).padStart(2, '0'))
    .join('')
}

function randomHex(bytes = 8): string {
  const arr = new Uint8Array(bytes)
  if (typeof crypto !== 'undefined' && crypto.getRandomValues) {
    crypto.getRandomValues(arr)
  } else {
    for (let i = 0; i < arr.length; i += 1) arr[i] = Math.floor(Math.random() * 256)
  }
  return Array.from(arr)
    .map((b) => b.toString(16).padStart(2, '0'))
    .join('')
}

function parseSipUriDomain(sipUri: string): string {
  const clean = sipUri.replace(/^sips?:/i, '')
  const at = clean.indexOf('@')
  const hostPart = at >= 0 ? clean.slice(at + 1) : clean
  return hostPart.split(/[;:]/)[0] || 'tone.local'
}

export function parseSipMessage(raw: string): ParsedSipMessage | null {
  const splitIdx = raw.indexOf('\r\n\r\n')
  const head = splitIdx >= 0 ? raw.slice(0, splitIdx) : raw
  const body = splitIdx >= 0 ? raw.slice(splitIdx + 4) : ''
  const lines = head.split('\r\n')
  if (lines.length === 0 || !lines[0]) return null

  const first = lines[0]
  const headers: Record<string, string> = {}
  const headerList: Record<string, string[]> = {}
  for (let i = 1; i < lines.length; i += 1) {
    const colon = lines[i].indexOf(':')
    if (colon > 0) {
      const name = lines[i].slice(0, colon).trim().toLowerCase()
      const val = lines[i].slice(colon + 1).trim()
      if (!(name in headers)) {
        headers[name] = val
      }
      if (!headerList[name]) headerList[name] = []
      headerList[name].push(val)
    }
  }

  if (first.startsWith('SIP/2.0 ')) {
    const parts = first.split(' ')
    const statusCode = Number.parseInt(parts[1] || '0', 10)
    return {
      isResponse: true,
      statusCode,
      reason: parts.slice(2).join(' '),
      method: '',
      headers,
      headerList,
      body,
    }
  }
  const reqParts = first.split(' ')
  return {
    isResponse: false,
    statusCode: 0,
    reason: '',
    method: reqParts[0] || '',
    headers,
    headerList,
    body,
  }
}

export function extractRouteSet(recordRouteHeaders: string[]): string[] {
  const routes: string[] = []
  for (const hdr of recordRouteHeaders) {
    let depth = 0
    let start = 0
    for (let i = 0; i < hdr.length; i += 1) {
      const ch = hdr[i]
      if (ch === '<') depth += 1
      else if (ch === '>') depth = Math.max(0, depth - 1)
      else if (ch === ',' && depth === 0) {
        const part = hdr.slice(start, i).trim()
        if (part) routes.push(part)
        start = i + 1
      }
    }
    const tail = hdr.slice(start).trim()
    if (tail) routes.push(tail)
  }
  return routes.reverse()
}

function extractUri(headerVal: string, fallback: string): string {
  const m = headerVal.match(/<([^>]+)>/)
  if (m && m[1]) return m[1]
  const stripped = headerVal.split(';')[0]?.trim()
  return stripped || fallback
}

function extractCaller(fromHeader: string): string {
  const uri = extractUri(fromHeader, fromHeader)
  const m = uri.match(/^sips?:([^@;>]+)/i)
  return m ? m[1] : uri
}

function extractTag(headerVal: string): string {
  const m = headerVal.match(/;tag=([^;\s]+)/i)
  return m ? m[1] : ''
}

export function rewriteSdpDirection(sdp: string, direction: 'sendonly' | 'sendrecv'): string {
  if (!sdp) return ''
  const dirRe = /^a=(sendrecv|sendonly|recvonly|inactive)\r?$/gm
  if (dirRe.test(sdp)) {
    return sdp.replace(dirRe, `a=${direction}`)
  }
  const suffix = sdp.endsWith('\r\n') ? '' : '\r\n'
  return `${sdp}${suffix}a=${direction}\r\n`
}

export function prepareFastIce(peer: RTCPeerConnection, maxMs = FAST_ICE_TIMEOUT_MS): () => Promise<void> {
  let candidateSeen = peer.iceGatheringState === 'complete'
  let settled = false
  let resolveWait: (() => void) | null = null
  let timer: ReturnType<typeof setTimeout> | null = null

  const finish = () => {
    if (settled) return
    settled = true
    if (timer) {
      clearTimeout(timer)
      timer = null
    }
    peer.onicegatheringstatechange = null
    peer.onicecandidate = null
    resolveWait?.()
  }

  peer.onicegatheringstatechange = () => {
    if (peer.iceGatheringState === 'complete') {
      candidateSeen = true
      finish()
    }
  }
  peer.onicecandidate = (ev) => {
    if (!ev.candidate) {
      candidateSeen = true
      finish()
      return
    }
    const cand = ev.candidate.candidate || ''
    if (/\btyp\s+(srflx|relay|host)\b/i.test(cand) || ev.candidate.type === 'srflx' || ev.candidate.type === 'relay' || ev.candidate.type === 'host') {
      candidateSeen = true
      finish()
    }
  }

  return () => {
    if (candidateSeen || settled || peer.iceGatheringState === 'complete') {
      finish()
      return Promise.resolve()
    }
    return new Promise<void>((resolve) => {
      resolveWait = resolve
      timer = setTimeout(finish, maxMs)
    })
  }
}

export function waitForFastIce(peer: RTCPeerConnection, maxMs = FAST_ICE_TIMEOUT_MS): Promise<void> {
  return prepareFastIce(peer, maxMs)()
}

function buildDigestHeader(
  challenge: string,
  method: string,
  uri: string,
  user: string,
  pass: string,
): string {
  const param = (name: string): string => {
    const m = challenge.match(new RegExp(`${name}="([^"]+)"`, 'i')) ?? challenge.match(new RegExp(`${name}=([^,\\s]+)`, 'i'))
    return m ? m[1] : ''
  }
  const realm = param('realm')
  const nonce = param('nonce')
  const qop = param('qop')
  const opaque = param('opaque')
  const ha1 = md5Hex(`${user}:${realm}:${pass}`)
  const ha2 = md5Hex(`${method}:${uri}`)

  let response: string
  let qopClause = ''
  if (qop.includes('auth')) {
    const nc = '00000001'
    const cnonce = randomHex(8)
    response = md5Hex(`${ha1}:${nonce}:${nc}:${cnonce}:auth:${ha2}`)
    qopClause = `, qop=auth, nc=${nc}, cnonce="${cnonce}"`
  } else {
    response = md5Hex(`${ha1}:${nonce}:${ha2}`)
  }

  const opaqueClause = opaque ? `, opaque="${opaque}"` : ''
  return `Digest username="${user}", realm="${realm}", nonce="${nonce}", uri="${uri}", response="${response}", algorithm=MD5${qopClause}${opaqueClause}`
}

export function createSoftphoneController(
  onSeatChange?: (state: SeatState) => void,
  onDeviceNotice?: (message: string) => void,
  onIncomingCall?: (offer: IncomingCallOffer | null) => void,
  onCallStateChange?: (state: 'IDLE' | 'RINGING' | 'IN_CALL') => void,
): SoftphoneController {
  let renewTimer: ReturnType<typeof setInterval> | null = null
  let keepaliveTimer: ReturnType<typeof setInterval> | null = null
  let reconnectTimer: ReturnType<typeof setTimeout> | null = null
  let reconnectAttempt = 0
  let intentionalClose = false
  let sipRegFailures = 0
  let sipCallFailures = 0

  let currentCreds: SoftphoneCreds | null = null
  let sipWs: WebSocket | null = null
  let cseq = 1
  const regCallId = `${randomHex(10)}@tone.client`
  let localTag = randomHex(6)

  let activeCallId = ''
  let activeCallRemoteUri = ''
  let activeRemoteTag = ''
  let dialogRouteSet: string[] = []
  let pendingInbound: PendingInboundDialog | null = null
  let pc: RTCPeerConnection | null = null
  let localStream: MediaStream | null = null
  let remoteAudioEl: HTMLAudioElement | null = null
  let audioCtx: AudioContext | null = null
  let gainNode: GainNode | null = null
  let dtmfSender: RTCDTMFSender | null = null

  const pendingWaiters = new Map<string, (msg: ParsedSipMessage) => void>()

  const session: SoftphoneSessionState = {
    registered: false,
    activeTarget: '',
    muted: false,
    held: false,
    gain: 72,
    dtmfHistory: [],
    incomingCall: null,
  }

  const clearTimers = () => {
    if (renewTimer) {
      clearInterval(renewTimer)
      renewTimer = null
    }
    if (keepaliveTimer) {
      clearInterval(keepaliveTimer)
      keepaliveTimer = null
    }
    if (reconnectTimer) {
      clearTimeout(reconnectTimer)
      reconnectTimer = null
    }
  }

  const startKeepalive = () => {
    if (keepaliveTimer) clearInterval(keepaliveTimer)
    keepaliveTimer = setInterval(() => {
      if (!session.registered || !sipWs || sipWs.readyState !== WebSocket.OPEN) return
      try {
        // RFC 5626 / RFC 7118 CRLF NAT keepalive ping
        sipWs.send('\r\n\r\n')
      } catch {
        // ignore send errors; onclose will drive reconnect
      }
    }, WSS_KEEPALIVE_MS)
  }

  const closeSipWs = () => {
    pendingWaiters.clear()
    if (sipWs) {
      try {
        sipWs.close()
      } catch {
        // ignore close error
      }
      sipWs = null
    }
  }

  const cleanupMedia = () => {
    dtmfSender = null
    if (pc) {
      try {
        pc.close()
      } catch {
        // ignore
      }
      pc = null
    }
    if (localStream) {
      for (const track of localStream.getTracks()) track.stop()
      localStream = null
    }
    if (remoteAudioEl) {
      remoteAudioEl.srcObject = null
      remoteAudioEl = null
    }
    if (audioCtx && typeof audioCtx.close === 'function') {
      void audioCtx.close().catch(() => {})
      audioCtx = null
      gainNode = null
    }
  }

  const resetDialog = () => {
    cleanupMedia()
    activeCallId = ''
    activeCallRemoteUri = ''
    activeRemoteTag = ''
    dialogRouteSet = []
    pendingInbound = null
    session.activeTarget = ''
    session.held = false
    session.muted = false
    session.incomingCall = null
    onIncomingCall?.(null)
  }

  const contactHeader = (): string => {
    const domain = currentCreds ? parseSipUriDomain(currentCreds.sip_uri) : 'tone.local'
    const user = currentCreds?.ephemeral_user || 'agent'
    return `Contact: <sip:${user}@${domain};transport=ws>`
  }

  const sendRawResponse = (
    statusCode: number,
    reason: string,
    viaList: string[],
    fromHdr: string,
    toHdr: string,
    callId: string,
    cseqHdr: string,
    extraHeaders: string[] = [],
    body = '',
  ) => {
    if (!sipWs || sipWs.readyState !== WebSocket.OPEN) return
    const bodyBytes = new TextEncoder().encode(body).byteLength
    const lines = [
      `SIP/2.0 ${statusCode} ${reason}`,
      ...viaList.map((v) => `Via: ${v}`),
      `From: ${fromHdr}`,
      `To: ${toHdr}`,
      `Call-ID: ${callId}`,
      `CSeq: ${cseqHdr}`,
      ...extraHeaders,
      `Content-Length: ${bodyBytes}`,
      '',
      body,
    ]
    sipWs.send(lines.join('\r\n'))
  }

  const scheduleReconnect = () => {
    if (intentionalClose || !session.registered || !currentCreds?.sip_ws_url) return
    if (reconnectTimer) return
    const delay = Math.min(15_000, 1000 * Math.pow(2, reconnectAttempt))
    reconnectAttempt += 1
    reconnectTimer = setTimeout(() => {
      reconnectTimer = null
      if (intentionalClose || !session.registered || !currentCreds?.sip_ws_url) return
      void ensureSipWebSocket(currentCreds.sip_ws_url).then((ws) => {
        if (ws && currentCreds) {
          void sendSipRegister(currentCreds.ttl_sec || 90).catch(() => {})
        }
      })
    }, delay)
  }

  const attachMediaPeer = async (): Promise<RTCPeerConnection | null> => {
    if (typeof RTCPeerConnection === 'undefined') return null
    cleanupMedia()

    const iceServers: RTCIceServer[] = (currentCreds?.turn_servers ?? []).map((url) => ({
      urls: url,
      username: currentCreds?.ephemeral_user,
      credential: currentCreds?.ephemeral_pass,
    }))
    pc = new RTCPeerConnection({ iceServers })

    if (typeof navigator !== 'undefined' && navigator.mediaDevices?.getUserMedia) {
      try {
        localStream = await navigator.mediaDevices.getUserMedia({
          audio: {
            echoCancellation: true,
            noiseSuppression: true,
            autoGainControl: true,
          },
          video: false,
        })
        for (const track of localStream.getAudioTracks()) {
          track.enabled = !session.muted
          const sender = pc.addTrack(track, localStream)
          if (sender.dtmf) {
            dtmfSender = sender.dtmf
          }
        }
      } catch (err) {
        const msg = err instanceof Error ? err.message : String(err || 'getUserMedia_failed')
        recordDiagEvent({
          level: 'error',
          component: 'media',
          errorCode: 'mic_capture_failed',
          message: `麦克风音频采集失败: ${msg}`,
        })
        void reportDiag({
          component: 'media',
          errorCode: 'mic_capture_failed',
          severity: 'warn',
          summary: '麦克风音频采集失败',
          detail: msg,
        })
        onDeviceNotice?.('无法访问麦克风，请检查系统音频权限')
      }
    }

    pc.ontrack = (ev) => {
      const remoteStream = ev.streams[0]
      if (!remoteStream) return
      const AudioCtx =
        window.AudioContext ||
        (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext
      if (AudioCtx) {
        audioCtx = new AudioCtx()
        const src = audioCtx.createMediaStreamSource(remoteStream)
        gainNode = audioCtx.createGain()
        gainNode.gain.value = (session.gain / 100) * 2
        src.connect(gainNode)
        gainNode.connect(audioCtx.destination)
      } else if (typeof Audio !== 'undefined') {
        remoteAudioEl = new Audio()
        remoteAudioEl.autoplay = true
        remoteAudioEl.srcObject = remoteStream
      }
    }

    return pc
  }

  const answerInboundDialog = async (dlg: PendingInboundDialog): Promise<void> => {
    try {
      const peer = await attachMediaPeer()
      let answerSdp = ''
      if (peer) {
        await peer.setRemoteDescription({ type: 'offer', sdp: dlg.sdpOffer })
        const answer = await peer.createAnswer()
        const waitIce = prepareFastIce(peer, FAST_ICE_TIMEOUT_MS)
        await peer.setLocalDescription(answer)
        await waitIce()
        answerSdp = peer.localDescription?.sdp || answer.sdp || ''
      }

      const toWithTag = dlg.to.includes(';tag=') ? dlg.to : `${dlg.to};tag=${dlg.localTag}`
      const extra = [
        ...dlg.recordRouteList.map((rr) => `Record-Route: ${rr}`),
        contactHeader(),
        'Content-Type: application/sdp',
      ]
      sendRawResponse(200, 'OK', dlg.viaList, dlg.from, toWithTag, dlg.callId, dlg.cseq, extra, answerSdp)

      sipCallFailures = 0
      pendingInbound = null
      session.activeTarget = dlg.caller
      session.incomingCall = null
      onIncomingCall?.(null)
      onCallStateChange?.('IN_CALL')
    } catch (err) {
      sipCallFailures += 1
      const msg = err instanceof Error ? err.message : String(err || 'inbound_answer_failed')
      if (sipCallFailures >= 2) {
        recordDiagEvent({
          level: 'error',
          component: 'sip',
          errorCode: 'sip_call_failed',
          message: `SIP 接听连续失败 ${sipCallFailures} 次: ${msg}`,
        })
        void reportDiag({
          component: 'sip',
          errorCode: 'sip_call_failed',
          severity: 'critical',
          summary: `软电话通话建立连续失败 ${sipCallFailures} 次`,
          detail: msg,
        })
      }
      throw err
    }
  }

  const handleIncomingInvite = (parsed: ParsedSipMessage) => {
    const callId = parsed.headers['call-id'] || ''
    const fromHdr = parsed.headers['from'] || ''
    const toHdr = parsed.headers['to'] || ''
    const cseqHdr = parsed.headers['cseq'] || ''
    const viaList = parsed.headerList['via'] || []
    const recordRouteList = parsed.headerList['record-route'] || []

    // In-dialog re-INVITE from remote peer
    if (activeCallId && callId === activeCallId && pc) {
      void (async () => {
        try {
          await pc!.setRemoteDescription({ type: 'offer', sdp: parsed.body })
          const answer = await pc!.createAnswer()
          const waitIce = prepareFastIce(pc!, FAST_ICE_TIMEOUT_MS)
          await pc!.setLocalDescription(answer)
          await waitIce()
          const sdp = pc!.localDescription?.sdp || answer.sdp || ''
          const toWithTag = toHdr.includes(';tag=') ? toHdr : `${toHdr};tag=${localTag}`
          sendRawResponse(
            200,
            'OK',
            viaList,
            fromHdr,
            toWithTag,
            callId,
            cseqHdr,
            [contactHeader(), 'Content-Type: application/sdp'],
            sdp,
          )
        } catch {
          sendRawResponse(488, 'Not Acceptable Here', viaList, fromHdr, toHdr, callId, cseqHdr)
        }
      })()
      return
    }

    // New inbound INVITE
    localTag = randomHex(6)
    const toWithTag = toHdr.includes(';tag=') ? toHdr : `${toHdr};tag=${localTag}`
    const contactUri = extractUri(parsed.headers['contact'] || '', extractUri(fromHdr, ''))
    const caller = extractCaller(fromHdr)
    const xToneCallId = parsed.headers['x-tone-call-id'] || ''

    // Reverse Record-Route into Route header set for subsequent in-dialog requests
    dialogRouteSet = extractRouteSet(recordRouteList)
    activeCallId = callId
    activeCallRemoteUri = contactUri
    activeRemoteTag = extractTag(fromHdr)

    // Immediately reply 180 Ringing (echoing Record-Route per RFC 3261)
    sendRawResponse(
      180,
      'Ringing',
      viaList,
      fromHdr,
      toWithTag,
      callId,
      cseqHdr,
      [...recordRouteList.map((rr) => `Record-Route: ${rr}`), contactHeader()],
    )

    const dlg: PendingInboundDialog = {
      callId,
      cseq: cseqHdr,
      from: fromHdr,
      to: toWithTag,
      localTag,
      viaList,
      recordRouteList,
      contactUri,
      caller,
      sdpOffer: parsed.body,
    }
    pendingInbound = dlg

    const shouldAutoAnswer = consumeClaimedRedlineCall(callId, xToneCallId, fromHdr)
    const offerView: IncomingCallOffer = {
      callId,
      caller,
      autoAnswered: shouldAutoAnswer,
    }
    session.incomingCall = offerView
    onCallStateChange?.('RINGING')
    onIncomingCall?.(offerView)

    if (shouldAutoAnswer) {
      void answerInboundDialog(dlg).catch(() => {})
    }
  }

  const ensureSipWebSocket = async (wsUrl: string): Promise<WebSocket | null> => {
    if (typeof WebSocket === 'undefined' || !wsUrl) return null
    if (sipWs && sipWs.readyState === WebSocket.OPEN) return sipWs
    closeSipWs()
    return new Promise<WebSocket | null>((resolve) => {
      try {
        const ws = new WebSocket(wsUrl, 'sip')
        const timer = setTimeout(() => {
          resolve(null)
        }, 4000)
        ws.onopen = () => {
          clearTimeout(timer)
          reconnectAttempt = 0
          sipWs = ws
          startKeepalive()
          resolve(ws)
        }
        ws.onerror = () => {
          clearTimeout(timer)
          resolve(null)
        }
        ws.onclose = () => {
          if (sipWs === ws) sipWs = null
          scheduleReconnect()
        }
        ws.onmessage = (ev) => {
          const raw = String(ev.data)
          if (!raw.trim()) return
          const parsed = parseSipMessage(raw)
          if (!parsed) return
          if (parsed.isResponse) {
            const cseqHdr = parsed.headers['cseq'] || ''
            const waiter = pendingWaiters.get(cseqHdr)
            if (waiter && parsed.statusCode >= 200) {
              pendingWaiters.delete(cseqHdr)
              waiter(parsed)
            }
            return
          }
          if (parsed.method === 'INVITE') {
            handleIncomingInvite(parsed)
          } else if (parsed.method === 'ACK') {
            // Dialog confirmed by remote peer
          } else if (parsed.method === 'OPTIONS') {
            sendRawResponse(
              200,
              'OK',
              parsed.headerList['via'] || [],
              parsed.headers['from'] || '',
              parsed.headers['to'] || '',
              parsed.headers['call-id'] || '',
              parsed.headers['cseq'] || '',
            )
          } else if (parsed.method === 'CANCEL' && pendingInbound && parsed.headers['call-id'] === pendingInbound.callId) {
            sendRawResponse(
              200,
              'OK',
              parsed.headerList['via'] || [],
              parsed.headers['from'] || '',
              parsed.headers['to'] || '',
              parsed.headers['call-id'] || '',
              parsed.headers['cseq'] || '',
            )
            sendRawResponse(
              487,
              'Request Terminated',
              pendingInbound.viaList,
              pendingInbound.from,
              pendingInbound.to,
              pendingInbound.callId,
              pendingInbound.cseq,
            )
            resetDialog()
            onCallStateChange?.('IDLE')
          } else if (parsed.method === 'BYE' && parsed.headers['call-id'] === activeCallId) {
            sendRawResponse(
              200,
              'OK',
              parsed.headerList['via'] || [],
              parsed.headers['from'] || '',
              parsed.headers['to'] || '',
              parsed.headers['call-id'] || '',
              parsed.headers['cseq'] || '',
            )
            resetDialog()
            onCallStateChange?.('IDLE')
          }
        }
      } catch {
        resolve(null)
      }
    })
  }

  const sendSipRequest = async (
    method: string,
    requestUri: string,
    callId: string,
    toUri: string,
    extraHeaders: string[],
    body = '',
    waitForResponse = true,
  ): Promise<ParsedSipMessage | null> => {
    if (!currentCreds) return null
    const ws = await ensureSipWebSocket(currentCreds.sip_ws_url)
    if (!ws || ws.readyState !== WebSocket.OPEN) return null

    const domain = parseSipUriDomain(currentCreds.sip_uri)
    const seqNum = cseq
    cseq += 1
    const cseqVal = `${seqNum} ${method}`
    const branch = `z9hG4bK${randomHex(8)}`
    const bodyBytes = new TextEncoder().encode(body).byteLength
    const routeHeaders =
      callId === activeCallId && dialogRouteSet.length > 0
        ? dialogRouteSet.map((r) => `Route: ${r}`)
        : []
    const lines = [
      `${method} ${requestUri} SIP/2.0`,
      `Via: SIP/2.0/WSS ${domain};branch=${branch};rport`,
      'Max-Forwards: 70',
      `From: <sip:${currentCreds.ephemeral_user}@${domain}>;tag=${localTag}`,
      `To: <${toUri}>${activeRemoteTag && callId === activeCallId ? `;tag=${activeRemoteTag}` : ''}`,
      `Call-ID: ${callId}`,
      `CSeq: ${cseqVal}`,
      contactHeader(),
      ...routeHeaders,
      'User-Agent: Tone-Softphone/1.0',
      ...extraHeaders,
      `Content-Length: ${bodyBytes}`,
      '',
      body,
    ]
    const frame = lines.join('\r\n')

    if (!waitForResponse) {
      ws.send(frame)
      return null
    }

    return new Promise<ParsedSipMessage | null>((resolve) => {
      const timer = setTimeout(() => {
        pendingWaiters.delete(cseqVal)
        resolve(null)
      }, 4500)
      pendingWaiters.set(cseqVal, (resp) => {
        clearTimeout(timer)
        resolve(resp)
      })
      ws.send(frame)
    })
  }

  const sendSipRegister = async (expiresSec: number): Promise<boolean> => {
    if (!currentCreds) return false
    const domain = parseSipUriDomain(currentCreds.sip_uri)
    const reqUri = `sip:${domain}`
    const toUri = `sip:${currentCreds.ephemeral_user}@${domain}`
    const first = await sendSipRequest('REGISTER', reqUri, regCallId, toUri, [`Expires: ${expiresSec}`])
    if (!first) return false
    if (first.statusCode === 200) return true
    if (first.statusCode === 401 || first.statusCode === 407) {
      const challenge = first.headers['www-authenticate'] || first.headers['proxy-authenticate'] || ''
      const hdrName = first.statusCode === 401 ? 'Authorization' : 'Proxy-Authorization'
      const authVal = buildDigestHeader(
        challenge,
        'REGISTER',
        reqUri,
        currentCreds.ephemeral_user,
        currentCreds.ephemeral_pass,
      )
      const second = await sendSipRequest('REGISTER', reqUri, regCallId, toUri, [
        `Expires: ${expiresSec}`,
        `${hdrName}: ${authVal}`,
      ])
      return Boolean(second && second.statusCode === 200)
    }
    return false
  }

  const sendReInviteHold = async (held: boolean): Promise<void> => {
    if (!activeCallId || !activeCallRemoteUri || !currentCreds?.sip_ws_url) return
    let sdp = ''
    if (pc) {
      const offer = await pc.createOffer({ offerToReceiveAudio: true, offerToReceiveVideo: false })
      sdp = rewriteSdpDirection(offer.sdp || pc.localDescription?.sdp || '', held ? 'sendonly' : 'sendrecv')
      await pc.setLocalDescription({ type: 'offer', sdp })
    } else {
      sdp = rewriteSdpDirection(
        'v=0\r\no=- 0 2 IN IP4 127.0.0.1\r\ns=Tone\r\nt=0 0\r\nm=audio 9 RTP/SAVPF 111\r\na=sendrecv\r\n',
        held ? 'sendonly' : 'sendrecv',
      )
    }
    const resp = await sendSipRequest(
      'INVITE',
      activeCallRemoteUri,
      activeCallId,
      activeCallRemoteUri,
      ['Content-Type: application/sdp'],
      sdp,
    )
    if (resp && resp.statusCode === 200) {
      if (resp.body && pc) {
        await pc.setRemoteDescription({ type: 'answer', sdp: resp.body })
      }
      await sendSipRequest('ACK', activeCallRemoteUri, activeCallId, activeCallRemoteUri, [], '', false)
    }
  }

  const fetchCredsAndRegister = async (): Promise<{ seatState: SeatState; expiresInSec: number }> => {
    try {
      const creds = await apiFetch<SoftphoneCreds>('POST', '/api/v1/rtc/credentials', {}, true)
      currentCreds = creds
      const ttl = creds.ttl_sec || 90
      if (creds.sip_ws_url) {
        const regOk = await sendSipRegister(ttl)
        if (regOk) {
          sipRegFailures = 0
        } else {
          sipRegFailures += 1
          if (sipRegFailures >= 2) {
            recordDiagEvent({
              level: 'error',
              component: 'sip',
              errorCode: 'sip_register_failed',
              message: `SIP REGISTER 连续失败 ${sipRegFailures} 次`,
            })
            void reportDiag({
              component: 'sip',
              errorCode: 'sip_register_failed',
              severity: 'critical',
              summary: `软电话 SIP 注册连续失败 ${sipRegFailures} 次`,
              detail: `sip_ws_url=${creds.sip_ws_url}`,
            })
          }
        }
      } else {
        sipRegFailures = 0
      }
      session.registered = Boolean(creds.sip_uri && creds.ephemeral_user)
      onSeatChange?.('active_ready')
      return { seatState: 'active_ready', expiresInSec: ttl }
    } catch (err) {
      const code = (err as { code?: string })?.code
      if (code === 'seat_limit_reached') {
        session.registered = false
        onSeatChange?.('standby_queued')
        return { seatState: 'standby_queued', expiresInSec: 90 }
      }
      sipRegFailures += 1
      if (sipRegFailures >= 2) {
        const msg = err instanceof Error ? err.message : String(err || 'sip_register_error')
        recordDiagEvent({
          level: 'error',
          component: 'sip',
          errorCode: 'sip_register_failed',
          message: `SIP 注册连续失败 ${sipRegFailures} 次: ${msg}`,
        })
        void reportDiag({
          component: 'sip',
          errorCode: 'sip_register_failed',
          severity: 'critical',
          summary: `软电话 SIP 注册连续失败 ${sipRegFailures} 次`,
          detail: msg,
        })
      }
      throw err
    }
  }

  const applyGain = (percent: number) => {
    session.gain = Math.max(0, Math.min(100, percent))
    if (gainNode) {
      gainNode.gain.value = (session.gain / 100) * 2
    }
  }

  const setupPeerConnectionOffer = async (): Promise<string> => {
    const peer = await attachMediaPeer()
    if (!peer) return ''
    const offer = await peer.createOffer({ offerToReceiveAudio: true, offerToReceiveVideo: false })
    const waitIce = prepareFastIce(peer, FAST_ICE_TIMEOUT_MS)
    await peer.setLocalDescription(offer)
    await waitIce()
    return peer.localDescription?.sdp || offer.sdp || ''
  }

  return {
    available: true,
    getSession: () => ({
      ...session,
      dtmfHistory: [...session.dtmfHistory],
      incomingCall: session.incomingCall ? { ...session.incomingCall } : null,
    }),
    register: async () => {
      intentionalClose = false
      const res = await fetchCredsAndRegister()
      if (renewTimer) clearInterval(renewTimer)
      // 90s dynamic SIP/TURN credentials renewed silently every 60s without dropping active SRTP media
      renewTimer = setInterval(() => {
        if (!session.registered) return
        void fetchCredsAndRegister().catch(() => {})
      }, 60_000)
      return res
    },
    unregister: async () => {
      intentionalClose = true
      const wasRegistered = session.registered
      clearTimers()
      if (activeCallId && activeCallRemoteUri) {
        try {
          await sendSipRequest('BYE', activeCallRemoteUri, activeCallId, activeCallRemoteUri, [], '', false)
        } catch {
          // ignore
        }
      }
      if (wasRegistered && currentCreds?.sip_ws_url) {
        try {
          await sendSipRegister(0)
        } catch {
          // ignore
        }
      }
      resetDialog()
      closeSipWs()
      session.registered = false
      currentCreds = null
      if (wasRegistered) {
        await apiFetch('POST', '/api/v1/rtc/presence', { state: 'offline' }, true)
      }
      onSeatChange?.('offline')
    },
    dial: async (target: string) => {
      try {
        if (!currentCreds) {
          await fetchCredsAndRegister()
        }
        session.activeTarget = target
        if (currentCreds) {
          const domain = parseSipUriDomain(currentCreds.sip_uri)
          const targetUri = target.startsWith('sip:') ? target : `sip:${target}@${domain}`
          activeCallId = `${randomHex(10)}@tone.client`
          activeCallRemoteUri = targetUri
          activeRemoteTag = ''
          dialogRouteSet = []

          const sdpOffer = await setupPeerConnectionOffer()
          if (currentCreds.sip_ws_url && sdpOffer) {
            let resp = await sendSipRequest(
              'INVITE',
              targetUri,
              activeCallId,
              targetUri,
              ['Content-Type: application/sdp'],
              sdpOffer,
            )
            if (resp && (resp.statusCode === 401 || resp.statusCode === 407)) {
              const challenge = resp.headers['www-authenticate'] || resp.headers['proxy-authenticate'] || ''
              const hdrName = resp.statusCode === 401 ? 'Authorization' : 'Proxy-Authorization'
              const authVal = buildDigestHeader(
                challenge,
                'INVITE',
                targetUri,
                currentCreds.ephemeral_user,
                currentCreds.ephemeral_pass,
              )
              resp = await sendSipRequest(
                'INVITE',
                targetUri,
                activeCallId,
                targetUri,
                ['Content-Type: application/sdp', `${hdrName}: ${authVal}`],
                sdpOffer,
              )
            }
            if (resp && resp.statusCode === 200) {
              sipCallFailures = 0
              const toHdr = resp.headers['to'] || ''
              const tag = extractTag(toHdr)
              if (tag) activeRemoteTag = tag
              const rrList = resp.headerList['record-route'] || []
              if (rrList.length > 0) {
                dialogRouteSet = extractRouteSet(rrList)
              }
              if (resp.headers['contact']) {
                activeCallRemoteUri = extractUri(resp.headers['contact'], targetUri)
              }
              if (resp.body && pc) {
                await pc.setRemoteDescription({ type: 'answer', sdp: resp.body })
              }
              await sendSipRequest('ACK', activeCallRemoteUri, activeCallId, targetUri, [], '', false)
            } else {
              sipCallFailures += 1
              if (sipCallFailures >= 2) {
                const statusInfo = resp ? `SIP ${resp.statusCode} ${resp.reason}` : 'INVITE_TIMEOUT'
                recordDiagEvent({
                  level: 'error',
                  component: 'sip',
                  errorCode: 'sip_call_failed',
                  message: `外呼 INVITE 连续失败 ${sipCallFailures} 次: ${statusInfo}`,
                })
                void reportDiag({
                  component: 'sip',
                  errorCode: 'sip_call_failed',
                  severity: 'critical',
                  summary: `软电话外呼连续失败 ${sipCallFailures} 次`,
                  detail: statusInfo,
                })
              }
            }
          }
        }
        await apiFetch('POST', '/api/v1/rtc/presence', { state: 'active_ready' }, true)
      } catch (err) {
        sipCallFailures += 1
        if (sipCallFailures >= 2) {
          const msg = err instanceof Error ? err.message : String(err || 'dial_failed')
          recordDiagEvent({
            level: 'error',
            component: 'sip',
            errorCode: 'sip_call_failed',
            message: `外呼异常连续失败 ${sipCallFailures} 次: ${msg}`,
          })
          void reportDiag({
            component: 'sip',
            errorCode: 'sip_call_failed',
            severity: 'critical',
            summary: `软电话外呼连续失败 ${sipCallFailures} 次`,
            detail: msg,
          })
        }
        throw err
      }
    },
    answerIncoming: async () => {
      if (!pendingInbound) return
      await answerInboundDialog(pendingInbound)
    },
    rejectIncoming: async () => {
      if (!pendingInbound) return
      sendRawResponse(
        486,
        'Busy Here',
        pendingInbound.viaList,
        pendingInbound.from,
        pendingInbound.to,
        pendingInbound.callId,
        pendingInbound.cseq,
      )
      resetDialog()
      onCallStateChange?.('IDLE')
    },
    hangup: async () => {
      if (pendingInbound) {
        sendRawResponse(
          486,
          'Busy Here',
          pendingInbound.viaList,
          pendingInbound.from,
          pendingInbound.to,
          pendingInbound.callId,
          pendingInbound.cseq,
        )
      } else if (activeCallId && activeCallRemoteUri) {
        try {
          await sendSipRequest('BYE', activeCallRemoteUri, activeCallId, activeCallRemoteUri, [], '', false)
        } catch {
          // ignore
        }
      }
      resetDialog()
      await apiFetch('POST', '/api/v1/rtc/presence', { state: 'active_ready' }, true)
    },
    toggleMute: () => {
      session.muted = !session.muted
      if (localStream) {
        for (const track of localStream.getAudioTracks()) {
          track.enabled = !session.muted
        }
      }
      return session.muted
    },
    toggleHold: () => {
      session.held = !session.held
      if (pc && typeof pc.getTransceivers === 'function') {
        for (const transceiver of pc.getTransceivers()) {
          transceiver.direction = session.held ? 'sendonly' : 'sendrecv'
        }
      }
      if (gainNode) {
        gainNode.gain.value = session.held ? 0 : (session.gain / 100) * 2
      }
      if (activeCallId && activeCallRemoteUri) {
        void sendReInviteHold(session.held).catch(() => {})
      }
      return session.held
    },
    setGain: (percent: number) => {
      applyGain(percent)
    },
    sendDtmf: (digit: string) => {
      session.dtmfHistory.push(digit)
      if (dtmfSender && dtmfSender.canInsertDTMF) {
        dtmfSender.insertDTMF(digit, 100, 70)
      }
    },
    subscribeDevices: (onHotplug: (devices: MediaDeviceInfo[]) => void) => {
      if (typeof navigator === 'undefined' || !navigator.mediaDevices) {
        return () => {}
      }
      let prevCount = -1
      const inspect = async () => {
        try {
          const list = await navigator.mediaDevices.enumerateDevices()
          const audioDevices = list.filter((d) => d.kind === 'audioinput' || d.kind === 'audiooutput')
          if (prevCount !== -1 && audioDevices.length < prevCount) {
            onDeviceNotice?.('检测到耳麦或音频设备已拔出，请确认默认输出通道')
          }
          prevCount = audioDevices.length
          onHotplug(audioDevices)
        } catch {
          onDeviceNotice?.('音频设备枚举受限，请检查系统麦克风权限')
        }
      }
      void inspect()
      const handler = () => void inspect()
      navigator.mediaDevices.addEventListener?.('devicechange', handler)
      return () => {
        navigator.mediaDevices.removeEventListener?.('devicechange', handler)
      }
    },
  }
}
