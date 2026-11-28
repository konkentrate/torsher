import { beforeAll, describe, expect, it, vi } from 'vitest'
import { ANDROID_BACK, readKey } from './keys.ts'

// Тесты идут без DOM: классам полей ввода хватит заглушек
class FieldStub {
  value = ''
  selectionStart: number | null = 0
  selectionEnd: number | null = 0
}

beforeAll(() => {
  vi.stubGlobal('HTMLInputElement', FieldStub)
  vi.stubGlobal('HTMLTextAreaElement', class extends FieldStub {})
})

function field(value: string, start: number, end = start) {
  const el = new FieldStub()
  el.value = value
  el.selectionStart = start
  el.selectionEnd = end

  return el
}

function key(keyCode: number, init: { shiftKey?: boolean } = {}) {
  return { keyCode, target: null, shiftKey: false, ...init } as KeyboardEvent
}

describe('readKey: цифры', () => {
  it('читает цифры верхнего ряда и цифрового блока', () => {
    expect(readKey(key(48))).toEqual({ type: 'digit', digit: 0 })
    expect(readKey(key(57))).toEqual({ type: 'digit', digit: 9 })
    expect(readKey(key(101))).toEqual({ type: 'digit', digit: 5 })
  })

  it('с Shift это не цифра', () => {
    expect(readKey(key(49, { shiftKey: true }))).toBeUndefined()
  })
})

describe('readKey: стрелки в поле ввода', () => {
  it('в середине текста двигают каретку', () => {
    expect(readKey({ keyCode: 39, target: field('Arrival', 3) } as unknown as KeyboardEvent))
      .toBeUndefined()
    expect(readKey({ keyCode: 37, target: field('Arrival', 3) } as unknown as KeyboardEvent))
      .toBeUndefined()
  })

  it('на краю текста уходят к соседнему элементу', () => {
    expect(readKey({ keyCode: 39, target: field('Arrival', 7) } as unknown as KeyboardEvent))
      .toEqual({ type: 'move', direction: 'right' })
    expect(readKey({ keyCode: 37, target: field('Arrival', 0) } as unknown as KeyboardEvent))
      .toEqual({ type: 'move', direction: 'left' })
  })

  it('с выделением стрелки схлопывают его, а не меняют фокус', () => {
    expect(readKey({ keyCode: 39, target: field('Arrival', 2, 5) } as unknown as KeyboardEvent))
      .toBeUndefined()
  })

  it('поле без каретки стрелками не управляется', () => {
    const number = field('42', 0)
    number.selectionStart = null
    number.selectionEnd = null

    expect(readKey({ keyCode: 39, target: number } as unknown as KeyboardEvent))
      .toBeUndefined()
  })
})

describe('readKey: листание экранами', () => {
  it('шаг на экран — PageUp и PageDown', () => {
    expect(readKey(key(33))).toEqual({ type: 'page', direction: 'up' })
    expect(readKey(key(34))).toEqual({ type: 'page', direction: 'down' })
  })
})

describe('readKey: Android TV', () => {
  it('back от оболочки', () => {
    expect(readKey(key(ANDROID_BACK))).toEqual({ type: 'back' })
  })

  it('медиакнопки пульта', () => {
    expect(readKey(key(179))).toEqual({ type: 'media', key: 'playPause' })
    expect(readKey(key(178))).toEqual({ type: 'media', key: 'stop' })
    expect(readKey(key(228))).toEqual({ type: 'media', key: 'forward' })
    expect(readKey(key(227))).toEqual({ type: 'media', key: 'rewind' })
  })
})
