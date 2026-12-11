// A speculative-decoding draft (a DFlash/DSpark GGUF, the scanner's `draft`) speeds up the model it was made for and
// never loads on its own (the daemon refuses it): its Library row says which model it is for, with no Load and no
// Load settings of its own.
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { ModelsScreen } from './ModelsScreen'
import type { ModelEntry } from '../lib/types'

// The models list as the daemon answers it; each test sets it before rendering.
const state: { models: ModelEntry[] } = { models: [] }
const setHidden = vi.fn()

vi.mock('../lib/queries', () => ({
  queryKeys: { models: ['models'], status: ['status'] },
  useModels: () => ({ data: { models: state.models, scanning: false }, isLoading: false, isError: false, refetch: vi.fn() }),
  useModelDirs: () => ({ data: { dirs: ['/models'], primaryDir: '/models' } }),
  useModelMutations: () => ({
    rescan: { mutate: vi.fn() }, addDir: { mutate: vi.fn(), isPending: false, error: null },
    removeDir: { mutate: vi.fn() }, setPrimaryDir: { mutate: vi.fn(), isPending: false },
  }),
  useModelActions: () => ({
    load: { mutate: vi.fn(), isPending: false, variables: undefined },
    eject: { mutate: vi.fn(), isPending: false },
    setHidden: { mutate: setHidden, isPending: false },
  }),
  useStatus: () => ({ data: { engine: { state: 'stopped' }, model: null } }),
  useSysInfo: () => ({ data: undefined }),
  useShowAllEngineModels: () => false,
  useDownloads: () => ({ data: undefined }),
}))
vi.mock('../lib/model-loader', () => ({ useModelLoader: () => ({ requestLoad: vi.fn(), isPending: false, pendingKey: undefined }) }))
vi.mock('../lib/link-queries', () => ({
  useLinks: () => ({ data: undefined }),
  useRemoteModels: () => ({ data: undefined }),
  useRemoteModelActions: () => ({
    load: { mutate: vi.fn(), isPending: false, variables: undefined },
    unload: { mutate: vi.fn(), isPending: false, variables: undefined },
  }),
}))
vi.mock('../lib/onboarding-queries', () => ({ useOnboardingState: () => ({ data: undefined }) }))
vi.mock('../lib/usePinnedModels', () => ({ usePinnedModels: () => ({ isPinned: () => false, togglePinned: vi.fn() }) }))
vi.mock('./models/DiscoverTab', () => ({ DiscoverTab: () => null }))
vi.mock('./models/ModelDetailDialog', () => ({ ModelDetailDialog: () => null }))
vi.mock('./models/HfRepoDialog', () => ({ HfRepoDialog: () => null }))
vi.mock('./engines/FsBrowser', () => ({ FsBrowser: () => null }))
vi.mock('../lib/api', async (importOriginal) => ({
  ...(await importOriginal<typeof import('../lib/api')>()),
  track: vi.fn(),
  deleteModel: vi.fn(),
}))
let desktop = true
vi.mock('../lib/useIsDesktop', () => ({ useIsDesktop: () => desktop }))

function entry(over: Partial<ModelEntry> = {}): ModelEntry {
  return {
    key: 'gemma|Q4_K_M|1', name: 'gemma-3-270m', quant: 'Q4_K_M', arch: 'gemma3', dir: '/models',
    path: '/models/gemma.gguf', sizeBytes: 2.5e8, nativeCtx: 32768, loaded: false,
    compatibleWithActiveEngine: true, format: 'gguf', hasChatTemplate: true,
    ...over,
  } as ModelEntry
}
const LFM3 = entry({ key: 'lfm3 1.7b|Q4_K_M|1', name: 'LFM3 1.7B', arch: 'lfm3', path: '/models/lfm3.gguf' })
const DSPARK = entry({
  key: 'lfm3 1.7b dspark|Q8_0|2', name: 'LFM3 1.7B DSpark', quant: 'Q8_0', arch: 'dflash', path: '/models/dspark.gguf',
  draft: { kind: 'dflash', target: 'LFM3 1.7B', targetRepo: 'LiquidAI/LFM3-1.7B' },
})

function renderScreen(path = '/models') {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <MemoryRouter initialEntries={[path]}><ModelsScreen /></MemoryRouter>
    </QueryClientProvider>,
  )
}

beforeEach(() => {
  state.models = [LFM3, DSPARK]
  desktop = true
})

describe('ModelsScreen — a draft model', () => {
  it.each([[true], [false]])('says which model it speeds up, and offers no Load or Load settings (desktop %s)', (isDesktop) => {
    desktop = isDesktop
    renderScreen()
    expect(screen.getByText('Draft')).toBeTruthy()
    expect(screen.getByText(/Draft for LFM3 1\.7B/)).toBeTruthy()
    expect(screen.getByText('Speeds up LFM3 1.7B')).toBeTruthy()
    // Only the target's row has a Load and a Load settings button.
    expect(screen.getAllByRole('button', { name: /^Load$/ })).toHaveLength(1)
    expect(screen.getAllByRole('button', { name: 'Load settings' })).toHaveLength(1)
  })

  it('reads as a draft for another model when its header names none', () => {
    state.models = [{ ...DSPARK, draft: { kind: 'dflash', target: null, targetRepo: null } }]
    renderScreen()
    expect(screen.getByText(/Draft for another model/)).toBeTruthy()
    expect(screen.queryByRole('button', { name: /^Load$/ })).toBeNull()
  })

  it('keeps its menu: it can still be hidden or deleted', async () => {
    state.models = [DSPARK]
    renderScreen()
    await userEvent.click(screen.getByRole('button', { name: 'Model actions' }))
    expect(await screen.findByRole('menuitem', { name: 'Hide' })).toBeTruthy()
    expect(screen.getByRole('menuitem', { name: /Delete file/ })).toBeTruthy()
  })
})
