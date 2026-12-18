export type ProviderTestKind =
  'key' | 'models' | 'search' | 'classification' | 'embeddings' | 'voices' | 'get';

// Matches internal/app/proxy/providercheck/check.go ForProfile.
const MODEL_LIST_PROFILES = new Set([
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
]);

// Matches primary search profiles in internal/proxyprofile/profile.go (excludes companion exa-mcp).
const SEARCH_PROFILES = new Set([
  'exa',
  'brave',
  'tavily',
  'perplexity',
  'parallel',
  'youcom',
  'keenable',
  'sofya',
]);

// Matches classification profiles in internal/proxyprofile/profile.go.
const CLASSIFICATION_PROFILES = new Set(['typesafe', 'openai-decisions', 'cloudflare-clef']);

// Matches primary embeddings profiles in internal/proxyprofile/profile.go (excludes companion jina-reader).
const EMBEDDINGS_PROFILES = new Set(['voyage', 'jina', 'openai-embeddings']);

// Matches media profiles with a read-only voice-listing endpoint.
const VOICES_PROFILES = new Set(['elevenlabs']);

export const DEFAULT_SEARCH_QUERY = 'Go programming language';
export const DEFAULT_CLASSIFICATION_INPUT = 'My invoice is incorrect';
export const DEFAULT_EMBEDDINGS_INPUT = 'Go programming language';

/**
 * Classifies how a route profile can be tested, shared by saved providers and draft forms.
 * Empty profile or 'relay' uses an operator-chosen relative GET request.
 */
export function testKind(profile: string): ProviderTestKind | undefined {
  const id = profile.trim();
  if (!id || id === 'relay') return 'get';
  if (id === 'openrouter') return 'key';
  if (MODEL_LIST_PROFILES.has(id)) return 'models';
  if (SEARCH_PROFILES.has(id)) return 'search';
  if (CLASSIFICATION_PROFILES.has(id)) return 'classification';
  if (EMBEDDINGS_PROFILES.has(id)) return 'embeddings';
  if (VOICES_PROFILES.has(id)) return 'voices';
  return undefined;
}
