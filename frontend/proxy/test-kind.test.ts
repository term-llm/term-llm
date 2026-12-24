import { expect, it } from 'vitest';
import { testKind } from './test-kind';

it('uses an authenticated key check for OpenRouter', () => {
  expect(testKind('openrouter')).toBe('key');
});

it.each([
  'copilot',
  'grok',
  'openai',
  'xai',
  'venice',
  'nearai',
  'sambanova',
  'obscurify',
  'hopscotch',
  'zen',
  'opencode-go',
  'mistral',
  'gemini',
  'vllm',
  'openai-compatible',
  'chatgpt',
  'anthropic',
  'ollama',
])('classifies model-list profile %s as models', (profile) => {
  expect(testKind(profile)).toBe('models');
});

it.each(['exa', 'brave', 'tavily', 'perplexity', 'parallel', 'youcom', 'keenable', 'sofya'])(
  'classifies search profile %s as search',
  (profile) => {
    expect(testKind(profile)).toBe('search');
  },
);

it.each(['typesafe', 'openai-decisions', 'cloudflare-clef'])(
  'classifies classifier profile %s as classification',
  (profile) => {
    expect(testKind(profile)).toBe('classification');
  },
);

it.each(['voyage', 'jina'])('classifies embeddings profile %s as embeddings', (profile) => {
  expect(testKind(profile)).toBe('embeddings');
});

it('classifies elevenlabs as voices', () => {
  expect(testKind('elevenlabs')).toBe('voices');
});

it.each(['', '   ', 'relay'])('classifies %j as get', (profile) => {
  expect(testKind(profile)).toBe('get');
});

it.each([
  'chatgpt-backend',
  'chatgpt-openai',
  'gemini-live',
  'grok-bin',
  'jina-reader',
  'exa-mcp',
  'claude-bin',
  'agy-bin',
  'bedrock',
  'flux',
  'opencode-go-messages',
  'opencode-go-gemini',
  'cursor-bin',
  'unknown-future-profile',
])('returns undefined for unsupported or companion profile %s', (profile) => {
  expect(testKind(profile)).toBeUndefined();
});
