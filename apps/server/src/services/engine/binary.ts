import { join } from 'node:path'
import process from 'node:process'
import { config } from '../../config.ts'

/** Исходники движка в монорепо: `engine:build` собирает их Go */
export const ENGINE_SOURCE_DIR = join(
  import.meta.dirname,
  '../../../../../engine',
)

const suffix = process.platform === 'win32' ? '.exe' : ''

/** Куда `engine:build` кладёт бинарник в разработке */
export function builtEnginePath() {
  return join(config.dataDir, 'engine', `torsher-engine${suffix}`)
}

/** Свой бинарник движка: `ENGINE_PATH` или собранный в каталог данных */
export function engineBinaryPath() {
  return config.enginePath ?? builtEnginePath()
}
