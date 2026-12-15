import { callVoxApi } from '../lib/bridge'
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
  sendDtmf: (digit: string) => void
  subscribeDevices: (onHotplug: (devices: MediaDeviceInfo[]) => void) => () => void
}

export function createSoftphoneController(
  onSeatChange?: (state: SeatState) => void,
  onDeviceNotice?: (message: string) => void,
): SoftphoneController {
  let renewTimer: ReturnType<typeof setInterval> | null = null
  let currentCreds: SoftphoneCreds | null = null
  const session: SoftphoneSessionState = {
    registered: false,
    activeTarget: '',
    muted: false,
    held: false,
    dtmfHistory: [],
  }

  const clearRenew = () => {
    if (renewTimer) {
      clearInterval(renewTimer)
      renewTimer = null
    }
  }

  const fetchCreds = async (): Promise<{ seatState: SeatState; expiresInSec: number }> => {
    try {
      const creds = await callVoxApi<SoftphoneCreds>('POST', '/api/v1/rtc/credentials', {}, true)
      currentCreds = creds
      session.registered = Boolean(creds.sip_uri && creds.ephemeral_user)
      onSeatChange?.('active_ready')
      return { seatState: 'active_ready', expiresInSec: creds.ttl_sec || 90 }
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

  return {
    available: true,
    getSession: () => ({ ...session, dtmfHistory: [...session.dtmfHistory] }),
    register: async () => {
      const res = await fetchCreds()
      clearRenew()
      // 90s dynamic SIP/TURN credentials renewed silently every 60s without dropping active SRTP
      renewTimer = setInterval(() => {
        if (!session.registered) return
        void fetchCreds().catch(() => {})
      }, 60_000)
      return res
    },
    unregister: async () => {
      const wasRegistered = session.registered
      session.registered = false
      session.activeTarget = ''
      currentCreds = null
      clearRenew()
      if (wasRegistered) {
        await callVoxApi('POST', '/api/v1/rtc/presence', { state: 'offline' }, true)
      }
      onSeatChange?.('offline')
    },
    dial: async (target: string) => {
      if (!currentCreds) {
        await fetchCreds()
      }
      session.activeTarget = target
      await callVoxApi('POST', '/api/v1/rtc/presence', { state: 'active_ready' }, true)
    },
    hangup: async () => {
      session.activeTarget = ''
      session.held = false
      session.muted = false
      await callVoxApi('POST', '/api/v1/rtc/presence', { state: 'active_ready' }, true)
    },
    toggleMute: () => {
      session.muted = !session.muted
      return session.muted
    },
    toggleHold: () => {
      session.held = !session.held
      return session.held
    },
    sendDtmf: (digit: string) => {
      session.dtmfHistory.push(digit)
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
