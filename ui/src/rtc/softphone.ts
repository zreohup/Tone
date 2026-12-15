import { callVoxApi } from '../lib/bridge'
import type { SeatState } from '../lib/types'

export const SOFTPHONE_AVAILABLE = true

export interface SoftphoneCreds {
  sipUri: string
  realm: string
  username: string
  hmacSecret: string
  turnServers: string[]
  expiresInSec: number
  seatState: SeatState
}

export interface SoftphoneController {
  available: boolean
  register: () => Promise<{ seatState: SeatState; expiresInSec: number }>
  unregister: () => Promise<void>
  dial: (target: string, routeId?: string) => Promise<void>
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
  let muted = false
  let held = false
  let active = false

  const clearRenew = () => {
    if (renewTimer) {
      clearInterval(renewTimer)
      renewTimer = null
    }
  }

  const fetchCreds = async (): Promise<{ seatState: SeatState; expiresInSec: number }> => {
    try {
      const creds = await callVoxApi<SoftphoneCreds>('POST', '/api/v1/rtc/credentials', {}, true)
      onSeatChange?.(creds.seatState)
      return { seatState: creds.seatState, expiresInSec: creds.expiresInSec || 90 }
    } catch (err) {
      const code = (err as { code?: string })?.code
      if (code === 'seat_limit_reached') {
        onSeatChange?.('standby_queued')
        return { seatState: 'standby_queued', expiresInSec: 90 }
      }
      throw err
    }
  }

  return {
    available: true,
    register: async () => {
      const res = await fetchCreds()
      active = res.seatState === 'active_ready'
      clearRenew()
      // 90s dynamic credential renewed silently every 60s without dropping in-flight SRTP
      renewTimer = setInterval(() => {
        if (!active) return
        void fetchCreds().catch(() => {})
      }, 60_000)
      return res
    },
    unregister: async () => {
      active = false
      clearRenew()
      try {
        await callVoxApi('POST', '/api/v1/rtc/presence', { state: 'offline' }, true)
      } catch {
        // ignore network errors during teardown
      }
      onSeatChange?.('offline')
    },
    dial: async (target: string, routeId?: string) => {
      await callVoxApi('POST', '/api/v1/calls/dial', { target, routeId }, true)
    },
    hangup: async () => {
      await callVoxApi('POST', '/api/v1/calls/hangup', {}, true)
    },
    toggleMute: () => {
      muted = !muted
      return muted
    },
    toggleHold: () => {
      held = !held
      return held
    },
    sendDtmf: (digit: string) => {
      void callVoxApi('POST', '/api/v1/calls/dtmf', { digit }, true).catch(() => {})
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
          // mediaDevices enumeration unavailable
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
