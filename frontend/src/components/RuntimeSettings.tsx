import type { RefObject } from 'preact';
import { useEffect, useLayoutEffect, useRef, useState } from 'preact/hooks';
import { useStore } from '../app/context';
import { compactModelLabel, speedTierName, type SpeedTier } from '../domain/runtime';
import { observePopoverPosition, positionPopover } from '../platform/browser';
import { containPopoverScroll } from '../platform/popover-scroll';
import { Icon } from './Icon';
import { ModelOptions } from './ModelOptions';
import { RuntimeSpeedControl } from './RuntimeSpeedControl';
import { SelectControl } from './SelectControl';

export interface RuntimeSettingsProps {
  id: string;
  trigger: RefObject<HTMLButtonElement | null>;
  pointerOpened: boolean;
  providerID: string;
  /** Empty while the model is not in the loaded catalog. */
  modelID: string;
  efforts: string[];
  tiers: SpeedTier[];
  speedTier: string;
  fixedTier: boolean;
  onClose: () => void;
}

/**
 * Provider, model, effort, speed and MCP servers for the next reply. Loaded
 * when the header's runtime chip is first used.
 */
export function RuntimeSettings({
  id,
  trigger,
  pointerOpened,
  providerID,
  modelID,
  efforts,
  tiers,
  speedTier,
  fixedTier,
  onClose,
}: RuntimeSettingsProps) {
  const store = useStore();
  // Safari draws a focus ring for the scripted initial focus even after a
  // click. Hide it for pointer opens until the user reaches for the keyboard.
  const [hideFocusRing, setHideFocusRing] = useState(pointerOpened);
  const popover = useRef<HTMLDialogElement>(null);
  const initialFocus = useRef<HTMLButtonElement>(null);
  useEffect(() => store.runtime.refreshPicker(), [store]);
  const locked = store.runActive.value;
  const session = store.activeSession.value;
  const mcpOwnerId = session?.id || store.composer.runtimeDraftId();
  const pageTools = store.webMCP.available.value && store.webMCPEnabled.value ? 1 : 0;
  const mcpNames =
    store.mcp.value.ownerId === mcpOwnerId ? store.mcp.value.enabled : session?.mcpEnabled || [];
  const mcpCount = pageTools + mcpNames.length;
  const mcpHint = [...mcpNames, ...(pageTools ? ['Page tools'] : [])].join(', ') || 'None enabled';
  const preferredTier = store.runtime.preferredSpeedTier.value;
  const [speedNotice, setSpeedNotice] = useState('');
  const speedModelKey = modelID ? `${providerID}:${modelID}` : '';
  const prevSpeedModel = useRef(speedModelKey);
  useEffect(() => {
    if (!speedModelKey || speedModelKey === prevSpeedModel.current) return;
    const changedModel = Boolean(prevSpeedModel.current);
    prevSpeedModel.current = speedModelKey;
    setSpeedNotice(
      changedModel && !fixedTier && preferredTier && preferredTier !== speedTier
        ? `${speedTierName(preferredTier)} isn't available for ${modelID}, so speed fell back to ${speedTierName(speedTier)}.`
        : '',
    );
  }, [preferredTier, fixedTier, modelID, speedModelKey, speedTier]);
  useLayoutEffect(() => {
    if (!trigger.current || !popover.current) return;
    positionPopover(trigger.current, popover.current);
    initialFocus.current?.focus({ preventScroll: true });
    const stopPositioning = observePopoverPosition(trigger.current, popover.current);
    const stopScrollContainment = containPopoverScroll(popover.current);
    return () => {
      stopPositioning();
      stopScrollContainment();
    };
  }, [trigger]);
  const close = () => {
    const panel = popover.current;
    if (panel && typeof panel.close === 'function') panel.close();
    onClose();
  };
  return (
    <dialog
      ref={popover}
      id={id}
      class="chip-popover chip-popover-runtime"
      aria-label="Runtime settings"
      data-pointer-opened={hideFocusRing || undefined}
      onKeyDown={() => hideFocusRing && setHideFocusRing(false)}
      onCancel={(event) => {
        event.preventDefault();
        close();
      }}
      onClick={(event) => {
        if (event.target === event.currentTarget) close();
      }}
    >
      <div class="runtime-popover-header">
        <div class="runtime-popover-heading">
          <div class="runtime-popover-title">Runtime</div>
          <div class="runtime-popover-hint">
            Provider, model, effort, speed, and MCP servers for the next reply
          </div>
        </div>
        <button
          ref={initialFocus}
          type="button"
          class="runtime-popover-close close-button"
          aria-label="Close runtime settings"
          autoFocus
          onClick={close}
        >
          <Icon name="close" />
        </button>
      </div>
      <div class="runtime-popover-fields">
        <label class="runtime-popover-field">
          <span class="runtime-popover-label">Provider</span>
          <SelectControl
            class="runtime-popover-select"
            aria-label="Provider"
            disabled={locked}
            value={store.selectedProvider.value}
            onChange={(event) => store.setPreference('provider', event.currentTarget.value)}
          >
            <option value="">Auto (server default)</option>
            {store.providers.value.map((entry) => (
              <option key={entry.id} value={entry.id}>
                {entry.name}
                {entry.is_default ? ' (default)' : ''}
              </option>
            ))}
          </SelectControl>
        </label>
        <label class="runtime-popover-field">
          <span class="runtime-popover-label">Model</span>
          <SelectControl
            class="runtime-popover-select"
            aria-label="Runtime model"
            disabled={locked}
            value={store.selectedModel.value}
            onChange={(event) => store.setPreference('model', event.currentTarget.value)}
          >
            <option value="">Auto (server default)</option>
            <ModelOptions models={store.models.value} label={compactModelLabel} />
          </SelectControl>
        </label>
        <label class="runtime-popover-field">
          <span class="runtime-popover-label">Effort</span>
          <SelectControl
            class="runtime-popover-select"
            aria-label="Reasoning effort"
            value={efforts.includes(store.selectedEffort.value) ? store.selectedEffort.value : ''}
            onChange={(event) => store.setPreference('effort', event.currentTarget.value)}
          >
            {efforts.map((entry) => (
              <option key={entry || 'auto'} value={entry}>
                {entry || 'Auto (server default)'}
              </option>
            ))}
          </SelectControl>
        </label>
        <RuntimeSpeedControl
          id={id}
          tiers={tiers}
          selected={speedTier}
          onSelect={(tier) => {
            setSpeedNotice('');
            store.runtime.setSpeedTier(tier);
          }}
        />
        {speedNotice && (
          <div class="speed-notice" role="status">
            {speedNotice}
          </div>
        )}
        <div class="runtime-mcp-row runtime-popover-fast-row">
          <div>
            <div class="runtime-popover-label">MCP servers</div>
            <div class="runtime-popover-fast-hint">{mcpHint}</div>
          </div>
          <button
            type="button"
            class="runtime-mcp-manage"
            aria-label="Manage MCP servers"
            onClick={() => {
              close();
              store.modal.value = 'mcp';
              void store.loadMCP();
            }}
          >
            {mcpCount ? `${mcpCount} enabled` : 'Manage'}
            <Icon name="chevron-right" />
          </button>
        </div>
      </div>
    </dialog>
  );
}
