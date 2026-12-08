import { onBeforeUnmount, onMounted, ref } from 'vue'
import {
  FULLSCREEN_CHANGE_EVENTS,
  fullscreenAvailable,
  fullscreenElement,
  toggleFullscreen,
} from '../lib/fullscreen.ts'

interface FullscreenOptions {
  /** Кнопка нужна только в браузере: оболочка ТВ и webOS занимают экран сами */
  enabled: () => boolean
  /** Элемент плеера: его удаление из DOM само выводит из режима */
  target: () => Element | null | undefined
}

/**
 * Полноэкранный режим плеера в браузере. Состояние читается по событию
 * документа: так же приходит и выход по Esc.
 */
export function useFullscreen(options: FullscreenOptions) {
  const available = ref(false)
  const active = ref(false)

  function read() {
    active.value = fullscreenElement(document) !== null
  }

  onMounted(() => {
    // Без документа (тест в node, SSR) режима нет: кнопка не появляется
    if (typeof document === 'undefined')
      return

    const target = options.target()

    if (!options.enabled() || !target || !fullscreenAvailable(document, target))
      return

    available.value = true
    read()

    for (const event of FULLSCREEN_CHANGE_EVENTS)
      document.addEventListener(event, read)
  })

  onBeforeUnmount(() => {
    for (const event of FULLSCREEN_CHANGE_EVENTS)
      document.removeEventListener(event, read)
  })

  function toggle() {
    const target = options.target()

    if (!available.value || !target)
      return

    toggleFullscreen(document, target)
  }

  return { available, active, toggle }
}
