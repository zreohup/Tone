import { apiFetch } from '../lib/bridge'

const claimedRedlineCalls = new Map<string, number>()
const CLAIM_TTL_MS = 15_000

export function markClaimedRedlineCall(callId: string): void {
  if (!callId) return
  claimedRedlineCalls.set(callId, Date.now())
}

export function consumeClaimedRedlineCall(
  sipCallId: string,
  xToneCallId?: string,
  fromHeader?: string,
): boolean {
  const now = Date.now()
  for (const [id, ts] of claimedRedlineCalls.entries()) {
    if (now - ts > CLAIM_TTL_MS) {
      claimedRedlineCalls.delete(id)
    }
  }
  if (claimedRedlineCalls.size === 0) return false

  for (const [id] of claimedRedlineCalls.entries()) {
    if (
      id === sipCallId ||
      (xToneCallId && id === xToneCallId) ||
      (fromHeader && fromHeader.includes(id))
    ) {
      claimedRedlineCalls.delete(id)
      return true
    }
  }

  // Fallback: PBX bridge leg may assign a fresh SIP Call-ID immediately after claim (<10s)
  for (const [id, ts] of claimedRedlineCalls.entries()) {
    if (now - ts <= 10_000) {
      claimedRedlineCalls.delete(id)
      return true
    }
  }
  return false
}

export function clearClaimedRedlineCalls(): void {
  claimedRedlineCalls.clear()
}

export async function claimRedlineCall(callId: string): Promise<{ bridged: boolean; callId: string }> {
  markClaimedRedlineCall(callId)
  return apiFetch<{ bridged: boolean; callId: string }>(
    'POST',
    `/api/v1/calls/${encodeURIComponent(callId)}/claim`,
    {},
    true,
  )
}
