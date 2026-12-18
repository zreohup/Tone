// @vitest-environment node
import { afterEach, describe, expect, it } from 'vitest'
import { clearClaimedRedlineCalls, markClaimedRedlineCall } from '../rtc/offhook'
import {
  createSoftphoneController,
  extractRouteSet,
  FAST_ICE_TIMEOUT_MS,
  parseSipMessage,
  rewriteSdpDirection,
  waitForFastIce,
} from '../rtc/softphone'

class FakeWebSocket {
  static OPEN = 1
  static instances: FakeWebSocket[] = []
  readyState = FakeWebSocket.OPEN
  sent: string[] = []
  onopen: (() => void) | null = null
  onclose: (() => void) | null = null
  onerror: (() => void) | null = null
  onmessage: ((ev: { data: string }) => void) | null = null

  constructor(
    public url: string,
    public protocol?: string,
  ) {
    FakeWebSocket.instances.push(this)
    queueMicrotask(() => {
      this.onopen?.()
    })
  }

  send(data: string) {
    this.sent.push(data)
    // Auto-acknowledge REGISTER with 200 OK
    if (data.startsWith('REGISTER ')) {
      const parsed = parseSipMessage(data)
      if (parsed) {
        queueMicrotask(() => {
          this.emitServerMessage(
            [
              'SIP/2.0 200 OK',
              `Via: ${parsed.headers['via'] || ''}`,
              `From: ${parsed.headers['from'] || ''}`,
              `To: ${parsed.headers['to'] || ''};tag=srvreg`,
              `Call-ID: ${parsed.headers['call-id'] || ''}`,
              `CSeq: ${parsed.headers['cseq'] || ''}`,
              'Content-Length: 0',
              '',
              '',
            ].join('\r\n'),
          )
        })
      }
    }
    // Auto-acknowledge in-dialog re-INVITE with 200 OK
    if (data.startsWith('INVITE ')) {
      const parsed = parseSipMessage(data)
      if (parsed) {
        const answerSdp = parsed.body.replace('a=sendonly', 'a=recvonly')
        queueMicrotask(() => {
          this.emitServerMessage(
            [
              'SIP/2.0 200 OK',
              `Via: ${parsed.headers['via'] || ''}`,
              `From: ${parsed.headers['from'] || ''}`,
              `To: ${parsed.headers['to'] || ''}`,
              `Call-ID: ${parsed.headers['call-id'] || ''}`,
              `CSeq: ${parsed.headers['cseq'] || ''}`,
              'Content-Type: application/sdp',
              `Content-Length: ${answerSdp.length}`,
              '',
              answerSdp,
            ].join('\r\n'),
          )
        })
      }
    }
  }

  close() {
    this.readyState = 3
  }

  emitServerMessage(raw: string) {
    this.onmessage?.({ data: raw })
  }
}

class FakeRTCPeerConnection {
  iceGatheringState: RTCIceGatheringState = 'gathering'
  localDescription: { type: string; sdp: string } | null = null
  remoteDescription: { type: string; sdp: string } | null = null
  onicegatheringstatechange: (() => void) | null = null
  onicecandidate: ((ev: { candidate: { candidate: string; type?: string } | null }) => void) | null = null
  ontrack: ((ev: { streams: unknown[] }) => void) | null = null
  transceivers = [{ direction: 'sendrecv' as RTCRtpTransceiverDirection }]

  async setRemoteDescription(desc: { type: string; sdp: string }) {
    this.remoteDescription = desc
  }

  async createAnswer() {
    return {
      type: 'answer',
      sdp: 'v=0\r\no=- 1 2 IN IP4 127.0.0.1\r\ns=ToneAnswer\r\nt=0 0\r\nm=audio 9 RTP/SAVPF 111\r\na=sendrecv\r\n',
    }
  }

  async createOffer() {
    return {
      type: 'offer',
      sdp: 'v=0\r\no=- 1 3 IN IP4 127.0.0.1\r\ns=ToneOffer\r\nt=0 0\r\nm=audio 9 RTP/SAVPF 111\r\na=sendrecv\r\n',
    }
  }

  async setLocalDescription(desc: { type: string; sdp: string }) {
    this.localDescription = desc
    // Emit an immediate host candidate so fast ICE resolves right away
    queueMicrotask(() => {
      this.onicecandidate?.({
        candidate: { candidate: 'candidate:1 1 UDP 2122260223 10.0.0.5 54321 typ host', type: 'host' },
      })
    })
  }

  getTransceivers() {
    return this.transceivers
  }

  close() {}
}

describe('softphone inbound INVITE, re-INVITE hold, and fast ICE', () => {
  const g = globalThis as unknown as Record<string, unknown>
  const origWebSocket = g.WebSocket
  const origRTCPeerConnection = g.RTCPeerConnection
  const origFetch = g.fetch

  afterEach(() => {
    FakeWebSocket.instances = []
    clearClaimedRedlineCalls()
    g.WebSocket = origWebSocket
    g.RTCPeerConnection = origRTCPeerConnection
    g.fetch = origFetch
  })

  it('reverses Record-Route into Route set and rewrites SDP hold direction', () => {
    const routes = extractRouteSet([
      '<sip:proxy1.tone.internal;lr>, <sip:proxy2.tone.internal;lr>',
      '<sip:edge.tone.internal:5061;transport=tls;lr>',
    ])
    expect(routes).toEqual([
      '<sip:edge.tone.internal:5061;transport=tls;lr>',
      '<sip:proxy2.tone.internal;lr>',
      '<sip:proxy1.tone.internal;lr>',
    ])

    const baseSdp = 'v=0\r\nm=audio 9 RTP/SAVPF 111\r\na=sendrecv\r\n'
    expect(rewriteSdpDirection(baseSdp, 'sendonly')).toContain('a=sendonly')
    expect(rewriteSdpDirection(rewriteSdpDirection(baseSdp, 'sendonly'), 'sendrecv')).toContain('a=sendrecv')
  })

  it('handles inbound INVITE (180 Ringing + 200 OK SDP Answer + Route set) and re-INVITE hold', async () => {
    g.WebSocket = FakeWebSocket
    g.RTCPeerConnection = FakeRTCPeerConnection
    g.fetch = async (url: string) => ({
      ok: true,
      status: 200,
      text: async () =>
        url.includes('/rtc/credentials')
          ? JSON.stringify({
              sip_uri: 'sip:agent01@sip.tone.internal',
              sip_ws_url: 'wss://sip.tone.internal:8443/ws',
              ephemeral_user: '1799999999:u1_d1',
              ephemeral_pass: 'secret123',
              ttl_sec: 90,
              turn_servers: ['turn:turn.tone.internal:3478'],
            })
          : '{}',
    })

    const incomingOffers: Array<{ callId: string; caller: string; autoAnswered: boolean } | null> = []
    const callStates: string[] = []
    const ctrl = createSoftphoneController(
      undefined,
      undefined,
      (offer) => incomingOffers.push(offer),
      (st) => callStates.push(st),
    )

    await ctrl.register()
    const ws = FakeWebSocket.instances[0]
    expect(ws).toBeTruthy()
    expect(ws.protocol).toBe('sip')

    const offerSdp =
      'v=0\r\no=fs 1 1 IN IP4 10.0.0.2\r\ns=FS\r\nt=0 0\r\nm=audio 16384 RTP/SAVPF 111\r\na=sendrecv\r\n'
    const inboundInvite = [
      'INVITE sip:1799999999:u1_d1@sip.tone.internal SIP/2.0',
      'Via: SIP/2.0/WSS kamailio.tone.internal;branch=z9hG4bK-in-1',
      'Record-Route: <sip:kamailio.tone.internal;lr>',
      'Record-Route: <sip:fs.tone.internal;lr>',
      'From: <sip:+8613800138831@fs.tone.internal>;tag=fs-tag-1',
      'To: <sip:1799999999:u1_d1@sip.tone.internal>',
      'Call-ID: call-inbound-101',
      'CSeq: 1 INVITE',
      'Contact: <sip:fs@10.0.0.2:5060>',
      'Content-Type: application/sdp',
      `Content-Length: ${offerSdp.length}`,
      '',
      offerSdp,
    ].join('\r\n')

    ws.emitServerMessage(inboundInvite)

    // 1. Immediate 180 Ringing sent with echoed Record-Route
    const ringing = ws.sent.find((m) => m.startsWith('SIP/2.0 180 Ringing'))
    expect(ringing).toBeTruthy()
    expect(ringing).toContain('Record-Route: <sip:kamailio.tone.internal;lr>')
    expect(ringing).toContain('Record-Route: <sip:fs.tone.internal;lr>')
    expect(incomingOffers[0]?.callId).toBe('call-inbound-101')
    expect(incomingOffers[0]?.autoAnswered).toBe(false)

    // 2. Manual answer sends 200 OK with SDP Answer
    await ctrl.answerIncoming()
    const ok200 = ws.sent.find((m) => m.startsWith('SIP/2.0 200 OK') && m.includes('v=0'))
    expect(ok200).toBeTruthy()
    expect(ok200).toContain('Content-Type: application/sdp')
    expect(ok200).toContain('s=ToneAnswer')
    expect(callStates).toContain('IN_CALL')

    // 3. Receive ACK
    ws.emitServerMessage(
      [
        'ACK sip:1799999999:u1_d1@sip.tone.internal SIP/2.0',
        'Via: SIP/2.0/WSS kamailio.tone.internal;branch=z9hG4bK-ack-1',
        'From: <sip:+8613800138831@fs.tone.internal>;tag=fs-tag-1',
        'To: <sip:1799999999:u1_d1@sip.tone.internal>;tag=local',
        'Call-ID: call-inbound-101',
        'CSeq: 1 ACK',
        'Content-Length: 0',
        '',
        '',
      ].join('\r\n'),
    )

    // 4. toggleHold sends real in-dialog re-INVITE with a=sendonly and reversed Route headers
    expect(ctrl.toggleHold()).toBe(true)
    await new Promise((r) => setTimeout(r, 20))
    const holdReInvite = ws.sent.find((m) => m.startsWith('INVITE sip:fs@10.0.0.2:5060') && m.includes('a=sendonly'))
    expect(holdReInvite).toBeTruthy()
    const idxFs = holdReInvite!.indexOf('Route: <sip:fs.tone.internal;lr>')
    const idxKam = holdReInvite!.indexOf('Route: <sip:kamailio.tone.internal;lr>')
    expect(idxFs).toBeGreaterThan(0)
    expect(idxKam).toBeGreaterThan(idxFs)

    // 5. Unhold sends re-INVITE with a=sendrecv
    expect(ctrl.toggleHold()).toBe(false)
    await new Promise((r) => setTimeout(r, 20))
    const unholdReInvite = ws.sent.find((m) => m.startsWith('INVITE sip:fs@10.0.0.2:5060') && m.includes('a=sendrecv'))
    expect(unholdReInvite).toBeTruthy()

    await ctrl.unregister()
  })

  it('auto-answers inbound INVITE in <100ms when matching redline call was claimed', async () => {
    g.WebSocket = FakeWebSocket
    g.RTCPeerConnection = FakeRTCPeerConnection
    g.fetch = async () => ({
      ok: true,
      status: 200,
      text: async () =>
        JSON.stringify({
          sip_uri: 'sip:agent01@sip.tone.internal',
          sip_ws_url: 'wss://sip.tone.internal:8443/ws',
          ephemeral_user: '1799999999:u1_d1',
          ephemeral_pass: 'secret123',
          ttl_sec: 90,
          turn_servers: [],
        }),
    })

    const ctrl = createSoftphoneController()
    await ctrl.register()
    const ws = FakeWebSocket.instances[0]

    markClaimedRedlineCall('redline-call-999')
    const t0 = performance.now()
    const offerSdp = 'v=0\r\nm=audio 16384 RTP/SAVPF 111\r\na=sendrecv\r\n'
    ws.emitServerMessage(
      [
        'INVITE sip:1799999999:u1_d1@sip.tone.internal SIP/2.0',
        'Via: SIP/2.0/WSS kamailio.tone.internal;branch=z9hG4bK-rl-1',
        'From: <sip:+8613800138831@fs.tone.internal>;tag=rl-1',
        'To: <sip:1799999999:u1_d1@sip.tone.internal>',
        'Call-ID: sip-leg-redline-999',
        'X-Tone-Call-ID: redline-call-999',
        'CSeq: 1 INVITE',
        'Contact: <sip:fs@10.0.0.2:5060>',
        'Content-Type: application/sdp',
        `Content-Length: ${offerSdp.length}`,
        '',
        offerSdp,
      ].join('\r\n'),
    )

    await new Promise((r) => setTimeout(r, 30))
    const elapsed = performance.now() - t0
    expect(elapsed).toBeLessThan(100)
    expect(ws.sent.some((m) => m.startsWith('SIP/2.0 180 Ringing'))).toBe(true)
    expect(ws.sent.some((m) => m.startsWith('SIP/2.0 200 OK') && m.includes('s=ToneAnswer'))).toBe(true)

    await ctrl.unregister()
  })

  it('caps ICE gathering at <=150ms when no candidates arrive and resolves immediately on first usable candidate', async () => {
    expect(FAST_ICE_TIMEOUT_MS).toBeLessThanOrEqual(150)

    // Case 1: Immediate resolve on first srflx candidate
    const fastPeer = {
      iceGatheringState: 'gathering',
      onicegatheringstatechange: null as (() => void) | null,
      onicecandidate: null as ((ev: { candidate: { candidate: string; type?: string } | null }) => void) | null,
    }
    const tFast = performance.now()
    const pFast = waitForFastIce(fastPeer as unknown as RTCPeerConnection, FAST_ICE_TIMEOUT_MS)
    fastPeer.onicecandidate?.({
      candidate: { candidate: 'candidate:2 1 UDP 1686052607 203.0.113.5 40000 typ srflx', type: 'srflx' },
    })
    await pFast
    expect(performance.now() - tFast).toBeLessThan(50)

    // Case 2: Slow/stalled ICE capped at 150ms
    const stalledPeer = {
      iceGatheringState: 'gathering',
      onicegatheringstatechange: null as (() => void) | null,
      onicecandidate: null as ((ev: { candidate: unknown }) => void) | null,
    }
    const tCap = performance.now()
    await waitForFastIce(stalledPeer as unknown as RTCPeerConnection, FAST_ICE_TIMEOUT_MS)
    const capElapsed = performance.now() - tCap
    expect(capElapsed).toBeGreaterThanOrEqual(130)
    expect(capElapsed).toBeLessThan(260)
  })
})
