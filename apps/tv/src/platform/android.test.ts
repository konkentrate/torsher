import { afterEach, beforeEach, expect, it, vi } from 'vitest'

class Bridge {
  onmessage: ((event: MessageEvent<string>) => void) | null = null
  postMessage = vi.fn()

  send(value: unknown) {
    this.onmessage?.({ data: JSON.stringify(value) } as MessageEvent<string>)
  }
}

let bridge: Bridge

beforeEach(() => {
  vi.resetModules()
  bridge = new Bridge()
  vi.stubGlobal('window', {
    TorsherShell: {
      platform: 'android',
      version: '1.0.0',
      bridge: 'torsherBridge',
      voiceSearch: true,
    },
    torsherBridge: bridge,
  })
})

afterEach(() => vi.unstubAllGlobals())

it('only offers voice when the shell reports a recognizer', async () => {
  const shell = await import('./android.ts')
  expect(shell.hasVoiceSearch).toBe(true)

  vi.stubGlobal('window', {
    TorsherShell: {
      platform: 'android',
      version: '1.0.0',
      bridge: 'torsherBridge',
      voiceSearch: false,
    },
    torsherBridge: bridge,
  })
  vi.resetModules()
  const withoutRecognizer = await import('./android.ts')
  expect(withoutRecognizer.hasVoiceSearch).toBe(false)
})

it('posts a voice request and delivers live partial text', async () => {
  const shell = await import('./android.ts')
  shell.connectAndroidShell()
  const onStarted = vi.fn()
  const onPartial = vi.fn()
  shell.onVoiceSearchStarted(onStarted)
  shell.onVoiceSearchPartial(onPartial)

  shell.requestVoiceSearch()
  bridge.send({ type: 'voice.search.started' })
  bridge.send({ type: 'voice.search.partial', query: 'Arri' })
  expect(onStarted).toHaveBeenCalledTimes(1)
  expect(onPartial).toHaveBeenCalledWith('Arri')

  shell.cancelVoiceSearch()
  expect(bridge.postMessage).toHaveBeenLastCalledWith(
    JSON.stringify({ type: 'voice.search.cancel' }),
  )
})

it('posts a voice request and delivers the recognized text', async () => {
  const shell = await import('./android.ts')
  shell.connectAndroidShell()
  const onResult = vi.fn()
  shell.onVoiceSearchResult(onResult)

  expect(shell.requestVoiceSearch()).toBe(true)
  expect(bridge.postMessage).toHaveBeenCalledWith(
    JSON.stringify({ type: 'voice.search' }),
  )

  bridge.send({ type: 'voice.search.result', query: 'Arrival' })
  expect(onResult).toHaveBeenCalledWith('Arrival')
  bridge.send({ type: 'voice.search.result', query: null })
  expect(onResult).toHaveBeenLastCalledWith(null)
})

it('reports an unavailable recognizer and unsubscribes', async () => {
  const shell = await import('./android.ts')
  shell.connectAndroidShell()
  const onUnavailable = vi.fn()
  const stop = shell.onVoiceSearchUnavailable(onUnavailable)

  bridge.send({ type: 'voice.search.unavailable' })
  expect(onUnavailable).toHaveBeenCalledTimes(1)

  stop()
  bridge.send({ type: 'voice.search.unavailable' })
  expect(onUnavailable).toHaveBeenCalledTimes(1)
})
