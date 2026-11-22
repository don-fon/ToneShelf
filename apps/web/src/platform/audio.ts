export interface OriginalAudioSource {
  url: string
  contentType: string
}
export interface AudioEngine {
  load(url: string, original?: OriginalAudioSource): void
  play(): Promise<void>
  pause(): void
  unload(): void
  seek(seconds: number): void
  setVolume(value: number): void
  position(): number
  duration(): number
  element(): HTMLAudioElement
}
type SharedAudioContext = { context: AudioContext; users: Set<object> }
const contexts = new WeakMap<typeof AudioContext, SharedAudioContext>()

export class WebAudioEngine implements AudioEngine {
  private readonly audio = new Audio()
  private sourceKey = ''
  private fallbackURL: string | null = null
  private pendingPosition: number | null = null
  private lastPosition = 0
  private wantsPlaying = false
  private volume = 1
  private shared: SharedAudioContext | null = null
  private gain: GainNode | null = null
  private source: MediaElementAudioSourceNode | null = null
  private connected = false
  private readonly resumeIfPlaying = () => {
    if (this.wantsPlaying && this.shared && this.shared.context.state !== 'running') void this.shared.context.resume().catch(() => {})
  }
  private readonly onVisibility = () => { if (document.visibilityState === 'visible') this.resumeIfPlaying() }

  constructor() {
    this.audio.addEventListener('loadedmetadata', () => {
      if (this.pendingPosition !== null) {
        this.audio.currentTime = this.pendingPosition
        this.pendingPosition = null
      }
    })
    this.audio.addEventListener('timeupdate', () => {
      if (this.pendingPosition === null) this.lastPosition = this.audio.currentTime
    })
    this.audio.addEventListener('error', () => {
      if (this.useFallback() && this.wantsPlaying) void this.play().catch(() => {})
    })
  }
  load(url: string, original?: OriginalAudioSource) {
    const preferred = original?.url && original.contentType && this.audio.canPlayType(original.contentType) ? original.url : url
    const key = preferred + '|' + url
    if (this.sourceKey === key) return
    this.sourceKey = key
    this.fallbackURL = preferred !== url ? url : null
    this.pendingPosition = null
    this.lastPosition = 0
    this.audio.src = preferred
  }
  async play() {
    this.wantsPlaying = true
    const source = this.audio.src
    const start = () => {
      this.connectGain()
      if (!this.gain && this.volume > 1) return Promise.reject(new Error('当前浏览器不支持超过 100% 的音量'))
      return Promise.all([this.audio.play(), this.shared?.context.resume()]).then(() => {})
    }
    try { await start() } catch (reason) {
      if (reason instanceof DOMException && reason.name === 'NotSupportedError' && (source !== this.audio.src || this.useFallback())) {
        await start()
      } else throw reason
    }
  }
  pause() { this.wantsPlaying = false; this.audio.pause() }
  unload() {
    this.pause(); this.sourceKey = ''; this.fallbackURL = null; this.pendingPosition = null; this.lastPosition = 0
    this.audio.removeAttribute('src'); this.audio.load()
    if (this.connected && this.shared) {
      this.source?.disconnect(); this.gain?.disconnect(); this.connected = false
      this.shared.context.removeEventListener('statechange', this.resumeIfPlaying)
      document.removeEventListener('visibilitychange', this.onVisibility)
      this.shared.users.delete(this)
      if (!this.shared.users.size) void this.shared.context.suspend().catch(() => {})
    }
  }
  seek(seconds: number) {
    this.lastPosition = seconds
    if (this.audio.readyState >= 1) {
      this.audio.currentTime = seconds
      this.pendingPosition = null
    } else this.pendingPosition = seconds
  }
  private useFallback() {
    if (!this.fallbackURL) return false
    const position = this.pendingPosition ?? (this.audio.currentTime || this.lastPosition)
    const url = this.fallbackURL
    this.fallbackURL = null
    this.pendingPosition = position
    this.audio.src = url
    return true
  }
  private connectGain() {
    const Context = globalThis.AudioContext
    if (!Context) return
    if (!this.shared) {
      let shared = contexts.get(Context)
      if (!shared) { shared = { context: new Context(), users: new Set() }; contexts.set(Context, shared) }
      const gain = shared.context.createGain()
      const source = shared.context.createMediaElementSource(this.audio)
      gain.gain.value = this.volume
      this.shared = shared; this.gain = gain; this.source = source
    }
    if (!this.connected) {
      this.source!.connect(this.gain!); this.gain!.connect(this.shared.context.destination)
      this.shared.users.add(this); this.connected = true
      this.shared.context.addEventListener('statechange', this.resumeIfPlaying)
      document.addEventListener('visibilitychange', this.onVisibility)
    }
    this.audio.volume = 1
  }
  setVolume(value: number) {
    this.volume = Number.isFinite(value) ? Math.max(0, Math.min(2, value)) : 0
    if (this.volume > 1 || this.gain) this.connectGain()
    if (this.gain && this.shared) {
      this.gain.gain.cancelScheduledValues(this.shared.context.currentTime)
      this.gain.gain.setTargetAtTime(this.volume, this.shared.context.currentTime, 0.015)
      this.resumeIfPlaying()
    } else {
      this.audio.volume = Math.min(1, this.volume)
      if (this.volume > 1) throw new Error('当前浏览器不支持超过 100% 的音量')
    }
  }
  position() { return this.pendingPosition ?? (this.audio.currentTime || 0) }
  duration() { return this.audio.duration || 0 }
  element() { return this.audio }
}
