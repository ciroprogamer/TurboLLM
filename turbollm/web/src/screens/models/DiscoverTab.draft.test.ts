// A Hugging Face repo of speculative-decoding drafts (tagged `draft-model`, e.g. rasyosef/LFM3-1.7B-DSpark-GGUF) is
// marked in Discover's results before anyone downloads it as a model of its own.
import { describe, expect, it } from 'vitest'
import { isDraftRepo } from './DiscoverTab'

describe('isDraftRepo', () => {
  it('reads the draft-model tag, in any case', () => {
    expect(isDraftRepo(['llama.cpp', 'gguf', 'speculative-decoding', 'dspark', 'draft-model'])).toBe(true)
    expect(isDraftRepo(['Draft-Model'])).toBe(true)
  })

  it('reads no other tag as a draft', () => {
    expect(isDraftRepo(['gguf', 'speculative-decoding', 'text-generation'])).toBe(false)
    expect(isDraftRepo([])).toBe(false)
    expect(isDraftRepo(undefined)).toBe(false)
  })
})
