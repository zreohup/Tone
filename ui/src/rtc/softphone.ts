import { apiFetch } from '../lib/bridge'
import type { SeatState } from '../lib/types'

export const SOFTPHONE_AVAILABLE = true

export interface SoftphoneCreds {
  sip_uri: string
  sip_ws_url: string
  ephemeral_user: string
  ephemeral_pass: string
  ttl_sec: number
  turn_servers: string[]
}

export interface SoftphoneSessionState {
  registered: boolean
  activeTarget: string
  muted: boolean
  held: boolean
  gain: number
  dtmfHistory: string[]
}

export interface SoftphoneController {
  available: boolean
  getSession: () => SoftphoneSessionState
  register: () => Promise<{ seatState: SeatState; expiresInSec: number }>
  unregister: () => Promise<void>
  dial: (target: string) => Promise<void>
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
  body: string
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
  return hostPart.split(/[;:]/)[0] || 'vox.local'
}

function parseSipMessage(raw: string): ParsedSipMessage | null {
  const splitIdx = raw.indexOf('\r\n\r\n')
  const head = splitIdx >= 0 ? raw.slice(0, splitIdx) : raw
  const body = splitIdx >= 0 ? raw.slice(splitIdx + 4) : ''
  const lines = head.split('\r\n')
  if (lines.length === 0 || !lines[0]) return null

  const first = lines[0]
  const headers: Record<string, string> = {}
  for (let i = 1; i < lines.length; i += 1) {
    const colon = lines[i].indexOf(':')
    if (colon > 0) {
      headers[lines[i].slice(0, colon).trim().toLowerCase()] = lines[i].slice(colon + 1).trim()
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
    body,
  }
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
): SoftphoneController {
  let renewTimer: ReturnType<typeof setInterval> | null = null
  let currentCreds: SoftphoneCreds | null = null
  let sipWs: WebSocket | null = null
  let cseq = 1
  const regCallId = `${randomHex(10)}@vox.client`
  const fromTag = randomHex(6)

  let activeCallId = ''
  let activeCallRemoteUri = ''
  let activeRemoteTag = ''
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
  }

  const clearRenew = () => {
    if (renewTimer) {
      clearInterval(renewTimer)
      renewTimer = null
    }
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
          sipWs = ws
          resolve(ws)
        }
        ws.onerror = () => {
          clearTimeout(timer)
          resolve(null)
        }
        ws.onclose = () => {
          if (sipWs === ws) sipWs = null
        }
        ws.onmessage = (ev) => {
          const parsed = parseSipMessage(String(ev.data))
          if (!parsed) return
          if (parsed.isResponse) {
            const cseqHdr = parsed.headers['cseq'] || ''
            const waiter = pendingWaiters.get(cseqHdr)
            if (waiter && parsed.statusCode >= 200) {
              pendingWaiters.delete(cseqHdr)
              waiter(parsed)
            }
          } else if (parsed.method === 'BYE' && parsed.headers['call-id'] === activeCallId) {
            // Acknowledge remote BYE and tear down media cleanly
            const ok200 = [
              'SIP/2.0 200 OK',
              `Via: ${parsed.headers['via'] || ''}`,
              `From: ${parsed.headers['from'] || ''}`,
              `To: ${parsed.headers['to'] || ''}`,
              `Call-ID: ${parsed.headers['call-id'] || ''}`,
              `CSeq: ${parsed.headers['cseq'] || ''}`,
              'Content-Length: 0',
              '',
              '',
            ].join('\r\n')
            try {
              ws.send(ok200)
            } catch {
              // ignore
            }
            cleanupMedia()
            activeCallId = ''
            activeCallRemoteUri = ''
            activeRemoteTag = ''
            session.activeTarget = ''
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
    const lines = [
      `${method} ${requestUri} SIP/2.0`,
      `Via: SIP/2.0/WSS ${domain};branch=${branch};rport`,
      'Max-Forwards: 70',
      `From: <sip:${currentCreds.ephemeral_user}@${domain}>;tag=${fromTag}`,
      `To: <${toUri}>${activeRemoteTag && callId === activeCallId ? `;tag=${activeRemoteTag}` : ''}`,
      `Call-ID: ${callId}`,
      `CSeq: ${cseqVal}`,
      `Contact: <sip:${currentCreds.ephemeral_user}@${domain};transport=ws>`,
      'User-Agent: Vox-Softphone/1.0',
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

  const fetchCredsAndRegister = async (): Promise<{ seatState: SeatState; expiresInSec: number }> => {
    try {
      const creds = await apiFetch<SoftphoneCreds>('POST', '/api/v1/rtc/credentials', {}, true)
      currentCreds = creds
      const ttl = creds.ttl_sec || 90
      // Perform RFC 7118 SIP REGISTER over WSS without tearing down any active RTCPeerConnection
      if (creds.sip_ws_url) {
        await sendSipRegister(ttl)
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
      throw err
    }
  }

  const applyGain = (percent: number) => {
    session.gain = Math.max(0, Math.min(100, percent))
    if (gainNode) {
      gainNode.gain.value = (session.gain / 100) * 2
    }
  }

  const setupPeerConnection = async (): Promise<string> => {
    if (typeof RTCPeerConnection === 'undefined') return ''
    cleanupMedia()

    const iceServers: RTCIceServer[] = (currentCreds?.turn_servers ?? []).map((url) => ({
      urls: url,
      username: currentCreds?.ephemeral_user,
      credential: currentCreds?.ephemeral_pass,
    }))
    pc = new RTCPeerConnection({ iceServers })

    // Capture microphone via getUserMedia and wire WebAudio GainNode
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
      } catch {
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

    const offer = await pc.createOffer({ offerToReceiveAudio: true, offerToReceiveVideo: false })
    await pc.setLocalDescription(offer)

    // Wait briefly for ICE gathering to include srflx/relay candidates
    await new Promise<void>((resolve) => {
      if (!pc || pc.iceGatheringState === 'complete') {
        resolve()
        return
      }
      const timer = setTimeout(resolve, 800)
      pc.onicegatheringstatechange = () => {
        if (pc?.iceGatheringState === 'complete') {
          clearTimeout(timer)
          resolve()
        }
      }
    })

    return pc.localDescription?.sdp || offer.sdp || ''
  }

  return {
    available: true,
    getSession: () => ({ ...session, dtmfHistory: [...session.dtmfHistory] }),
    register: async () => {
      const res = await fetchCredsAndRegister()
      clearRenew()
      // 90s dynamic SIP/TURN credentials renewed silently every 60s without dropping active SRTP media
      renewTimer = setInterval(() => {
        if (!session.registered) return
        void fetchCredsAndRegister().catch(() => {})
      }, 60_000)
      return res
    },
    unregister: async () => {
      const wasRegistered = session.registered
      clearRenew()
      if (activeCallId) {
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
      cleanupMedia()
      closeSipWs()
      session.registered = false
      session.activeTarget = ''
      activeCallId = ''
      activeCallRemoteUri = ''
      activeRemoteTag = ''
      currentCreds = null
      if (wasRegistered) {
        await apiFetch('POST', '/api/v1/rtc/presence', { state: 'offline' }, true)
      }
      onSeatChange?.('offline')
    },
    dial: async (target: string) => {
      if (!currentCreds) {
        await fetchCredsAndRegister()
      }
      session.activeTarget = target
      if (currentCreds) {
        const domain = parseSipUriDomain(currentCreds.sip_uri)
        const targetUri = target.startsWith('sip:') ? target : `sip:${target}@${domain}`
        activeCallId = `${randomHex(10)}@vox.client`
        activeCallRemoteUri = targetUri
        activeRemoteTag = ''

        const sdpOffer = await setupPeerConnection()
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
            const toHdr = resp.headers['to'] || ''
            const tagMatch = toHdr.match(/;tag=([^;\s]+)/i)
            if (tagMatch) activeRemoteTag = tagMatch[1]
            if (resp.body && pc) {
              await pc.setRemoteDescription({ type: 'answer', sdp: resp.body })
            }
            await sendSipRequest('ACK', targetUri, activeCallId, targetUri, [], '', false)
          }
        }
      }
      await apiFetch('POST', '/api/v1/rtc/presence', { state: 'active_ready' }, true)
    },
    hangup: async () => {
      if (activeCallId && activeCallRemoteUri) {
        try {
          await sendSipRequest('BYE', activeCallRemoteUri, activeCallId, activeCallRemoteUri, [], '', false)
        } catch {
          // ignore
        }
      }
      cleanupMedia()
      activeCallId = ''
      activeCallRemoteUri = ''
      activeRemoteTag = ''
      session.activeTarget = ''
      session.held = false
      session.muted = false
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
      if (pc) {
        for (const transceiver of pc.getTransceivers()) {
          transceiver.direction = session.held ? 'sendonly' : 'sendrecv'
        }
      }
      if (gainNode) {
        gainNode.gain.value = session.held ? 0 : (session.gain / 100) * 2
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
