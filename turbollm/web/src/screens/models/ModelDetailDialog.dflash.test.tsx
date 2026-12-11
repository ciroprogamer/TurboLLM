// A DFlash draft (a DSpark/DFlash GGUF, the scanner's `draft`) is no chat model and is rarely published beside its
// target (rasyosef/LFM3-1.7B-DSpark-GGUF drafts for LiquidAI/LFM3-1.7B): the DFlash picker lists drafts only, scoped
// to the ones whose header names this model, and Load settings offers a matching draft while speculative decoding is
// off. The in-app engine offers DFlash too.
import { describe, it, expect, vi } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { ModelDetailDialog } from './ModelDetailDialog'
import { defaultGpu, defaultVllm } from '../../lib/types'
import type { LoadProfile, ModelDetail } from '../../lib/types'

const h = vi.hoisted(() => ({ detail: null as unknown, engines: null as unknown }))

function profile(over: Partial<LoadProfile> = {}): LoadProfile {
  return {
    ctx: 8192, ngl: 0, nCpuMoe: 0, parallel: 1, kvUnified: true, kvTypeK: 'f16', kvTypeV: 'f16',
    flashAttn: 'auto', kvOffload: true, threads: 0, threadsBatch: 0, useMmproj: false, mmprojGpu: false,
    imageMaxTokens: 0, cacheReuse: 0, useJinja: true, chatTemplateFile: '', speculative: 'off',
    mtpHeadPath: '', draftModelPath: '',
    sampling: { temp: 0.8, topP: 0.95, topK: 40, minP: 0.05, repeatPenalty: 1, presencePenalty: 0, frequencyPenalty: 0, stop: [] },
    contextOverflow: 'shift', nKeep: 0, ropeScalingType: 'none', ropeFreqBase: 0, ropeFreqScale: 0,
    gpu: defaultGpu(), vllm: defaultVllm(), extraArgs: [],
    ...over,
  }
}

function detail(p: LoadProfile): ModelDetail {
  return {
    key: 'lfm3', name: 'LFM3 1.7B', path: '/models/lfm3.gguf', dir: '/models', format: 'gguf',
    sizeBytes: 1.1e9, sizeLabel: '1.7B', arch: 'lfm3', quant: 'Q4_K_M', nativeCtx: 32768, blockCount: 24,
    headCountKv: 8, moe: false, expertCount: 0, nextnLayers: 0, vision: false, audio: false,
    mmprojPath: null, hasChatTemplate: true, reasoningEffort: false, embedding: false, incomplete: false,
    parseError: null, loaded: false, hasProfile: false, benchTps: null, lastTps: null, liveTps: null,
    compatibleWithActiveEngine: true, mtime: '', sourceRepo: 'LiquidAI/LFM3-1.7B-GGUF',
    profile: p, vramFit: { estMb: 0, totalVramMb: 0, pct: 0, verdict: 'fits' },
    gpu: { name: 'Test GPU', vramMb: 16000 }, gpus: [{ name: 'Test GPU', vramMb: 16000 }], cores: 8,
  } as unknown as ModelDetail
}

// Built ONCE at module scope: the dialog clones its draft in an effect keyed on `detail` identity.
const OFF = detail(profile())
const DFLASH = detail(profile({ speculative: 'dflash' }))
const SDK_NEXTN = detail(profile({ speculative: 'nextn' }))
const SERVER = { engines: [{ id: 'e1', name: 'llama.cpp', kind: 'llama-server', capabilities: { kvTypes: ['f16'], flags: [] } }], activeEngineId: 'e1' }
const IN_APP = {
  engines: [{ id: 'sdk', name: 'In-app llama.cpp', kind: 'turbollm-sdk', formats: ['gguf'], capabilities: { kvTypes: ['f16'], flags: [] } }],
  activeEngineId: 'sdk',
}
// The in-app llama.cpp row as the daemon now registers it: its capabilities parsed from llama-server's --help, which
// the in-app engine prints for its own llama.cpp.
const IN_APP_PROBED = {
  engines: [{
    id: 'sdk', name: 'llama.cpp (CPU)', kind: 'turbollm-sdk', formats: ['gguf'],
    sdkEngine: { id: 'llama.cpp-cpu', kind: 'llama.cpp', formats: ['gguf'], backends: ['cpu', 'gpu'] },
    capabilities: {
      kvTypes: ['f16', 'q8_0', 'q4_0'],
      flags: ['--spec-type', '--model-draft', '--spec-draft-model', 'spec-type:draft-simple', 'spec-type:draft-dflash', '--cache-ram', '--repeat-penalty'],
    },
  }],
  activeEngineId: 'sdk',
}
const DRAFT_MODE = detail(profile({ speculative: 'draft' }))
const PRESETS = { presets: [], pinnedId: null }
const STATUS = { engine: { state: 'stopped' } }
const row = (over: Record<string, unknown>) => ({ loaded: false, embedding: false, compatibleWithActiveEngine: true, sourceRepo: null, format: 'gguf', dir: '/models', ...over })
const MODELS = {
  models: [
    row({ key: 'lfm3', name: 'LFM3 1.7B', quant: 'Q4_K_M', path: '/models/lfm3.gguf', sourceRepo: 'LiquidAI/LFM3-1.7B-GGUF' }),
    row({ key: 'lfm3-350m', name: 'LFM3 350M', quant: 'Q8_0', path: '/models/lfm3-350m.gguf' }),
    row({ key: 'dspark', name: 'LFM3 1.7B DSpark', quant: 'Q8_0', path: '/models/dspark.gguf', draft: { kind: 'dflash', target: 'LFM3 1.7B', targetRepo: 'LiquidAI/LFM3-1.7B' } }),
    row({ key: 'qwen-dflash', name: 'Qwen3 8B DFlash', quant: 'Q8_0', path: '/models/qwen-dflash.gguf', draft: { kind: 'dflash', target: 'Qwen3 8B', targetRepo: 'Qwen/Qwen3-8B' } }),
    row({ key: 'lfm3-eagle3', name: 'LFM3 1.7B EAGLE3', quant: 'F16', path: '/models/lfm3-eagle3.gguf', draft: { kind: 'eagle3', target: 'LFM3 1.7B', targetRepo: 'LiquidAI/LFM3-1.7B' } }),
  ],
}

vi.mock('../../lib/queries', () => ({
  useEngines: () => ({ data: h.engines ?? SERVER }),
  useModelDetail: () => ({ data: h.detail }),
  useModelActions: () => ({
    load: { mutate: vi.fn(), isPending: false, error: null },
    eject: { mutate: vi.fn(), isPending: false },
    save: { mutate: vi.fn(), isPending: false },
    reset: { mutate: vi.fn(), isPending: false },
  }),
  useBenchActions: () => ({
    start: { mutate: vi.fn(), isPending: false, error: null },
    cancel: { mutate: vi.fn() },
    save: { mutate: vi.fn() },
  }),
  useBenchState: () => null,
  useStatus: () => ({ data: STATUS }),
  useModelPresets: () => ({ data: PRESETS }),
  useModelPresetMutations: () => ({
    apply: { mutate: vi.fn() }, create: { mutate: vi.fn(), isPending: false },
    update: { mutate: vi.fn(), isPending: false }, remove: { mutate: vi.fn() },
  }),
  useModels: () => ({ data: MODELS }),
}))
vi.mock('../../lib/api', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../../lib/api')>()),
  track: vi.fn(),
}))

function renderDialog(d: ModelDetail, engines: unknown = null) {
  h.detail = d
  h.engines = engines
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <ModelDetailDialog modelKey="lfm3" onClose={vi.fn()} />
    </QueryClientProvider>,
  )
}

async function draftSelect() {
  const label = await screen.findByText('Draft model')
  return within(label.parentElement!.parentElement!).getByRole('combobox') as HTMLSelectElement
}
const optionValues = (select: HTMLSelectElement) => within(select).getAllByRole('option').map((o) => (o as HTMLOptionElement).value)

describe('ModelDetailDialog — DFlash drafts', () => {
  // Some forks' DFlash drafts carry their base architecture, so 'Show all models' offers every GGUF chat model too, as
  // the picker did before drafts were recognised. An EAGLE3 draft is never a DFlash draft.
  it("lists the drafts made for this model, and every DFlash draft and chat model on 'Show all models'", async () => {
    renderDialog(DFLASH)
    const select = await draftSelect()
    expect(optionValues(select)).toEqual(['', '/models/dspark.gguf'])
    expect(screen.getByText(/Drafts made for this model: by their own header, or from/)).toBeTruthy()
    await userEvent.click(screen.getByRole('button', { name: 'Show all models' }))
    expect(optionValues(await draftSelect())).toEqual(['', '/models/lfm3-350m.gguf', '/models/dspark.gguf', '/models/qwen-dflash.gguf'])
  })

  it('offers chat models, not drafts that cannot run alone, in draft mode', async () => {
    renderDialog(DRAFT_MODE, IN_APP_PROBED)
    expect(optionValues(await draftSelect())).toEqual(['', '/models/lfm3-350m.gguf'])
  })

  it('offers a matching draft while speculative decoding is off, and "Use it" picks it', async () => {
    renderDialog(OFF)
    expect(await screen.findByText(/A DFlash draft for this model is in your library: LFM3 1\.7B DSpark\./)).toBeTruthy()
    await userEvent.click(screen.getByRole('button', { name: 'Use it' }))
    expect((await draftSelect()).value).toBe('/models/dspark.gguf')
    expect(screen.queryByRole('button', { name: 'Use it' })).toBeNull()
  })

  it('offers DFlash on the in-app engine, with its draft tokens and no min drafts', async () => {
    renderDialog(DFLASH, IN_APP)
    expect(await screen.findByText('Speculative decoding')).toBeTruthy()
    expect((await draftSelect()).value).toBe('')
    expect(screen.getByText('Draft tokens')).toBeTruthy()
    expect(screen.queryByText('Min drafts')).toBeNull()
    expect(screen.queryByRole('button', { name: 'NextN' })).toBeNull()
  })

  it('reads a mode the in-app engine does not run as Off', async () => {
    renderDialog(SDK_NEXTN, IN_APP)
    expect(await screen.findByText('Speculative decoding')).toBeTruthy()
    expect(screen.queryByText('Draft model')).toBeNull()
    expect(screen.getByText(/A DFlash draft for this model is in your library/)).toBeTruthy()
  })

  it('offers every draft mode the in-app engine\'s llama-server takes, with max and min drafts outside DFlash', async () => {
    renderDialog(DRAFT_MODE, IN_APP_PROBED)
    expect(await screen.findByText('Speculative decoding')).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Draft' })).toBeTruthy()
    expect(screen.getByRole('button', { name: 'DFlash' })).toBeTruthy()
    expect(screen.getByText('Max drafts')).toBeTruthy()
    expect(screen.getByText('Min drafts')).toBeTruthy()
    expect(screen.queryByText('Draft tokens')).toBeNull()
  })
})

describe("ModelDetailDialog — the in-app llama.cpp engine takes llama-server's options", () => {
  it('shows penalties, parallel requests and template beside its own placement group, each control once', async () => {
    renderDialog(OFF, IN_APP_PROBED)
    expect(await screen.findByText('Compute')).toBeTruthy()
    expect(screen.getByText('KV cache memory')).toBeTruthy()
    for (const label of ['Repeat penalty', 'Presence penalty', 'Frequency penalty', 'Stop strings', 'Parallel requests', 'Context overflow', 'Use Jinja chat template']) {
      expect(screen.getByText(label)).toBeTruthy()
    }
    // Context, cache types and batch are the in-app group's: shown once, not again from the llama-server section.
    expect(screen.getAllByText('Context length')).toHaveLength(1)
    expect(screen.getAllByText('K cache type')).toHaveLength(1)
    expect(screen.queryByText('Micro-batch size')).toBeNull()
    expect(screen.queryByText('Auto-fit GPU layers')).toBeNull()
  })

  it('has an Advanced section with cache reuse and the prompt cache, but no engine port or second thread count', async () => {
    renderDialog(OFF, IN_APP_PROBED)
    await userEvent.click(await screen.findByRole('button', { name: /Advanced/ }))
    expect(screen.getByText('Reuse cached prompt')).toBeTruthy()
    expect(screen.getByText('Prompt cache RAM (MiB)')).toBeTruthy()
    expect(screen.getByText('RoPE scaling')).toBeTruthy()
    expect(screen.queryByText('Engine port')).toBeNull()
    expect(screen.getAllByText('CPU threads')).toHaveLength(1)
    expect(screen.getByText('Extra command-line flags')).toBeTruthy()
  })
})
