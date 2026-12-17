const SCALE_RAMP = ['#4c0519', '#881337', '#e11d48', '#fb7185', '#ffe4e6'] as const
const LANE_RAMP = ['#042f2e', '#115e59', '#0d9488', '#2dd4bf', '#ccfbf1'] as const
const SCALE_LEVELS = [0.34, 0.56, 0.42, 0.88, 0.64, 0.94, 0.52, 0.78, 0.46, 0.72, 0.38, 0.61] as const

export function AutoscaleStrip({
  liteMode = false,
  activeNodes = 8,
  maxNodes = 12,
}: {
  liteMode?: boolean
  activeNodes?: number
  maxNodes?: number
}) {
  return (
    <div data-testid="autoscale-strip" className="space-y-2.5 py-2">
      <div className="flex items-baseline justify-between">
        <span className="text-xs font-medium text-white">自动扩容</span>
        <span className="font-mono text-xs tabular-nums text-[#f59e0b]">
          {activeNodes} / {maxNodes}
        </span>
      </div>
      <div aria-hidden="true" className="flex h-16 items-end justify-between gap-1.5 border-b border-white/[0.09] pb-2">
        {SCALE_LEVELS.map((level, idx) => {
          const lit = idx < activeNodes
          const color = lit
            ? SCALE_RAMP[Math.min(SCALE_RAMP.length - 1, Math.floor(level * SCALE_RAMP.length))]
            : '#262626'
          return (
            <div
              key={idx}
              className="w-full origin-bottom rounded-[2px]"
              style={{
                height: `${Math.round(level * 100)}%`,
                backgroundColor: color,
                animation:
                  lit && !liteMode
                    ? `scale-bar ${1.6 + (idx % 4) * 0.25}s ease-in-out ${idx * 90}ms infinite`
                    : undefined,
              }}
            />
          )
        })}
      </div>
    </div>
  )
}

export function LoadBalanceStrip({
  liteMode = false,
  lanes = 4,
}: {
  liteMode?: boolean
  lanes?: number
}) {
  const count = Math.max(2, Math.min(5, lanes))
  return (
    <div data-testid="balance-strip" className="space-y-2.5 py-2">
      <div className="flex items-baseline justify-between">
        <span className="text-xs font-medium text-white">流量分配</span>
        <span className="font-mono text-xs tabular-nums text-[#81ff07]">
          {count} 路
        </span>
      </div>
      <div aria-hidden="true" className="flex h-16 flex-col justify-between border-b border-white/[0.09] pb-2">
        {Array.from({ length: count }).map((_, idx) => {
          const color = LANE_RAMP[(idx + 1) % LANE_RAMP.length]
          return (
            <div key={idx} className="relative h-1.5 w-full overflow-hidden rounded-full bg-[#262626]">
              <div
                className="absolute inset-y-0 left-0 w-1/4 rounded-full"
                style={{
                  background: `linear-gradient(90deg, transparent 0%, ${color} 55%, ${LANE_RAMP[4]} 100%)`,
                  animation: liteMode
                    ? undefined
                    : `lane-pulse ${1.9 + idx * 0.28}s cubic-bezier(0.2, 0.7, 0.2, 1) ${idx * 220}ms infinite`,
                  transform: liteMode ? `translateX(${idx * 65}%)` : undefined,
                }}
              />
            </div>
          )
        })}
      </div>
    </div>
  )
}

export function CapacityBand({
  liteMode = false,
  activeNodes = 8,
  maxNodes = 12,
  lanes = 4,
}: {
  liteMode?: boolean
  activeNodes?: number
  maxNodes?: number
  lanes?: number
}) {
  return (
    <section aria-label="容量监控" className="grid grid-cols-1 gap-6 md:grid-cols-2">
      <AutoscaleStrip liteMode={liteMode} activeNodes={activeNodes} maxNodes={maxNodes} />
      <LoadBalanceStrip liteMode={liteMode} lanes={lanes} />
    </section>
  )
}
