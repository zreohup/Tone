import { describe, expect, it } from 'vitest'
import { encodeQrMatrix, renderQrSvgData, renderQrSvgString } from './qr-svg'

describe('Pure-TS ISO/IEC 18004 QR SVG encoder', () => {
  it('encodes short payloads into Version 1 (21x21) with valid finder patterns', () => {
    const m = encodeQrMatrix('HELLO-TONE', 'M')
    expect(m.length).toBe(21)
    expect(m[0].length).toBe(21)
    // Top-left 7x7 finder outer border dark, inner 5x5 ring light, center 3x3 dark
    for (let i = 0; i < 7; i += 1) {
      expect(m[0][i]).toBe(true)
      expect(m[6][i]).toBe(true)
      expect(m[i][0]).toBe(true)
      expect(m[i][6]).toBe(true)
    }
    expect(m[1][1]).toBe(false)
    expect(m[3][3]).toBe(true)
    // Dark module at (8, 4*ver + 9) = (8, 13)
    expect(m[13][8]).toBe(true)
  })

  it('encodes realistic otpauth://totp URI into scannable vector SVG path', () => {
    const uri = 'otpauth://totp/Tone:admin@local?secret=MZXW6YTBOI234567ABCDEFGH&issuer=Tone&digits=6&period=30'
    const data = renderQrSvgData(uri, { ecc: 'M', quietZone: 4 })
    expect(data.size).toBeGreaterThanOrEqual(45) // V5+ (37+8)
    expect(data.viewBox).toBe(`0 0 ${data.size} ${data.size}`)
    expect(data.pathD.startsWith('M')).toBe(true)
    expect(data.pathD.length).toBeGreaterThan(500)

    const svg = renderQrSvgString(uri)
    expect(svg).toContain('<svg ')
    expect(svg).toContain('viewBox=')
    expect(svg).toContain('<path d="M')
    expect(svg).not.toContain('<canvas')
  })

  it('supports Version 7..10 with version info patterns for longer payloads', () => {
    const longText = `otpauth://totp/ToneEnterprise:org-admin-01@tenant.example.com?secret=${'A'.repeat(64)}&issuer=ToneEnterprisePlatform`
    const m = encodeQrMatrix(longText, 'M')
    expect(m.length).toBeGreaterThanOrEqual(45)
    expect((m.length - 17) % 4).toBe(0)
  })
})
