// The in-app SDK engines are registered by the Android reconciler, which alone decides whether one becomes the active
// engine (ADR-462). Registering it must therefore never select it, and the per-process bearer token must never be stored.
import assert from 'node:assert/strict'
import { join } from 'node:path'
import { test } from 'node:test'
import { ConfigStore, type Engine } from '../config/config'
import { Registry } from './registry'
import { LITERT_INFO, LLAMA_INFO, sdkRowsOf } from '../test-support/android-engines'
import { tmpDir } from '../test-support/tmp'

const SDK_URL = 'http://sdk.invalid:1'

function registryWithLlamaCpp(): { reg: Registry; store: ConfigStore } {
  const store = ConfigStore.load(join(tmpDir('tllm-sdk-registry-'), 'config.json'))
  const llama: Engine = {
    id: 'llama', name: 'llama.cpp', binPath: '/x/llama-server', kind: 'llama-server', version: '',
    capabilities: { kvTypes: [], flags: [] }, addedAt: '',
  }
  store.update((c) => {
    c.engines = [llama]
    c.activeEngineId = llama.id
  })
  return { reg: new Registry(store), store }
}

function emptyRegistry(): Registry {
  const store = ConfigStore.load(join(tmpDir('tllm-sdk-registry-'), 'config.json'))
  store.update((c) => {
    c.engines = []
    c.activeEngineId = ''
  })
  return new Registry(store)
}

// ADR-462: one row per SDK engine, keyed by kind 'turbollm-sdk' + sdkEngine.id (plan D-4). The first five cases are the
// former single-row registration's cases (M1), ported one-for-one.

/** The M1 build's single SDK row, which names no SDK engine. */
function addLegacySdkRow(reg: Registry): Engine {
  const legacy: Engine = {
    id: 'm1', name: 'TurboLLM SDK', binPath: '', kind: 'turbollm-sdk', version: 'in-app', baseUrl: SDK_URL,
    capabilities: { kvTypes: [], flags: [] }, addedAt: '',
  }
  reg.reinstate(legacy, false)
  return legacy
}

test('upsertSdkEngine registers an in-app row at its base URL with no binary, carrying the descriptor', () => {
  const { reg } = registryWithLlamaCpp()
  const eng = reg.upsertSdkEngine(LITERT_INFO, SDK_URL)
  assert.equal(eng.kind, 'turbollm-sdk')
  assert.equal(eng.name, 'LiteRT-LM')
  assert.equal(eng.baseUrl, SDK_URL)
  assert.equal(eng.binPath, '')
  assert.equal(eng.version, 'in-app')
  assert.deepEqual(eng.capabilities, { kvTypes: [], flags: [] })
  assert.deepEqual(reg.get(eng.id)?.sdkEngine, { id: 'litert-lm', kind: 'litert-lm', formats: ['litertlm'], backends: ['gpu', 'cpu'] })
})

test('upsertSdkEngine leaves the active engine as it was', () => {
  const { reg } = registryWithLlamaCpp()
  reg.upsertSdkEngine(LITERT_INFO, SDK_URL)
  assert.equal(reg.list().activeEngineId, 'llama')
})

test('upsertSdkEngine does not select itself even when no engine is active', () => {
  const reg = emptyRegistry()
  reg.upsertSdkEngine(LLAMA_INFO, SDK_URL)
  assert.equal(reg.list().activeEngineId, '')
})

test('upsertSdkEngine stores no token in config', () => {
  const { reg, store } = registryWithLlamaCpp()
  const eng = reg.upsertSdkEngine(LLAMA_INFO, SDK_URL)
  const stored = store.snapshot().engines.find((e) => e.id === eng.id)
  assert.deepEqual(
    Object.keys(stored ?? {}).filter((key) => /token|auth|bearer|secret/i.test(key)),
    [],
  )
})

test('two SDK engines make two rows with distinct ids, and neither is active', () => {
  const reg = emptyRegistry()
  const llama = reg.upsertSdkEngine(LLAMA_INFO, SDK_URL)
  const litert = reg.upsertSdkEngine(LITERT_INFO, SDK_URL)
  assert.notEqual(llama.id, litert.id)
  assert.deepEqual(sdkRowsOf(reg).map((e) => e.sdkEngine?.id), ['llama.cpp-cpu', 'litert-lm'])
  assert.equal(reg.list().activeEngineId, '')
})

test('upsertSdkEngine again keeps one row per SDK engine id and repairs its URL', () => {
  const reg = emptyRegistry()
  const llama = reg.upsertSdkEngine(LLAMA_INFO, SDK_URL)
  const litert = reg.upsertSdkEngine(LITERT_INFO, SDK_URL)
  const next = 'http://sdk-next.invalid:1'
  assert.equal(reg.upsertSdkEngine(LLAMA_INFO, next).id, llama.id)
  assert.equal(reg.upsertSdkEngine({ ...LITERT_INFO, name: 'LiteRT-LM 2' }, next).id, litert.id)
  assert.deepEqual(sdkRowsOf(reg).map((e) => [e.id, e.name, e.baseUrl]), [
    [llama.id, 'llama.cpp (CPU)', next],
    [litert.id, 'LiteRT-LM 2', next],
  ])
})

test('a legacy SDK row is adopted under its id when adoptLegacy is set', () => {
  const reg = emptyRegistry()
  const legacy = addLegacySdkRow(reg)
  const adopted = reg.upsertSdkEngine(LLAMA_INFO, 'http://sdk-next.invalid:1', { adoptLegacy: true })
  assert.equal(adopted.id, legacy.id)
  assert.deepEqual(sdkRowsOf(reg).map((e) => [e.id, e.name, e.sdkEngine?.id, e.baseUrl]), [
    [legacy.id, 'llama.cpp (CPU)', 'llama.cpp-cpu', 'http://sdk-next.invalid:1'],
  ])
})

test('without adoptLegacy a legacy SDK row is left alone and a new row is made', () => {
  const reg = emptyRegistry()
  const legacy = addLegacySdkRow(reg)
  const fresh = reg.upsertSdkEngine(LITERT_INFO, SDK_URL)
  assert.notEqual(fresh.id, legacy.id)
  const legacyNow = reg.get(legacy.id)
  assert.equal(legacyNow?.name, 'TurboLLM SDK')
  assert.equal(legacyNow?.sdkEngine, undefined)
})

test('addLitertLm with fillEmptySelection false registers without selecting; without opts it still selects', () => {
  const quiet = emptyRegistry()
  quiet.addLitertLm('litert-lm-android', '/lib/liblitert_lm_main.so', '1', { fillEmptySelection: false })
  assert.equal(quiet.list().activeEngineId, '')
  const loud = emptyRegistry()
  const eng = loud.addLitertLm('litert-lm-android', '/lib/liblitert_lm_main.so', '1')
  assert.equal(loud.list().activeEngineId, eng.id)
})

// The in-app llama.cpp engine runs llama-server's own engine, and the SDK sends that llama.cpp's --version and --help:
// the row's capabilities and version are read from them as a llama-server's are from its own binary (probe.ts).
const LLAMA_SERVER_HELP = [
  'version: 1.1.1-dev (build 0, commit be51313)',
  'built with Clang for Android',
  '',
  '----- common params -----',
  '',
  '-c,    --ctx-size N                    size of the prompt context (default: 4096)',
  '-ctk,  --cache-type-k TYPE             KV cache data type for K',
  '                                       allowed values: f32, f16, bf16, q8_0, q4_0, q4_1, iq4_nl, q5_0, q5_1',
  '',
  '----- sampling params -----',
  '',
  '--min-p N                              min-p sampling (default: 0.05)',
  '',
  '----- speculative params -----',
  '',
  '--spec-type [none|draft-simple|draft-dflash|ngram-simple]',
  '                                       type of speculative decoding to use (default: none)',
  '-md,   --model-draft FNAME             draft model for speculative decoding',
  '',
].join('\n')

test('an in-app llama.cpp row takes its capabilities and version from the llama-server help the SDK sends', () => {
  const reg = emptyRegistry()
  const eng = reg.upsertSdkEngine({ ...LLAMA_INFO, llamaServerHelp: LLAMA_SERVER_HELP }, SDK_URL)
  for (const flag of ['--ctx-size', '--cache-type-k', '--min-p', '--spec-type', '--model-draft', 'spec-type:draft-dflash', 'spec-type:draft-simple']) {
    assert.ok(eng.capabilities.flags.includes(flag), flag)
  }
  assert.ok(eng.capabilities.kvTypes.includes('q8_0'))
  assert.equal(eng.version, '1.1.1-dev (build 0, commit be51313)')
})

test('an SDK row without llama-server help keeps no flags, which reads as unprobed', () => {
  const reg = emptyRegistry()
  const eng = reg.upsertSdkEngine(LITERT_INFO, SDK_URL)
  assert.deepEqual(eng.capabilities, { kvTypes: [], flags: [] })
  assert.equal(eng.version, 'in-app')
})

