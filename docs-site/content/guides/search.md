---
title: "Search"
weight: 6
description: "Use web search in term-llm, choose external providers, and control native versus external search routing."
kicker: "Web search"
featured: true
next:
  label: Jobs
  url: /guides/job-runner/
---
## Search modes

When you use `-s` or `--search`, term-llm can answer with either:

- **native provider search** when the model backend supports it
- **external search tools** using the configured search provider plus page reading

Examples:

```bash
term-llm ask "latest node.js version" -s
term-llm exec "install latest docker" -s
```

## Override search routing

```bash
term-llm ask "latest news" -s --native-search
term-llm ask "latest news" -s --no-native-search
```

`--native-search` overrides settings that force external search. It uses native search when the model provider supports it and falls back to external `web_search` otherwise (for example, on OpenRouter). It does not disable external page fetching (`read_url`), which is decided separately. Use `--no-native-search` to force external search.

## Default providers

term-llm defaults to Exa MCP for external search and Jina Reader for page fetch:

```yaml
search:
  provider: exa_mcp
  fetch_provider: jina
  force_external: false

  exa_mcp:
    url: https://mcp.exa.ai/mcp # optional; this is the default
    api_key: ${EXA_API_KEY}    # optional; raises Exa MCP free-tier limits
```

With these defaults, `web_search` uses Exa's free remote MCP server, while `read_url` continues to use the default Jina markdown reader. You do not need an Exa API key unless you want higher Exa MCP limits.

## Configure external search

Common configurations:

Default: Exa MCP search + Jina page fetch:

```yaml
search:
  provider: exa_mcp
  fetch_provider: jina
```

Use Exa MCP for both search and page fetch:

```yaml
search:
  provider: exa_mcp
  fetch_provider: exa_mcp
```

Use another search provider while keeping Jina for `read_url`:

```yaml
search:
  provider: perplexity
  fetch_provider: jina
  perplexity:
    api_key: ${PERPLEXITY_API_KEY}
```

Provider-specific credentials:

```yaml
search:
  exa:
    api_key: ${EXA_API_KEY}

  exa_mcp:
    # url is optional; defaults to https://mcp.exa.ai/mcp
    # api_key is optional; set it to raise Exa MCP free-tier limits
    api_key: ${EXA_API_KEY}

  context:
    api_key: ${CONTEXT_DEV_API_KEY}

  parallel:
    api_key: ${PARALLEL_API_KEY}

  youcom:
    # api_key is optional; without it the keyless free tier is used
    api_key: ${YDC_API_KEY}

  sofya:
    api_key: ${SOFYA_API_KEY}

  specstream:
    api_key: ${SPECSTREAM_API_KEY}

  brave:
    api_key: ${BRAVE_API_KEY}

  google:
    api_key: ${GOOGLE_SEARCH_API_KEY}
    cx: ${GOOGLE_SEARCH_CX}
```

Available external providers:

| Provider | Credentials | Notes |
|---|---|---|
| DuckDuckGo | none | free fallback option |
| Exa | `EXA_API_KEY` | semantic search |
| Exa MCP | optional `EXA_API_KEY` | default, free remote MCP-backed search (`provider: exa_mcp`); can also back page fetch with `fetch_provider: exa_mcp` |
| Perplexity | `PERPLEXITY_API_KEY` | search API with concise answer-oriented results |
| Parallel | `PARALLEL_API_KEY` | ranked search with multi-paragraph source excerpts (`provider: parallel`) |
| Context.dev | `CONTEXT_DEV_API_KEY` | query-relevant Highlights; unavailable page Highlights use search descriptions. Requests consume account credits (`provider: context`). |
| Tavily | `TAVILY_API_KEY` | agent-oriented search |
| Brave | `BRAVE_API_KEY` | independent index |
| Google | `GOOGLE_SEARCH_API_KEY` + `GOOGLE_SEARCH_CX` | [Custom Search JSON API](https://developers.google.com/custom-search/v1/overview), existing customers only; scheduled to shut down January 1, 2027 |
| You.com | optional `YDC_API_KEY` | works with no key on the free keyless tier (about 100 searches a day); a [key](https://you.com/platform?utm_source=samsaffron-term-llm&utm_medium=oss_integration&utm_campaign=2026-11-oss-integrations&utm_content=docs) switches to the Web Search API for higher limits (`provider: youcom`) |
| Keenable | optional `KEENABLE_API_KEY` | works with no key (1,000 requests per hour per IP, see [rate limits](https://docs.keenable.ai/rate-limits)); a key removes the hourly cap (`provider: keenable`) |
| Sofya | `SOFYA_API_KEY` | sends queries to Sofya; each successful snippet search costs one credit. Get a key at [sofya.co](https://sofya.co/dashboard) (`provider: sofya`). |
| SpecStream | `SPECSTREAM_API_KEY` | sends queries to the SpecStream fast tier ($1 per 1,000 searches); results use page passages when returned, else the snippet. Get a key at [specstream.ai](https://specstream.ai) (`provider: specstream`). |

To use Keenable without an API key, set `search.provider: keenable`.

Available fetch providers:

| Provider | Notes |
|---|---|
| Jina | default `read_url` implementation (`fetch_provider: jina`) |
| Exa MCP | use Exa MCP `web_fetch_exa` for `read_url` (`fetch_provider: exa_mcp`) |
| none | do not expose the external `read_url` tool (`fetch_provider: none`) |

`search.provider` and `search.fetch_provider` are independent. For example, `provider: exa_mcp` with `fetch_provider: jina` gives Exa MCP search results but keeps Jina for reading individual pages.

### Use a credential proxy

To use search or fetch without storing vendor keys on this machine, add and
approve a [search or fetch provider on the credential proxy](/guides/credential-proxy/#search-and-fetch-presets).
Use its provider name in `proxy.providers`, for example `providers: [exa, jina]`
under `proxy:`. This binds Exa REST, Exa MCP and Jina Reader when granted.
Your explicit search and fetch selectors still win over proxy defaults.

### URL checks and proxies

Before fetching, `read_url` validates the target and each redirect, rejecting local and private-network destinations. Direct redirect-check connections are pinned to the validated IP addresses while retaining the URL's hostname for HTTP and TLS.

Redirect checks honor `HTTP_PROXY`, `HTTPS_PROXY`, and `NO_PROXY`. Configured proxies are trusted routing endpoints: requests go to the proxy, and the proxy resolves the original target hostname using its own DNS and egress policy. Local validation cannot verify which destination IP a proxy ultimately uses, so configure only trusted proxies and enforce destination restrictions at the proxy as needed.

## Native versus external priority

Priority is:

1. CLI override: `--native-search` or `--no-native-search`
2. global config: `search.force_external: true`
3. provider config: `use_native_search: false`
4. default provider behavior

Example:

```yaml
search:
  force_external: true

providers:
  gemini:
    use_native_search: false
```

## Search in chat and agents

In chat mode:

- `Ctrl+S` toggles web search
- `/search` toggles web search

Agents can also enable search in their configuration:

```yaml
search: true
```

That exposes web search and page-reading tools to the agent.

## When to prefer each mode

Use **native search** when:

- you want the provider’s built-in grounding behavior
- you trust the provider’s integrated search product
- you want fewer moving pieces

Use **external search** when:

- you want one search stack across providers
- you need provider-independent behavior
- you want to debug the search pipeline more explicitly

## Related pages

- [Providers and models](/reference/providers-and-models/)
- [Configuration](/reference/configuration/)
- [Usage](/guides/usage/)
