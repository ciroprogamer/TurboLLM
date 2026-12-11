// Which load-config UI a model gets is decided by the engine that will load it — NOT by the model format
// (safetensors dirs report format 'mlx' under any engine, so format can't tell MLX from vLLM). `'none'` covers an
// absent/unrecognised engine, and a Laya model, which always loads on the Laya engine (no launch flags) whatever
// engine is active (ADR-443): show sampling only, assume nothing.
import { readsOnlyLitert } from './engine-groups'
import type { Engine, ModelEntry } from './types'

export type LoadMode = 'llamacpp' | 'mlx' | 'rapid-mlx' | 'mlx-vlm' | 'vllm' | 'litert-lm' | 'sdk-llama' | 'none'

export function loadModeFor(model: Pick<ModelEntry, 'laya'> & Partial<Pick<ModelEntry, 'format'>>, activeEngine?: Pick<Engine, 'kind' | 'formats'>): LoadMode {
  if (model.laya) return 'none'
  if (activeEngine?.kind === 'turbollm-sdk') return sdkRowLoadMode(activeEngine.formats, model.format)
  switch (activeEngine?.kind) {
    case 'llama-server':
      return 'llamacpp'
    case 'mlx':
      return 'mlx'
    case 'rapid-mlx':
      return 'rapid-mlx'
    case 'mlx-vlm':
      return 'mlx-vlm'
    case 'vllm':
      return 'vllm'
    case 'litert-lm':
      return 'litert-lm'
    default:
      return 'none'
  }
}

/** The in-app SDK's LiteRT-LM row (it reads only .litertlm) takes LiteRT-LM's options (ADR-462): its backend reaches
 *  the SDK through litertLmConfig, its ctx and threads through the load request. A row that reads GGUF (the in-app
 *  llama.cpp row, and the legacy row for anything but a .litertlm bundle) takes the in-app llama.cpp options, which
 *  reach the SDK through the load request's `llama` settings. A row with no formats has no knobs. */
function sdkRowLoadMode(formats: Engine['formats'], modelFormat?: ModelEntry['format']): LoadMode {
  const read = formats ?? []
  if (readsOnlyLitert(read)) return 'litert-lm'
  if (!read.includes('gguf')) return 'none'
  return modelFormat === 'litertlm' ? 'litert-lm' : 'sdk-llama'
}
