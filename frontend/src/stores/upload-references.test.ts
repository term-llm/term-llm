import { Blob as StructuredCloneBlob } from 'node:buffer';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { UploadControls } from '../api/client';
import { DEFAULT_ATTACHMENT_POLICY } from '../domain/attachments';
import * as blobs from '../platform/draft-blobs';
import { readDrafts, readPendingIntents, saveDraft } from '../platform/storage';
import { AppStore } from './app-store';
import { testConfig, testSession } from './store-test-fixtures';

const uploadID = (index: number) => `upl_${String(index).padStart(43, 'a')}`;
const result = (index: number) => ({
  upload_id: uploadID(index),
  filename: 'image.png',
  media_type: 'image/png',
  size_bytes: 4,
});
const storeWithRefs = () => {
  const store = new AppStore(testConfig);
  store.sessions.value = [testSession()];
  store.activeSessionId.value = 's1';
  store.draftActive.value = false;
  store.composer.applyAttachmentPolicy({ ...DEFAULT_ATTACHMENT_POLICY, uploadRefs: true });
  return store;
};
const image = (index: number) => new File(['data'], `photo ${index}.png`, { type: 'image/png' });
const frameCaption = 'Video frame: flight.webm at 00:03.700 of 00:08.000';

beforeEach(() => {
  localStorage.clear();
  vi.spyOn(blobs, 'blobChecksum').mockResolvedValue('checksum');
  vi.stubGlobal(
    'Image',
    class {
      naturalWidth = 1400;
      naturalHeight = 1400;
      onload: (() => void) | null = () => {};
      set src(_value: string) {
        queueMicrotask(() => this.onload?.());
      }
    },
  );
  URL.createObjectURL = vi.fn(() => 'blob:preview');
  URL.revokeObjectURL = vi.fn();
});
afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

it.each([
  ['legacy', 'send'],
  ['legacy', 'steer'],
  ['refs', 'send'],
  ['refs', 'steer'],
] as const)('orders frame captions with %s attachments on %s', async (protocol, operation) => {
  const store = storeWithRefs();
  if (protocol === 'legacy') store.composer.applyAttachmentPolicy(DEFAULT_ATTACHMENT_POLICY);
  store.endpoints.uploadAttachment = vi.fn(async (_blob, name) =>
    result(Number(name.match(/\d+/)?.[0])),
  );
  store.endpoints.createResponse = vi.fn(async () => new Response('rejected', { status: 400 }));
  store.endpoints.interrupt = vi.fn(async () => ({}));
  try {
    const prompt = 'Describe these frames';
    const nextCaption = 'Video frame: flight.webm at 00:07.200 of 00:08.000';
    store.prompt.value = prompt;
    expect(store.composer.addAttachments([image(0)], frameCaption)).toBe(1);
    expect(store.composer.addAttachments([image(1)])).toBe(1);
    expect(store.composer.addAttachments([image(2)], nextCaption)).toBe(1);
    await vi.waitFor(() =>
      expect(store.attachments.value.map(({ status }) => status)).toEqual([
        'ready',
        'ready',
        'ready',
      ]),
    );
    expect(store.prompt.value).toBe(prompt);
    const part = (index: number) =>
      protocol === 'refs'
        ? { type: 'input_upload', upload_id: uploadID(index) }
        : {
            type: 'input_image',
            filename: `photo ${index}.png`,
            image_url: 'data:image/png;base64,ZGF0YQ==',
            width: 1400,
            height: 1400,
          };
    const expected = [
      { type: 'input_text', text: frameCaption },
      part(0),
      part(1),
      { type: 'input_text', text: nextCaption },
      part(2),
      { type: 'input_text', text: prompt },
    ];
    if (operation === 'send') {
      await store.send();
      expect(store.endpoints.createResponse).toHaveBeenCalledOnce();
      expect(vi.mocked(store.endpoints.createResponse).mock.calls[0][0]).toHaveProperty(
        'input.0.content',
        expected,
      );
      expect(store.prompt.value).toBe(prompt);
      expect(store.attachments.value.map((attachment) => attachment.frameCaption)).toEqual([
        frameCaption,
        undefined,
        nextCaption,
      ]);
    } else {
      await store.steer(prompt);
      expect(store.endpoints.interrupt).toHaveBeenCalledOnce();
      const body = vi.mocked(store.endpoints.interrupt).mock.calls[0][1];
      expect(body).toHaveProperty('message', prompt);
      expect(body).toHaveProperty('content', expected);
    }
  } finally {
    store.dispose();
  }
});

describe('upload reference attachments', () => {
  it('keeps an inline selection local when refs become required during preparation', async () => {
    const store = storeWithRefs();
    const original = image(0);
    store.composer.applyAttachmentPolicy(DEFAULT_ATTACHMENT_POLICY);
    vi.mocked(blobs.blobChecksum).mockImplementationOnce(async () => {
      store.composer.applyAttachmentPolicy({ ...DEFAULT_ATTACHMENT_POLICY, uploadRefs: true });
      return 'checksum';
    });
    store.endpoints.uploadAttachment = vi.fn(async () => result(0));
    try {
      store.addAttachments([original]);
      await vi.waitFor(() => expect(store.attachments.value[0]?.status).toBe('error'));
      const attachment = store.attachments.value[0];
      expect(attachment.error).toMatch(/retry/i);
      expect(attachment.file).toBe(original);
      expect(attachment.blobRef).toBe(attachment.id);
      expect(store.endpoints.uploadAttachment).not.toHaveBeenCalled();
      store.retryAttachment(attachment.id);
      await vi.waitFor(() => expect(store.attachments.value[0]?.status).toBe('ready'));
      expect(vi.mocked(store.endpoints.uploadAttachment).mock.calls[0][0]).toBe(original);
      await expect(store.attachmentInput(store.attachments.value[0])).resolves.toEqual({
        type: 'input_upload',
        upload_id: uploadID(0),
      });
    } finally {
      store.dispose();
    }
  });

  it('uses the originals inline when refs turn off with transfers active and queued', async () => {
    const store = storeWithRefs();
    let reject!: (error: Error) => void;
    const transfer = new Promise<ReturnType<typeof result>>((_, fail) => {
      reject = fail;
    });
    store.endpoints.uploadAttachment = vi.fn(() => transfer);
    try {
      store.addAttachments([image(0), image(1), image(2)]);
      await vi.waitFor(() => {
        expect(store.endpoints.uploadAttachment).toHaveBeenCalledTimes(2);
        expect(store.attachments.value.every((a) => a.blobRef)).toBe(true);
      });
      store.composer.applyAttachmentPolicy(DEFAULT_ATTACHMENT_POLICY);
      reject(new Error('upload no longer supported'));
      await vi.waitFor(() =>
        expect(store.attachments.value.map((a) => a.status)).toEqual(['ready', 'ready', 'ready']),
      );
      expect(store.endpoints.uploadAttachment).toHaveBeenCalledTimes(2);
      for (const attachment of store.attachments.value) {
        await expect(store.attachmentInput(attachment)).resolves.toMatchObject({
          type: 'input_image',
          image_url: 'data:image/png;base64,ZGF0YQ==',
        });
      }
    } finally {
      store.dispose();
    }
  });

  it('uploads six originals with only two in flight, progress until finalization, and sends ordered refs without base64', async () => {
    const store = storeWithRefs();
    const base64 = vi.spyOn(blobs, 'blobToDataURL');
    const pending: Array<{
      filename: string;
      controls: UploadControls;
      resolve: (value: ReturnType<typeof result>) => void;
    }> = [];
    let active = 0;
    let maximum = 0;
    store.endpoints.uploadAttachment = vi.fn(
      (_blob, filename, controls = {}) =>
        new Promise<ReturnType<typeof result>>((resolve) => {
          active += 1;
          maximum = Math.max(maximum, active);
          pending.push({
            filename,
            controls,
            resolve: (value) => {
              active -= 1;
              resolve(value);
            },
          });
        }),
    );
    try {
      store.addAttachments(Array.from({ length: 6 }, (_, index) => image(index)));
      await vi.waitFor(() => expect(pending).toHaveLength(2));
      pending[0].controls.onProgress?.(4, 4);
      expect(
        store.attachments.value.find((entry) => entry.name === pending[0].filename),
      ).toMatchObject({ status: 'preparing', progress: 0.99 });
      for (let index = 0; index < 6; index += 1) {
        await vi.waitFor(() => expect(pending.length).toBeGreaterThan(index));
        pending[index].resolve(result(Number(pending[index].filename.match(/\d+/)![0])));
      }
      await vi.waitFor(() =>
        expect(store.attachments.value.every((entry) => entry.status === 'ready')).toBe(true),
      );
      expect(maximum).toBe(2);
      expect(base64).not.toHaveBeenCalled();
      expect(store.attachments.value.every((entry) => !entry.dataURL)).toBe(true);
      const saved = readDrafts(localStorage, store.keys.draftMessages)[0].attachments!;
      expect(saved.map((entry) => entry.uploadId)).toEqual(
        Array.from({ length: 6 }, (_, index) => uploadID(index)),
      );
      expect(saved.every((entry) => entry.blobRef && !entry.file && !entry.dataURL)).toBe(true);

      store.prompt.value = 'Six originals';
      store.endpoints.createResponse = vi.fn(async () => new Response('rejected', { status: 400 }));
      await store.send();
      const body = vi.mocked(store.endpoints.createResponse).mock.calls[0][0];
      expect(JSON.stringify(body).length).toBeLessThan(2000);
      expect((body as any).input[0].content.slice(0, 6)).toEqual(
        Array.from({ length: 6 }, (_, index) => ({
          type: 'input_upload',
          upload_id: uploadID(index),
        })),
      );
      expect(JSON.stringify(body)).not.toMatch(/base64|image_url|file_data/);
      expect(store.attachments.value.map((entry) => entry.uploadId)).toEqual(
        saved.map((entry) => entry.uploadId),
      );
    } finally {
      store.dispose();
    }
  });

  it('sends the finalized linked upload through the ordinary response path', async () => {
    const store = storeWithRefs();
    const fetch = vi
      .fn()
      .mockResolvedValueOnce(Response.json({ token: 'part' }, { status: 202 }))
      .mockResolvedValueOnce(Response.json(result(0), { status: 201 }));
    vi.stubGlobal('fetch', fetch);
    try {
      (store as any).applyCapabilities({
        linked_devices: { active: true, uploads: true },
        attachments: { upload_refs: { version: 1 } },
      });
      store.endpoints.createResponse = vi.fn(async () => new Response('rejected', { status: 400 }));
      store.addAttachments([
        new File([new Uint8Array(32769)], 'linked.pdf', { type: 'application/pdf' }),
      ]);
      await vi.waitFor(() => expect(store.attachments.value[0]?.status).toBe('ready'));
      expect(fetch).toHaveBeenCalledTimes(2);
      await store.send();
      const body = vi.mocked(store.endpoints.createResponse).mock.calls[0][0];
      expect((body as any).input[0].content).toContainEqual({
        type: 'input_upload',
        upload_id: uploadID(0),
      });
      expect(JSON.stringify(body)).not.toMatch(/base64|file_data|image_url/);
    } finally {
      store.dispose();
    }
  });

  it.each([
    [undefined, 1],
    [false, 1],
    [true, undefined],
    [true, 2],
    [true, '1'],
  ])(
    'does not fall back to inline on linked hosts (uploads=%s, version=%s)',
    async (uploads, version) => {
      const store = new AppStore({ ...testConfig, linkedDevicesScope: 'web-v1' });
      try {
        (store as any).applyCapabilities({
          linked_devices: { uploads },
          attachments: { upload_refs: { version } },
        });
        store.addAttachments([image(0)]);
        expect(store.attachments.value).toEqual([]);
        await expect(
          store.attachmentInput({
            name: 'restored',
            type: 'text/plain',
            dataURL: 'data:text/plain,abc',
          }),
        ).rejects.toThrow('does not support uploads');
      } finally {
        store.dispose();
      }
    },
  );

  it('keeps local image bytes in the optimistic row across acceptance without base64', async () => {
    const store = storeWithRefs();
    const base64 = vi.spyOn(blobs, 'blobToDataURL');
    store.endpoints.uploadAttachment = vi.fn(async () => result(0));
    let accept!: (response: Response) => void;
    store.endpoints.createResponse = vi.fn(
      () =>
        new Promise<Response>((resolve) => {
          accept = resolve;
        }),
    );
    let controller!: ReadableStreamDefaultController<Uint8Array>;
    const stream = new ReadableStream<Uint8Array>({
      start(value) {
        controller = value;
      },
    });
    let sending: Promise<void> | undefined;
    try {
      store.addAttachments([image(0)]);
      await vi.waitFor(() => expect(store.attachments.value[0]?.status).toBe('ready'));
      const original = store.attachments.value[0].file;
      sending = store.send();
      await vi.waitFor(() => expect(store.endpoints.createResponse).toHaveBeenCalledOnce());
      const optimistic = store.visibleMessages.value.find((message) => message.role === 'user')!;
      expect(optimistic.attachments?.[0].file).toBe(original);
      expect(optimistic.attachments?.[0].previewURL).toBeUndefined();
      const pending = readPendingIntents(localStorage, store.keys.pendingIntents);
      expect(pending.s1[0].attachments![0].file).toBeUndefined();
      expect(pending.s1[0].attachments![0].previewURL).toBeUndefined();
      accept(new Response(stream, { headers: { 'x-response-id': 'accepted-response' } }));
      await vi.waitFor(() => expect(URL.revokeObjectURL).toHaveBeenCalledWith('blob:preview'));
      expect(
        store.visibleMessages.value.find((message) => message.role === 'user')?.attachments?.[0]
          .file,
      ).toBe(original);
      expect(base64).not.toHaveBeenCalled();
      expect(store.pendingIntents.value).toEqual({});
    } finally {
      accept?.(new Response('rejected', { status: 400 }));
      store.dispose();
      controller.close();
      await sending;
    }
  });

  it.each(['removal', 'session switch'])('skips preparation after immediate %s', async (change) => {
    const store = storeWithRefs();
    store.endpoints.uploadAttachment = vi.fn(async () => result(1));
    try {
      expect(store.composer.addAttachments([image(0)])).toBe(1);
      const attachment = store.attachments.value[0];
      expect(attachment).toMatchObject({ status: 'preparing', draftId: 's1' });
      if (change === 'removal') {
        store.removeAttachment(attachment.id);
      } else {
        store.activeSessionId.value = 's2';
        store.composer.restore('s2', 'session');
      }

      expect(store.composer.addAttachments([image(1)])).toBe(1);
      await vi.waitFor(() =>
        expect(store.attachments.value).toEqual([
          expect.objectContaining({ name: 'photo 1.png', status: 'ready', uploadId: uploadID(1) }),
        ]),
      );
      expect(URL.createObjectURL).toHaveBeenCalledOnce();
      expect(store.endpoints.uploadAttachment).toHaveBeenCalledExactlyOnceWith(
        expect.any(Blob),
        'photo 1.png',
        expect.any(Object),
      );
    } finally {
      store.dispose();
    }
  });

  it('aborts removal and never starts a removed queued upload', async () => {
    const store = storeWithRefs();
    const started: Array<{ name: string; signal: AbortSignal }> = [];
    store.endpoints.uploadAttachment = vi.fn(
      (_blob, name, controls = {}) =>
        new Promise<ReturnType<typeof result>>((_resolve, reject) => {
          started.push({ name, signal: controls.signal! });
          controls.signal?.addEventListener('abort', () =>
            reject(new DOMException('Cancelled', 'AbortError')),
          );
        }),
    );
    try {
      store.addAttachments([image(0), image(1), image(2), image(3)]);
      await vi.waitFor(() => expect(started).toHaveLength(2));
      store.removeAttachment(store.attachments.value[3].id);
      const removed = store.attachments.value.find((entry) => entry.name === started[0].name)!;
      store.removeAttachment(removed.id);
      expect(started[0].signal.aborted).toBe(true);
      await vi.waitFor(() => expect(started).toHaveLength(3));
      expect(started.some((entry) => entry.name === 'photo 3.png')).toBe(false);
      expect(store.attachments.value).toHaveLength(2);
    } finally {
      store.dispose();
    }
  });

  it('keeps successes and IDs across failure/reload, retries from saved Blob, and never sweeps other drafts or pending blobs', async () => {
    const sweep = vi.spyOn(blobs.DraftBlobStore.prototype, 'deleteOrphans');
    const removeBlob = vi.spyOn(blobs.DraftBlobStore.prototype, 'delete');
    // fake-indexeddb uses Node's structuredClone, which cannot clone jsdom's
    // Blob internals. Store native Blob bytes to model the browser IDB boundary.
    const put = blobs.DraftBlobStore.prototype.put;
    vi.spyOn(blobs.DraftBlobStore.prototype, 'put').mockImplementation(function (
      this: blobs.DraftBlobStore,
      record,
    ) {
      return put.call(this, {
        ...record,
        blob: new StructuredCloneBlob(['data'], { type: record.mime }) as unknown as Blob,
      });
    });
    const first = storeWithRefs();
    first.endpoints.uploadAttachment = vi.fn(async (_blob, filename) => {
      if (filename.includes('1')) throw new Error('upload failed');
      return result(0);
    });
    first.addAttachments([image(0)]);
    first.composer.addAttachments([image(1)], frameCaption);
    await vi.waitFor(() =>
      expect(first.attachments.value.map((entry) => entry.status)).toEqual(['ready', 'error']),
    );
    expect(readDrafts(localStorage, first.keys.draftMessages)[0]).toMatchObject({
      content: '',
      attachments: [{ name: 'photo 0.png' }, { name: 'photo 1.png', frameCaption }],
    });
    const ids = first.attachments.value.map((entry) => entry.id);
    first.dispose();
    const restored = storeWithRefs();
    restored.endpoints.uploadAttachment = vi.fn(async () => result(1));
    try {
      // A tighter limit prevents the failed attachment's original from being
      // loaded on restore. Relaxing it lets Retry reopen the saved bytes.
      restored.composer.applyAttachmentPolicy({
        ...DEFAULT_ATTACHMENT_POLICY,
        uploadRefs: true,
        maxCount: 1,
      });
      restored.composer.restore('s1', 'session');
      await vi.waitFor(() =>
        expect(restored.attachments.value.map((entry) => entry.status)).toEqual(['ready', 'error']),
      );
      expect(restored.attachments.value[0].uploadId).toBe(uploadID(0));
      expect(restored.attachments.value[0].file?.size).toBe(4);
      expect(restored.attachments.value[0].file?.type).toBe('image/png');
      expect(restored.endpoints.uploadAttachment).not.toHaveBeenCalled();
      expect(restored.attachments.value[1].file).toBeUndefined();
      restored.composer.applyAttachmentPolicy({ ...DEFAULT_ATTACHMENT_POLICY, uploadRefs: true });
      restored.retryAttachment(ids[1]);
      await vi.waitFor(() =>
        expect(restored.attachments.value[1]).toMatchObject({
          status: 'ready',
          error: '',
          frameCaption,
        }),
      );
      expect(restored.attachments.value.map((entry) => entry.id)).toEqual(ids);
      expect(restored.attachments.value.map((entry) => entry.uploadId)).toEqual([
        uploadID(0),
        uploadID(1),
      ]);
      expect(restored.endpoints.uploadAttachment).toHaveBeenCalledOnce();
      expect(vi.mocked(restored.endpoints.uploadAttachment).mock.calls[0][0]).toMatchObject({
        size: 4,
        type: 'image/png',
      });
      restored.removeAttachment(ids[1]);
      expect(restored.attachments.value).toHaveLength(1);
      expect(readDrafts(localStorage, restored.keys.draftMessages)[0].attachments).toEqual([
        expect.objectContaining({ id: ids[0] }),
      ]);
      restored.endpoints.createResponse = vi.fn(
        async () => new Response('rejected', { status: 400 }),
      );
      await restored.send();
      expect(vi.mocked(restored.endpoints.createResponse).mock.calls[0][0]).toMatchObject({
        input: [{ content: [{ type: 'input_upload', upload_id: uploadID(0) }] }],
      });
      restored.composer.releaseResources(restored.attachments.value);
      expect(sweep).not.toHaveBeenCalled();
      expect(removeBlob).not.toHaveBeenCalled();
    } finally {
      restored.dispose();
    }
  });

  it('keeps a missing local ref attachment visibly blocked instead of silently omitting it', async () => {
    const store = storeWithRefs();
    try {
      saveDraft(localStorage, store.keys.draftMessages, {
        sessionId: 's1',
        content: 'Do not drop this attachment',
        updated: Date.now(),
        attachments: [
          {
            id: 'missing-original',
            name: 'important.png',
            type: 'image/png',
            size: 4,
            blobRef: 'missing-blob',
            status: 'preparing',
            uploadScope: `${location.origin}|/ui|`,
          },
        ],
      });
      store.composer.restore('s1', 'session');
      await vi.waitFor(() =>
        expect(store.attachments.value[0]).toMatchObject({
          id: 'missing-original',
          status: 'error',
          error: expect.stringContaining('reselect'),
        }),
      );
      expect(store.attachments.value).toHaveLength(1);
      store.endpoints.createResponse = vi.fn();
      await store.send();
      expect(store.endpoints.createResponse).not.toHaveBeenCalled();
      expect(readDrafts(localStorage, store.keys.draftMessages)[0].attachments).toHaveLength(1);
    } finally {
      store.dispose();
    }
  });

  it('aborts active and queued owners on draft switch and releases every local preview URL', async () => {
    const store = storeWithRefs();
    const started: AbortSignal[] = [];
    store.endpoints.uploadAttachment = vi.fn(
      (_blob, _name, controls = {}) =>
        new Promise<ReturnType<typeof result>>((_resolve, reject) => {
          started.push(controls.signal!);
          controls.signal?.addEventListener('abort', () =>
            reject(new DOMException('Cancelled', 'AbortError')),
          );
        }),
    );
    try {
      store.addAttachments([image(0), image(1), image(2), image(3)]);
      await vi.waitFor(() => expect(started).toHaveLength(2));
      await vi.waitFor(() =>
        expect(store.attachments.value.every((entry) => entry.blobRef)).toBe(true),
      );
      store.composer.persist();
      store.activeSessionId.value = 's2';
      store.composer.restore('s2', 'session');
      await Promise.resolve();
      await Promise.resolve();
      expect(started.every((signal) => signal.aborted)).toBe(true);
      expect(store.endpoints.uploadAttachment).toHaveBeenCalledTimes(2);
      expect(URL.revokeObjectURL).toHaveBeenCalledTimes(4);
      expect(store.attachments.value).toEqual([]);
    } finally {
      store.dispose();
    }
  });

  it('rejects a ref from another node namespace instead of silently sending it', async () => {
    const store = storeWithRefs();
    try {
      await expect(
        store.attachmentInput({
          name: 'other.png',
          type: 'image/png',
          status: 'ready',
          uploadId: uploadID(0),
          uploadScope: 'other-node',
        }),
      ).rejects.toThrow('this node');
    } finally {
      store.dispose();
    }
  });

  it.each([undefined, 2])(
    'falls back to inline data for upload_refs version %s',
    async (version) => {
      const store = storeWithRefs();
      try {
        (store as any).applyCapabilities({ attachments: { upload_refs: { version } } });
        expect(
          await store.attachmentInput({
            name: 'image.png',
            type: 'image/png',
            dataURL: 'data:image/png;base64,AA==',
            status: 'ready',
          }),
        ).toMatchObject({ type: 'input_image', image_url: 'data:image/png;base64,AA==' });
      } finally {
        store.dispose();
      }
    },
  );
});
