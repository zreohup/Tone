import { callVoxApi } from '../lib/bridge'

export async function claimRedlineCall(callId: string): Promise<{ bridged: boolean; callId: string }> {
  return callVoxApi<{ bridged: boolean; callId: string }>(
    'POST',
    `/api/v1/calls/${encodeURIComponent(callId)}/claim`,
    {},
    true,
  )
}
