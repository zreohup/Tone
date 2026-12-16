import { fetchDecryptedAudioChunk } from './bridge'

export type TrackSoloMode = 'both' | 'ch0' | 'ch1'

// 384KB stereo 8kHz 16-bit PCM ring buffer (6 x 64KB = 12 seconds @ 32KB/s, zero disk residue)
export const RING_BUFFER_BYTES = 384 * 1024
export const CHUNK_BYTES = 64 * 1024
export const RING_SLOTS = RING_BUFFER_BYTES / CHUNK_BYTES
export const CHUNK_DURATION_MS = 2000
export const SAMPLE_RATE = 8000

interface SlotMeta {
  chunkIdx: number
  byteLength: number
}

export class StereoRingPlayer {
  private ringBuffer = new Uint8Array(RING_BUFFER_BYTES)
  private slotTable: Array<SlotMeta | null> = Array.from({ length: RING_SLOTS }, () => null)
  private inflight = new Map<number, Promise<number>>()
  private ctx: AudioContext | null = null
  private splitter: ChannelSplitterNode | null = null
  private merger: ChannelMergerNode | null = null
  private leftGain: GainNode | null = null
  private rightGain: GainNode | null = null
  private soloMode: TrackSoloMode = 'both'
  private scheduledSources = new Set<AudioBufferSourceNode>()
  private currentCallId = ''
  private playing = false
  private positionMs = 0
  private durationMs = 0
  private totalChunks = 0
  private nextChunkToSchedule = 0
  private nextScheduleTime = 0
  private playbackGen = 0
  private timer: ReturnType<typeof setInterval> | null = null
  private onTick?: (ms: number) => void

  constructor(onTick?: (ms: number) => void) {
    this.onTick = onTick
  }

  setOnTick(cb?: (ms: number) => void): void {
    this.onTick = cb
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
    this.playbackGen += 1
    const gen = this.playbackGen

    this.currentCallId = callId
    this.durationMs = Math.max(1000, durationSec * 1000)
    this.totalChunks = Math.max(1, Math.ceil(this.durationMs / CHUNK_DURATION_MS))
    this.positionMs = Math.max(0, Math.min(startMs, this.durationMs))

    const startChunk = Math.floor(this.positionMs / CHUNK_DURATION_MS)
    const offsetInChunkSec = (this.positionMs % CHUNK_DURATION_MS) / 1000
    this.nextChunkToSchedule = startChunk

    this.playing = true
    this.ensureAudioGraph()
    if (this.ctx) {
      this.nextScheduleTime = this.ctx.currentTime + 0.02
    }

    // Fetch initial chunk and immediately kick off lookahead prefetch of subsequent chunks
    try {
      const byteLen = await this.fetchChunkIntoRing(callId, startChunk, gen)
      if (gen !== this.playbackGen || !this.playing) return
      if (byteLen > 0) {
        this.scheduleSlot(startChunk, byteLen, offsetInChunkSec, gen)
        this.nextChunkToSchedule = startChunk + 1
      }
      this.prefetchAhead(callId, startChunk + 1, gen)
      void this.pumpSchedule(gen)
    } catch {
      // Fallback to local clock progression when audio hardware is absent in headless mode
    }

    this.timer = setInterval(() => {
      if (!this.playing || gen !== this.playbackGen) return
      this.positionMs = Math.min(this.durationMs, this.positionMs + 20)
      this.onTick?.(this.positionMs)
      if (this.positionMs >= this.durationMs) {
        this.pause()
        return
      }
      void this.pumpSchedule(gen)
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
    this.playbackGen += 1
    this.stopPlaybackOnly()
  }

  isPlaying(): boolean {
    return this.playing
  }

  getPositionMs(): number {
    return this.positionMs
  }

  // Zero-fill 384KB memory ring buffer immediately on lock screen or logout
  zeroMemory(): void {
    this.pause()
    this.ringBuffer.fill(0)
    this.slotTable.fill(null)
    this.inflight.clear()
    this.currentCallId = ''
    this.positionMs = 0
    this.totalChunks = 0
    this.nextChunkToSchedule = 0
    this.nextScheduleTime = 0
    if (this.ctx && typeof this.ctx.close === 'function') {
      void this.ctx.close().catch(() => {})
      this.ctx = null
      this.splitter = null
      this.merger = null
      this.leftGain = null
      this.rightGain = null
    }
  }

  private stopPlaybackOnly(): void {
    if (this.timer) {
      clearInterval(this.timer)
      this.timer = null
    }
    this.inflight.clear()
    for (const src of this.scheduledSources) {
      try {
        src.onended = null
        src.stop()
      } catch {
        // already stopped
      }
      try {
        src.disconnect()
      } catch {
        // already disconnected
      }
    }
    this.scheduledSources.clear()
  }

  private ensureAudioGraph(): void {
    if (typeof window === 'undefined') return
    const AudioCtx =
      window.AudioContext ||
      (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext
    if (!AudioCtx) return

    if (!this.ctx) {
      this.ctx = new AudioCtx({ sampleRate: SAMPLE_RATE })
      this.splitter = this.ctx.createChannelSplitter(2)
      this.merger = this.ctx.createChannelMerger(2)
      this.leftGain = this.ctx.createGain()
      this.rightGain = this.ctx.createGain()
      this.leftGain.gain.value = this.soloMode === 'ch1' ? 0 : 1
      this.rightGain.gain.value = this.soloMode === 'ch0' ? 0 : 1

      this.splitter.connect(this.leftGain, 0)
      this.splitter.connect(this.rightGain, 1)
      this.leftGain.connect(this.merger, 0, 0)
      this.rightGain.connect(this.merger, 0, 1)
      this.merger.connect(this.ctx.destination)
    }
    if (this.ctx.state === 'suspended') {
      void this.ctx.resume().catch(() => {})
    }
  }

  private async fetchChunkIntoRing(callId: string, chunkIdx: number, gen: number): Promise<number> {
    if (chunkIdx < 0 || chunkIdx >= this.totalChunks) return 0
    const slot = chunkIdx % RING_SLOTS
    const existing = this.slotTable[slot]
    if (existing && existing.chunkIdx === chunkIdx && existing.byteLength > 0) {
      return existing.byteLength
    }
    const pending = this.inflight.get(chunkIdx)
    if (pending) return pending

    const promise = (async () => {
      const pcm = await fetchDecryptedAudioChunk(callId, chunkIdx)
      if (gen !== this.playbackGen) return 0
      const len = Math.min(pcm.length, CHUNK_BYTES)
      const offset = slot * CHUNK_BYTES
      this.ringBuffer.fill(0, offset, offset + CHUNK_BYTES)
      this.ringBuffer.set(pcm.subarray(0, len), offset)
      this.slotTable[slot] = { chunkIdx, byteLength: len }
      return len
    })().finally(() => {
      this.inflight.delete(chunkIdx)
    })

    this.inflight.set(chunkIdx, promise)
    return promise
  }

  private prefetchAhead(callId: string, fromChunkIdx: number, gen: number): void {
    // Keep up to 2 chunks (4 seconds) prefetched ahead inside the 6-slot 384KB ring
    for (let i = 0; i < 2; i += 1) {
      const idx = fromChunkIdx + i
      if (idx >= this.totalChunks) break
      const slot = idx % RING_SLOTS
      const meta = this.slotTable[slot]
      if (!meta || meta.chunkIdx !== idx) {
        void this.fetchChunkIntoRing(callId, idx, gen).catch(() => {})
      }
    }
  }

  private async pumpSchedule(gen: number): Promise<void> {
    if (!this.playing || gen !== this.playbackGen || !this.ctx || !this.currentCallId) return
    if (this.nextChunkToSchedule >= this.totalChunks) return

    const leadSec = this.nextScheduleTime - this.ctx.currentTime
    if (leadSec > 1.2) return

    const chunkIdx = this.nextChunkToSchedule
    this.nextChunkToSchedule += 1
    try {
      const byteLen = await this.fetchChunkIntoRing(this.currentCallId, chunkIdx, gen)
      if (!this.playing || gen !== this.playbackGen) return
      if (byteLen > 0) {
        this.scheduleSlot(chunkIdx, byteLen, 0, gen)
      }
      this.prefetchAhead(this.currentCallId, chunkIdx + 1, gen)
    } catch {
      // Allow timer clock to continue even if trailing chunk is unavailable
    }
  }

  private scheduleSlot(chunkIdx: number, byteLen: number, offsetSec: number, gen: number): void {
    if (!this.ctx || !this.splitter || gen !== this.playbackGen) return
    const slot = chunkIdx % RING_SLOTS
    const baseOffset = slot * CHUNK_BYTES
    const frameCount = Math.floor(byteLen / 4)
    if (frameCount <= 0) return

    const audioBuffer = this.ctx.createBuffer(2, frameCount, SAMPLE_RATE)
    const ch0 = audioBuffer.getChannelData(0)
    const ch1 = audioBuffer.getChannelData(1)
    const view = new DataView(this.ringBuffer.buffer, this.ringBuffer.byteOffset + baseOffset, byteLen)
    for (let i = 0; i < frameCount; i += 1) {
      ch0[i] = view.getInt16(i * 4, true) / 32768
      ch1[i] = view.getInt16(i * 4 + 2, true) / 32768
    }

    const source = this.ctx.createBufferSource()
    source.buffer = audioBuffer
    source.connect(this.splitter)

    const now = this.ctx.currentTime
    const when = Math.max(now + 0.01, this.nextScheduleTime)
    const clampedOffset = Math.max(0, Math.min(offsetSec, audioBuffer.duration))
    const playDuration = Math.max(0, audioBuffer.duration - clampedOffset)

    this.scheduledSources.add(source)
    source.onended = () => {
      this.scheduledSources.delete(source)
      try {
        source.disconnect()
      } catch {
        // already disconnected
      }
      if (this.playing && gen === this.playbackGen) {
        void this.pumpSchedule(gen)
      }
    }

    source.start(when, clampedOffset)
    this.nextScheduleTime = when + playDuration
  }
}
