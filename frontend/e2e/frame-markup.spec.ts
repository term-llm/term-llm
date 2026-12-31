import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { test, expect, type Locator, type Page, type Request } from '@playwright/test';

const imageReference = '0123456789abcdef0123456789abcdef';
const htmlReference = 'fedcba9876543210fedcba9876543210';
const videoReference = '1234567890abcdef1234567890abcdef';
const imagePath = `/ui/media/${imageReference}.png`;
const htmlPath = `/ui/media/${htmlReference}.html`;
const videoPath = `/ui/media/${videoReference}.webm`;
const imageLabel = 'Published test frame';
const videoLabel = 'Published test clip';
const scrollRegister = readFileSync(
  new URL('../../examples/show-media/scroll-register.html', import.meta.url),
  'utf8',
);
const snapshotHelper = readFileSync(
  new URL('../../internal/app/serve/server/preview_snapshot.js', import.meta.url),
  'utf8',
);
const ordinaryPreview = `<!doctype html><style>
  body { margin: 0; padding-top: 300px; height: 200vh; }
  main { height: 80px; overflow: auto; }
  section { height: 100px; background: #b00; }
  .active section:last-child { background: #158279; }
</style>
<main><section>Providers</section><section>Relay</section></main>
<button onclick="document.body.classList.add('active')">Test</button>
<label>Mock field <input></label>`;
const htmlLabel = 'Preview: Interactive test mock';
const draftText = 'Keep this unsent caption.';
const originalMessage = 'Here are the original outputs.';
// 320×240 indexed PNG: pale ground with blue upper-left and green lower-right corners.
const fixturePNG = Buffer.from(
  'iVBORw0KGgoAAAANSUhEUgAAAUAAAADwCAMAAABG801ZAAAACVBMVEXn7PIlTooqclSMOXdhAAAAuklEQVR42u3QsQ0AAAQAMPx/' +
    'tAcMRpL2hEYuBTOBAgUKFChQoECBAgUKFChQoECBAgUKFChQoECBAgUKFChQoECBAgUiUKBAgQgUKFAgAgUCAAAAAAAAAAAAAAAA' +
    'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAADxTS6YEChQoEIECBQpEoECBAhEoUKBAgQIFChQoUKBAgQIFChQo' +
    'UKBAgQIFChQoUKBAgQIFCjwS2NItEsE8ZXdcAAAAAElFTkSuQmCC',
  'base64',
);

// Two seconds of 64×48 VP8: blue at the start, rust-red at the second keyframe.
// Embedded here so the smoke needs neither codecs beyond Chromium's VP8 nor ffmpeg at runtime.
const fixtureVideo = Buffer.from(
  'GkXfo59ChoEBQveBAULygQRC84EIQoKEd2VibUKHgQJChYECGFOAZwEAAAAAAAK/EU2bdLpNu4tTq4QVSalmU6yBoU27i1OrhBZU' +
    'rmtTrIHGTbuMU6uEElTDZ1OsggEiTbuMU6uEHFO7a1OsggKX7AEAAAAAAABZAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA' +
    'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAVSalmoCrXsYMPQkBNgIRM' +
    'YXZmV0GETGF2ZkSJiECfQAAAAAAAFlSua9euAQAAAAAAAE7XgQFzxYgAAAAAAAAAAZyBACK1nIN1bmSIgQCGhVZfVlA4g4EBI+OD' +
    'hA7msoDgkLCBQLqBMJqBAlWwhFW5gQFV7oEA7AEAAAAAAAACAAASVMNn0HNzzWPAi2PFiAAAAAAAAAABZ8iYRaOHRU5DT0RFUkSH' +
    'i0xhdmMgbGlidnB4Z8ihRaOIRFVSQVRJT05Eh5MwMDowMDowMi4wMDAwMDAwMDAAH0O2dUEa54EAo8GBAACAUAMAnQEqQAAwAABH' +
    'CIWFiIWEiAICAnWqA/gCBwjVZ5mPN9IA/v7QVD/5l58y8+Zef8y8/+px+Tj8nH9ZQKOWgQD6ANEBAAEQEAAYABhYL/QACIwAAKOW' +
    'gQH0ANEBAAEQEAAYABhYL/QACIwAAKOWgQLuANEBAAEQEAAYABhYL/QACIwAAKPCgQPogFADAJ0BKkAAMAAARwiFhYiFhIgCAgJ1' +
    'qgP4AgcI1WeZjzfSAP740Av/fAn3gT7wJ/vF//YZ/2Gf9hn/9gsAo5aBBOIA0QEAARAQABgAGFgv9AAIjAAAo5aBBdwA0QEAARAQ' +
    'ABgAGFgv9AAIjAAAo5aBBtYA0QEAARAQABgAGFgv9AAIjAAAHFO7a6O7j7OBALeK94EB8YIBd/CBA7uQs4ID6LeK94EB8YIBd/CB' +
    'jg==',
  'base64',
);

// Track actual production requests in a cold browser context, not source-module imports.
test.use({ serviceWorkers: 'block' });

const fixtureUploadID = `upl_${'a'.repeat(43)}`;

async function openFixture(
  page: Page,
  {
    kind,
    uploadRefs = false,
  }: {
    kind?: 'video' | 'canvas' | 'scroll' | 'switch' | 'gallery' | 'unsupported';
    uploadRefs?: boolean;
  } = {},
) {
  const sends: Request[] = [];
  const uploads: Request[] = [];
  const media = [
    { reference: imageReference, url: imagePath, type: 'image/png', name: 'source.png' },
    { reference: htmlReference, url: htmlPath, type: 'text/html', name: 'mock.html' },
  ];
  const hasVideo = ['video', 'scroll', 'switch'].includes(kind ?? '');
  if (hasVideo)
    media.push({
      reference: videoReference,
      url: videoPath,
      type: 'video/webm',
      name: 'two-scenes.webm',
    });
  const videoMarkdown = `![${videoLabel}](term-llm-media://${videoReference})`;
  const id = 'markup-fixture';
  const session = {
    id,
    number: 1,
    title: 'Frame markup fixture',
    mode: 'chat',
    origin: 'web',
    created_at: 1_700_000_000,
    last_message_at: 1_700_000_001,
  };
  const tool = { tool_call_id: 'show-fixtures', tool_name: 'show_media' };
  const messages = [
    {
      id: 1,
      sequence: 0,
      role: 'user',
      parts: [
        { type: 'text', text: 'Show me the fixtures.' },
        ...(kind === 'gallery'
          ? ['first', 'second'].map((name) => ({
              type: 'image',
              image_url: imagePath + '?' + name,
              filename: name + '.png',
              mime_type: 'image/png',
            }))
          : []),
      ],
    },
    { id: 2, sequence: 1, role: 'assistant', parts: [{ type: 'tool_call', ...tool }] },
    {
      id: 3,
      sequence: 2,
      role: 'tool',
      parts: [
        {
          type: 'tool_result',
          ...tool,
          media,
        },
      ],
    },
    {
      id: 4,
      sequence: 3,
      role: 'assistant',
      parts: [
        {
          type: 'text',
          text:
            kind === 'scroll'
              ? `${originalMessage}\n\n${'Earlier paragraph.\n\n'.repeat(30)}${videoMarkdown}`
              : `${originalMessage}\n\n![${imageLabel}](term-llm-media://${imageReference})\n\n${kind === 'switch' ? `${videoMarkdown}\n\n${'Permit register notes.\n\n'.repeat(35)}` : ''}![Interactive test mock](term-llm-media://${htmlReference})${hasVideo && kind !== 'switch' ? `\n\n${videoMarkdown}` : ''}`,
        },
      ],
    },
  ];
  await page.route('**/v1/**', (route) => {
    const request = route.request();
    const { pathname: path, searchParams } = new URL(request.url());
    const json = (value: unknown, status = 200) => route.fulfill({ status, json: value });
    if (path.endsWith('/responses') && request.method() === 'POST') {
      sends.push(request);
      return json({ error: 'No provider in this browser fixture' }, 400);
    }
    if (path.endsWith('/capabilities'))
      return json({
        projects: { enabled: true },
        ...(uploadRefs && { attachments: { upload_refs: { version: 1 } } }),
      });
    if (path.endsWith('/providers'))
      return json({
        object: 'list',
        data: [
          {
            name: 'openai',
            configured: true,
            is_default: true,
            default_model: 'gpt-test',
            models: ['gpt-test'],
          },
        ],
      });
    if (path.endsWith('/models'))
      return json({ object: 'list', data: [{ id: 'gpt-test', owned_by: 'openai' }] });
    if (path.endsWith('/sidebar')) return json({ sessions: [session], recent_sessions: [session] });
    if (path.endsWith('/sessions/status')) return json({ sessions: [] });
    if (path.endsWith('/sessions') && searchParams.get('selected_only') === '1')
      return json({ selected_session: session, selected_transcript: { bodies: { messages } } });
    if (path.endsWith(`/sessions/${id}/state`)) return json({ session });
    if (path.endsWith(`/sessions/${id}/transcript`)) return json({ messages });
    return json({});
  });
  await page.route('**/ui/uploads', (route) => {
    const request = route.request();
    uploads.push(request);
    return route.fulfill({
      status: 201,
      json: {
        upload_id: fixtureUploadID,
        filename: decodeURIComponent(request.headers()['x-term-llm-upload-filename'] ?? ''),
        media_type: 'image/png',
        size_bytes: request.postDataBuffer()?.length ?? 0,
      },
    });
  });
  await page.route(`**${imagePath}*`, (route) =>
    route.fulfill({ contentType: 'image/png', body: fixturePNG }),
  );
  let htmlRequests = 0;
  await page.route(`**${htmlPath}?preview=1`, (route) => {
    htmlRequests++;
    const html = kind === 'canvas' ? scrollRegister : ordinaryPreview;
    return route.fulfill({
      contentType: 'text/html',
      headers: {
        'content-security-policy':
          "sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data:",
      },
      // Also exercise the manual fallback for older servers without the helper.
      body: kind === 'unsupported' ? html : `${html}<script>${snapshotHelper}</script>`,
    });
  });
  if (hasVideo) {
    await page.route(`**${videoPath}`, (route) => {
      const size = fixtureVideo.length;
      const range = /^bytes=(\d+)-(\d*)$/.exec(route.request().headers()['range'] ?? '');
      const headers = { 'accept-ranges': 'bytes' };
      const contentType = 'video/webm';
      if (!range) return route.fulfill({ headers, contentType, body: fixtureVideo });
      const start = Number(range[1]);
      const end = range[2] ? Math.min(size - 1, Number(range[2])) : size - 1;
      return route.fulfill({
        status: 206,
        headers: { ...headers, 'content-range': `bytes ${start}-${end}/${size}` },
        contentType,
        body: fixtureVideo.subarray(start, end + 1),
      });
    });
  }

  await page.goto(`./chat/${id}`);
  await expect(page.locator('#startupSplash')).toBeHidden({ timeout: 10_000 });
  await expect(page.getByText(originalMessage, { exact: true })).toBeVisible();
  const composer = page.getByRole('textbox', { name: 'Message', exact: true });
  await composer.fill(draftText);
  return { composer, sends, uploads, htmlRequests: () => htmlRequests };
}

async function openHTML(page: Page, canvas = false) {
  await page.getByRole('button', { name: htmlLabel, exact: true }).click();
  const preview = page.getByRole('dialog', { name: htmlLabel, exact: true });
  const frame = preview.frameLocator('iframe');
  const field = frame.getByRole('textbox', { name: 'Mock field' });
  if (!canvas) await field.fill('Unsaved input inside the preview');
  return { preview, frame, field };
}

async function drawPenStroke(page: Page, surface: Locator, touch: boolean) {
  await surface.scrollIntoViewIfNeeded();
  const box = (await surface.boundingBox())!;
  const x = box.x + box.width * 0.23;
  const y = box.y + box.height * 0.32;
  const dx = box.width * 0.39;
  if (!touch) {
    await page.mouse.move(x, y);
    await page.mouse.down();
    await page.mouse.move(x + dx, y, { steps: 8 });
    await page.mouse.up();
    return;
  }
  // Playwright touchscreen exposes only a tap. Use Chromium's real touch events for a drag.
  const cdp = await page.context().newCDPSession(page);
  try {
    await cdp.send('Input.dispatchTouchEvent', { type: 'touchStart', touchPoints: [{ x, y }] });
    for (let step = 1; step <= 8; step++) {
      await cdp.send('Input.dispatchTouchEvent', {
        type: 'touchMove',
        touchPoints: [{ x: x + (dx * step) / 8, y }],
      });
    }
    await cdp.send('Input.dispatchTouchEvent', { type: 'touchEnd', touchPoints: [] });
  } finally {
    await cdp.detach();
  }
}

async function addAnchoredText(editor: Locator, surface: Locator, touch: boolean) {
  const textTool = editor.getByRole('button', { name: 'Text', exact: true });
  if (touch) await textTool.tap();
  else await textTool.click();
  await expect(textTool).toHaveAttribute('aria-pressed', 'true');
  const { width, height } = (await surface.boundingBox())!;
  const position = { x: width * 0.23, y: height * 0.63 };
  if (touch) await surface.tap({ position });
  else await surface.click({ position });
  const text = editor.getByRole('textbox', { name: 'Frame label' });
  await expect(text).toBeFocused();
  await text.fill('Look here');
  await text.press('Enter');
  await expect(text).toBeHidden();
}

async function inspectPNG(image: Locator) {
  return image.evaluate(async (node: HTMLImageElement) => {
    await node.decode();
    const blob = await (await fetch(node.currentSrc)).blob();
    const bitmap = await createImageBitmap(blob);
    try {
      const { width, height } = bitmap;
      const canvas = document.createElement('canvas');
      canvas.width = width;
      canvas.height = height;
      const ctx = canvas.getContext('2d')!;
      ctx.drawImage(bitmap, 0, 0);
      const pixel = (x: number, y: number) => [...ctx.getImageData(x, y, 1, 1).data];
      const inkPixels = (x: number, y: number, w: number, h: number) => {
        const { data } = ctx.getImageData(x, y, w, h);
        let count = 0;
        for (let i = 0; i < data.length; i += 4) {
          // Red-dominant ink, including antialiased edges. No fixture pixels or dark
          // label backing qualify, so this still detects the actual exported marks.
          if (data[i] - data[i + 1] > 65 && data[i] - data[i + 2] > 65) count++;
        }
        return count;
      };
      // The translucent plate blends with this fixture's pale RGB(231,236,242)
      // ground. An opaque plate also has legible text but must not pass here.
      const { data } = ctx.getImageData(60, 126, 170, 84);
      let blended = 0;
      for (let i = 0; i < data.length; i += 4)
        if (
          Math.abs(data[i] - 36) <= 2 &&
          Math.abs(data[i + 1] - 39) <= 2 &&
          Math.abs(data[i + 2] - 40) <= 2
        )
          blended++;
      return {
        blended,
        mime: blob.type,
        size: blob.size,
        signature: [...new Uint8Array(await blob.slice(0, 8).arrayBuffer())],
        width,
        height,
        upperLeft: pixel(15, 15),
        lowerRight: pixel(width - 15, height - 15),
        center: pixel(160, 120),
        penPixels: inkPixels(60, 60, 150, 34),
        textPixels: inkPixels(60, 126, 170, 84),
      };
    } finally {
      bitmap.close();
    }
  });
}

const markupEditor = (page: Page) =>
  page.getByRole('region', { name: 'Frame markup', exact: true });
const addToDraft = (editor: Locator) => editor.getByRole('button', { name: 'Save', exact: true });
const markupPencil = (scope: Page | Locator) => scope.getByRole('button', { name: /^Mark up /i });
const videoPencil = (page: Page) =>
  page.getByRole('button', { name: 'Mark up video', exact: true });
async function markUpImage(page: Page) {
  await expect(page.getByRole('button', { name: 'Mark up image', exact: true })).toHaveCount(0);
  await page.getByRole('img', { name: imageLabel, exact: true }).click();
  await markupPencil(page.getByRole('dialog', { name: 'Media preview', exact: true })).click();
}
async function videoReady(page: Page) {
  const video = page.getByLabel(videoLabel, { exact: true });
  await expect.poll(() => video.evaluate((node: HTMLVideoElement) => node.duration)).toBeCloseTo(2);
}
const markedThumbnail = (page: Page) =>
  page.getByRole('button', { name: /^Preview .*marked\.png$/i }).locator('img');
const removeMarked = (page: Page) => page.getByRole('button', { name: /^Remove .*marked\.png$/i });

function expectCapturedFrame(frame: Awaited<ReturnType<typeof inspectPNG>>) {
  expect(frame).toMatchObject({
    mime: 'image/png',
    signature: [137, 80, 78, 71, 13, 10, 26, 10],
    width: 320,
    height: 240,
    upperLeft: [37, 78, 138, 255],
    lowerRight: [42, 114, 84, 255],
    center: [231, 236, 242, 255],
  });
  expect(frame.size).toBeLessThanOrEqual(1024 * 1024);
}

test('opening a transcript video pencil keeps the editor at the video location', async ({
  page,
}) => {
  await openFixture(page, { kind: 'scroll' });
  const viewport = page.locator('#chatScroll');
  const pencil = videoPencil(page);
  const card = page.locator('.inline-video-media');
  await videoReady(page);
  await expect(pencil).toBeInViewport();
  // The transcript starts pinned to the tail; inserting controls must not move the page.
  const before = await viewport.evaluate((node) => node.scrollTop);
  expect(before).toBeGreaterThan(100);
  const top = (await card.boundingBox())!.y;
  await pencil.click();
  const editor = markupEditor(page);
  await expect(addToDraft(editor)).toBeEnabled();
  await page.evaluate(
    () =>
      new Promise<void>((done) => requestAnimationFrame(() => requestAnimationFrame(() => done()))),
  );
  expect(Math.abs((await editor.boundingBox())!.y - top)).toBeLessThan(5);
  expect(Math.abs((await viewport.evaluate((node) => node.scrollTop)) - before)).toBeLessThan(5);
  await editor.getByRole('button', { name: 'Close editor' }).click();
  await expect(editor).toHaveCount(0);
  await expect(pencil).toBeFocused();
  expect(Math.abs((await card.boundingBox())!.y - top)).toBeLessThan(5);
});

test('an inline HTML pencil releases the tail pin before asynchronous layout growth', async ({
  page,
}) => {
  await openFixture(page, { kind: 'canvas' });
  const { preview } = await openHTML(page, true);
  const pencil = markupPencil(preview);
  const viewport = page.locator('#chatScroll');
  // Put the header in view even on a small phone, while the chat is pinned to its tail.
  await preview.locator('iframe').evaluate((node) => {
    node.style.height = '120px';
  });
  await viewport.evaluate((node) =>
    node.dispatchEvent(new Event('term-llm:scroll-transcript-to-tail')),
  );
  await expect(pencil).toBeInViewport();
  const chunk = /\/chunks\/frame-markup-session-[^/]+\.js$/;
  let release!: () => void;
  const gate = new Promise<void>((resolve) => {
    release = resolve;
  });
  await page.route(chunk, async (route) => {
    await gate;
    await route.continue();
  });
  try {
    const request = page.waitForRequest(chunk);
    await pencil.click();
    await request;
    const [before, after] = await viewport.evaluate(async (node) => {
      const before = node.scrollTop;
      // Model more transcript output while capture is loading. This triggers the
      // same ResizeObserver as a growing response, without any user scroll event.
      const growingRow = document.createElement('div');
      growingRow.style.height = '1200px';
      node.querySelector('#messages')!.append(growingRow);
      await new Promise<void>((done) =>
        requestAnimationFrame(() => requestAnimationFrame(() => done())),
      );
      return [before, node.scrollTop];
    });
    expect(Math.abs(after - before)).toBeLessThan(5);
  } finally {
    release();
  }
  await expect(addToDraft(markupEditor(page))).toBeEnabled();
});

test('a cold pencil click does not undo scrolling away while the editor loads', async ({
  page,
}) => {
  await openFixture(page, { kind: 'scroll' });
  await videoReady(page);
  const editorChunk = /\/chunks\/frame-markup-session-[^/]+\.js$/;
  const fetched = page.waitForRequest(editorChunk);
  let release!: () => void;
  const gate = new Promise<void>((resolve) => {
    release = resolve;
  });
  await page.route(editorChunk, async (route) => {
    await gate;
    await route.continue();
  });
  const pencil = videoPencil(page);
  await pencil.click();
  const viewport = page.locator('#chatScroll');
  let scrolled = 0;
  try {
    await fetched;
    scrolled = await viewport.evaluate((node) => {
      node.scrollTop = Math.floor(node.scrollTop / 2);
      return node.scrollTop;
    });
  } finally {
    release();
  }
  await expect(addToDraft(markupEditor(page))).toBeEnabled();
  await page.evaluate(
    () =>
      new Promise<void>((done) => requestAnimationFrame(() => requestAnimationFrame(() => done()))),
  );
  expect(Math.abs((await viewport.evaluate((node) => node.scrollTop)) - scrolled)).toBeLessThan(5);
});

for (const dirty of [false, true]) {
  test(`a second pencil ${dirty ? 'offers a local choice for unsaved edits' : 'switches an untouched editor immediately'}`, async ({
    page,
    isMobile,
  }) => {
    const { composer, sends } = await openFixture(page, { kind: 'switch' });
    const { preview } = await openHTML(page);
    await videoReady(page);
    await videoPencil(page).click();
    const editor = markupEditor(page);
    const original = editor.getByText(/^Video frame at /);
    await expect(original).toBeVisible();
    const label = editor.getByRole('textbox', { name: 'Frame label' });
    if (dirty) {
      await editor.getByRole('button', { name: 'Text', exact: true }).click();
      const canvas = editor.getByLabel('Frozen frame', { exact: true });
      if (isMobile) await canvas.tap();
      else await canvas.click();
      await label.fill('Do not lose this unfinished label');
    }
    const next = markupPencil(preview);
    await next.click();
    if (dirty) {
      const keep = page.getByRole('button', { name: 'Keep editing', exact: true });
      const discard = page.getByRole('button', { name: 'Discard and switch', exact: true });
      await expect(keep).toBeInViewport();
      await expect(discard).toBeInViewport();
      await expect(original).not.toBeInViewport();
      await keep.click();
      await expect(label).toHaveValue('Do not lose this unfinished label');
      await expect(editor).toBeInViewport();
      await expect(discard).toHaveCount(0);
      // Native fullscreen makes the rest of the document inert. The choice
      // still belongs to the newly requested preview, not the old image.
      await preview.getByRole('button', { name: 'Full screen', exact: true }).click();
      expect(await preview.evaluate((dialog) => dialog.matches(':modal'))).toBe(true);
      await next.click();
      await expect(keep).toBeInViewport();
      await keep.click();
      await expect(label).toBeInViewport();
      await expect(label).toHaveValue('Do not lose this unfinished label');
      await expect(label).toBeFocused();
      await preview.getByRole('button', { name: 'Full screen', exact: true }).click();
      await next.click();
      await expect(discard).toBeInViewport();
      await discard.click();
    }
    await expect(editor).toHaveCount(1);
    await expect(editor.getByText('mock-marked.png', { exact: true })).toBeVisible();
    await expect(original).toHaveCount(0);
    await expect(editor.getByRole('button', { name: 'Undo', exact: true })).toBeDisabled();
    if (dirty) {
      await editor.getByRole('button', { name: 'Close editor' }).click();
      await preview.getByRole('button', { name: 'Exit full screen' }).click();
    }
    await expect(
      page.getByText('Finish or cancel the open markup first.', { exact: true }),
    ).toHaveCount(0);
    await expect(composer).toHaveValue(draftText);
    await expect(markedThumbnail(page)).toHaveCount(0);
    expect(sends).toEqual([]);
  });
}

test('keeping edits from a media viewer returns to the original inline editor', async ({
  page,
  isMobile,
}) => {
  const { composer, sends } = await openFixture(page, { kind: 'switch' });
  const { preview } = await openHTML(page);
  await markupPencil(preview).click();
  const editor = markupEditor(page);
  const surface = editor.getByLabel('Frozen frame', { exact: true });
  await drawPenStroke(page, surface, isMobile);
  await page.getByRole('img', { name: imageLabel, exact: true }).click();
  const viewer = page.getByRole('dialog', { name: 'Media preview', exact: true });
  await markupPencil(viewer).click();
  const keep = viewer.getByRole('button', { name: 'Keep editing', exact: true });
  await expect(keep).toBeInViewport();
  await keep.click();
  await expect(viewer).toHaveCount(0);
  await expect(surface).toBeInViewport();
  await expect(editor.getByRole('button', { name: 'Undo', exact: true })).toBeEnabled();
  await expect(composer).toHaveValue(draftText);
  await expect(markedThumbnail(page)).toHaveCount(0);
  expect(sends).toEqual([]);
});

test('Keep editing returns to the marked frame after its last control becomes disabled', async ({
  page,
  isMobile,
}) => {
  await openFixture(page, { kind: 'switch' });
  const { preview } = await openHTML(page);
  await videoReady(page);
  await videoPencil(page).click();
  const editor = markupEditor(page);
  const surface = editor.getByLabel('Frozen frame');
  await drawPenStroke(page, surface, isMobile);
  await editor.getByRole('button', { name: 'Undo', exact: true }).click();
  const redo = editor.getByRole('button', { name: 'Redo', exact: true });
  await redo.click();
  await expect(redo).toBeDisabled();
  // Exhausting the history must leave keyboard shortcuts inside the editor.
  const undo = editor.getByRole('button', { name: 'Undo', exact: true });
  await page.keyboard.press('Control+z');
  await expect(undo).toBeDisabled();
  await page.keyboard.press('Control+Shift+z');
  await expect(undo).toBeEnabled();
  await markupPencil(preview).click();
  await expect(surface).not.toBeInViewport();
  await preview.getByRole('button', { name: 'Keep editing' }).click();
  await expect(surface).toBeInViewport();
  await page.keyboard.press('Control+z');
  await expect(redo).toBeEnabled();
  await page.keyboard.press('Escape');
  await expect(editor.getByRole('button', { name: 'Discard', exact: true })).toBeVisible();
});

test('Escape dismisses the ink palette without erasing a half-written label', async ({
  page,
  isMobile,
}) => {
  await openFixture(page);
  await markUpImage(page);
  const editor = markupEditor(page);
  await editor.getByRole('button', { name: 'Text', exact: true }).click();
  const surface = editor.getByLabel('Frozen frame');
  if (isMobile) await surface.tap();
  else await surface.click();
  const label = editor.getByLabel('Frame label');
  await label.fill('Still writing');
  await editor.getByRole('button', { name: /Ink colour:/ }).click();
  await page.keyboard.press('Escape');
  await expect(editor.getByRole('group', { name: 'Ink colours' })).toBeHidden();
  await expect(label).toBeVisible();
  await expect(label).toHaveValue('Still writing');
});

test('a late inline HTML screenshot fallback leaves typing focus in the composer', async ({
  page,
}) => {
  const { composer } = await openFixture(page, { kind: 'unsupported' });
  const { preview } = await openHTML(page);
  await markupPencil(preview).click();
  await expect(markupEditor(page).getByText('Preparing frame…')).toBeVisible();
  await composer.fill('Continuing my reply');
  await expect(markupEditor(page).getByLabel('Choose screenshot')).toBeVisible();
  await expect(composer).toBeFocused();
  await page.keyboard.type('.');
  await expect(composer).toHaveValue('Continuing my reply.');
});

test('gallery navigation cannot remove a pending switch choice', async ({ page, isMobile }) => {
  await openFixture(page, { kind: 'gallery' });
  const { preview } = await openHTML(page);
  await markupPencil(preview).click();
  const editor = markupEditor(page);
  await drawPenStroke(page, editor.getByLabel('Frozen frame'), isMobile);
  await page.getByRole('img', { name: 'first.png', exact: true }).click();
  const viewer = page.getByRole('dialog', { name: 'Media preview' });
  await markupPencil(viewer).click();
  const keep = viewer.getByRole('button', { name: 'Keep editing' });
  await expect(keep).toBeFocused();
  await page.keyboard.press('ArrowRight');
  await expect(keep).toBeInViewport();
  await expect(viewer.getByText('1 / 2')).toBeVisible();
  await keep.click();
  await expect(viewer).toHaveCount(0);
  await expect(editor.getByRole('button', { name: 'Undo', exact: true })).toBeEnabled();
});

test('frame markup is lazy, reuses its assets, and stages pen and text without sending', async ({
  page,
  isMobile,
}) => {
  const assets: string[] = [];
  page.on('request', (request) => {
    const path = new URL(request.url()).pathname;
    if (/\/(?:chunks|assets)\/frame-markup[^/]*-[\w-]{8,}\.(?:js|css)$/i.test(path))
      assets.push(path);
  });
  const { composer, sends } = await openFixture(page);
  const original = page.getByRole('img', { name: imageLabel, exact: true });
  await expect(original).toBeVisible();
  expect(assets).toEqual([]);

  const { preview } = await openHTML(page);
  await expect(markupPencil(preview)).toBeVisible();
  expect(assets).toEqual([]);

  await original.click();
  const viewer = page.getByRole('dialog', { name: 'Media preview', exact: true });
  const pencil = markupPencil(viewer);
  await expect(pencil).toBeVisible();
  await expect(viewer.getByRole('img')).toBeVisible();
  await viewer.getByRole('button', { name: 'Zoom in', exact: true }).click();
  await expect(viewer.getByRole('button', { name: 'Reset zoom' })).not.toHaveText('100%');
  expect(assets, 'view-only media must not request the editor').toEqual([]);

  const editor = markupEditor(page);
  await pencil.click();
  await expect(addToDraft(editor)).toBeEnabled();
  expect(assets).toEqual(
    expect.arrayContaining([
      expect.stringMatching(/\/chunks\/frame-markup-session-[\w-]{8,}\.js$/),
      expect.stringMatching(/\/assets\/frame-markup-session-[\w-]{8,}\.css$/),
    ]),
  );
  expect(new Set(assets).size).toBe(assets.length);
  const firstLoad = [...assets];

  const surface = editor.getByLabel('Frozen frame', { exact: true });
  await expect(surface).toBeVisible();
  await addAnchoredText(editor, surface, isMobile);
  const pen = editor.getByRole('button', { name: 'Pen', exact: true });
  await pen.click();
  await expect(pen).toHaveAttribute('aria-pressed', 'true');
  await drawPenStroke(page, surface, isMobile);
  await addToDraft(editor).click();
  await expect(editor).toHaveCount(0);
  await expect(viewer).toBeHidden();
  await expect(composer).toBeFocused();

  const thumbnail = markedThumbnail(page);
  await expect(thumbnail).toBeVisible();
  const captured = await inspectPNG(thumbnail);
  expectCapturedFrame(captured);
  // Non-overlapping, originally blank regions must contain actual rasterized ink and text.
  expect(captured.penPixels).toBeGreaterThan(50);
  expect(captured.textPixels).toBeGreaterThan(20);
  expect(captured.blended).toBeGreaterThan(100);
  await expect(composer).toHaveValue(draftText);
  await expect(page.getByText(originalMessage, { exact: true })).toBeVisible();
  await expect(original).toHaveAttribute('src', imagePath);
  const untouched = await inspectPNG(original);
  expectCapturedFrame(untouched);
  expect(untouched).toMatchObject({ penPixels: 0, textPixels: 0 });
  expect(sends).toEqual([]);

  await original.click();
  await pencil.click();
  await expect(addToDraft(editor)).toBeEnabled();
  expect(assets).toEqual(firstLoad);
  await drawPenStroke(page, surface, isMobile);
  await editor.getByRole('button', { name: 'Close editor' }).click();
  await expect(editor.getByText('Discard your marks?')).toBeVisible();
  await editor.getByRole('button', { name: 'Discard', exact: true }).click();
  await expect(editor).toHaveCount(0);
  await expect(viewer.getByRole('img')).toBeVisible();
  await expect(pencil).toBeFocused();
  await viewer.getByRole('button', { name: 'Close', exact: true }).click();
  await expect(markedThumbnail(page)).toHaveCount(1);
  await removeMarked(page).click();
  await expect(removeMarked(page)).toHaveCount(0);
  await expect(original).toHaveAttribute('src', imagePath);
  await expect(composer).toHaveValue(draftText);
  expect(sends).toEqual([]);
});

test('ordinary HTML can be marked at the current page and nested scroll positions', async ({
  page,
  isMobile,
}) => {
  const { sends, htmlRequests } = await openFixture(page);
  const { preview, frame, field } = await openHTML(page);
  await frame.getByRole('button', { name: 'Test' }).press('Enter');
  const list = frame.getByRole('main');
  await list.evaluate((node) => {
    node.scrollTop = 100;
    window.scrollTo(0, 280);
  });
  const viewport = await list.evaluate(() => [innerWidth, innerHeight]);
  await markupPencil(preview).click();
  const editor = markupEditor(page);
  const frozen = editor.getByLabel('Frozen frame');
  await expect(frozen).toBeVisible();
  // Only the selected relay row has this colour, 20px below the viewport top.
  const result = await frozen.evaluate((canvas: HTMLCanvasElement) => ({
    size: [canvas.width, canvas.height],
    row: Array.from(canvas.getContext('2d')!.getImageData(30, 40, 1, 1).data),
  }));
  expect(result).toEqual({ size: viewport, row: [21, 130, 121, 255] });
  await drawPenStroke(page, frozen, isMobile);
  await addToDraft(editor).click();
  await expect(markedThumbnail(page)).toBeVisible();
  await expect(field).toHaveValue('Unsaved input inside the preview');
  expect(
    await list.evaluate((node) => [
      Math.round(window.scrollY),
      Math.round(node.scrollTop),
      window.origin,
    ]),
  ).toEqual([280, 100, 'null']);
  expect(htmlRequests()).toBe(1);
  expect(sends).toEqual([]);
});

for (const fullscreen of [false, true]) {
  test(`closing a marked ${fullscreen ? 'fullscreen' : 'inline'} preview centers the discard choice without scrolling`, async ({
    page,
    isMobile,
  }) => {
    await openFixture(page);
    const { preview, field } = await openHTML(page);
    if (fullscreen) await preview.getByRole('button', { name: 'Full screen', exact: true }).click();
    await markupPencil(preview).click();
    const editor = markupEditor(page);
    await drawPenStroke(page, editor.getByLabel('Frozen frame'), isMobile);
    const close = editor.getByRole('button', { name: 'Close editor' });
    await close.scrollIntoViewIfNeeded();
    const scroll = () =>
      editor.evaluate((node) => [node.scrollTop, document.getElementById('chatScroll')!.scrollTop]);
    const before = await scroll();
    await close.click();
    const dialog = page.getByRole('dialog', { name: 'Discard your marks?' });
    const keep = dialog.getByRole('button', { name: 'Keep editing' });
    const discard = dialog.getByRole('button', { name: 'Discard', exact: true });
    await expect(keep).toBeFocused();
    await expect(keep).toBeInViewport({ ratio: 1 });
    await expect(discard).toBeInViewport({ ratio: 1 });
    expect(
      await dialog.evaluate((node) => {
        const box = node.getBoundingClientRect();
        return node.matches(':modal') && Math.abs(box.top + box.bottom - innerHeight) < 2;
      }),
    ).toBe(true);
    if (fullscreen) await keep.click();
    else await page.keyboard.press('Escape');
    await expect(dialog).toHaveCount(0);
    await expect(close).toBeFocused();
    expect(await scroll()).toEqual(before);
    await expect(editor.getByRole('button', { name: 'Undo' })).toBeEnabled();
    await close.click();
    await discard.click();
    await expect(editor).toHaveCount(0);
    await expect(field).toHaveValue('Unsaved input inside the preview');
    await expect(markupPencil(preview)).toBeFocused();
    expect(await preview.evaluate((node) => node.matches(':modal'))).toBe(fullscreen);
    await expect(markedThumbnail(page)).toHaveCount(0);
  });
}

test('HTML markup falls back to a sized screenshot without replacing the sandboxed preview', async ({
  page,
}) => {
  const { composer, sends } = await openFixture(page, { kind: 'unsupported' });
  const { preview, field } = await openHTML(page);
  await expect(preview.locator('iframe')).toHaveAttribute('sandbox', 'allow-scripts');
  expect(await field.evaluate(() => window.origin)).toBe('null');
  await preview.getByRole('button', { name: 'Full screen', exact: true }).click();
  await expect(preview).toHaveJSProperty('open', true);
  expect(await preview.evaluate((dialog) => dialog.matches(':modal'))).toBe(true);
  await markupPencil(preview).click();

  const editor = markupEditor(page);
  const screenshot = editor.getByLabel('Choose screenshot', { exact: true });
  await expect(editor.getByRole('status')).toContainText(/choose a screenshot/i);
  await screenshot.setInputFiles({
    name: 'invalid.png',
    mimeType: 'image/png',
    buffer: Buffer.from('Not a PNG'),
  });
  await expect(editor.getByRole('alert')).toBeVisible();
  await expect(removeMarked(page)).toHaveCount(0);

  await screenshot.setInputFiles({
    name: 'mock-view.png',
    mimeType: 'image/png',
    buffer: fixturePNG,
  });
  await expect(addToDraft(editor)).toBeEnabled();
  await addToDraft(editor).click();
  await expect(editor).toHaveCount(0);
  const thumbnail = markedThumbnail(page);
  await expect(thumbnail).toBeVisible();
  expectCapturedFrame(await inspectPNG(thumbnail));
  expect(await preview.evaluate((dialog) => dialog.matches(':modal'))).toBe(false);
  await expect(composer).toBeFocused();
  await expect(field).toHaveValue('Unsaved input inside the preview');
  await expect(composer).toHaveValue(draftText);
  expect(sends).toEqual([]);
});

// Hash decoded RGBA, not encoded PNG bytes (different encoders need not emit identical streams).
async function framePixels(frame: Locator) {
  const { width, height, rgba } = await frame.evaluate(
    async (node: HTMLCanvasElement | HTMLImageElement | HTMLVideoElement) => {
      const canvas = node instanceof HTMLCanvasElement ? node : document.createElement('canvas');
      if (node instanceof HTMLVideoElement) {
        canvas.width = node.videoWidth;
        canvas.height = node.videoHeight;
        canvas.getContext('2d')!.drawImage(node, 0, 0);
      } else if (node instanceof HTMLImageElement) {
        await node.decode();
        canvas.width = node.naturalWidth;
        canvas.height = node.naturalHeight;
        canvas.getContext('2d')!.drawImage(node, 0, 0);
      }
      const { width, height } = canvas;
      const { data } = canvas.getContext('2d')!.getImageData(0, 0, width, height);
      let binary = '';
      for (let offset = 0; offset < data.length; offset += 8192)
        binary += String.fromCharCode(...data.subarray(offset, offset + 8192));
      return { width, height, rgba: btoa(binary) };
    },
  );
  return { width, height, pixels: createHash('sha256').update(rgba, 'base64').digest('hex') };
}

async function seekFrame(video: Locator, seconds: number) {
  await video.evaluate((node: HTMLVideoElement, time) => {
    node.pause();
    return new Promise<void>((resolve) => {
      node.addEventListener('seeked', () => resolve(), { once: true });
      node.currentTime = time;
    });
  }, seconds);
  await expect
    .poll(() => video.evaluate((node: HTMLVideoElement) => node.readyState))
    .toBeGreaterThanOrEqual(2);
  return framePixels(video);
}

for (const capability of ['copy', 'share', 'rejected', 'file-rejected', 'neither'] as const) {
  test(`published video file: ${capability} capability`, async ({ page }) => {
    const fileRequests: string[] = [];
    page.on('request', (request) => {
      if (new URL(request.url()).pathname === videoPath && request.resourceType() !== 'media')
        fileRequests.push(request.resourceType());
    });
    await page.addInitScript((capability) => {
      const inGesture = () =>
        window.event?.type === 'click' &&
        window.event.isTrusted &&
        navigator.userActivation.isActive;
      const bytes = async (blob: Blob) => Array.from(new Uint8Array(await blob.arrayBuffer()));
      Object.defineProperty(ClipboardItem, 'supports', {
        value: (type: string) =>
          type === 'image/png' || (capability === 'copy' && type === 'video/webm'),
      });
      Object.defineProperty(navigator, 'clipboard', {
        value: {
          write: async (items: ClipboardItem[]) => {
            const result = document.documentElement.dataset;
            result.videoAction = 'copy';
            const gesture = inGesture();
            const blobs = await Promise.all(
              items.map(async (item) => {
                const blob = await item.getType('video/webm');
                return { types: [...item.types], type: blob.type, bytes: await bytes(blob) };
              }),
            );
            result.videoPayload = JSON.stringify({ gesture, blobs });
          },
        },
      });
      if (capability === 'neither') {
        Object.defineProperty(navigator, 'share', { value: undefined });
        Object.defineProperty(navigator, 'canShare', { value: undefined });
        return;
      }
      Object.defineProperty(navigator, 'canShare', {
        value: ({ files }: ShareData) =>
          capability !== 'rejected' &&
          files?.length === 1 &&
          files[0] instanceof File &&
          files[0].size > 0 &&
          (capability !== 'file-rejected' || files[0].size === 1) &&
          files[0].type === 'video/webm',
      });
      Object.defineProperty(navigator, 'share', {
        value: async (data: ShareData) => {
          const result = document.documentElement.dataset;
          result.videoAction = 'share';
          const gesture = inGesture();
          const files = await Promise.all(
            (data.files ?? []).map(async (file) => ({
              name: file.name,
              type: file.type,
              bytes: await bytes(file),
            })),
          );
          result.videoPayload = JSON.stringify({ gesture, keys: Object.keys(data), files });
        },
      });
    }, capability);

    await openFixture(page, { kind: 'video' });
    const actions = page.getByRole('group', { name: 'Video actions', exact: true });
    const copy = actions.getByRole('button', { name: 'Copy video', exact: true });
    const share = actions.getByRole('button', { name: 'Share video', exact: true });
    await expect(actions.getByRole('link', { name: 'Download video', exact: true })).toBeVisible();
    await page.evaluate(() => customElements.whenDefined('video-file-toolbar').then(() => true));
    const root = page.locator('html');
    await expect(root).not.toHaveAttribute('data-video-action');
    expect(fileRequests).toEqual([]);
    if (capability === 'neither' || capability === 'rejected') {
      await expect(copy).toHaveCount(0);
      await expect(share).toHaveCount(0);
      return;
    }
    const action = capability === 'copy' ? copy : share;
    await expect(action).toBeVisible();
    await expect(action).toHaveText('');
    await expect(action.locator('svg')).toBeVisible();
    await expect(capability === 'copy' ? share : copy).toHaveCount(0);
    if (capability === 'file-rejected') {
      await share.focus();
      await share.press('Enter');
      await expect(share).toHaveCount(0);
      await expect(actions.getByRole('link', { name: 'Download video' })).toBeFocused();
      await expect(root).not.toHaveAttribute('data-video-action');
      return;
    }

    if (capability === 'share') {
      await share.click();
      await expect(page.getByText('Ready. Tap Share video again.', { exact: true })).toBeVisible();
      await expect(root).not.toHaveAttribute('data-video-action');
      await share.click();
    } else await copy.click();
    const original = { type: 'video/webm', bytes: [...fixtureVideo] };
    await expect(root).toHaveAttribute('data-video-action', capability);
    await expect
      .poll(async () => JSON.parse((await root.getAttribute('data-video-payload')) ?? 'null'))
      .toEqual(
        capability === 'copy'
          ? { gesture: true, blobs: [{ types: ['video/webm'], ...original }] }
          : { gesture: true, keys: ['files'], files: [{ name: 'two-scenes.webm', ...original }] },
      );
  });
}

test('streaming text after a video keeps the playing card and does not reload it', async ({
  page,
}) => {
  // Deliver actual SSE events one at a time, after each previous delta was painted.
  type StreamFixture = Window & { emitDelta?: (delta: string | null) => void };
  await page.addInitScript(() => {
    const realFetch = window.fetch;
    window.fetch = (input, init) => {
      if (String(input).endsWith('/v1/responses') && init?.method === 'POST') {
        const stream = new ReadableStream<Uint8Array>({
          start(controller) {
            let sequence = 0;
            const emit = (type: string, fields = {}) =>
              controller.enqueue(
                new TextEncoder().encode(
                  `event: ${type}\ndata: ${JSON.stringify({ response_id: 'r1', run_epoch: 1, sequence_number: ++sequence, ...fields })}\n\n`,
                ),
              );
            emit('response.created');
            (window as StreamFixture).emitDelta = (delta) => {
              if (delta !== null) emit('response.output_text.delta', { delta });
              else {
                emit('response.completed');
                controller.close();
              }
            };
          },
        });
        return Promise.resolve(
          new Response(stream, {
            headers: {
              'content-type': 'text/event-stream',
              'x-response-id': 'r1',
              'x-session-id': 'markup-fixture',
              'x-term-llm-response-status': 'in_progress',
            },
          }),
        );
      }
      return realFetch.call(window, input, init);
    };
  });
  await openFixture(page, { kind: 'video' });
  await page.getByRole('button', { name: 'Send message', exact: true }).click();
  const history = page.getByLabel(videoLabel, { exact: true });
  const historyPlayer = await history.elementHandle();
  const delta = (text: string | null) =>
    page.evaluate((value) => (window as StreamFixture).emitDelta!(value), text);
  await expect
    .poll(() => page.evaluate(() => typeof (window as StreamFixture).emitDelta))
    .toBe('function');
  await delta(`![Live clip](term-llm-media://${videoReference}) starting`);
  const live = page.getByLabel('Live clip', { exact: true });
  await expect(live).toBeVisible();
  const original = await live.evaluateHandle(async (node: HTMLVideoElement) => {
    node.muted = true;
    node.loop = true;
    await node.play();
    const events: string[] = [];
    for (const type of ['emptied', 'loadstart', 'pause'])
      node.addEventListener(type, () => events.push(type));
    return { node, card: node.parentElement!, paragraph: node.closest('p'), events };
  });
  async function unchanged() {
    expect(
      await live.evaluate(
        (node, original) => ({
          same: node === original.node && node.parentElement === original.card,
          playing: !original.node.paused,
          events: original.events,
        }),
        original,
      ),
    ).toEqual({ same: true, playing: true, events: [] });
  }
  for (const append of [' more words', ' before break', '\n\nNext paragraph']) {
    await delta(append);
    await expect(page.getByText(append.trim(), { exact: false }).last()).toBeVisible();
    await unchanged();
    if (!append.startsWith('\n')) {
      expect(
        await original.evaluate(
          ({ card, paragraph }) => paragraph !== null && card.parentElement === paragraph,
        ),
      ).toBe(true);
    }
    expect(await history.evaluate((node, first) => node === first, historyPlayer)).toBe(true);
  }
  await delta(null);
  await expect(page.getByRole('button', { name: 'Send message', exact: true })).toBeVisible();
  await expect(
    live.locator('xpath=ancestor::*[contains(@class,"streaming-markdown")]'),
  ).toHaveCount(0);
  await unchanged();
});

test('a pending video switch keeps the frame at the pencil click', async ({ page, isMobile }) => {
  await openFixture(page, { kind: 'video' });
  const { preview } = await openHTML(page);
  await markupPencil(preview).click();
  const editor = markupEditor(page);
  await drawPenStroke(page, editor.getByLabel('Frozen frame'), isMobile);
  const video = page.getByLabel(videoLabel, { exact: true });
  const firstFrame = await seekFrame(video, 0.25);
  const pencil = page.getByRole('button', { name: 'Mark up video', exact: true });
  // Click from the same task as play() settling, so the expected scene does
  // not depend on the browser runner's network latency or animation timing.
  const timing = await pencil.evaluate(async (node: HTMLButtonElement) => {
    const v = node.closest('.inline-video-media')!.querySelector('video')!;
    v.muted = true;
    await v.play();
    const clicked = v.currentTime;
    node.click();
    return { clicked, paused: v.paused };
  });
  const discard = page.getByRole('button', { name: 'Discard and switch' });
  await expect(discard).toBeVisible();
  expect(timing.paused).toBe(true);
  await discard.click();
  const caption = editor.getByText(/^Video frame at /);
  await expect(caption).toBeVisible();
  const seconds = Number(/at 00:([\d.]+) of /.exec(await caption.innerText())?.[1]);
  expect(seconds).toBeCloseTo(timing.clicked, 2);
  expect(await framePixels(editor.getByLabel('Frozen frame'))).toEqual(firstFrame);
  await expect(markedThumbnail(page)).toHaveCount(0);
});

for (const uploadRefs of [false, true]) {
  const inputType = uploadRefs ? 'input_upload' : 'input_image';
  test(`inline video markup sends the paused playhead alongside its ${inputType}`, async ({
    page,
  }) => {
    const { composer, sends } = await openFixture(page, { kind: 'video', uploadRefs });
    const caption = 'Video frame at 00:01.500 of 00:02.000 — two-scenes.webm';
    const video = page.getByLabel(videoLabel, { exact: true });
    await expect(video).toBeVisible();
    await expect
      .poll(() => video.evaluate((node: HTMLVideoElement) => node.duration))
      .toBeCloseTo(2);
    const startingScene = await seekFrame(video, 0.25);
    const selectedScene = await seekFrame(video, 1.5);
    expect(selectedScene).toMatchObject({ width: 64, height: 48 });
    expect(selectedScene.pixels).not.toEqual(startingScene.pixels);

    const pencil = page.getByRole('button', { name: 'Mark up video', exact: true });
    const download = page.getByRole('link', { name: 'Download video', exact: true });
    await expect(download).toBeVisible();
    await expect(download).toHaveText('');
    await expect(download.locator('svg')).toBeVisible();
    const playerBox = (await video.boundingBox())!;
    const downloadBox = (await download.boundingBox())!;
    const pencilBox = (await pencil.boundingBox())!;
    expect(downloadBox.y).toBeGreaterThanOrEqual(playerBox.y + playerBox.height - 1);
    expect(Math.abs(downloadBox.y - pencilBox.y)).toBeLessThan(2);
    await pencil.click();
    const editor = markupEditor(page);
    await expect(addToDraft(editor)).toBeEnabled();
    await expect(editor.getByText(caption, { exact: true })).toBeVisible();
    expect(await framePixels(editor.getByLabel('Frozen frame'))).toEqual(selectedScene);
    await addToDraft(editor).click();
    await expect(editor).toHaveCount(0);

    const draft = page.getByRole('button', { name: /^Preview .*_00m01s500-marked\.png$/ });
    await expect(draft).toBeVisible();
    const tile = page.locator('#attachmentsStrip').getByTitle(caption);
    await expect(tile.getByText('00:01.500', { exact: true })).toBeVisible();
    expect(await framePixels(draft.locator('img'))).toEqual(selectedScene);
    await expect(video).toBeVisible();
    expect(
      await video.evaluate((node: HTMLVideoElement) => ({
        paused: node.paused,
        time: node.currentTime,
      })),
    ).toEqual({ paused: true, time: 1.5 });
    await expect(composer).toHaveValue(draftText);
    expect(sends).toEqual([]);
    await page.getByRole('button', { name: 'Send message', exact: true }).click();
    await expect.poll(() => sends.length).toBe(1);
    expect(sends[0].postDataJSON().input[0].content).toEqual([
      { type: 'input_text', text: caption },
      uploadRefs
        ? { type: inputType, upload_id: fixtureUploadID }
        : expect.objectContaining({ type: inputType, filename: 'two-scenes_00m01s500-marked.png' }),
      { type: 'input_text', text: draftText },
    ]);
  });
}

test('keeps the inline toolbar in view above a tall message', async ({ page }) => {
  const { composer } = await openFixture(page, { kind: 'video' });
  await composer.fill('One more line\n'.repeat(12));
  await page.setViewportSize({ width: page.viewportSize()!.width, height: 520 });
  await videoReady(page);
  await videoPencil(page).click();
  const editor = page.getByRole('region', { name: 'Mark up frame' });
  const toolbar = editor.locator('.frame-markup-tools');
  await editor.evaluate((node) => node.scrollIntoView({ block: 'start' }));
  await expect(toolbar).toBeInViewport({ ratio: 1 });
  await editor.getByRole('button', { name: 'Shape: arrow', exact: true }).click();
  await expect(editor.getByRole('button', { name: 'Draw line', exact: true })).toBeInViewport({
    ratio: 1,
  });
});

test('comments on the paused frame of an inline video', async ({ page }) => {
  const { sends } = await openFixture(page, { kind: 'video' });
  const video = page.getByLabel(videoLabel, { exact: true });
  await expect.poll(() => video.evaluate((node: HTMLVideoElement) => node.duration)).toBeCloseTo(2);
  const selectedScene = await seekFrame(video, 1.5);
  await page.getByRole('button', { name: 'Comment on video', exact: true }).click();
  const viewer = page.getByRole('dialog', { name: 'Media preview' });
  const still = viewer.getByRole('img', { name: /00m01s500\.png$/ });
  await expect(still).toBeVisible();
  expect(await framePixels(still)).toEqual(selectedScene);
  await still.click();
  await viewer.getByRole('textbox', { name: 'Comment' }).fill('Too red');
  await viewer.getByRole('button', { name: 'Add to message', exact: true }).click();
  await expect(viewer).toHaveCount(0);
  await page.getByRole('button', { name: 'Send message', exact: true }).click();
  await expect.poll(() => sends.length).toBe(1);
  expect(sends[0].postDataJSON().input[0].content).toEqual([
    { type: 'input_text', text: 'Video frame at 00:01.500 of 00:02.000 — two-scenes.webm' },
    expect.objectContaining({ type: 'input_image', filename: 'two-scenes_00m01s500.png' }),
    { type: 'input_text', text: expect.stringMatching(/1\. \(x: 50%, y: 50%\) Too red$/) },
  ]);
});

test('keeps marks and comments on several uploads until they are sent together', async ({
  page,
}) => {
  const { sends } = await openFixture(page);
  const upload = (name: string) => ({ name, mimeType: 'image/png', buffer: fixturePNG });
  await page.locator('#fileInput').setInputFiles([upload('one.png'), upload('two.png')]);
  const viewer = page.getByRole('dialog', { name: 'Media preview' });
  const frame = viewer.getByLabel('Frozen frame', { exact: true });
  const press = (name: string) => viewer.getByRole('button', { name, exact: true }).click();
  const comment = async (text: string) => {
    await viewer.locator('.lightbox-content img').click();
    await viewer.getByRole('textbox', { name: 'Comment' }).fill(text);
  };

  await page.getByRole('button', { name: 'Preview one.png', exact: true }).click();
  await press('Mark up image');
  await press('Shape: arrow');
  await press('Draw rectangle');
  await frame.press('Enter');
  await press('Save');
  await expect(frame).toHaveCount(0);
  await press('Comment');
  await comment('Bigger');
  await press('Next media');
  await comment('Smaller');
  await press('Close');
  await expect(viewer).toHaveCount(0);

  await page.reload();
  const tiles = page.getByRole('list', { name: 'Uploads' }).getByRole('listitem');
  await expect(tiles).toHaveText(['1 comment', '1 comment']);
  await page.getByRole('button', { name: 'Preview one-marked.png', exact: true }).click();
  await press('Mark up image');
  await press('Select');
  await frame.press('Enter');
  await expect(viewer.getByRole('button', { name: 'Move corner 1', exact: true })).toBeVisible();
  await press('Close editor');
  await press('Comment');
  await expect(viewer.getByRole('button', { name: 'Comment 1: Bigger' })).toBeVisible();
  await press('Send');
  await expect.poll(() => sends.length).toBe(1);
  expect(sends[0].postDataJSON().input[0].content).toEqual([
    expect.objectContaining({ type: 'input_image', filename: 'one-marked.png' }),
    expect.objectContaining({ type: 'input_image', filename: 'two.png' }),
    {
      type: 'input_text',
      text: expect.stringMatching(/image 1, [^]*Bigger\n\n[^]*image 2, [^]*Smaller$/),
    },
  ]);
});

test('a plain canvas exports exactly its scrolled viewport and keeps the live iframe', async ({
  page,
}) => {
  const { composer, sends, htmlRequests } = await openFixture(page, { kind: 'canvas' });
  const { preview, frame } = await openHTML(page, true);
  const scrollport = frame.getByRole('main', { name: 'Scroll to choose a depth' });
  const register = frame.getByLabel('Scrolling depth register');
  await expect(register).toBeVisible();
  const atTop = await framePixels(register);
  const depth = 750_000;
  const viewport = await scrollport.evaluate(async (node, offset) => {
    const painted = new Promise<void>((resolve) => {
      node.addEventListener('scroll', () => requestAnimationFrame(() => resolve()), { once: true });
    });
    node.scrollTop = offset;
    await painted;
    return { width: node.clientWidth, height: node.clientHeight, top: node.scrollTop };
  }, depth);
  expect(viewport.top).toBe(depth);
  const atDepth = await framePixels(register);
  expect(atDepth).toMatchObject({ width: viewport.width, height: viewport.height });
  expect(atDepth.pixels).not.toEqual(atTop.pixels);

  await markupPencil(preview).click();
  const editor = markupEditor(page);
  await expect(addToDraft(editor)).toBeEnabled();
  expect(await framePixels(editor.getByLabel('Frozen frame'))).toEqual(atDepth);
  await addToDraft(editor).click();
  await expect(editor).toHaveCount(0);

  const thumbnail = markedThumbnail(page);
  await expect(thumbnail).toBeVisible();
  expect(await framePixels(thumbnail)).toEqual(atDepth);
  await expect(scrollport).toBeVisible();
  expect(await scrollport.evaluate((node) => node.scrollTop)).toBe(depth);
  await expect.poll(() => framePixels(register)).toEqual(atDepth);
  expect(htmlRequests()).toBe(1);
  await expect(composer).toHaveValue(draftText);
  expect(sends).toEqual([]);
});

for (const uploadRefs of [false, true]) {
  const inputType = uploadRefs ? 'input_upload' : 'input_image';
  test(`explicit Send transmits the staged markup as ${inputType}`, async ({ page, isMobile }) => {
    const { composer, sends, uploads } = await openFixture(page, { uploadRefs });
    await markUpImage(page);
    const editor = markupEditor(page);
    await expect(addToDraft(editor)).toBeEnabled();
    await drawPenStroke(page, editor.getByLabel('Frozen frame'), isMobile);
    await addToDraft(editor).click();
    await expect(editor).toHaveCount(0);

    const preview = markedThumbnail(page);
    await expect(preview).toBeVisible();
    const marked = await inspectPNG(preview);
    expectCapturedFrame(marked);
    expect(marked.penPixels).toBeGreaterThan(50);
    const stagedPNG = Buffer.from(
      await preview.evaluate(async (image: HTMLImageElement) => {
        const response = await fetch(image.currentSrc);
        return [...new Uint8Array(await response.arrayBuffer())];
      }),
    );
    const send = page.getByRole('button', { name: 'Send message', exact: true });
    await expect(send).toBeEnabled();
    await expect(composer).toHaveValue(draftText);
    expect(sends).toEqual([]);
    expect(uploads).toHaveLength(uploadRefs ? 1 : 0);

    await send.click();
    await expect.poll(() => sends.length).toBe(1);
    const content = sends[0].postDataJSON().input[0].content;
    expect(content).toEqual([
      uploadRefs
        ? { type: 'input_upload', upload_id: fixtureUploadID }
        : expect.objectContaining({ type: 'input_image', filename: 'source-marked.png' }),
      { type: 'input_text', text: draftText },
    ]);
    if (uploadRefs) {
      expect(uploads[0].headers()['content-type']).toBe('image/png');
      expect(uploads[0].postDataBuffer()).toEqual(stagedPNG);
    } else {
      const inline = /^data:image\/png;base64,(.+)$/.exec(content[0].image_url);
      expect(inline).not.toBeNull();
      expect(Buffer.from(inline![1], 'base64')).toEqual(stagedPNG);
    }
  });
}
