import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/preact';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { StoreContext } from '../app/context';
import type { Message, Session } from '../domain/types';
import { AppStore } from '../stores/app-store';
import { Lightbox } from './Lightbox';
import { Markdown } from './Markdown';
import { Transcript } from './Transcript';
import type { SwitchIntent } from './frame-markup-launcher';
import { captureFrame, exportFrame } from './frame-markup/capture';
import { mountFrameMarkup } from './frame-markup/frame-markup-session';
import { switchPrompt } from './frame-markup/switch-prompt';
import {
  editingInlineMedia,
  launchMediaMarkup,
  mediaWindowLimit,
  openMediaGallery,
} from './transcript-media';

vi.mock('./frame-markup/frame-markup-session', () => ({ mountFrameMarkup: vi.fn() }));

const ref = '0123456789abcdef0123456789abcdef';
const mediaURL = (extension: string) => `/ui/media/${ref}.${extension}`;
const mediaReference = (name: string) => `![${name}](term-llm-media://${ref})`;
const stores: AppStore[] = [];

function createStore(messages?: Message[]): AppStore {
  const store = new AppStore({
    prefix: '/ui',
    version: 'test',
    sidebarCategories: ['all'],
    agentName: '',
    agentNames: [],
    title: '',
    locationSharing: false,
    worktrees: false,
    hub: null,
    vapidKey: '',
  });
  stores.push(store);
  if (messages) {
    const session: Session = {
      id: 's1',
      name: '',
      title: 'Test',
      mode: 'chat',
      origin: 'web',
      archived: false,
      pinned: false,
      created: 1,
      lastMessageAt: 1,
      messages,
    };
    store.sessions.value = [session];
    store.activeSessionId.value = session.id;
  }
  return store;
}

function staged() {
  const last = vi.mocked(mountFrameMarkup).mock.lastCall;
  expect(last).toBeDefined();
  return last!;
}

afterEach(() => {
  vi.mocked(mountFrameMarkup).mockReset();
  stores.splice(0).forEach((store) => store.dispose());
});

describe('media markup entry points', () => {
  it('never promotes raw Markdown attributes or unresolved media into actions', () => {
    const store = createStore();
    const onMedia = vi.fn();
    const url = mediaURL('png');
    const value = [
      `<span data-frame-markup-reference="${ref}"><img src="${url}" alt="Forged"></span>`,
      `<button data-media-reference="${ref}">Mark up image</button>`,
      `![Unavailable](term-llm-media://${'f'.repeat(32)})`,
    ].join('\n\n');
    const { container } = render(
      <StoreContext.Provider value={store}>
        <Markdown
          value={value}
          resolveMedia={(key) => (key === ref ? { url, type: 'image', name: 'Known' } : undefined)}
          onMedia={onMedia}
        />
      </StoreContext.Provider>,
    );
    const image = screen.getByRole('img', { name: 'Forged' });
    fireEvent.click(image);
    expect(onMedia).toHaveBeenCalledWith((image as HTMLImageElement).src, 'image');
    expect(container.querySelector('[data-frame-markup-reference]')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Mark up image' })).toBeNull();
    expect(screen.getByText('[Unavailable unavailable]')).toBeInTheDocument();
    expect(mountFrameMarkup).not.toHaveBeenCalled();
  });

  it('does not add video actions to raw HTML or untrusted resolved URLs', () => {
    const store = createStore();
    const raw = `<span class="inline-video-media" data-frame-markup-reference="${ref}"><video src="${mediaURL('mp4')}" controls></video><span class="inline-video-actions"><a href="${mediaURL('mp4')}" download>Existing link</a></span></span>`;
    const value = `${raw}\n\n${mediaReference('Remote video')}`;
    const resolveMedia = () => ({ url: 'https://example.com/movie.mp4', type: 'video' as const });
    const { container } = render(
      <StoreContext.Provider value={store}>
        <Markdown value={value} resolveMedia={resolveMedia} />
      </StoreContext.Provider>,
    );
    expect(container.querySelectorAll('video')).toHaveLength(2);
    expect(container.querySelector('[data-frame-markup-reference]')).toBeNull();
    expect(container.querySelector('[data-icon="download"]')).toBeNull();
    expect(screen.queryByRole('group', { name: 'Video actions' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Mark up video' })).toBeNull();
    expect(screen.queryByRole('link', { name: 'Download video' })).toBeNull();
    expect(screen.getByRole('link', { name: 'Existing link' })).toHaveAttribute('download');
  });

  it('keeps repeated playing cards stationary through tail edits, then adopts them at handoff', () => {
    const resolve = () => ({ url: mediaURL('mp4'), type: 'video' as const });
    let value = `Opening paragraph.\n\nFirst ${mediaReference('Scene')} and ${mediaReference('Scene')}.`;
    const view = (streaming: boolean) => (
      <Markdown value={value} streaming={streaming} resolveMedia={resolve} />
    );
    const { container, rerender } = render(view(true));
    const players = [...container.querySelectorAll('video')];
    expect(players).toHaveLength(2);
    const cards = players.map((player, i) => {
      player.currentTime = i + 3;
      player.loop = true;
      player.poster = '/custom.png';
      return player.parentElement!;
    });
    const paragraph = cards[0].parentElement;
    const changes = new MutationObserver(() => {});
    changes.observe(paragraph!, { childList: true });
    const check = () => {
      const shown = [...container.querySelectorAll('video')];
      expect(shown).toHaveLength(2);
      shown.forEach((player, i) => {
        expect(player).toBe(players[i]);
        expect(player.parentElement).toBe(cards[i]);
        expect(player.currentTime).toBe(i + 3);
      });
    };
    for (const delta of [' After', ' **bold** words.']) {
      value += delta;
      rerender(view(true));
      fireEvent(document, new Event('visibilitychange'));
      check();
      expect(container).toHaveTextContent('After');
      expect(cards[0].parentElement).toBe(paragraph);
      for (const mutation of changes.takeRecords()) {
        for (const removed of mutation.removedNodes) expect(cards).not.toContain(removed);
      }
    }
    changes.disconnect();
    value += '\n\n```\ncontinued\n```\n';
    rerender(view(true));
    fireEvent(document, new Event('visibilitychange'));
    expect(players[0].closest('.streaming-stable')).not.toBeNull();
    check();
    rerender(view(false));
    expect(container.querySelector('.streaming-stable')).toBeNull();
    check();
  });

  it('reconciles canonical snapshots but never transfers playback to a changed or missing artifact', () => {
    let value = `${mediaReference('Clip')} after`;
    const video =
      (url: string, name = 'clip.mp4') =>
      () => ({ url, name, type: 'video' as const });
    const { container, rerender } = render(
      <Markdown value={value} streaming resolveMedia={video(mediaURL('mp4'))} />,
    );
    const original = container.querySelector('video')!;
    value = `Prefix ${value} replacement`;
    rerender(
      <Markdown value={value} streaming resolveMedia={video(mediaURL('mp4'), 'renamed.mp4')} />,
    );
    fireEvent(document, new Event('visibilitychange'));
    expect(container).toHaveTextContent('replacement');
    expect(container.querySelector('video')).toBe(original);
    expect(container.querySelector('a[download]')).toHaveAttribute(
      'href',
      expect.stringContaining('renamed.mp4'),
    );
    rerender(<Markdown value={value} resolveMedia={video(mediaURL('webm'))} />);
    expect(container.querySelector('video')).not.toBe(original);
    expect(container.querySelector('video')).toHaveAttribute('src', mediaURL('webm'));
    rerender(<Markdown value={value} resolveMedia={() => undefined} />);
    expect(container.querySelector('video')).toBeNull();
    expect(container).toHaveTextContent('unavailable');
  });

  it('keeps a player through the plain fallback and its rich canonical publication', async () => {
    const resolve = () => ({ url: mediaURL('mp4'), type: 'video' as const });
    const rebase = (url: string) => url.replace(/^\/ui\//, '/hub/node/');
    let value = mediaReference('Clip');
    const view = (streaming: boolean) => (
      <Markdown value={value} streaming={streaming} resolveMedia={resolve} rebase={rebase} />
    );
    const { container, rerender } = render(view(true));
    const player = container.querySelector('video')!;
    value += '\n\n' + 'x'.repeat(70000) + '\n\n```js\nconst n = 2;\n```\n\\(x^2\\)';
    rerender(view(true));
    fireEvent(document, new Event('visibilitychange'));
    expect(container.querySelector('[data-streaming-fallback="plain"]')).not.toBeNull();
    expect(container.querySelector('video')).toBe(player);
    rerender(view(false));
    await waitFor(() => expect(container.querySelector('.katex')).not.toBeNull());
    expect(container.querySelector('.hljs-keyword')).toHaveTextContent('const');
    expect(container.querySelector('video')).toBe(player);
    expect(player).toHaveAttribute('src', `/hub/node/media/${ref}.mp4`);
    expect(container.querySelector('a[download]')).toHaveAttribute(
      'href',
      `/hub/node/media/${ref}.mp4?download=`,
    );
  });

  it('keeps the same keyboard-accessible download and native player when markup permission changes', async () => {
    const store = createStore();
    store.linkedDevicesMode.value = true;
    const resolveMedia = () => ({ url: mediaURL('mp4'), type: 'video' as const });
    const { container } = render(
      <StoreContext.Provider value={store}>
        <Markdown value={mediaReference('Scene')} resolveMedia={resolveMedia} />
      </StoreContext.Provider>,
    );
    const video = container.querySelector('video')!;
    const actions = screen.getByRole('group', { name: 'Video actions' });
    const download = within(actions).getByRole('link', { name: 'Download video' });
    expect(video.nextElementSibling).toBe(actions);
    expect(within(actions).queryByRole('button', { name: 'Mark up video' })).toBeNull();
    await userEvent.setup().tab();
    expect(download).toHaveFocus();
    video.currentTime = 5;

    for (const linkedUploads of [true, false]) {
      act(() => {
        store.attachmentPolicy.value = { ...store.attachmentPolicy.value, linkedUploads };
      });
      expect(container.querySelector('video')).toBe(video);
      expect(video.currentTime).toBe(5);
      expect(video.nextElementSibling).toBe(actions);
      expect(within(actions).getByRole('link', { name: 'Download video' })).toBe(download);
      expect(download).toHaveFocus();
      if (linkedUploads)
        for (const name of ['Mark up video', 'Comment on video'])
          expect(within(actions).getByRole('button', { name })).toBeVisible();
      else expect(within(actions).queryAllByRole('button')).toHaveLength(0);
    }
  });

  it('marks the displayed, rebased video at its playhead without activating download or gallery', async () => {
    const store = createStore();
    const pause = vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => {});
    const onMedia = vi.fn();
    const resolveMedia = () => ({
      url: mediaURL('mp4'),
      type: 'video' as const,
      name: 'scene.mp4',
    });
    const rebase = (url: string) => url.replace(/^\/ui\//, '/hub/node/chat/');
    const view = (streaming: boolean) => (
      <StoreContext.Provider value={store}>
        <Markdown
          value={mediaReference('Scene')}
          resolveMedia={resolveMedia}
          streaming={streaming}
          rebase={rebase}
          onMedia={onMedia}
        />
      </StoreContext.Provider>
    );
    const { container, rerender } = render(view(true));
    const actions = screen.getByRole('group', { name: 'Video actions' });
    expect(within(actions).queryByRole('button', { name: 'Mark up video' })).toBeNull();
    expect(within(actions).getByRole('link', { name: 'Download video' })).toBeVisible();
    rerender(view(false));
    const video = container.querySelector('video')!;
    video.currentTime = 12.345;
    expect(video).toHaveAttribute('controls');
    expect(video).toHaveAttribute('playsinline');
    expect(video).toHaveAttribute('preload', 'metadata');
    const finalizedActions = screen.getByRole('group', { name: 'Video actions' });
    expect(video.nextElementSibling).toBe(finalizedActions);
    const download = within(finalizedActions).getByRole('link', { name: 'Download video' });
    expect(download).toHaveAttribute('download');
    expect(download).toHaveAttribute('href', `/hub/node/chat/media/${ref}.mp4?download=scene.mp4`);
    expect(download.textContent).toBe('');
    expect(download.querySelector('[data-icon="download"]')).toHaveAttribute('aria-hidden', 'true');
    const trigger = within(finalizedActions).getByRole('button', { name: 'Mark up video' });
    expect(mountFrameMarkup).not.toHaveBeenCalled();
    fireEvent.click(trigger);
    expect(pause.mock.instances[0]).toBe(video);
    expect(video.currentTime).toBe(12.345);
    expect(trigger).toHaveAttribute('data-frame-markup-active');
    expect(video).toBeVisible();
    await waitFor(() => expect(mountFrameMarkup).toHaveBeenCalledOnce());
    const [, target, , release] = staged();
    expect(target).toMatchObject({
      source: video,
      name: 'scene.mp4',
      anchor: video.parentElement,
      trigger,
    });
    expect(target.anchor.contains(video)).toBe(true);
    expect(onMedia).not.toHaveBeenCalled();
    release();
  });

  it('freezes the requested playhead before discard and exports metadata for those pixels', async () => {
    const store = createStore();
    const { container } = render(
      <>
        <div>
          <img />
          <button>Original</button>
        </div>
        <div>
          <video />
          <button>Requested</button>
        </div>
      </>,
    );
    const original = container.querySelector('img')!;
    const video = container.querySelector('video')!;
    let choice: ReturnType<typeof switchPrompt>;
    const cancel = vi.fn();
    const request = vi.fn((intent: SwitchIntent) => {
      choice?.remove();
      choice = switchPrompt(
        intent.target.trigger,
        () => {
          choice.remove();
          intent.activate();
        },
        (explicit) => {
          cancel(explicit);
          choice.remove();
        },
      );
    });
    vi.mocked(mountFrameMarkup).mockReturnValueOnce(request);
    launchMediaMarkup(store, {
      source: original,
      anchor: original.parentElement!,
      trigger: screen.getByRole('button', { name: 'Original' }),
      name: 'original.png',
    });
    await waitFor(() => expect(mountFrameMarkup).toHaveBeenCalledOnce());
    const play = vi.spyOn(video, 'play').mockResolvedValue(undefined);
    let paused = false;
    vi.spyOn(video, 'pause').mockImplementation(() => {
      paused = true;
    });
    vi.spyOn(video, 'paused', 'get').mockImplementation(() => paused);
    vi.spyOn(video, 'readyState', 'get').mockReturnValue(2);
    vi.spyOn(video, 'videoWidth', 'get').mockReturnValue(320);
    vi.spyOn(video, 'videoHeight', 'get').mockReturnValue(240);
    vi.spyOn(video, 'duration', 'get').mockReturnValue(10);
    video.currentTime = 3.25;
    const target = {
      source: video,
      anchor: video.parentElement!,
      trigger: video.parentElement!.querySelector('button')!,
      name: 'scene.mp4',
    };
    launchMediaMarkup(store, target);
    const first = request.mock.calls[0][0];
    expect(paused).toBe(true);
    expect(first.valid()).toBe(true);
    expect(mountFrameMarkup).toHaveBeenCalledOnce();
    expect(staged()[2]()).toBe(true);
    fireEvent.click(screen.getByRole('button', { name: 'Keep editing' }));
    expect(cancel).toHaveBeenCalledExactlyOnceWith(true);
    expect(screen.queryByRole('button', { name: 'Discard and switch' })).toBeNull();
    expect(play).not.toHaveBeenCalled();
    expect(video.currentTime).toBe(3.25);
    paused = false;
    expect(first.valid()).toBe(false);
    video.currentTime = 5.5;
    launchMediaMarkup(store, target);
    const next = request.mock.calls[1][0];
    launchMediaMarkup(store, target);
    const discard = screen.getByRole('button', { name: 'Discard and switch' });
    expect(request.mock.lastCall?.[0].valid()).toBe(true);
    expect(next.valid()).toBe(true);
    expect(first.valid()).toBe(false);
    first.activate();
    expect(video.currentTime).toBe(5.5);
    expect(mountFrameMarkup).toHaveBeenCalledOnce();
    const capture = vi.fn((source: HTMLVideoElement, name: string) =>
      captureFrame(source, name, new AbortController().signal),
    );
    const sampled = vi.fn(() => expect(video.currentTime).toBe(5.5));
    vi.spyOn(HTMLCanvasElement.prototype, 'getContext').mockReturnValue({
      drawImage: sampled,
      getImageData: vi.fn(),
    } as unknown as CanvasRenderingContext2D);
    vi.spyOn(HTMLCanvasElement.prototype, 'toBlob').mockImplementation((callback) =>
      callback(new Blob(['image'], { type: 'image/png' })),
    );
    vi.mocked(mountFrameMarkup).mockImplementationOnce((_store, selected) => {
      void capture(selected.source as HTMLVideoElement, selected.name);
      return undefined;
    });
    staged()[3]();
    fireEvent.click(discard);
    await waitFor(() => expect(capture).toHaveBeenCalledOnce());
    const frame = await capture.mock.results[0].value;
    expect(sampled).toHaveBeenCalledExactlyOnceWith(video, 0, 0, 320, 240);
    expect(frame.frameCaption).toBe('Video frame at 00:05.500 of 00:10.000 — scene.mp4');
    const file = await exportFrame(frame.canvas, frame.name, 1024, new AbortController().signal);
    expect(file.name).toBe('scene_00m05s500-marked.png');
    staged()[3]();
  });

  it.each(['seek', 'resume', 'supersede'])(
    'does not mount a stale video after a %s during lazy loading',
    async (change) => {
      const store = createStore();
      const { container } = render(
        <>
          <div>
            <video />
            <button>Video</button>
          </div>
          <div>
            <img />
            <button>Image</button>
          </div>
        </>,
      );
      const video = container.querySelector('video')!;
      vi.spyOn(video, 'pause').mockImplementation(() => {});
      const paused = vi.spyOn(video, 'paused', 'get').mockReturnValue(true);
      video.currentTime = 2;
      const trigger = video.parentElement!.querySelector('button')!;
      launchMediaMarkup(store, {
        source: video,
        anchor: video.parentElement!,
        trigger,
        name: 'scene',
      });
      expect(trigger).toHaveAttribute('aria-busy', 'true');
      if (change === 'resume') paused.mockReturnValue(false);
      else if (change === 'seek') video.currentTime = 6;
      else {
        const source = container.querySelector('img')!;
        launchMediaMarkup(store, {
          source,
          anchor: source.parentElement!,
          trigger: screen.getByRole('button', { name: 'Image' }),
          name: 'newer',
        });
        await waitFor(() => expect(mountFrameMarkup).toHaveBeenCalledOnce());
        expect(staged()[1].source).toBe(source);
        staged()[3]();
      }
      await waitFor(() => expect(trigger).not.toHaveAttribute('data-frame-markup-active'));
      if (change !== 'supersede') expect(mountFrameMarkup).not.toHaveBeenCalled();
      expect(video.currentTime).toBe(change === 'seek' ? 6 : 2);
    },
  );

  it('opens a resolved linked image in the gallery without nesting a pencil in its link', async () => {
    const store = createStore();
    const resolveMedia = () => ({
      url: mediaURL('png'),
      type: 'image' as const,
      name: 'shown.png',
    });
    render(
      <StoreContext.Provider value={store}>
        <Markdown
          value={`[${mediaReference('Shown')}](https://example.com/)`}
          resolveMedia={resolveMedia}
          onMedia={(...args) => openMediaGallery(store, ...args)}
        />
        <Lightbox />
      </StoreContext.Provider>,
    );
    expect(screen.queryByRole('button', { name: 'Mark up image' })).toBeNull();
    const source = screen.getByRole('img', { name: 'Shown' });
    expect(source.closest('a')).not.toBeNull();
    fireEvent.click(source);
    const viewer = screen.getByRole('dialog', { name: 'Media preview' });
    const displayed = viewer.querySelector('img')!;
    expect(displayed).not.toBe(source);
    fireEvent.click(screen.getByRole('button', { name: 'Mark up image' }));
    await waitFor(() => expect(mountFrameMarkup).toHaveBeenCalledOnce());
    const [, target, , release] = staged();
    expect(target).toMatchObject({
      source: displayed,
      name: 'shown.png',
      anchor: displayed.parentElement,
    });
    release();
  });

  it('guards a gallery switch choice and keeps a neutral Escape and explicit Close', () => {
    const store = createStore();
    store.lightbox.value = {
      src: '/ui/images/one.png',
      type: 'image',
      onRemove: vi.fn(),
      items: [
        { key: 'one', src: '/ui/images/one.png', name: 'One', type: 'image' },
        { key: 'two', src: '/ui/images/two.png', name: 'Two', type: 'image' },
      ],
    };
    render(
      <StoreContext.Provider value={store}>
        <Lightbox />
      </StoreContext.Provider>,
    );
    const viewer = screen.getByRole('dialog', { name: 'Media preview' });
    const controls = within(viewer);
    const close = controls.getByRole('button', { name: 'Close' });
    const backdrop = controls.getByRole('button', { name: 'Close media preview' });
    const next = controls.getByRole('button', { name: 'Next media' });
    const request = controls.getByRole('button', { name: 'Mark up image' });
    const discard = vi.fn();
    let choice: ReturnType<typeof switchPrompt>;
    const keep = vi.fn(() => choice.remove());
    act(() => {
      choice = switchPrompt(request as HTMLButtonElement, discard, keep);
    });
    const stay = controls.getByRole('button', { name: 'Keep editing' });
    expect(stay).toHaveFocus();
    expect(backdrop).toHaveAttribute('inert');
    expect(next.closest('[inert]')).not.toBeNull();
    fireEvent.keyDown(stay, { key: 'ArrowRight' });
    fireEvent.click(next);
    fireEvent.click(backdrop);
    expect(controls.getByRole('img', { name: 'One' })).toBeVisible();
    expect(stay).toHaveFocus();
    expect(keep).not.toHaveBeenCalled();
    expect(discard).not.toHaveBeenCalled();
    fireEvent.keyDown(stay, { key: 'Tab' });
    expect(close).toHaveFocus();
    fireEvent.keyDown(close, { key: 'Tab', shiftKey: true });
    expect(stay).toHaveFocus();
    close.focus();
    fireEvent.keyDown(close, { key: 'Escape' });
    expect(keep).toHaveBeenCalledExactlyOnceWith(false);
    expect(viewer).toBeVisible();
    fireEvent.keyDown(viewer, { key: 'ArrowRight' });
    expect(controls.getByRole('img', { name: 'Two' })).toBeVisible();
    act(() => {
      choice = switchPrompt(request as HTMLButtonElement, discard, keep);
    });
    fireEvent.click(close);
    expect(viewer).not.toBeInTheDocument();
    expect(discard).not.toHaveBeenCalled();
    choice!.remove();
  });

  it.each(['none', 'reader input', 'reopened viewer'])(
    'reveals after closing the gallery unless interrupted (%s)',
    async (interrupt) => {
      const store = createStore();
      render(
        <StoreContext.Provider value={store}>
          <Lightbox />
        </StoreContext.Provider>,
      );
      const open = () => openMediaGallery(store, '/ui/images/one.png', 'image', 'One');
      act(open);
      fireEvent.click(screen.getByRole('button', { name: 'Mark up image' }));
      await waitFor(() => expect(mountFrameMarkup).toHaveBeenCalledOnce());
      const [, target, , release] = staged();
      release();
      const frames: FrameRequestCallback[] = [];
      vi.spyOn(window, 'requestAnimationFrame').mockImplementation((callback) =>
        frames.push(callback),
      );
      const reveal = vi.fn();
      act(() => target.exitViewer?.(reveal));
      expect(screen.queryByRole('dialog', { name: 'Media preview' })).toBeNull();
      expect(reveal).not.toHaveBeenCalled();
      if (interrupt === 'reader input') fireEvent.wheel(document.body);
      if (interrupt === 'reopened viewer') act(open);
      frames.shift()!(0);
      expect(reveal).toHaveBeenCalledTimes(interrupt === 'none' ? 1 : 0);
    },
  );

  it('opens an HTML screenshot action in the existing sandboxed dialog and follows permissions', async () => {
    const store = createStore();
    store.linkedDevicesMode.value = true;
    const resolveMedia = () => ({
      url: mediaURL('html'),
      type: 'html' as const,
      name: 'mock.html',
    });
    const { container } = render(
      <StoreContext.Provider value={store}>
        <Markdown value={mediaReference('Mock')} resolveMedia={resolveMedia} />
      </StoreContext.Provider>,
    );
    fireEvent.click(screen.getByRole('button', { name: 'Preview: Mock' }));
    const fullscreen = await screen.findByRole('button', { name: 'Full screen' });
    expect(fullscreen).toHaveFocus();
    const frame = container.querySelector('iframe')!;
    expect(frame).toHaveAttribute('sandbox', 'allow-scripts');
    expect(screen.queryByRole('button', { name: 'Mark up preview' })).toBeNull();
    act(() => {
      store.attachmentPolicy.value = { ...store.attachmentPolicy.value, linkedUploads: true };
    });
    fireEvent.click(screen.getByRole('button', { name: 'Mark up preview' }));
    await waitFor(() => expect(mountFrameMarkup).toHaveBeenCalledOnce());
    const [, target, , release] = staged();
    expect(target).toMatchObject({ source: frame, anchor: frame, name: 'mock.html' });
    expect(target.trigger.closest('dialog')).toBe(frame.parentElement);
    expect(container.querySelector('iframe')).toBe(frame);
    const showModal = vi.spyOn(HTMLDialogElement.prototype, 'showModal');
    fireEvent.click(fullscreen);
    expect(showModal).not.toHaveBeenCalled();
    release();
    const keep = vi.fn();
    const choice = switchPrompt(target.trigger, vi.fn(), keep);
    fireEvent.click(fullscreen);
    expect(showModal).not.toHaveBeenCalled();
    expect(frame).toHaveAttribute('inert');
    fireEvent(target.trigger.closest('dialog')!, new Event('cancel', { cancelable: true }));
    expect(keep).toHaveBeenCalledExactlyOnceWith(false);
    choice.remove();
    expect(frame).not.toHaveAttribute('inert');
    fireEvent.click(fullscreen);
    expect(showModal).toHaveBeenCalledOnce();
    expect(container.querySelector('iframe')).toBe(frame);
  });

  it.each([false, true])(
    'reveals after the HTML preview returns to flow unless interrupted (reader input: %s)',
    async (interrupt) => {
      const store = createStore();
      const { container } = render(
        <StoreContext.Provider value={store}>
          <Markdown
            value={mediaReference('Demo')}
            resolveMedia={() => ({ url: mediaURL('html'), type: 'html', name: 'demo.html' })}
          />
        </StoreContext.Provider>,
      );
      fireEvent.click(screen.getByRole('button', { name: 'Preview: Demo' }));
      const pencil = await screen.findByRole('button', { name: 'Mark up preview' });
      fireEvent.click(pencil);
      await waitFor(() => expect(mountFrameMarkup).toHaveBeenCalledOnce());
      const [, target, , release] = staged();
      release();
      const dialog = container.querySelector('dialog')!;
      vi.spyOn(dialog, 'matches').mockImplementation((selector) => selector === ':modal');
      const frames: FrameRequestCallback[] = [];
      vi.spyOn(window, 'requestAnimationFrame').mockImplementation((callback) =>
        frames.push(callback),
      );
      const reveal = vi.fn();
      target.exitViewer!(reveal);
      expect(reveal).not.toHaveBeenCalled();
      frames.shift()!(0);
      expect(reveal).not.toHaveBeenCalled();
      if (interrupt) fireEvent.wheel(document.body);
      frames.shift()!(16);
      expect(reveal).toHaveBeenCalledTimes(interrupt ? 0 : 1);
    },
  );

  it('opens a generated image in the gallery without a pencil and pins an inline edit to its row', async () => {
    const row: Message = {
      id: 'generated',
      role: 'tool-group',
      created: 1,
      content: '',
      tools: [
        { id: 'gen', name: 'generate_image', status: 'done', images: ['/ui/images/one.png'] },
      ],
    };
    const store = createStore([row]);
    render(
      <StoreContext.Provider value={store}>
        <Transcript />
      </StoreContext.Provider>,
    );
    const image = screen.getByRole('img', { name: 'generate_image output' });
    const trigger = image.closest('button')!;
    expect(screen.queryByRole('button', { name: 'Mark up image' })).toBeNull();
    launchMediaMarkup(store, {
      source: image as HTMLImageElement,
      anchor: trigger.parentElement!,
      trigger,
      name: 'one',
    });
    await waitFor(() => expect(mountFrameMarkup).toHaveBeenCalledOnce());
    const [, target, , release] = staged();
    expect(target.source).toBe(image);
    expect(store.lightbox.peek()).toBeNull();
    const messages: Message[] = [row, { id: 'u2', role: 'user', content: 'Next', created: 2 }];
    expect(mediaWindowLimit(store, messages, 1)).toBe(2);
    release();
    await waitFor(() => expect(mediaWindowLimit(store, messages, 1)).toBe(1));
    fireEvent.click(image);
    expect(store.lightbox.peek()?.items).toMatchObject([{ src: '/ui/images/one.png' }]);
  });

  it('keeps separate stores pinned and ignores late releases after a switch', async () => {
    const a = createStore(),
      b = createStore();
    const row = (store: AppStore, id: string) => {
      const source = document.createElement('img'),
        trigger = document.createElement('button');
      const anchor = document.createElement('div');
      anchor.dataset.messageId = id;
      anchor.append(source, trigger);
      document.body.append(anchor);
      launchMediaMarkup(store, { anchor, source, trigger, name: id });
      return anchor;
    };
    const one = row(a, 'one');
    await waitFor(() => expect(mountFrameMarkup).toHaveBeenCalledTimes(1));
    const releaseOne = staged()[3];
    const two = row(b, 'two');
    await waitFor(() => expect(mountFrameMarkup).toHaveBeenCalledTimes(2));
    const releaseTwo = staged()[3];
    expect(editingInlineMedia(a)).toBe(true);
    expect(editingInlineMedia(b)).toBe(true);
    const three = row(a, 'three');
    await waitFor(() => expect(mountFrameMarkup).toHaveBeenCalledTimes(3));
    releaseOne();
    releaseTwo();
    expect(editingInlineMedia(a)).toBe(true);
    expect(editingInlineMedia(b)).toBe(false);
    staged()[3]();
    expect(editingInlineMedia(a)).toBe(false);
    for (const anchor of [one, two, three]) anchor.remove();
  });

  it.each([
    { start: 700, mode: 'inline' },
    { start: 260, mode: 'inline' },
    { start: 700, mode: 'modal' },
  ])(
    'handles tail-follow at scrollTop $start while marking an HTML preview ($mode)',
    async ({ start, mode }) => {
      const store = createStore([
        {
          id: 'frame',
          role: 'tool-group',
          created: 1,
          content: '',
          tools: [
            {
              id: 'show',
              name: 'show_media',
              status: 'done',
              media: [{ reference: ref, type: 'text/html', url: mediaURL('html') }],
            },
          ],
        },
        { id: 'answer', role: 'assistant', created: 2, content: mediaReference('Frame') },
      ]);
      let resize = () => {};
      vi.stubGlobal(
        'ResizeObserver',
        class {
          callback: () => void;
          constructor(callback: () => void) {
            this.callback = callback;
          }
          observe(node: HTMLElement) {
            if (node.id === 'messages') resize = this.callback;
          }
          disconnect() {}
          unobserve() {}
        },
      );
      try {
        const { container } = render(
          <StoreContext.Provider value={store}>
            <Transcript />
          </StoreContext.Provider>,
        );
        const viewport = container.querySelector<HTMLElement>('#chatScroll')!;
        let height = 1000;
        Object.defineProperties(viewport, {
          scrollHeight: { get: () => height },
          clientHeight: { value: 300 },
        });
        fireEvent.click(screen.getByRole('button', { name: 'Preview: Frame' }));
        const pencil = await screen.findByRole('button', { name: 'Mark up preview' });
        const dialog = pencil.closest('dialog')!;
        expect(dialog.open).toBe(true);
        if (mode === 'modal') {
          fireEvent.click(screen.getByRole('button', { name: 'Full screen' }));
          // jsdom's showModal shim opens the dialog but has no native top layer.
          vi.spyOn(dialog, 'matches').mockImplementation((selector) => selector === ':modal');
        }
        viewport.scrollTop = start;
        fireEvent.scroll(viewport);
        fireEvent.click(pencil);
        await waitFor(() => expect(mountFrameMarkup).toHaveBeenCalledOnce());
        height += 100;
        act(resize);
        expect(viewport.scrollTop).toBe(mode === 'modal' ? height : start);
        expect(editingInlineMedia(store)).toBe(mode === 'inline');
        viewport.scrollTop = 100;
        fireEvent.scroll(viewport);
        const [, , , release] = staged();
        release();
        await waitFor(() => expect(editingInlineMedia(store)).toBe(false));
        act(resize);
        expect(viewport.scrollTop).toBe(100);
      } finally {
        vi.unstubAllGlobals();
      }
    },
  );

  it('marks the current gallery video, suspends viewer controls, and does not restore old focus on Add', async () => {
    const store = createStore([
      {
        id: 'older',
        role: 'user',
        created: 1,
        content: 'Image',
        attachments: [{ name: 'one.png', type: 'image/png', url: '/ui/images/one.png' }],
      },
      {
        id: 'newer',
        role: 'user',
        created: 2,
        content: 'Video',
        attachments: [{ name: 'scene.mp4', type: 'video/mp4', url: '/ui/files/scene.mp4' }],
      },
    ]);
    const pause = vi.spyOn(HTMLMediaElement.prototype, 'pause').mockImplementation(() => {});
    vi.spyOn(HTMLMediaElement.prototype, 'load').mockImplementation(() => {});
    const { container } = render(
      <StoreContext.Provider value={store}>
        <button type="button">Origin</button>
        <Transcript />
        <Lightbox returnFocus={document.querySelector('body')} />
      </StoreContext.Provider>,
    );
    const origin = screen.getByRole('button', { name: 'Origin' });
    const restore = vi.spyOn(document.body, 'focus');
    origin.focus();
    fireEvent.click(container.querySelectorAll('.message-image-button')[1]);
    const viewer = screen.getByRole('dialog', { name: 'Media preview' });
    const video = viewer.querySelector('video')!;
    expect(video).toHaveAttribute('src', '/ui/files/scene.mp4');
    video.currentTime = 5;
    fireEvent.click(screen.getByRole('button', { name: 'Mark up video' }));
    expect(pause.mock.instances.at(-1)).toBe(video);
    await waitFor(() => expect(mountFrameMarkup).toHaveBeenCalledOnce());
    const [, target, , release] = staged();
    expect(target).toMatchObject({ source: video, name: 'scene.mp4', anchor: video.parentElement });
    expect(editingInlineMedia(store)).toBe(false);
    fireEvent.keyDown(viewer, { key: 'ArrowLeft' });
    fireEvent.keyDown(viewer, { key: 'Escape' });
    fireEvent.click(screen.getByRole('button', { name: 'Previous media' }));
    expect(viewer.querySelector('video')).toBe(video);
    expect(video.currentTime).toBe(5);
    release();
    act(() => target.exitViewer?.());
    expect(store.lightbox.peek()).toBeNull();
    expect(restore).not.toHaveBeenCalled();
    act(() => openMediaGallery(store, 'https://example.com/ordinary.mp4', 'video'));
    expect(screen.queryByRole('button', { name: 'Mark up video' })).toBeNull();
  });
});
