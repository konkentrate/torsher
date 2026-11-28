import type { TorrentSettings } from '../torrents/settings.ts'
import { dirname, join } from 'node:path'
import process from 'node:process'
import { config } from '../../config.ts'

/** Исходники движка в монорепо: `engine:build` собирает их Go */
export const ENGINE_SOURCE_DIR = join(
  import.meta.dirname,
  '../../../../../engine',
)

export type EngineBackend = TorrentSettings['engine']

const suffix = process.platform === 'win32' ? '.exe' : ''

const binaryNames: Record<EngineBackend, string> = {
  anacrolix: `torsher-engine${suffix}`,
  rasterbar: `torsher-engine-rasterbar${suffix}`,
}

/** Куда `engine:build` кладёт бинарник в разработке */
export function builtEnginePath(engine: EngineBackend = 'anacrolix') {
  return join(config.dataDir, 'engine', binaryNames[engine])
}

/** Свой бинарник у каждого движка: выбранный не подменяется другим */
export function engineBinaryPath(engine: EngineBackend = 'anacrolix') {
  if (engine === 'anacrolix')
    return config.enginePath ?? builtEnginePath(engine)

  if (config.engineRasterbarPath)
    return config.engineRasterbarPath

  const base = config.enginePath ?? builtEnginePath(engine)

  return config.enginePath
    ? join(dirname(base), binaryNames[engine])
    : base
}
