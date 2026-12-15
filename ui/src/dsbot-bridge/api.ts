import { callVoxApi } from '../lib/bridge'

interface BotEnvelope<T = unknown> {
  ok: boolean
  value?: T
  error?: { code?: string; message?: string; details?: unknown }
}

export async function call<T = unknown>(
  endpoint: string,
  payload?: unknown,
  _signal?: AbortSignal,
): Promise<T> {
  const res = await callVoxApi<BotEnvelope<T> | T>(
    'POST',
    '/api/bot',
    { endpoint, payload: payload ?? null },
    true,
  )
  if (res && typeof res === 'object' && 'ok' in (res as Record<string, unknown>)) {
    const env = res as BotEnvelope<T>
    if (!env.ok) {
      const err = new Error(env.error?.message ?? 'Bot request failed') as Error & {
        code?: string
        details?: unknown
      }
      err.code = env.error?.code ?? 'bot/error'
      err.details = env.error?.details
      throw err
    }
    return env.value as T
  }
  return res as T
}

export function callKeepalive(endpoint: string, payload?: unknown): void {
  void call(endpoint, payload).catch(() => {})
}
