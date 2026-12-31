import { signal, type Signal } from '@preact/signals';
import { rebaseHubAssetURL } from '../app/config';
import { showAudioMediaError } from '../domain/audio-media';
import { isDocumentMedia, trustedPublishedMediaURL } from '../domain/published-media';
import type { Message } from '../domain/types';
import type { AppStore, LightboxItem } from '../stores/app-store';
import { composerOpen } from './composer-open';
import { startFrameMarkup } from './frame-markup-launcher';
import { iconElement, type IconName } from './Icon';

type RowPin = { id: string; inline: boolean } | null;
const pins = new WeakMap<AppStore, Signal<RowPin>>();
function rowPin(store: AppStore) {
  let pin = pins.get(store);
  if (!pin) pins.set(store, (pin = signal<RowPin>(null)));
  return pin;
}
let galleryKey = 0;
const gallerySources = new WeakMap<HTMLElement, LightboxItem>();
const markableGalleryItems = new WeakSet<LightboxItem>();
const previewMarkup = new WeakMap<HTMLDialogElement, HTMLButtonElement>();

export function previewMarkupButton(preview: HTMLDialogElement, button: HTMLButtonElement): void {
  previewMarkup.set(preview, button);
}

export function syncPreviewMarkup(root: HTMLElement, allowed: boolean): void {
  for (const preview of root.querySelectorAll<HTMLDialogElement>('dialog.html-preview')) {
    const button = previewMarkup.get(preview);
    if (allowed && button && !button.parentElement) preview.firstElementChild?.append(button);
    else if (!allowed) button?.remove();
  }
}

export function publishedMediaURL(store: AppStore, value: string, type: string): string {
  const url = rebaseHubAssetURL(store.config, value);
  if (!isDocumentMedia(type)) return trustedPublishedMediaURL(url);
  // Documents must be on this chat's media route, not just a plausible same-origin mount.
  if (!trustedPublishedMediaURL(url, type)) return '';
  const parsed = new URL(url, location.href);
  const mount = store.config.prefix.replace(/\/$/, '');
  return parsed.pathname.slice(0, parsed.pathname.lastIndexOf('/')) === `${mount}/media`
    ? parsed.href
    : '';
}

export function canMarkMedia(store: AppStore): boolean {
  const policy = store.composer.attachmentPolicy.value;
  return (
    !store.authRequired.value &&
    store.composer.attachmentsAllowed.value &&
    composerOpen(store) &&
    (policy.mimeTypes.includes('*/*') ||
      policy.mimeTypes.includes('image/png') ||
      policy.extensions.includes('.png'))
  );
}

// Same-origin server-projected tool/attachment media, including configured files routes.
export function isMarkableMediaURL(src: string): boolean {
  try {
    const url = new URL(src, location.href);
    return !!src && /^https?:$/.test(url.protocol) && url.origin === location.origin;
  } catch {
    return false;
  }
}

export function launchMediaMarkup(
  store: AppStore,
  target: Parameters<typeof startFrameMarkup>[1],
): void {
  if (!canMarkMedia(store)) return;
  startFrameMarkup(store, target, () => {
    const pin = rowPin(store);
    const id = target.anchor.closest<HTMLElement>('[data-message-id]')?.dataset.messageId;
    if (id) {
      // An open HTML preview stays in the transcript flow until showModal().
      const inline =
        !target.anchor.closest('dialog')?.matches(':modal') &&
        !target.anchor.closest('[aria-modal="true"]');
      pin.value = { id, inline };
    }
    return () => {
      pin.value = null;
    };
  });
}

export function editingInlineMedia(store: AppStore): boolean {
  return !!rowPin(store).value?.inline;
}

export function mediaWindowLimit(store: AppStore, messages: Message[], limit: number): number {
  const pin = rowPin(store).value;
  if (!pin) return limit;
  const row = messages.findIndex(({ id }) => id === pin.id);
  if (row < 0) return limit;
  // An assistant/tool row belongs to the next user boundary up from it.
  let turns = messages[row].role === 'user' ? 0 : 1;
  for (let i = row; i < messages.length; i += 1) if (messages[i].role === 'user') turns++;
  return Math.max(limit, turns);
}

function mediaButton(
  className: string,
  title: string,
  icon: IconName,
  onClick: () => void,
  label = '',
): HTMLButtonElement {
  const button = document.createElement('button');
  button.type = 'button';
  button.className = className;
  button.title = title;
  button.setAttribute('aria-label', title);
  button.append(iconElement(icon));
  if (label) button.append(Object.assign(document.createElement('span'), { textContent: label }));
  button.onclick = (event) => {
    event.preventDefault();
    event.stopPropagation();
    onClick();
  };
  return button;
}

export function mediaMarkupButton(
  store: AppStore,
  target: Omit<Parameters<typeof startFrameMarkup>[1], 'trigger'>,
  className = 'icon-btn frame-markup-pencil',
  label = '',
): HTMLButtonElement {
  const kind =
    target.source instanceof HTMLIFrameElement
      ? 'preview'
      : target.source instanceof HTMLVideoElement
        ? 'video'
        : 'image';
  const trigger = mediaButton(
    className,
    `Mark up ${kind}`,
    label ? 'scribble' : 'edit',
    () => launchMediaMarkup(store, { ...target, trigger }),
    label,
  );
  return trigger;
}

/** Snapshot only application-registered gallery entries. Model HTML can have arbitrary data attributes. */
export function gallerySource(
  node: HTMLElement | null,
  src: string,
  type: LightboxItem['type'],
  name: string,
  markable = true,
): void {
  if (!node) return;
  const item = { key: String(++galleryKey), src, type, name };
  gallerySources.set(node, item);
  node.dataset.gallerySource = '';
  if (markable && isMarkableMediaURL(src)) markableGalleryItems.add(item);
}

export function isMarkableGalleryItem(item: LightboxItem): boolean {
  return markableGalleryItems.has(item);
}

const pauseTranscriptPlayers = new Set<() => void>();

/** Stop transcript playback before starting a video preview outside its root. */
export function pauseTranscriptMedia(): void {
  for (const pause of pauseTranscriptPlayers) pause();
}

/** Native play/error do not bubble. Keep playback scoped to one transcript. */
export function bindTranscriptMedia(root: HTMLElement): () => void {
  const players = () => [...root.querySelectorAll<HTMLMediaElement>('audio,video')];
  let active: HTMLMediaElement | null = null;
  const pause = (player: HTMLMediaElement) => {
    if (!player.paused) player.pause();
  };
  const onPlay = (event: Event) => {
    const player = event.target;
    if (!(player instanceof HTMLMediaElement)) return;
    if (active && active !== player) pause(active);
    active = player;
    for (const other of players()) if (other !== player) pause(other);
  };
  const onError = (event: Event) => {
    if (event.target instanceof HTMLAudioElement) showAudioMediaError(event.target);
  };
  const observer = new MutationObserver(() => {
    if (active && !root.contains(active)) {
      pause(active);
      active = null;
    }
  });
  const pauseAll = () => {
    for (const player of players()) if (player !== active) pause(player);
    if (active) pause(active);
    active = null;
  };
  pauseTranscriptPlayers.add(pauseAll);
  root.addEventListener('play', onPlay, true);
  root.addEventListener('error', onError, true);
  observer.observe(root, { childList: true, subtree: true });
  return () => {
    pauseTranscriptPlayers.delete(pauseAll);
    root.removeEventListener('play', onPlay, true);
    root.removeEventListener('error', onError, true);
    observer.disconnect();
    pauseAll();
  };
}

export function openMediaGallery(
  store: AppStore,
  src: string,
  type: LightboxItem['type'],
  markableName?: string,
  commentAt?: number,
): void {
  const items = [...document.querySelectorAll<HTMLElement>('[data-gallery-source]')].flatMap(
    (node) => {
      const item = gallerySources.get(node);
      return item?.src ? [item] : [];
    },
  );
  let index = items.findIndex((item) => item.src === src && item.type === type);
  if (index < 0) {
    const item = { key: `${src}-${items.length}`, src, type, name: markableName || '' };
    if (markableName !== undefined && isMarkableMediaURL(src)) markableGalleryItems.add(item);
    items.push(item);
    index = items.length - 1;
  }
  store.lightbox.value = { ...items[index], items, index, commentAt };
}

export function videoCommentButton(
  store: AppStore,
  video: HTMLVideoElement,
  name: string,
): HTMLButtonElement {
  return mediaButton('icon-btn video-comment', 'Comment on video', 'point-at', () => {
    video.pause();
    openMediaGallery(store, video.currentSrc || video.src, 'video', name, video.currentTime);
  });
}
