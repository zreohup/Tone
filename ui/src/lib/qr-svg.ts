// Pure-TypeScript ISO/IEC 18004 QR Code encoder (Byte mode, Versions 1..10, ECC L/M).
// Zero external dependencies; renders crisp vector SVG paths without any <canvas>.

export type QrEccLevel = 'L' | 'M'

interface VersionSpec {
  ver: number
  totalCw: number
  eccPerBlock: number
  g1Blocks: number
  g1Data: number
  g2Blocks: number
  g2Data: number
}

// ISO/IEC 18004 Table 9 for Versions 1..10 (ECC Level L and M)
const SPECS_L: VersionSpec[] = [
  { ver: 1, totalCw: 26, eccPerBlock: 7, g1Blocks: 1, g1Data: 19, g2Blocks: 0, g2Data: 0 },
  { ver: 2, totalCw: 44, eccPerBlock: 10, g1Blocks: 1, g1Data: 34, g2Blocks: 0, g2Data: 0 },
  { ver: 3, totalCw: 70, eccPerBlock: 15, g1Blocks: 1, g1Data: 55, g2Blocks: 0, g2Data: 0 },
  { ver: 4, totalCw: 100, eccPerBlock: 20, g1Blocks: 1, g1Data: 80, g2Blocks: 0, g2Data: 0 },
  { ver: 5, totalCw: 134, eccPerBlock: 26, g1Blocks: 1, g1Data: 108, g2Blocks: 0, g2Data: 0 },
  { ver: 6, totalCw: 172, eccPerBlock: 18, g1Blocks: 2, g1Data: 68, g2Blocks: 0, g2Data: 0 },
  { ver: 7, totalCw: 196, eccPerBlock: 20, g1Blocks: 2, g1Data: 78, g2Blocks: 0, g2Data: 0 },
  { ver: 8, totalCw: 242, eccPerBlock: 24, g1Blocks: 2, g1Data: 97, g2Blocks: 0, g2Data: 0 },
  { ver: 9, totalCw: 292, eccPerBlock: 30, g1Blocks: 2, g1Data: 116, g2Blocks: 0, g2Data: 0 },
  { ver: 10, totalCw: 346, eccPerBlock: 18, g1Blocks: 2, g1Data: 68, g2Blocks: 2, g2Data: 69 },
]

const SPECS_M: VersionSpec[] = [
  { ver: 1, totalCw: 26, eccPerBlock: 10, g1Blocks: 1, g1Data: 16, g2Blocks: 0, g2Data: 0 },
  { ver: 2, totalCw: 44, eccPerBlock: 16, g1Blocks: 1, g1Data: 28, g2Blocks: 0, g2Data: 0 },
  { ver: 3, totalCw: 70, eccPerBlock: 26, g1Blocks: 1, g1Data: 44, g2Blocks: 0, g2Data: 0 },
  { ver: 4, totalCw: 100, eccPerBlock: 18, g1Blocks: 2, g1Data: 32, g2Blocks: 0, g2Data: 0 },
  { ver: 5, totalCw: 134, eccPerBlock: 24, g1Blocks: 2, g1Data: 43, g2Blocks: 0, g2Data: 0 },
  { ver: 6, totalCw: 172, eccPerBlock: 16, g1Blocks: 4, g1Data: 27, g2Blocks: 0, g2Data: 0 },
  { ver: 7, totalCw: 196, eccPerBlock: 18, g1Blocks: 4, g1Data: 31, g2Blocks: 0, g2Data: 0 },
  { ver: 8, totalCw: 242, eccPerBlock: 22, g1Blocks: 2, g1Data: 38, g2Blocks: 2, g2Data: 39 },
  { ver: 9, totalCw: 292, eccPerBlock: 22, g1Blocks: 3, g1Data: 36, g2Blocks: 2, g2Data: 37 },
  { ver: 10, totalCw: 346, eccPerBlock: 26, g1Blocks: 4, g1Data: 43, g2Blocks: 1, g2Data: 44 },
]

const ALIGN_CENTERS: number[][] = [
  [],
  [],
  [6, 18],
  [6, 22],
  [6, 26],
  [6, 30],
  [6, 34],
  [6, 22, 38],
  [6, 24, 42],
  [6, 26, 46],
  [6, 28, 50],
]

// GF(256) with primitive polynomial 0x11D
const GF_EXP = new Uint8Array(512)
const GF_LOG = new Uint8Array(256)
{
  let x = 1
  for (let i = 0; i < 255; i += 1) {
    GF_EXP[i] = x
    GF_LOG[x] = i
    x <<= 1
    if (x & 0x100) x ^= 0x11d
  }
  for (let i = 255; i < 512; i += 1) {
    GF_EXP[i] = GF_EXP[i - 255]
  }
}

function gfMul(a: number, b: number): number {
  if (a === 0 || b === 0) return 0
  return GF_EXP[GF_LOG[a] + GF_LOG[b]]
}

function rsGeneratorPoly(degree: number): Uint8Array {
  let poly = new Uint8Array([1])
  for (let i = 0; i < degree; i += 1) {
    const next = new Uint8Array(poly.length + 1)
    const factor = GF_EXP[i]
    for (let j = 0; j < poly.length; j += 1) {
      next[j] ^= poly[j]
      next[j + 1] ^= gfMul(poly[j], factor)
    }
    poly = next
  }
  return poly
}

function rsComputeEcc(data: Uint8Array, eccLen: number): Uint8Array {
  const gen = rsGeneratorPoly(eccLen)
  const rem = new Uint8Array(eccLen)
  for (let i = 0; i < data.length; i += 1) {
    const factor = data[i] ^ rem[0]
    for (let j = 0; j < eccLen - 1; j += 1) {
      rem[j] = rem[j + 1] ^ gfMul(gen[j + 1], factor)
    }
    rem[eccLen - 1] = gfMul(gen[eccLen], factor)
  }
  return rem
}

function selectSpec(byteLen: number, ecc: QrEccLevel): VersionSpec {
  const table = ecc === 'L' ? SPECS_L : SPECS_M
  for (const s of table) {
    const countBits = s.ver <= 9 ? 8 : 16
    const dataCw = s.g1Blocks * s.g1Data + s.g2Blocks * s.g2Data
    const maxBytes = Math.floor((dataCw * 8 - 4 - countBits) / 8)
    if (byteLen <= maxBytes) return s
  }
  throw new Error('qr_payload_too_long')
}

function buildCodewords(bytes: Uint8Array, spec: VersionSpec): Uint8Array {
  const dataCwCount = spec.g1Blocks * spec.g1Data + spec.g2Blocks * spec.g2Data
  const bits: number[] = []
  const pushBits = (val: number, len: number) => {
    for (let i = len - 1; i >= 0; i -= 1) {
      bits.push((val >>> i) & 1)
    }
  }

  // Mode indicator: Byte mode = 0100
  pushBits(0b0100, 4)
  pushBits(bytes.length, spec.ver <= 9 ? 8 : 16)
  for (let i = 0; i < bytes.length; i += 1) {
    pushBits(bytes[i], 8)
  }

  const maxBits = dataCwCount * 8
  const term = Math.min(4, maxBits - bits.length)
  for (let i = 0; i < term; i += 1) bits.push(0)
  while (bits.length % 8 !== 0) bits.push(0)

  const dataCw = new Uint8Array(dataCwCount)
  let cwIdx = 0
  for (let i = 0; i < bits.length; i += 8) {
    let b = 0
    for (let j = 0; j < 8; j += 1) b = (b << 1) | bits[i + j]
    dataCw[cwIdx++] = b
  }
  const pads = [0xec, 0x11]
  let padIdx = 0
  while (cwIdx < dataCwCount) {
    dataCw[cwIdx++] = pads[padIdx++ & 1]
  }

  const blocks: Uint8Array[] = []
  const eccBlocks: Uint8Array[] = []
  let offset = 0
  for (let i = 0; i < spec.g1Blocks; i += 1) {
    const blk = dataCw.subarray(offset, offset + spec.g1Data)
    offset += spec.g1Data
    blocks.push(blk)
    eccBlocks.push(rsComputeEcc(blk, spec.eccPerBlock))
  }
  for (let i = 0; i < spec.g2Blocks; i += 1) {
    const blk = dataCw.subarray(offset, offset + spec.g2Data)
    offset += spec.g2Data
    blocks.push(blk)
    eccBlocks.push(rsComputeEcc(blk, spec.eccPerBlock))
  }

  const out = new Uint8Array(spec.totalCw)
  let pos = 0
  const maxDataLen = Math.max(spec.g1Data, spec.g2Data)
  for (let i = 0; i < maxDataLen; i += 1) {
    for (const blk of blocks) {
      if (i < blk.length) out[pos++] = blk[i]
    }
  }
  for (let i = 0; i < spec.eccPerBlock; i += 1) {
    for (const eb of eccBlocks) {
      out[pos++] = eb[i]
    }
  }
  return out
}

function makeMatrix(size: number): { modules: boolean[][]; isFunc: boolean[][] } {
  const modules = Array.from({ length: size }, () => Array<boolean>(size).fill(false))
  const isFunc = Array.from({ length: size }, () => Array<boolean>(size).fill(false))
  return { modules, isFunc }
}

function setFunc(
  modules: boolean[][],
  isFunc: boolean[][],
  x: number,
  y: number,
  dark: boolean,
): void {
  modules[y][x] = dark
  isFunc[y][x] = true
}

function drawFinder(modules: boolean[][], isFunc: boolean[][], cx: number, cy: number): void {
  const size = modules.length
  for (let dy = -4; dy <= 4; dy += 1) {
    for (let dx = -4; dx <= 4; dx += 1) {
      const x = cx + dx
      const y = cy + dy
      if (x < 0 || y < 0 || x >= size || y >= size) continue
      const dist = Math.max(Math.abs(dx), Math.abs(dy))
      const dark = dist !== 2 && dist !== 4
      setFunc(modules, isFunc, x, y, dark)
    }
  }
}

function drawAlignment(modules: boolean[][], isFunc: boolean[][], cx: number, cy: number): void {
  for (let dy = -2; dy <= 2; dy += 1) {
    for (let dx = -2; dx <= 2; dx += 1) {
      const dist = Math.max(Math.abs(dx), Math.abs(dy))
      setFunc(modules, isFunc, cx + dx, cy + dy, dist !== 1)
    }
  }
}

function formatInfoBits(ecc: QrEccLevel, mask: number): number {
  const eccBits = ecc === 'L' ? 0b01 : 0b00
  const data = (eccBits << 3) | mask
  let rem = data
  for (let i = 0; i < 10; i += 1) {
    rem = (rem << 1) ^ ((rem >>> 9) * 0x537)
  }
  return ((data << 10) | rem) ^ 0x5412
}

function drawFormatBits(
  modules: boolean[][],
  isFunc: boolean[][],
  ecc: QrEccLevel,
  mask: number,
): void {
  const size = modules.length
  const bits = formatInfoBits(ecc, mask)
  for (let i = 0; i <= 5; i += 1) setFunc(modules, isFunc, 8, i, ((bits >>> i) & 1) !== 0)
  setFunc(modules, isFunc, 8, 7, ((bits >>> 6) & 1) !== 0)
  setFunc(modules, isFunc, 8, 8, ((bits >>> 7) & 1) !== 0)
  setFunc(modules, isFunc, 7, 8, ((bits >>> 8) & 1) !== 0)
  for (let i = 9; i < 15; i += 1) setFunc(modules, isFunc, 14 - i, 8, ((bits >>> i) & 1) !== 0)

  for (let i = 0; i < 8; i += 1) setFunc(modules, isFunc, size - 1 - i, 8, ((bits >>> i) & 1) !== 0)
  for (let i = 8; i < 15; i += 1) setFunc(modules, isFunc, 8, size - 15 + i, ((bits >>> i) & 1) !== 0)
  setFunc(modules, isFunc, 8, size - 8, true)
}

function drawVersionBits(modules: boolean[][], isFunc: boolean[][], ver: number): void {
  if (ver < 7) return
  const size = modules.length
  let rem = ver
  for (let i = 0; i < 12; i += 1) {
    rem = (rem << 1) ^ ((rem >>> 11) * 0x1f25)
  }
  const bits = (ver << 12) | rem
  for (let i = 0; i < 18; i += 1) {
    const dark = ((bits >>> i) & 1) !== 0
    const a = size - 11 + (i % 3)
    const b = Math.floor(i / 3)
    setFunc(modules, isFunc, a, b, dark)
    setFunc(modules, isFunc, b, a, dark)
  }
}

function drawFunctionPatterns(
  modules: boolean[][],
  isFunc: boolean[][],
  ver: number,
  ecc: QrEccLevel,
): void {
  const size = modules.length
  for (let i = 0; i < size; i += 1) {
    setFunc(modules, isFunc, 6, i, i % 2 === 0)
    setFunc(modules, isFunc, i, 6, i % 2 === 0)
  }
  drawFinder(modules, isFunc, 3, 3)
  drawFinder(modules, isFunc, size - 4, 3)
  drawFinder(modules, isFunc, 3, size - 4)

  const centers = ALIGN_CENTERS[ver] ?? []
  for (let i = 0; i < centers.length; i += 1) {
    for (let j = 0; j < centers.length; j += 1) {
      const isCorner =
        (i === 0 && j === 0) ||
        (i === 0 && j === centers.length - 1) ||
        (i === centers.length - 1 && j === 0)
      if (!isCorner) drawAlignment(modules, isFunc, centers[i], centers[j])
    }
  }
  drawFormatBits(modules, isFunc, ecc, 0)
  drawVersionBits(modules, isFunc, ver)
}

function drawCodewords(modules: boolean[][], isFunc: boolean[][], data: Uint8Array): void {
  const size = modules.length
  let bitIdx = 0
  const totalBits = data.length * 8
  for (let right = size - 1; right >= 1; right -= 2) {
    if (right === 6) right = 5
    for (let vert = 0; vert < size; vert += 1) {
      const upward = ((right + 1) & 2) === 0
      const y = upward ? size - 1 - vert : vert
      for (let j = 0; j < 2; j += 1) {
        const x = right - j
        if (!isFunc[y][x]) {
          let dark = false
          if (bitIdx < totalBits) {
            dark = ((data[bitIdx >>> 3] >>> (7 - (bitIdx & 7))) & 1) !== 0
            bitIdx += 1
          }
          modules[y][x] = dark
        }
      }
    }
  }
}

function maskBit(mask: number, x: number, y: number): boolean {
  switch (mask) {
    case 0:
      return (x + y) % 2 === 0
    case 1:
      return y % 2 === 0
    case 2:
      return x % 3 === 0
    case 3:
      return (x + y) % 3 === 0
    case 4:
      return (Math.floor(y / 2) + Math.floor(x / 3)) % 2 === 0
    case 5:
      return ((x * y) % 2) + ((x * y) % 3) === 0
    case 6:
      return (((x * y) % 2) + ((x * y) % 3)) % 2 === 0
    case 7:
      return (((x + y) % 2) + ((x * y) % 3)) % 2 === 0
    default:
      return false
  }
}

function applyMask(modules: boolean[][], isFunc: boolean[][], mask: number): void {
  const size = modules.length
  for (let y = 0; y < size; y += 1) {
    for (let x = 0; x < size; x += 1) {
      if (!isFunc[y][x] && maskBit(mask, x, y)) {
        modules[y][x] = !modules[y][x]
      }
    }
  }
}

function computePenalty(modules: boolean[][]): number {
  const size = modules.length
  let penalty = 0
  // Rule 1: adjacent modules in row/col
  for (let y = 0; y < size; y += 1) {
    let runColor = modules[y][0]
    let runLen = 1
    for (let x = 1; x < size; x += 1) {
      if (modules[y][x] === runColor) {
        runLen += 1
        if (runLen === 5) penalty += 3
        else if (runLen > 5) penalty += 1
      } else {
        runColor = modules[y][x]
        runLen = 1
      }
    }
  }
  for (let x = 0; x < size; x += 1) {
    let runColor = modules[0][x]
    let runLen = 1
    for (let y = 1; y < size; y += 1) {
      if (modules[y][x] === runColor) {
        runLen += 1
        if (runLen === 5) penalty += 3
        else if (runLen > 5) penalty += 1
      } else {
        runColor = modules[y][x]
        runLen = 1
      }
    }
  }
  // Rule 2: 2x2 blocks
  for (let y = 0; y < size - 1; y += 1) {
    for (let x = 0; x < size - 1; x += 1) {
      const c = modules[y][x]
      if (c === modules[y][x + 1] && c === modules[y + 1][x] && c === modules[y + 1][x + 1]) {
        penalty += 3
      }
    }
  }
  // Rule 4: dark/light balance
  let darkCount = 0
  for (let y = 0; y < size; y += 1) {
    for (let x = 0; x < size; x += 1) {
      if (modules[y][x]) darkCount += 1
    }
  }
  const total = size * size
  const k = Math.floor(Math.abs(darkCount * 20 - total * 10) / total)
  penalty += k * 10
  return penalty
}

export function encodeQrMatrix(text: string, ecc: QrEccLevel = 'M'): boolean[][] {
  const bytes = new TextEncoder().encode(text)
  const spec = selectSpec(bytes.length, ecc)
  const codewords = buildCodewords(bytes, spec)
  const size = spec.ver * 4 + 17
  const { modules, isFunc } = makeMatrix(size)

  drawFunctionPatterns(modules, isFunc, spec.ver, ecc)
  drawCodewords(modules, isFunc, codewords)

  let bestMask = 0
  let bestPenalty = Number.MAX_SAFE_INTEGER
  for (let mask = 0; mask < 8; mask += 1) {
    applyMask(modules, isFunc, mask)
    drawFormatBits(modules, isFunc, ecc, mask)
    const pen = computePenalty(modules)
    if (pen < bestPenalty) {
      bestPenalty = pen
      bestMask = mask
    }
    applyMask(modules, isFunc, mask)
  }
  applyMask(modules, isFunc, bestMask)
  drawFormatBits(modules, isFunc, ecc, bestMask)
  return modules
}

export function renderQrSvgData(
  text: string,
  opts?: { ecc?: QrEccLevel; quietZone?: number },
): { size: number; pathD: string; viewBox: string } {
  const ecc = opts?.ecc ?? 'M'
  const qz = Math.max(0, Math.floor(opts?.quietZone ?? 4))
  const matrix = encodeQrMatrix(text, ecc)
  const n = matrix.length
  const total = n + qz * 2
  const segs: string[] = []
  for (let y = 0; y < n; y += 1) {
    let x = 0
    while (x < n) {
      if (!matrix[y][x]) {
        x += 1
        continue
      }
      let run = 1
      while (x + run < n && matrix[y][x + run]) run += 1
      segs.push(`M${x + qz},${y + qz}h${run}v1h-${run}z`)
      x += run
    }
  }
  return {
    size: total,
    pathD: segs.join(''),
    viewBox: `0 0 ${total} ${total}`,
  }
}

export function renderQrSvgString(
  text: string,
  opts?: { ecc?: QrEccLevel; quietZone?: number; fg?: string; bg?: string },
): string {
  const fg = opts?.fg ?? '#0f172a'
  const bg = opts?.bg ?? '#ffffff'
  const { size, pathD, viewBox } = renderQrSvgData(text, opts)
  return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="${viewBox}" shape-rendering="crispEdges"><rect width="${size}" height="${size}" fill="${bg}"/><path d="${pathD}" fill="${fg}"/></svg>`
}
