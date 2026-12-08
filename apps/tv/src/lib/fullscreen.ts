/** Префиксный WebKit-режим: Safari объявляет его отдельными полями */
interface WebkitDocument extends Document {
  webkitFullscreenElement?: Element | null
  webkitFullscreenEnabled?: boolean
  webkitExitFullscreen?: () => void
}

interface WebkitElement extends Element {
  webkitRequestFullscreen?: () => void
}

/**
 * События смены режима: WebKit шлёт префиксное вместо стандартного, и по ним
 * же приходит выход по Esc
 */
export const FULLSCREEN_CHANGE_EVENTS = [
  'fullscreenchange',
  'webkitfullscreenchange',
] as const

export function fullscreenElement(doc: Document): Element | null {
  const webkit = doc as WebkitDocument

  return doc.fullscreenElement ?? webkit.webkitFullscreenElement ?? null
}

/** Режим разрешён в браузере и элемент плеера умеет в него войти */
export function fullscreenAvailable(doc: Document, target: Element): boolean {
  const webkit = doc as WebkitDocument
  const enabled
    = doc.fullscreenEnabled ?? webkit.webkitFullscreenEnabled ?? false

  if (!enabled)
    return false

  const element = target as WebkitElement

  return (
    typeof element.requestFullscreen === 'function'
    || typeof element.webkitRequestFullscreen === 'function'
  )
}

/**
 * Войти в режим или выйти из него. Отказ браузера — нет жеста, режим запрещён
 * политикой — оставляет всё как есть, поэтому промис гасим
 */
export function toggleFullscreen(doc: Document, target: Element): void {
  const webkit = doc as WebkitDocument

  if (fullscreenElement(doc)) {
    const exit
      = typeof doc.exitFullscreen === 'function'
        ? doc.exitFullscreen.bind(doc)
        : webkit.webkitExitFullscreen?.bind(webkit)

    void Promise.resolve(exit?.()).catch(() => {})
    return
  }

  const element = target as WebkitElement
  const request
    = typeof element.requestFullscreen === 'function'
      ? element.requestFullscreen.bind(element)
      : element.webkitRequestFullscreen?.bind(element)

  void Promise.resolve(request?.()).catch(() => {})
}
