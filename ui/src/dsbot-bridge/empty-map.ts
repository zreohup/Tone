export interface LngLatLike {
  lng: number
  lat: number
}

export function supported(): boolean {
  return false
}

export class Map {
  private container: HTMLElement | null
  private center: [number, number]

  constructor(opts: { container?: HTMLElement | string; center?: [number, number] } = {}) {
    this.container =
      typeof opts.container === 'string'
        ? document.querySelector<HTMLElement>(opts.container)
        : (opts.container ?? null)
    this.center = opts.center ?? [0, 0]
    if (this.container) {
      this.container.textContent = `坐标 ${this.center[1].toFixed(4)}, ${this.center[0].toFixed(4)}`
      this.container.className = 'flex items-center justify-center rounded-lg border border-white/[0.09] bg-[#171717]/70 px-3 py-2 text-xs font-mono text-[#c4c4c4]'
    }
  }

  on() {
    return this
  }
  off() {
    return this
  }
  addControl() {
    return this
  }
  remove() {
    if (this.container) this.container.textContent = ''
  }
  resize() {}
  setCenter(center: [number, number]) {
    this.center = center
  }
}

export class Marker {
  setLngLat() {
    return this
  }
  addTo() {
    return this
  }
  remove() {}
}

export class NavigationControl {}

export default { Map, Marker, NavigationControl, supported }
