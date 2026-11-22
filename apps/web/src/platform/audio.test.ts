import { afterEach, describe, expect, it, vi } from 'vitest'
import { WebAudioEngine } from './audio'

afterEach(() => { vi.unstubAllGlobals(); vi.restoreAllMocks() })

function setup(supported = true) {
  const audio = document.createElement('audio')
  let ready = 0
  Object.defineProperty(audio, 'readyState', { get: () => ready })
  vi.spyOn(audio, 'canPlayType').mockReturnValue(supported ? 'probably' : '')
  const play = vi.spyOn(audio, 'play').mockResolvedValue(undefined)
  const pause = vi.spyOn(audio, 'pause').mockImplementation(() => {})
  vi.spyOn(audio, 'load').mockImplementation(() => {})
  vi.stubGlobal('Audio', vi.fn(function () { return audio }))
  return {
    engine: new WebAudioEngine(), audio, play, pause,
    metadata: () => { ready = 1; audio.dispatchEvent(new Event('loadedmetadata')) },
  }
}

describe('original audio with fallback', () => {
  it('unloads on logout and can reload the same source on a subsequent mount', async () => {
    const { engine, audio, pause, play } = setup()
    const load = vi.spyOn(audio, 'load').mockImplementation(() => {})
    engine.load('/private.mp3'); await engine.play()
    engine.seek(40)
    engine.unload()
    expect(pause).toHaveBeenCalledOnce()
    expect(load).toHaveBeenCalledOnce()
    expect(audio.getAttribute('src')).toBeNull()
    expect(engine.position()).toBe(0)
    audio.dispatchEvent(new Event('error'))
    expect(play).toHaveBeenCalledOnce()
    engine.load('/private.mp3')
    expect(audio.src).toMatch(/private\.mp3$/)
  })
  it('prefers a supported original and applies restored progress after metadata', () => {
    const { engine, audio, metadata } = setup()
    engine.load('/fallback.mp3', { url: '/original.flac', contentType: 'audio/flac' })
    engine.seek(48)
    expect(audio.src).toMatch(/original\.flac$/)
    expect(audio.currentTime).toBe(0)
    engine.pause()
    expect(engine.position()).toBe(48) // Persistence must retain pending seeks before metadata arrives.
    metadata()
    expect(audio.currentTime).toBe(48)
    expect(engine.position()).toBe(48)
  })

  it('selects the fallback immediately for an unsupported format', () => {
    const { engine, audio } = setup(false)
    engine.load('/fallback.mp3', { url: '/original.wma', contentType: 'audio/x-ms-wma' })
    expect(audio.src).toMatch(/fallback\.mp3$/)
  })

  it('falls back once after a decode error while preserving position, volume, and play intent', async () => {
    const { engine, audio, metadata, play } = setup()
    engine.load('/fallback.mp3', { url: '/original.flac', contentType: 'audio/flac' })
    engine.setVolume(.4)
    metadata()
    audio.currentTime = 60
    audio.dispatchEvent(new Event('timeupdate'))
    await engine.play()
    audio.dispatchEvent(new Event('error'))
    expect(audio.src).toMatch(/fallback\.mp3$/)
    metadata()
    expect(audio.currentTime).toBe(60)
    expect(audio.volume).toBe(.4)
    expect(play).toHaveBeenCalledTimes(2)
    audio.dispatchEvent(new Event('error'))
    expect(play).toHaveBeenCalledTimes(2)
    engine.load('/fallback.mp3', { url: '/original.flac', contentType: 'audio/flac' })
    expect(audio.src).toMatch(/fallback\.mp3$/)
  })

  it('retries a format rejection using the fallback, but does not bypass autoplay restrictions', async () => {
    const { engine, audio, play } = setup()
    engine.load('/fallback.mp3', { url: '/original.flac', contentType: 'audio/flac' })
    play.mockRejectedValueOnce(new DOMException('format', 'NotSupportedError'))
    await engine.play()
    expect(audio.src).toMatch(/fallback\.mp3$/)
    engine.load('/second.mp3', { url: '/second.flac', contentType: 'audio/flac' })
    play.mockRejectedValueOnce(new DOMException('autoplay', 'NotAllowedError'))
    await expect(engine.play()).rejects.toMatchObject({ name: 'NotAllowedError' })
    expect(audio.src).toMatch(/second\.flac$/)
  })
})

function gainContext() {
  const gain = { gain: { value: 1, cancelScheduledValues: vi.fn(), setTargetAtTime: vi.fn() }, connect: vi.fn(), disconnect: vi.fn() }
  const source = { connect: vi.fn(), disconnect: vi.fn() }
  const instances: TestContext[] = []
  class TestContext extends EventTarget {
    state = 'suspended'
    currentTime = 7
    destination = {}
    resume = vi.fn(async () => { this.state = 'running' })
    suspend = vi.fn(async () => { this.state = 'suspended' })
    createGain = vi.fn(() => gain)
    createMediaElementSource = vi.fn(() => source)
    constructor() { super(); instances.push(this) }
  }
  vi.stubGlobal('AudioContext', TestContext)
  return { gain, source, instances }
}

describe('playback gain', () => {
  it('amplifies to 200% and changes gain without reloading, seeking, or replaying', async () => {
    const { gain, instances } = gainContext()
    const { engine, audio, play, metadata } = setup()
    engine.load('/song.mp3'); metadata(); engine.seek(42)
    engine.setVolume(2)
    await engine.play()
    expect(audio.volume).toBe(1)
    expect(gain.gain.setTargetAtTime).toHaveBeenLastCalledWith(2, 7, 0.015)
    engine.setVolume(1.5 * .8)
    expect(gain.gain.setTargetAtTime.mock.lastCall?.[0]).toBeCloseTo(1.2)
    engine.setVolume(0)
    expect(gain.gain.setTargetAtTime).toHaveBeenLastCalledWith(0, 7, 0.015)
    expect(audio.src).toMatch(/song.mp3$/)
    expect(audio.currentTime).toBe(42)
    expect(audio.load).not.toHaveBeenCalled()
    expect(play).toHaveBeenCalledOnce()
    expect(instances[0].createMediaElementSource).toHaveBeenCalledExactlyOnceWith(audio)
  })

  it('retains gain and a single media source through format fallback and song changes', async () => {
    const { gain, instances } = gainContext()
    const { engine, audio, play, metadata } = setup()
    engine.setVolume(1.6)
    engine.load('/fallback.mp3', {url:'/original.flac',contentType:'audio/flac'})
    metadata(); engine.seek(60)
    await engine.play()
    audio.dispatchEvent(new Event('error'))
    metadata()
    expect(audio.src).toMatch(/fallback.mp3$/)
    expect(audio.currentTime).toBe(60)
    expect(gain.gain.setTargetAtTime).toHaveBeenLastCalledWith(1.6, 7, 0.015)
    expect(play).toHaveBeenCalledTimes(2)
    engine.load('/second.mp3'); await engine.play()
    expect(instances[0].createMediaElementSource).toHaveBeenCalledOnce()
  })

  it('disconnects and suspends on unload, then reconnects the same source on reuse', async () => {
    const { source, gain, instances } = gainContext()
    const { engine } = setup()
    engine.load('/song.mp3'); engine.setVolume(1.5); await engine.play()
    engine.unload()
    expect(source.disconnect).toHaveBeenCalledOnce()
    expect(gain.disconnect).toHaveBeenCalledOnce()
    expect(instances[0].suspend).toHaveBeenCalledOnce()
    engine.load('/song.mp3'); await engine.play()
    expect(instances).toHaveLength(1)
    expect(instances[0].createMediaElementSource).toHaveBeenCalledOnce()
    expect(source.connect).toHaveBeenCalledTimes(2)
    expect(instances[0].resume).toHaveBeenCalledTimes(2)
  })

  it('shares a context between players and only suspends after the last disconnect', async () => {
    const { instances } = gainContext()
    const first = setup().engine
    const second = setup().engine
    first.load('/first.mp3'); await first.play()
    second.load('/second.mp3'); await second.play()
    expect(instances).toHaveLength(1)
    expect(instances[0].createMediaElementSource).toHaveBeenCalledTimes(2)
    first.unload()
    expect(instances[0].suspend).not.toHaveBeenCalled()
    second.unload()
    expect(instances[0].suspend).toHaveBeenCalledOnce()
  })

  it('resumes an interrupted context only when playback is wanted', async () => {
    const { instances } = gainContext()
    const { engine } = setup()
    engine.load('/song.mp3'); await engine.play()
    const context = instances[0]
    context.state = 'interrupted'; context.dispatchEvent(new Event('statechange'))
    expect(context.resume).toHaveBeenCalledTimes(2)
    engine.pause()
    context.state = 'interrupted'; context.dispatchEvent(new Event('statechange'))
    expect(context.resume).toHaveBeenCalledTimes(2)
  })

  it('keeps ordinary playback available without Web Audio and reports unsupported boosting', async () => {
    vi.stubGlobal('AudioContext', undefined)
    const { engine, audio } = setup()
    engine.load('/song.mp3'); engine.setVolume(.8); await engine.play()
    expect(audio.volume).toBe(.8)
    expect(() => engine.setVolume(1.5)).toThrow('不支持超过 100%')
    engine.setVolume(.8); await engine.play()
    expect(audio.volume).toBe(.8)
  })
})
