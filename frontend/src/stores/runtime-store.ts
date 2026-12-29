import { batch, computed, signal, type ReadonlySignal, type Signal } from '@preact/signals';
import type { Session } from '../domain/types';
import type { RuntimeOption } from './store-types';
import { listFrom } from './store-utils';
import type { AgentChoice } from '../domain/agent-choice';
import {
  defaultProvider,
  matchModelEffortSuffix,
  normalizeServiceTier,
  FAST_TIER,
} from '../domain/runtime';
import type { AppStoreServices } from './app-store-services';
import { MODEL_CATALOG_FRESH_MS, providerFingerprint } from './workspace-cache';

export interface RuntimeStoreOptions {
  activeSession: ReadonlySignal<Session | null>;
  streaming: ReadonlySignal<boolean>;
  draftActive: ReadonlySignal<boolean>;
  activeProjectId: ReadonlySignal<string>;
}

/** Owns provider/model discovery and persisted runtime preferences. */
export class RuntimeStore {
  readonly providers = signal<RuntimeOption[]>([]);
  readonly models = signal<RuntimeOption[]>([]);
  voiceHandoverCapability: unknown = null;
  readonly modelsLoadingProvider = signal<string | null>(null);
  readonly modelCatalogs = signal<Record<string, RuntimeOption[]>>({});
  private modelRequest: Promise<void> = Promise.resolve();
  private modelRequestProvider = '';
  private modelRequestPending = false;
  private modelRequestFingerprint = '';
  /** When each displayed catalog was fetched from the server (cached or live). */
  private readonly catalogFetchedAt = new Map<string, number>();
  private providersVerified = false;
  readonly selectedProvider: Signal<string>;
  readonly selectedModel: Signal<string>;
  readonly selectedEffort: Signal<string>;
  readonly preferredSpeedTier: Signal<string | undefined>;
  readonly selectedReasoningMode: Signal<string>;
  readonly agentNames: Signal<readonly string[]>;
  readonly pinnedAgent: string;
  private readonly agentApprovalActions: Signal<Record<string, boolean> | undefined>;
  private agentRefresh?: Promise<void>;
  /** Explicit named agent preference ('' when none). Automatic choices never write it. */
  readonly selectedAgent: Signal<string>;
  /** Explicit Chat mode (no agent) for a new draft; distinct from the server default. */
  readonly agentChat: Signal<boolean>;
  /** Agent name a new draft is actually sent with. */
  readonly effectiveAgent: ReadonlySignal<string>;
  /** True when no explicit agent choice owns the effective draft agent. */
  readonly agentAutomatic: ReadonlySignal<boolean>;
  /** Resolved identity for labels, including a server-pinned agent. */
  readonly resolvedAgentLabel: ReadonlySignal<string>;
  /** What Automatic resolves to now, independent of an explicit named choice. */
  readonly automaticAgentLabel: ReadonlySignal<string>;
  /**
   * Whether the draft's effective agent can produce approval-governed actions.
   * Undefined means the server could not classify it; callers must stay conservative.
   */
  readonly draftApprovalActions: ReadonlySignal<boolean | undefined>;

  private modelAbort: AbortController | null = null;
  private modelEpoch = 0;

  constructor(
    private readonly services: AppStoreServices,
    private readonly options: RuntimeStoreOptions,
  ) {
    const { storage, keys, config } = services;
    this.selectedProvider = signal(storage.getItem(keys.selectedProvider) || '');
    this.selectedModel = signal(storage.getItem(keys.selectedModel) || '');
    this.selectedEffort = signal(storage.getItem(keys.selectedEffort) || '');
    const storedSpeed = storage.getItem(keys.selectedSpeedTier);
    const legacyFast = storage.getItem(keys.legacySelectedFast);
    const initialSpeed =
      storedSpeed ?? (legacyFast === '1' || legacyFast === 'true' ? FAST_TIER : undefined);
    this.preferredSpeedTier = signal(
      initialSpeed === undefined ? undefined : normalizeServiceTier(initialSpeed),
    );
    if (storedSpeed === null && initialSpeed) {
      storage.setItem(keys.selectedSpeedTier, initialSpeed);
    }
    this.selectedReasoningMode = signal(storage.getItem(keys.selectedReasoningMode) || 'standard');
    this.agentNames = signal(Object.freeze([...config.agentNames]));
    this.pinnedAgent = config.agentNames.length ? '' : config.agentName;
    this.agentApprovalActions = signal(config.agentApprovalActions);
    const agent = storage.getItem(keys.selectedAgent) || '';
    this.selectedAgent = signal(config.agentNames.includes(agent) ? agent : '');
    this.agentChat = signal(storage.getItem(keys.selectedAgentChat) === '1');
    const projectActive = () =>
      this.options.draftActive.value && Boolean(this.options.activeProjectId.value);
    const defaultAgent = computed(() => {
      const fallback = (projectActive() ? config.projectDefaultAgent : config.defaultAgent) || '';
      return this.agentNames.value.includes(fallback) ? fallback : '';
    });
    // A saved Chat preference must not bypass the current server's project policy.
    const explicitChat = () =>
      this.agentChat.value && (!projectActive() || config.allowProjectChat);
    this.effectiveAgent = computed(() => {
      // The server applies its pin regardless of the request's selection.
      if (this.pinnedAgent) return '';
      if (this.selectedAgent.value) return this.selectedAgent.value;
      if (explicitChat()) return '';
      return defaultAgent.value;
    });
    this.agentAutomatic = computed(() => !this.selectedAgent.value && !explicitChat());
    this.automaticAgentLabel = computed(() => this.pinnedAgent || defaultAgent.value || 'Chat');
    this.resolvedAgentLabel = computed(
      () => this.pinnedAgent || this.effectiveAgent.value || 'Chat',
    );
    this.draftApprovalActions = computed(() => {
      const actions = this.agentApprovalActions.value;
      if (!actions) return undefined;
      const name = this.effectiveAgent.value;
      return Object.hasOwn(actions, name) ? actions[name] : undefined;
    });
  }

  refreshAgents(): Promise<void> {
    if (this.pinnedAgent) return Promise.resolve();
    const request: Promise<void> = this.services.endpoints.agents(undefined, 'choices').then(
      ({ selectable, approval_actions }) => {
        // A read started before a more recent invalidation cannot install its
        // snapshot. Mutation callers wait for that newer refresh too.
        if (this.agentRefresh !== request) return this.agentRefresh;
        if (this.services.isDisposed) return;
        batch(() => {
          if (selectable) {
            const current = this.agentNames.peek();
            if (
              selectable.length !== current.length ||
              selectable.some((name, i) => name !== current[i])
            )
              this.agentNames.value = Object.freeze([...selectable]);
          }
          if (selectable || approval_actions) this.agentApprovalActions.value = approval_actions;
        });
      },
      (error) => {
        if (this.agentRefresh !== request) return this.agentRefresh;
        throw error;
      },
    );
    return (this.agentRefresh = request);
  }

  /** Applies an explicit choice; automatic resolution remains read-only. */
  setAgentChoice(choice: AgentChoice): void {
    const { keys, storage } = this.services;
    if (choice.kind === 'agent') {
      this.selectedAgent.value = choice.name;
      this.agentChat.value = false;
      storage.setItem(keys.selectedAgent, choice.name);
      storage.removeItem(keys.selectedAgentChat);
      return;
    }
    this.selectedAgent.value = '';
    storage.removeItem(keys.selectedAgent);
    if (choice.kind === 'chat') {
      this.agentChat.value = true;
      storage.setItem(keys.selectedAgentChat, '1');
    } else {
      this.agentChat.value = false;
      storage.removeItem(keys.selectedAgentChat);
    }
  }

  /** Reset an unavailable Chat choice, keeping explicit named agents intact. */
  syncDraftAgentForProject(projectId: string): void {
    if (this.services.config.allowProjectChat) return;
    if (projectId && !this.selectedAgent.peek() && this.agentChat.peek())
      this.setAgentChoice({ kind: 'auto' });
  }

  /**
   * Installs a provider list. Only an authoritative (server) list may prune a
   * saved preference or refresh the persisted copy; a cached list is a label hint.
   */
  applyProviders(data: Record<string, unknown>, authoritative = true): void {
    const values = listFrom(data, 'data', 'providers', 'items')
      .map((entry) => ({
        ...entry,
        id: String(entry.id || entry.name || ''),
        name: String(entry.display_name || entry.name || entry.id || ''),
        models: Array.isArray(entry.models) ? entry.models : [],
      }))
      .filter((entry) => entry.id);
    if (authoritative) {
      const catalogs = { ...this.modelCatalogs.peek() };
      for (const id of Object.keys(catalogs)) {
        const previous = this.providers.peek().find((entry) => entry.id === id);
        const incoming = values.find((entry) => entry.id === id);
        if (providerFingerprint(previous) === providerFingerprint(incoming)) continue;
        // Freshness cannot outlive the provider configuration it describes.
        delete catalogs[id];
        this.catalogFetchedAt.delete(id);
        if (id === this.selectedProvider.peek()) this.models.value = [];
      }
      this.modelCatalogs.value = catalogs;
    }
    this.providers.value = values;
    if (!authoritative) return;
    this.providersVerified = true;
    this.services.workspaceCache.saveProviders(data);
    if (
      this.selectedProvider.value &&
      !values.some((provider) => provider.id === this.selectedProvider.value)
    ) {
      this.selectedProvider.value = '';
      this.services.storage.removeItem(this.services.keys.selectedProvider);
    }
  }

  /**
   * Shows the last-known provider list and the selected provider's model
   * catalog before discovery answers. Never prunes preferences.
   */
  async restoreCachedDiscovery(): Promise<void> {
    const cache = this.services.workspaceCache;
    if (!cache.enabled) return;
    const providers = await cache.readProviders();
    if (!providers) {
      this.services.recordDiscovery({ discoveryCacheMisses: 1 });
      return;
    }
    // A real response may already have landed while IndexedDB was reading.
    if (!this.providersVerified) this.applyProviders(providers.value.payload, false);
    const provider = this.selectedProvider.peek();
    const fingerprint = providerFingerprint(this.providers.peek().find((p) => p.id === provider));
    const models = provider ? await cache.readModels(provider, fingerprint) : null;
    this.services.recordDiscovery({
      discoveryCacheHits: models ? 2 : 1,
      discoveryCacheMisses: provider && !models ? 1 : 0,
    });
    // Authoritative providers may have landed (and changed this provider's
    // configuration) while IndexedDB was reading: never reinstall a catalog
    // for a fingerprint that is no longer current.
    const current = providerFingerprint(this.providers.peek().find((p) => p.id === provider));
    if (!models || current !== fingerprint || this.modelCatalogs.peek()[provider]) return;
    this.catalogFetchedAt.set(provider, models.updated);
    batch(() => {
      this.modelCatalogs.value = { ...this.modelCatalogs.peek(), [provider]: models.value.models };
      if (provider === this.selectedProvider.peek()) this.models.value = models.value.models;
    });
  }

  /**
   * Background startup discovery: skipped while the displayed catalog is
   * younger than the freshness window, otherwise one deduplicated request.
   */
  refreshModelsInBackground(provider = this.selectedProvider.peek()): Promise<void> {
    const fetchedAt = this.catalogFetchedAt.get(provider);
    if (
      this.modelCatalogs.peek()[provider] &&
      fetchedAt !== undefined &&
      Date.now() - fetchedAt < MODEL_CATALOG_FRESH_MS
    )
      return Promise.resolve();
    return this.loadModels(provider);
  }

  /** Skips providers with no list yet: loading one here would flash the loading state. */
  refreshPicker(): void {
    const provider = this.selectedProvider.peek();
    if (this.modelCatalogs.peek()[provider]) void this.loadModels(provider).catch(() => undefined);
  }

  /** Concurrent loads of the same provider share one request. */
  loadModels(provider = this.selectedProvider.value): Promise<void> {
    const fingerprint = this.catalogFingerprint(provider);
    if (
      this.modelRequestPending &&
      this.modelRequestProvider === provider &&
      this.modelRequestFingerprint === fingerprint
    )
      return this.modelRequest;
    this.modelRequestProvider = provider;
    this.modelRequestFingerprint = fingerprint;
    this.modelRequestPending = true;
    const request = this.fetchModels(provider, fingerprint).finally(() => {
      if (this.modelRequest === request) this.modelRequestPending = false;
    });
    this.modelRequest = request;
    return request;
  }

  whenModelsReady(provider = this.selectedProvider.peek()): Promise<void> {
    if (this.modelCatalogs.peek()[provider]) return Promise.resolve();
    if (this.modelsLoadingProvider.peek() === provider) return this.modelRequest;
    return this.loadModels(provider);
  }

  modelFor(provider: string, id: string): RuntimeOption | undefined {
    return (
      this.modelCatalogs.value[provider]?.find((entry) => entry.id === id) ||
      this.models.value.find(
        (entry) => entry.id === id && (!entry.provider || entry.provider === provider),
      )
    );
  }

  applyVoiceHandoverCapability(value: unknown): void {
    this.voiceHandoverCapability = value;
  }

  private async fetchModels(provider: string, fingerprint: string): Promise<void> {
    const epoch = ++this.modelEpoch;
    this.modelAbort?.abort();
    const controller = new AbortController();
    this.modelAbort = controller;
    this.modelsLoadingProvider.value = this.modelCatalogs.peek()[provider] ? null : provider;
    let data: Record<string, unknown>;
    const started = performance.now();
    this.services.recordDiscovery({ discoveryFetches: 1 });
    try {
      data = await this.services.endpoints.models(provider, controller.signal);
    } catch (error) {
      if (controller.signal.aborted || epoch !== this.modelEpoch) return;
      this.modelsLoadingProvider.value = null;
      throw error;
    }
    this.services.recordDiscovery({}, performance.now() - started);
    if (controller.signal.aborted || epoch !== this.modelEpoch) return;
    batch(() => {
      this.modelsLoadingProvider.value = null;
      if (this.catalogFingerprint(provider) !== fingerprint) return;
      const models = parseModelList(data, provider);
      this.catalogFetchedAt.set(provider, Date.now());
      this.modelCatalogs.value = { ...this.modelCatalogs.peek(), [provider]: models };
      if (this.providersVerified)
        this.services.workspaceCache.saveModels(provider, fingerprint, models);
      // Settings previews can display a non-selected provider's catalog.
      this.models.value = models;
    });
    const models = this.modelCatalogs.peek()[provider];
    if (!models || this.catalogFingerprint(provider) !== fingerprint) return;
    if (provider !== this.selectedProvider.peek()) return;
    if (
      this.selectedModel.value &&
      !this.models.value.some((model) => model.id === this.selectedModel.value)
    ) {
      const suffixMatch = matchModelEffortSuffix(this.selectedModel.value);
      if (!suffixMatch) return;
      const [, modelID, suffix] = suffixMatch;
      const matching = models.find((model) => model.id === modelID);
      if (!matching) return;
      this.setPreference('model', matching.id, false);
      const migratedEffort = suffix.toLowerCase();
      if (
        !this.selectedEffort.peek() &&
        (!matching.efforts?.length || matching.efforts.includes(migratedEffort))
      ) {
        this.setPreference('effort', migratedEffort, false);
      }
    }
  }

  private catalogFingerprint(provider: string): string {
    return providerFingerprint(this.providers.peek().find((entry) => entry.id === provider));
  }

  setSpeedTier(value: string): void {
    const tier = normalizeServiceTier(value);
    this.preferredSpeedTier.value = tier;
    // Keep explicit Standard so the legacy/scoped preference cannot return on reload.
    this.services.storage.setItem(this.services.keys.selectedSpeedTier, tier);
  }

  providerFor(id: string): RuntimeOption | undefined {
    return (
      this.providers.value.find((entry) => entry.id === id) || defaultProvider(this.providers.value)
    );
  }

  setPreference(
    name: 'provider' | 'model' | 'effort' | 'reasoning' | 'agent',
    value: string,
    commit = true,
  ): void {
    const { keys, storage } = this.services;
    const map = {
      provider: [this.selectedProvider, keys.selectedProvider],
      model: [this.selectedModel, keys.selectedModel],
      effort: [this.selectedEffort, keys.selectedEffort],
      reasoning: [this.selectedReasoningMode, keys.selectedReasoningMode],
      agent: [this.selectedAgent, keys.selectedAgent],
    } as const;
    const [target, key] = map[name];
    const changed = target.peek() !== value;
    if (name === 'agent') {
      // Prefer the explicit choice API; an empty preference means automatic.
      this.setAgentChoice(value ? { kind: 'agent', name: value } : { kind: 'auto' });
    } else {
      target.value = value;
      if (value) storage.setItem(key, value);
      else storage.removeItem(key);
    }
    if (name === 'provider' && changed) {
      this.selectedModel.value = '';
      storage.removeItem(keys.selectedModel);
      const provider = this.providers.peek().find((entry) => entry.id === value);
      const fallback = Array.isArray(provider?.models) ? provider.models : [];
      this.models.value =
        this.modelCatalogs.peek()[value] ||
        fallback
          .map((entry) => {
            const source: Record<string, unknown> =
              entry && typeof entry === 'object'
                ? (entry as Record<string, unknown>)
                : { id: entry };
            const id = String(source.id || source.name || '');
            return {
              ...source,
              id,
              name: String(source.display_name || source.name || id),
              provider: value,
            } as RuntimeOption;
          })
          .filter((entry) => entry.id);
      void this.loadModels().catch((error) => this.services.toast(error, 'error'));
    }
    const activeSession = this.options.activeSession.value;
    if (commit && name === 'effort' && this.options.streaming.value && activeSession) {
      void this.services.endpoints
        .runtime(activeSession.id, 'effort', {
          model: this.selectedModel.value || activeSession.activeModel,
          provider: this.selectedProvider.value || activeSession.activeProvider,
          reasoning_effort: value,
        })
        .catch((error) => this.services.toast(error, 'error'));
    }
  }

  dispose(): void {
    this.modelAbort?.abort();
    this.modelAbort = null;
    this.modelEpoch += 1;
  }
}

function parseModelList(data: Record<string, unknown>, provider: string): RuntimeOption[] {
  return listFrom(data, 'data', 'models', 'items')
    .map((entry) => ({
      ...entry,
      id: String(entry.id || entry.name || ''),
      name: String(entry.display_name || entry.name || entry.id || ''),
      provider: String(entry.provider || provider || ''),
      alias: entry.alias === true,
      voice_handover: entry.voice_handover === true,
      efforts: Array.isArray(entry.reasoning_efforts)
        ? entry.reasoning_efforts.map(String)
        : Array.isArray(entry.efforts)
          ? entry.efforts.map(String)
          : undefined,
      default_effort: String(entry.default_reasoning_effort || entry.default_effort || ''),
    }))
    .filter((entry) => entry.id) as RuntimeOption[];
}
