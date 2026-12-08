import { expect, it, vi } from 'vitest'
import {
  fullscreenAvailable,
  fullscreenElement,
  toggleFullscreen,
} from './fullscreen.ts'

interface FakeDocument {
  fullscreenElement?: Element | null
  webkitFullscreenElement?: Element | null
  fullscreenEnabled?: boolean
  webkitFullscreenEnabled?: boolean
  exitFullscreen?: () => Promise<void> | void
  webkitExitFullscreen?: () => void
  documentElement: Element
}

function asDocument(fake: FakeDocument): Document {
  return fake as unknown as Document
}

function element(kind: 'standard' | 'webkit' = 'standard') {
  return (
    kind === 'webkit'
      ? { webkitRequestFullscreen: vi.fn() }
      : { requestFullscreen: vi.fn(() => Promise.resolve()) }
  ) as unknown as Element
}

it('reads the fullscreen element of both API generations', () => {
  const standard = element()
  const prefixed = element()

  expect(
    fullscreenElement(
      asDocument({ documentElement: element(), fullscreenElement: standard }),
    ),
  ).toBe(standard)
  expect(
    fullscreenElement(
      asDocument({
        documentElement: element(),
        webkitFullscreenElement: prefixed,
      }),
    ),
  ).toBe(prefixed)
  expect(
    fullscreenElement(asDocument({ documentElement: element() })),
  ).toBe(null)
})

it('needs both the browser switch and a request method', () => {
  expect(
    fullscreenAvailable(
      asDocument({ documentElement: element(), fullscreenEnabled: true }),
      element(),
    ),
  ).toBe(true)
  expect(
    fullscreenAvailable(
      asDocument({
        documentElement: element(),
        webkitFullscreenEnabled: true,
      }),
      element('webkit'),
    ),
  ).toBe(true)
  expect(
    fullscreenAvailable(
      asDocument({ documentElement: element(), fullscreenEnabled: false }),
      element(),
    ),
  ).toBe(false)
  expect(
    fullscreenAvailable(
      asDocument({ documentElement: element(), fullscreenEnabled: true }),
      {} as Element,
    ),
  ).toBe(false)
})

it('requests the player element and leaves the mode through exit', () => {
  const target = element()
  const exit = vi.fn(() => Promise.resolve())
  const doc = asDocument({
    documentElement: element(),
    fullscreenEnabled: true,
    exitFullscreen: exit,
  })

  toggleFullscreen(doc, target)
  expect(target.requestFullscreen).toHaveBeenCalledTimes(1)
  expect(exit).not.toHaveBeenCalled()

  const inside = asDocument({
    documentElement: element(),
    fullscreenElement: target,
    exitFullscreen: exit,
  })

  toggleFullscreen(inside, target)
  expect(exit).toHaveBeenCalledTimes(1)
  expect(target.requestFullscreen).toHaveBeenCalledTimes(1)
})

it('prefers the prefixed calls where the standard ones are missing', () => {
  const target = element('webkit')
  const webkitExitFullscreen = vi.fn()
  const doc = asDocument({ documentElement: element() })

  toggleFullscreen(doc, target)
  expect(
    (target as unknown as { webkitRequestFullscreen: () => void })
      .webkitRequestFullscreen,
  ).toHaveBeenCalledTimes(1)

  const inside = asDocument({
    documentElement: element(),
    webkitFullscreenElement: target,
    webkitExitFullscreen,
  })

  toggleFullscreen(inside, target)
  expect(webkitExitFullscreen).toHaveBeenCalledTimes(1)
})

it('keeps quiet when the browser refuses or has no API at all', async () => {
  const refused = {
    requestFullscreen: vi.fn(() => Promise.reject(new Error('no gesture'))),
  } as unknown as Element

  toggleFullscreen(
    asDocument({ documentElement: element(), fullscreenEnabled: true }),
    refused,
  )
  toggleFullscreen(asDocument({ documentElement: element() }), {} as Element)

  await Promise.resolve()
  expect(refused.requestFullscreen).toHaveBeenCalledTimes(1)
})
