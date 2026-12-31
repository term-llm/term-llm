import type { RefObject } from 'preact';
import { useLayoutEffect, useRef } from 'preact/hooks';
import { useStore } from '../app/context';
import { attachmentIconName } from '../domain/attachment-icons';
import {
  attachmentTypeLabel,
  formatAttachmentSize,
  isNativeImageType,
} from '../domain/attachments';
import type { Attachment } from '../domain/types';
import { Carousel, preventFocusSteal, revealTile } from './Carousel';
import { draftThumbnail, openDraftPreview } from './draft-preview';
import { Icon } from './Icon';
import { useAttachmentPreview } from './useAttachmentPreview';
import '../styles/features/draft-attachments.css';

const FRAME_TIME = /^Video frame at ((?:\d+:)?\d{2}:\d{2}(?:\.\d+)?)(?=\s|$)/;

function frameTimestamp(caption?: string): string {
  return caption?.match(FRAME_TIME)?.[1] ?? '';
}

function isTileVisible(list: HTMLElement, tile: HTMLElement): boolean {
  const listRect = list.getBoundingClientRect();
  const tileRect = tile.getBoundingClientRect();
  if (listRect.width <= 0 || tileRect.width <= 0) return false;
  return tileRect.left >= listRect.left - 1 && tileRect.right <= listRect.right + 1;
}

function Progress({ value = 0 }: { value?: number }) {
  return (
    <span class="att-status" role="status">
      <span class="visually-hidden">Preparing </span>
      {Math.round(value * 100)}%
    </span>
  );
}

function UploadError({ attachment }: { attachment: Attachment }) {
  const store = useStore();
  return (
    <span class="att-error" role="alert">
      <span title={attachment.error}>{attachment.error || 'Preparation failed'}</span>
      {(attachment.file || attachment.blobRef) && (
        <button
          type="button"
          aria-label={`Retry preparing ${attachment.name}`}
          onMouseDown={preventFocusSteal}
          onClick={() => store.retryAttachment(attachment.id)}
        >
          Retry
        </button>
      )}
    </span>
  );
}

function ImageTile({
  attachment,
  src,
  onPreview,
}: {
  attachment: Attachment;
  src: string;
  onPreview: () => void;
}) {
  if (attachment.status === 'preparing')
    return (
      <>
        <img src={src} alt={attachment.name} />
        <Progress value={attachment.progress} />
      </>
    );
  return (
    <button
      class="att-preview"
      type="button"
      aria-label={`Preview ${attachment.name}`}
      onClick={onPreview}
    >
      <img src={src} alt="" />
    </button>
  );
}

function FileTile({ attachment }: { attachment: Attachment }) {
  const { name, type, status, size, progress } = attachment;
  return (
    <>
      <span class="att-type">
        <Icon name={attachmentIconName(type, name)} class="att-icon" />
        <span>{attachmentTypeLabel(name)}</span>
      </span>
      <span class="att-name">{name}</span>
      {status === 'error' ? (
        <UploadError attachment={attachment} />
      ) : status === 'preparing' ? (
        <Progress value={progress} />
      ) : (
        <span class="att-size">{formatAttachmentSize(size)}</span>
      )}
    </>
  );
}

function DraftAttachment({
  attachment,
  onPreview,
  onRemove,
}: {
  attachment: Attachment;
  onPreview: () => void;
  onRemove: (event: MouseEvent) => void;
}) {
  const { name, type, status, file, frameCaption, comments } = attachment;
  const original = status === 'preparing' && isNativeImageType(type) ? file : undefined;
  const preview = useAttachmentPreview(original, draftThumbnail(attachment));
  const failed = status === 'error';
  const src = failed ? '' : preview;
  const timestamp = src && status !== 'preparing' ? frameTimestamp(frameCaption) : '';
  return (
    <li
      class={`attachment-chip${src ? ' is-image' : ''}${failed ? ' is-error' : ''}`}
      title={frameCaption || name}
    >
      {src ? (
        <ImageTile attachment={attachment} src={src} onPreview={onPreview} />
      ) : (
        <FileTile attachment={attachment} />
      )}
      {timestamp && <span class="att-frame-time">{timestamp}</span>}
      {src && !!comments?.length && (
        <span class="att-comments">
          {comments.length}
          <span class="visually-hidden">{comments.length === 1 ? ' comment' : ' comments'}</span>
        </span>
      )}
      <button
        class="att-remove"
        type="button"
        aria-label={`Remove ${name}`}
        onMouseDown={preventFocusSteal}
        onClick={onRemove}
      >
        <Icon name="close" />
      </button>
    </li>
  );
}

export function DraftAttachments({ prompt }: { prompt: RefObject<HTMLTextAreaElement | null> }) {
  const store = useStore();
  const attachments = store.attachments.value;
  const count = attachments.length;
  const failedCount = attachments.filter((item) => item.status === 'error').length;
  const strip = useRef<HTMLUListElement>(null);
  const failures = useRef<HTMLLIElement[]>([]);
  const activeFailure = useRef<HTMLLIElement | null>(null);

  useLayoutEffect(() => {
    const list = strip.current;
    if (!list) return;

    // Keyed tiles survive progress updates. Only reveal a new failure or a
    // remaining one after retry/removal; don't undo the user's own scrolling.
    const previous = failures.current;
    const current = Array.from(list.querySelectorAll<HTMLLIElement>('li.is-error'));
    failures.current = current;
    const added = current.find((tile) => !previous.includes(tile));
    if (added) {
      activeFailure.current = added;
      revealTile(added);
    } else if (current.length < previous.length) {
      const visible = current.find((tile) => isTileVisible(list, tile));
      activeFailure.current = visible ?? current[0] ?? null;
      // Keyboard removal has already moved focus to a neighbouring button.
      if (!visible && !list.contains(document.activeElement)) revealTile(activeFailure.current);
    }
  }, [attachments]);

  const jumpToNextFailure = (event: MouseEvent) => {
    const tiles = failures.current;
    const index = activeFailure.current ? tiles.indexOf(activeFailure.current) : -1;
    const ordered = [...tiles.slice(index + 1), ...tiles.slice(0, index + 1)];
    const tile = ordered.find((item) => !isTileVisible(strip.current!, item)) ?? ordered[0];
    if (!tile) return;
    activeFailure.current = tile;
    revealTile(tile, 'center');
    if (event.detail === 0) tile.querySelector('button')?.focus({ preventScroll: true });
  };

  const remove = (event: MouseEvent, id?: string) => {
    const fromKeyboard = event.detail === 0;
    const tile = (event.currentTarget as HTMLElement).closest('li')!;
    const neighbour = tile.nextElementSibling || tile.previousElementSibling;
    store.removeAttachment(id);
    if (fromKeyboard)
      (neighbour?.querySelector<HTMLElement>('.att-remove') || prompt.current)?.focus();
  };

  return (
    <div class="attachments-area">
      <Carousel
        strip={strip}
        id="attachmentsStrip"
        label="Uploads"
        count={count}
        fallbackFocus={prompt}
      >
        {attachments.map((attachment) => (
          <DraftAttachment
            key={attachment.id}
            attachment={attachment}
            onPreview={() => openDraftPreview(store, attachment.id)}
            onRemove={(event) => remove(event, attachment.id)}
          />
        ))}
      </Carousel>
      {failedCount > 0 && (
        <button
          type="button"
          class="attachments-failures"
          aria-controls="attachmentsStrip"
          title={failedCount === 1 ? 'Jump to failed upload' : 'Jump to next failed upload'}
          onMouseDown={preventFocusSteal}
          onClick={jumpToNextFailure}
        >
          <Icon name="alert-circle" class="att-failures-icon" />
          <span>{failedCount === 1 ? '1 upload failed' : `${failedCount} uploads failed`}</span>
        </button>
      )}
    </div>
  );
}
