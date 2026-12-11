// A speculative-decoding draft (rasyosef/LFM3-1.7B-DSpark-GGUF: arch `dflash`, tagged `draft-model`, its base model
// LiquidAI/LFM3-1.7B) listed as a model of its own, with a Load that could only fail. The scanner marks it as a draft
// and names the model it drafts for, from the file's own header.
import assert from 'node:assert/strict'
import { rmSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'
import { test } from 'node:test'
import { defaultConfig, type Config, type ConfigStore } from '../config/config'
import { Scanner } from './scanner'
import { tmpDir } from '../test-support/tmp'
import { draftLoadRefusal, draftOf } from './scanner'

const T_UINT32 = 4
const T_STRING = 8
const T_ARRAY = 9

type Value = string | number | string[]

/** Minimal valid GGUF v3 header (scanner.embedding.test.ts's construction, with string arrays). */
function buildGguf(kvs: Array<[string, Value]>): Buffer {
  const parts: Buffer[] = []
  const u32 = (n: number) => { const b = Buffer.alloc(4); b.writeUInt32LE(n); return b }
  const u64 = (n: number) => { const b = Buffer.alloc(8); b.writeBigUInt64LE(BigInt(n)); return b }
  const str = (s: string) => { const body = Buffer.from(s, 'utf8'); return Buffer.concat([u64(body.length), body]) }
  parts.push(u32(0x46554747), u32(3), u64(0), u64(kvs.length))
  for (const [key, value] of kvs) {
    parts.push(str(key))
    if (Array.isArray(value)) parts.push(u32(T_ARRAY), u32(T_STRING), u64(value.length), ...value.map(str))
    else if (typeof value === 'string') parts.push(u32(T_STRING), str(value))
    else parts.push(u32(T_UINT32), u32(value))
  }
  return Buffer.concat(parts)
}

const MIN_SIZE = (1 << 20) + 16

function writeGguf(dir: string, filename: string, kvs: Array<[string, Value]>): string {
  const path = join(dir, filename)
  const header = buildGguf(kvs)
  writeFileSync(path, header.length >= MIN_SIZE ? header : Buffer.concat([header, Buffer.alloc(MIN_SIZE - header.length)]))
  return path
}

function memStore(root: string, seed: Partial<Config> = {}): ConfigStore {
  const cfg: Config = { ...defaultConfig(), modelDirs: [root], ...seed }
  return {
    dir: () => root,
    snapshot: () => cfg, read: () => cfg,
    update: (fn: (c: Config) => void) => { fn(cfg) },
  } as unknown as ConfigStore
}

async function scan(files: Array<[string, Array<[string, Value]>]>) {
  const root = tmpDir('turbollm-draft-test-')
  try {
    for (const [name, kvs] of files) writeGguf(root, name, kvs)
    const scanner = new Scanner(memStore(root))
    await scanner.rescan()
    return scanner.list().models
  } finally {
    rmSync(root, { recursive: true, force: true })
  }
}

const DSPARK_HEADER: Array<[string, Value]> = [
  ['general.architecture', 'dflash'],
  ['general.name', 'LFM3 1.7B DSpark'],
  ['general.tags', ['speculative-decoding', 'speculators', 'dspark', 'draft-model']],
  ['general.base_model.0.name', 'LFM3 1.7B'],
  ['general.base_model.0.repo_url', 'https://huggingface.co/LiquidAI/LFM3-1.7B'],
  ['dflash.block_size', 8],
]

test('a DSpark draft is marked as a draft for the model its header names', async () => {
  const [model] = await scan([['LFM3-1.7B-DSpark-Q8_0.gguf', DSPARK_HEADER]])
  assert.deepEqual(model.draft, { kind: 'dflash', target: 'LFM3 1.7B', targetRepo: 'LiquidAI/LFM3-1.7B' })
})

test('its target, an ordinary model with a base model of its own, is not a draft', async () => {
  const [model] = await scan([['LFM3-1.7B-Q4_K_M.gguf', [
    ['general.architecture', 'lfm3'],
    ['general.name', 'LFM3 1.7B'],
    ['general.tags', ['liquid', 'lfm3', 'text-generation']],
    ['general.base_model.0.name', 'LFM3 1.7B Base'],
    ['general.base_model.0.repo_url', 'https://huggingface.co/LiquidAI/LFM3-1.7B-Base'],
  ]]])
  assert.equal(model.draft, undefined)
  assert.equal('draft' in model, false)
})

test('a dflash or eagle3 file is a draft even when it names no target', () => {
  assert.deepEqual(
    draftOf({ arch: 'dflash', baseModelName: '', baseModelRepo: '' }),
    { kind: 'dflash', target: null, targetRepo: null },
  )
  assert.deepEqual(
    draftOf({ arch: 'EAGLE3', baseModelName: 'Llama 3.1 8B', baseModelRepo: 'meta-llama/Llama-3.1-8B' }),
    { kind: 'eagle3', target: 'Llama 3.1 8B', targetRepo: 'meta-llama/Llama-3.1-8B' },
  )
  assert.equal(draftOf(null), undefined)
})

// A small chat model published for classic drafting carries the draft-model tag too, and runs on its own: it was
// refused a Load and left out of every chat picker.
test('a chat model tagged draft-model is not a draft: it loads and chats on its own', async () => {
  const [model] = await scan([['Qwen3-0.6B-Q4_K_M.gguf', [
    ['general.architecture', 'qwen3'],
    ['general.name', 'Qwen3 0.6B'],
    ['general.tags', ['text-generation', 'draft-model']],
    ['general.base_model.0.name', 'Qwen3 8B'],
  ]]])
  assert.equal(model.draft, undefined)
  assert.equal(draftOf({ arch: 'constructor', baseModelName: '', baseModelRepo: '' }), undefined)
})

test('the refusal of a standalone load names the target and where the draft is used', () => {
  assert.equal(
    draftLoadRefusal('LFM3 1.7B DSpark', { kind: 'dflash', target: 'LFM3 1.7B' }),
    "LFM3 1.7B DSpark is a draft model: it speeds up LFM3 1.7B and can't be loaded on its own. " +
      "Pick it under Speculative decoding in LFM3 1.7B's Load settings.",
  )
  assert.match(
    draftLoadRefusal('A draft', { kind: 'dflash', target: null }),
    /speeds up the model it was made for.*that model's Load settings/,
  )
  // Speculative decoding has no EAGLE3 mode, so its refusal names the flags that use it.
  assert.equal(
    draftLoadRefusal('Llama 3.1 8B EAGLE3', { kind: 'eagle3', target: 'Llama 3.1 8B' }),
    "Llama 3.1 8B EAGLE3 is an EAGLE3 draft model: it speeds up Llama 3.1 8B and can't be loaded on its own. " +
      'Use it from Llama 3.1 8B\'s Load settings, by adding "--spec-type draft-eagle3 --spec-draft-model <this file>" ' +
      'to Extra command-line flags.',
  )
})
