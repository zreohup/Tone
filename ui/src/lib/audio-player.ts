import { fetchDecryptedAudioChunk } from './bridge'

export type TrackSoloMode = 'both' | 'ch0' | 'ch1'

// 384KB stereo 8kHz 16-bit PCM ring buffer (12 seconds @ 32KB/s, zero disk residue)
export const RING_BUFFER_BYTES = 384 * 1024
export const CHUNK_BYTES = 64 * 1024
export const SAMPLE_RATE = 8000

export class StereoRingPlayer {
  private ringBuffer = new Uint8Array(RING_BUFFER_BYTES)
  private ctx: AudioContext | null = null
  private leftGain: GainNode | null = null
  private rightGain: GainNode | null = null
  private soloMode: TrackSoloMode = 'both'
  private activeSource: AudioBufferSourceNode | null = null
  private currentCallId = ''
  private playing = false
  private positionMs = 0
  private durationMs = 0
  private timer: ReturnType<typeof setInterval> | null = null
  private onTick?: (ms: number) => void

  constructor(onTick?: (ms: number) => void) {
    this.onTick = onTick
  }

  getSoloMode(): TrackSoloMode {
    return this.soloMode
  }

  getRingBuffer(): Uint8Array {
    return this.ringBuffer
  }

  setSoloMode(mode: TrackSoloMode): void {
    this.soloMode = mode
    if (this.leftGain && this.rightGain) {
      this.leftGain.gain.value = mode === 'ch1' ? 0 : 1
      this.rightGain.gain.value = mode === 'ch0' ? 0 : 1
    }
  }

  async loadAndPlay(callId: string, durationSec: number, startMs = 0): Promise<void> {
    this.stopPlaybackOnly()
    this.currentCallId = callId
    this.durationMs = Math.max(1000, durationSec * 1000)
    this.positionMs = Math.max(0, Math.min(startMs, this.durationMs))

    const chunkIdx = Math.floor(this.positionMs / 2000)
    try {
      const pcm = await fetchDecryptedAudioChunk(callId, chunkIdx)
      const len = Math.min(pcm.length, this.ringBuffer.length)
      this.ringBuffer.set(pcm.subarray(0, len), 0)
      this.playBufferThroughSplitter(pcm.subarray(0, len))
    } catch {
      // Fallback to local clock progression if headless or audio hardware is absent
    }

    this.playing = true
    this.timer = setInterval(() => {
      if (!this.playing) return
      this.positionMs = Math.min(this.durationMs, this.positionMs + 20)
      this.onTick?.(this.positionMs)
      if (this.positionMs >= this.durationMs) {
        this.pause()
      }
    }, 20)
  }

  jumpToRange(startMs: number, endMs: number): void {
    this.positionMs = Math.max(0, startMs)
    this.onTick?.(this.positionMs)
    if (this.currentCallId && endMs > startMs) {
      void this.loadAndPlay(this.currentCallId, Math.ceil(this.durationMs / 1000), startMs)
    }
  }

  pause(): void {
    this.playing = false
    this.stopPlaybackOnly()
  }

  isPlaying(): boolean {
    return this.playing
  }

  getPositionMs(): number {
    return this.positionMs
  }

  // Zero-fill memory buffer immediately on lock screen or logout
  zeroMemory(): void {
    this.pause()
    this.ringBuffer.fill(0)
    this.currentCallId = ''
    this.positionMs = 0
    if (this.ctx && typeof this.ctx.close === 'function') {
      void this.ctx.close().catch(() => {})
      this.ctx = null
      this.leftGain = null
      this.rightGain = null
    }
  }

  private stopPlaybackOnly(): void {
    if (this.timer) {
      clearInterval(this.timer)
      this.timer = null
    }
    if (this.activeSource) {
      try {
        this.activeSource.stop()
      } catch {
        // already stopped
      }
      this.activeSource.disconnect()
      this.activeSource = null
    }
  }

  private playBufferThroughSplitter(pcmBytes: Uint8Array): void {
    if (typeof window === 'undefined') return
    const AudioCtx = window.AudioContext || (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext
    if (!AudioCtx) return

    if (!this.ctx) {
      this.ctx = new AudioCtx({ sampleRate: SAMPLE_RATE })
    }
    if (this.ctx.state === 'suspended') {
      void this.ctx.resume().catch(() => {})
    }

    const frameCount = Math.floor(pcmBytes.length / 4)
    if (frameCount <= 0) return

    const audioBuffer = this.ctx.createBuffer(2, frameCount, SAMPLE_RATE)
    const ch0 = audioBuffer.getChannelData(0)
    const ch1 = audioBuffer.getChannelData(1)
    const view = new DataView(pcmBytes.buffer, pcmBytes.byteOffset, pcmBytes.byteLength)
    for (let i = 0; i < frameCount; i += 1) {
      ch0[i] = view.getInt16(i * 4, true) / 32768
      ch1[i] = view.getInt16(i * 4 + 2, true) / 32768
    }

    const source = this.ctx.createBufferSource()
    source.buffer = audioBuffer
    const splitter = this.ctx.createChannelSplitter(2)
    const merger = this.ctx.createChannelMerger(2)
    this.leftGain = this.ctx.createGain()
    this.rightGain = this.ctx.createGain()
    this.leftGain.gain.value = this.soloMode === 'ch1' ? 0 : 1
    this.rightGain.gain.value = this.soloMode === 'ch0' ? 0 : 1

    source.connect(splitter)
    splitter.connect(this.leftGain, 0)
    splitter.connect(this.rightGain, 1)
    this.leftGain.connect(merger, 0, 0)
    this.rightGain.connect(merger, 0, 1)
    merger.connect(this.ctx.destination)

    source.start()
    this.activeSource = source
  }
}
