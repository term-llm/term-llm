import { batch, computed, signal, type ReadonlySignal } from '@preact/signals';
import type { Session, Attachment } from '../domain/types';
import {
  DEFAULT_ATTACHMENT_POLICY,
  attachmentAccept,
  validateAttachmentFile,
  isNativeImageType,
  type AttachmentPolicy,
} from '../domain/attachments';
import { readDrafts, saveDraft, type DraftMessage } from '../platform/storage';
import { errorMessage } from '../domain/text';
import type { AppStoreServices } from './app-store-services';
import type { ComposerAttachmentFiles } from './composer-attachment-files';
import { uuid } from './store-utils';

type ComposerOwner = 'draft' | 'session';

export interface ComposerStoreHost {
  linkedDevicesMode: ReadonlySignal<boolean>;
  activeSessionId: ReadonlySignal<string>;
  activeProjectId: ReadonlySignal<string>;
  draftActive: ReadonlySignal<boolean>;
  selectedProvider: ReadonlySignal<string>;
  selectedModel: ReadonlySignal<string>;
  selectedEffort: ReadonlySignal<string>;
  selectedReasoningMode: ReadonlySignal<string>;
  selectedAgent: ReadonlySignal<string>;
  setPreference: (
    name: 'provider' | 'model' | 'effort' | 'reasoning' | 'agent',
    value: string,
    commit?: boolean,
  ) => void;
  publishDraftChange: (sessionId: string, revision: number, operationId: string) => void;
}

/** Owns composer text, draft persistence, and attachment materialization. */
export class ComposerStore {
  readonly prompt = signal('');
  readonly attachments = signal<Attachment[]>([]);
  readonly sendPending = signal(false);
  readonly attachmentPolicy = signal<AttachmentPolicy>(DEFAULT_ATTACHMENT_POLICY);
  readonly attachmentsAllowed = computed(
    () => !this.host.linkedDevicesMode.value || this.attachmentPolicy.value.linkedUploads === true,
  );
  readonly attachmentAccept = computed(() => attachmentAccept(this.attachmentPolicy.value));
  readonly selectedDraftWorktree = signal('');
  /**
   * Each project's newest new-chat draft that still holds an unsent message,
   * except the one open in the composer.
   */
  readonly unsentNewChats = signal<DraftMessage[]>([]);

  // A text-only conversation never loads attachment code or opens the blob DB.
  private attachmentFiles?: ComposerAttachmentFiles;
  private readonly attachmentGenerations = new Map<string, number>();
  private readonly uploadAborts = new Map<string, AbortController>();
  private currentDraftRev = 0;
  private newDraftID: string;
  private requestedDraftID = '';
  private runtimeDraftID = `draft_${uuid()}`;

  constructor(
    private readonly services: AppStoreServices,
    private readonly host: ComposerStoreHost,
  ) {
    const storedDraftID = services.storage.getItem(services.keys.draftSessionActive) || '';
    this.newDraftID = storedDraftID.startsWith('draft:') ? storedDraftID : `draft:${uuid()}`;
    // The blob DB is shared by all node namespaces and unresolved intents.
    // A draft-only mark/sweep cannot prove ownership; retain blobs conservatively.
  }

  ownerKey(): string {
    return this.host.draftActive.peek() ? this.storageId() : this.host.activeSessionId.peek();
  }

  storageId(): string {
    return this.host.activeSessionId.peek() || this.newDraftID;
  }

  runtimeDraftId(): string {
    return this.runtimeDraftID;
  }

  /** Makes the next `beginNewDraft` open this new-chat draft. */
  requestNewChatDraft(id: string): void {
    this.requestedDraftID = id;
  }

  beginNewDraft(fromSession: boolean, selectedProject: string): void {
    const requested = this.requestedDraftID;
    this.requestedDraftID = '';
    if (fromSession || (requested && requested !== this.newDraftID)) {
      this.newDraftID = `draft:${uuid()}`;
      this.runtimeDraftID = `draft_${uuid()}`;
      this.currentDraftRev = 0;
    }
    if (requested) this.newDraftID = requested;
    // Opening a conversation clears the active-draft pointer, so returning to
    // a new chat resumes this project's unsent draft instead of orphaning it.
    else if (!this.services.storage.getItem(this.services.keys.draftSessionActive)) {
      const legacyID = `draft:${selectedProject || 'none'}`;
      const resumable =
        this.readUnsentNewChats().find((draft) => (draft.projectId || '') === selectedProject)
          ?.sessionId ||
        (readDrafts(this.services.storage, this.services.keys.draftMessages).some(
          (draft) => draft.sessionId === legacyID,
        )
          ? legacyID
          : '');
      if (resumable) this.newDraftID = resumable;
    }
    this.services.storage.setItem(this.services.keys.draftSessionActive, this.newDraftID);
  }

  /**
   * Discards an unsent new-chat draft and returns it so the caller can offer
   * undo. Attachment blobs are kept, matching the conservative blob retention.
   */
  discardNewChatDraft(id: string): DraftMessage | null {
    if (this.host.draftActive.peek() && id === this.storageId()) return null;
    const draft = this.readUnsentNewChats().find((entry) => entry.sessionId === id);
    if (!draft) return null;
    try {
      saveDraft(this.services.storage, this.services.keys.draftMessages, {
        sessionId: id,
        content: '',
        updated: Date.now(),
        rev: draft.rev,
      });
    } catch (error) {
      this.services.toast(error, 'error');
      return null;
    }
    this.refreshUnsentNewChats();
    // Undo is based on the deletion revision, not an unconditional overwrite:
    // another tab may still have this draft open and save a newer edit.
    return { ...draft, rev: (draft.rev || 0) + 1 };
  }

  restoreNewChatDraft(draft: DraftMessage): void {
    try {
      saveDraft(this.services.storage, this.services.keys.draftMessages, draft);
    } catch (error) {
      this.services.toast(error, 'error');
    }
    this.refreshUnsentNewChats();
  }

  refreshUnsentNewChats(): void {
    const open = this.host.draftActive.peek() ? this.storageId() : '';
    const seen = new Set<string>();
    const next = this.readUnsentNewChats().filter((draft) => {
      const project = draft.projectId || '';
      if (seen.has(project)) return false;
      seen.add(project);
      return draft.sessionId !== open;
    });
    const identity = (drafts: DraftMessage[]) =>
      JSON.stringify(drafts.map((draft) => [draft.sessionId, draft.content, draft.updated]));
    if (identity(next) !== identity(this.unsentNewChats.peek())) this.unsentNewChats.value = next;
  }

  /** Every new-chat draft holding an unsent message, newest first. */
  private readUnsentNewChats(): DraftMessage[] {
    return readDrafts(this.services.storage, this.services.keys.draftMessages)
      .filter(
        (draft) =>
          draft.sessionId.startsWith('draft:') &&
          Boolean(draft.content.trim() || draft.attachments?.length),
      )
      .sort((a, b) => (b.updated || 0) - (a.updated || 0));
  }

  persist(): void {
    const id = this.storageId();
    try {
      const drafts = saveDraft(this.services.storage, this.services.keys.draftMessages, {
        sessionId: id,
        content: this.prompt.peek(),
        projectId: this.host.activeProjectId.peek(),
        updated: Date.now(),
        rev: this.currentDraftRev,
        provider: this.host.selectedProvider.peek(),
        model: this.host.selectedModel.peek(),
        effort: this.host.selectedEffort.peek(),
        reasoningMode: this.host.selectedReasoningMode.peek(),
        agent: this.host.selectedAgent.peek(),
        ...(this.host.draftActive.peek() ? { worktreeDir: this.selectedDraftWorktree.peek() } : {}),
        attachments: this.attachments
          .peek()
          .map(
            ({ file: _file, dataURL: _dataURL, previewURL: _previewURL, ...attachment }) =>
              attachment,
          ),
      });
      this.currentDraftRev = drafts.find((draft) => draft.sessionId === id)?.rev || 0;
      if (!this.services.isDisposed)
        this.host.publishDraftChange(
          id,
          this.currentDraftRev,
          `draft:${id}:${this.currentDraftRev}`,
        );
    } catch (error) {
      if (!this.services.isDisposed) this.services.toast(error, 'error');
    }
  }

  reconcileStorage(id: string): void {
    this.refreshUnsentNewChats();
    const incoming = readDrafts(this.services.storage, this.services.keys.draftMessages).find(
      (entry) => entry.sessionId === id,
    );
    if (
      incoming &&
      (incoming.rev || 0) > this.currentDraftRev &&
      Boolean(this.prompt.peek().trim()) &&
      incoming.content !== this.prompt.peek()
    ) {
      this.services.toast(
        'This draft changed in another tab. Reload the conversation to choose that version.',
        'error',
      );
      return;
    }
    this.restore(id, this.host.draftActive.peek() ? 'draft' : 'session');
  }

  restore(id: string, owner: ComposerOwner): void {
    this.releaseResources(this.attachments.peek());
    const draft = readDrafts(this.services.storage, this.services.keys.draftMessages).find(
      (entry) => entry.sessionId === id,
    );
    this.currentDraftRev = draft?.rev || 0;
    batch(() => {
      this.prompt.value = draft?.content || '';
      this.attachments.value = (draft?.attachments || []).map((attachment, index) => {
        const validation = validateAttachmentFile(
          { name: attachment.name, type: attachment.type, size: Number(attachment.size) || 0 },
          index,
          this.attachmentPolicy.peek(),
        );
        return {
          ...attachment,
          status: validation
            ? ('error' as const)
            : attachment.blobRef
              ? ('preparing' as const)
              : attachment.status || ('error' as const),
          error: validation?.message || attachment.error,
        };
      });
      // This signal belongs only to a new-conversation draft. Existing
      // conversations get their checkout exclusively from Session.worktreeDir.
      this.selectedDraftWorktree.value = owner === 'draft' ? draft?.worktreeDir || '' : '';
    });
    for (const attachment of this.attachments.peek())
      if (attachment.id && attachment.blobRef && attachment.status !== 'error')
        void this.restoreAttachmentBlob(id, attachment.id, attachment.blobRef);
    this.refreshUnsentNewChats();
    if (!draft) return;
    if (draft.provider) this.host.setPreference('provider', draft.provider, false);
    if (draft.model) this.host.setPreference('model', draft.model, false);
    if (draft.effort) this.host.setPreference('effort', draft.effort, false);
    if (draft.reasoningMode) this.host.setPreference('reasoning', draft.reasoningMode, false);
    if (draft.agent) this.host.setPreference('agent', draft.agent, false);
  }

  syncRuntimeFromSession(session: Session): void {
    if (session.activeProvider) this.host.setPreference('provider', session.activeProvider, false);
    if (session.activeModel) this.host.setPreference('model', session.activeModel, false);
    // A confirmed effort applies at once, including the server default, so a
    // revisited conversation never shows the previous one's effort.
    const effort = session.confirmedEffort ?? (session.activeEffort || undefined);
    if (effort !== undefined && !this.draftPinsEffort(session.id))
      this.host.setPreference('effort', effort, false);
    if (session.activeReasoningMode)
      this.host.setPreference('reasoning', session.activeReasoningMode, false);
  }

  /**
   * Adopts the confirmed effort of a freshly hydrated session, so the composer
   * stops showing whichever effort the previously viewed session left in the
   * shared preference. An unsent draft that pinned its own effort, or a
   * selection the user changed after `sampledEffort` was read, takes precedence.
   */
  syncPersistedEffort(session: Session, sampledEffort: string): void {
    if (session.confirmedEffort === undefined) return;
    if (this.host.activeSessionId.peek() !== session.id) return;
    if (this.host.selectedEffort.peek() !== sampledEffort) return;
    if (this.draftPinsEffort(session.id)) return;
    this.host.setPreference('effort', session.confirmedEffort, false);
  }

  // Leaving any project conversation persists a draft stamped with the shared
  // effort, so only a draft holding an unsent message records a deliberate one.
  private draftPinsEffort(sessionId: string): boolean {
    const draft = readDrafts(this.services.storage, this.services.keys.draftMessages).find(
      (entry) => entry.sessionId === sessionId,
    );
    return Boolean(draft?.effort && (draft.content.trim() || draft.attachments?.length));
  }

  /** Last revision this composer persisted or restored, sampled before sending. */
  draftRevision(): number {
    return this.currentDraftRev;
  }

  clearSubmitted(
    sessionId: string,
    inputText: string,
    attachments: Attachment[],
    draftSessionId = sessionId,
    submittedDraftRev?: number,
    releaseSubmitted = false,
  ): void {
    const value = inputText.trim();
    const submittedIDs = new Set(
      attachments.map((attachment) => attachment.id).filter((id): id is string => Boolean(id)),
    );
    if (this.host.activeSessionId.peek() === sessionId)
      batch(() => {
        if (this.prompt.peek().trim() === value) this.prompt.value = '';
        const submitted = new Set(attachments);
        // On late steering receipts, release only the live previews for these
        // exact ids. A newer caption or additional files belong to the draft.
        const sent = (file: Attachment) =>
          submitted.has(file) || Boolean(file.id && submittedIDs.has(file.id));
        const current = this.attachments.peek();
        if (releaseSubmitted) this.releaseResources(current.filter(sent));
        this.attachments.value = current.filter((file) => !sent(file));
      });
    try {
      const draft = readDrafts(this.services.storage, this.services.keys.draftMessages).find(
        (candidate) => candidate.sessionId === draftSessionId,
      );
      if (draft) {
        const drafts = saveDraft(this.services.storage, this.services.keys.draftMessages, {
          ...draft,
          // Upload completion can save a partial caption. The revision sampled
          // before sending identifies that stale text without erasing later edits.
          content:
            draft.content.trim() === value ||
            (submittedDraftRev !== undefined && (draft.rev || 0) === submittedDraftRev)
              ? ''
              : draft.content,
          // Clear submitted IDs independently of text, preserving newer edits.
          attachments: (draft.attachments || []).filter(
            (attachment) => !attachment.id || !submittedIDs.has(attachment.id),
          ),
          updated: Date.now(),
        });
        // Cleaning submitted attachment IDs must not adopt another tab's edit.
        if (this.storageId() === draftSessionId && (draft.rev || 0) === this.currentDraftRev)
          this.currentDraftRev =
            drafts.find((entry) => entry.sessionId === draftSessionId)?.rev || 0;
      }
    } catch {
      this.services.bumpDiagnostic('storageFailures');
    }
    this.refreshUnsentNewChats();
  }

  applyAttachmentPolicy(policy: AttachmentPolicy): void {
    this.attachmentPolicy.value = policy;
    if (policy.uploadRefs)
      this.attachments.value = this.attachments.peek().map((attachment) =>
        attachment.status === 'ready' &&
        (!attachment.uploadId || attachment.uploadScope !== this.uploadScope())
          ? {
              ...attachment,
              status: 'error',
              error: 'Retry to upload this saved attachment to this node.',
            }
          : attachment,
      );
  }

  private async loadAttachmentFiles(): Promise<ComposerAttachmentFiles> {
    if (this.attachmentFiles) return this.attachmentFiles;
    const [{ ComposerAttachmentFiles }, blobs] = await Promise.all([
      import('./composer-attachment-files'),
      import('../platform/draft-blobs'),
    ]);
    if (this.services.isDisposed) throw new DOMException('Composer closed', 'AbortError');
    return (this.attachmentFiles ??= new ComposerAttachmentFiles(
      blobs,
      this,
      this.host.linkedDevicesMode,
      this.services.endpoints,
      () => this.uploadScope(),
      (id, patch) => this.updateAttachment(id, patch),
    ));
  }

  async attachmentInput(attachment: Attachment): Promise<Record<string, unknown>> {
    if (!this.attachmentsAllowed.peek())
      throw new Error('This linked device does not support uploads.');
    if (attachment.status && attachment.status !== 'ready')
      throw new Error(attachment.error || `${attachment.name} is not ready to send.`);
    if (this.attachmentPolicy.peek().uploadRefs) {
      if (!attachment.uploadId || attachment.uploadScope !== this.uploadScope())
        throw new Error(`${attachment.name} must finish uploading to this node before sending.`);
      return { type: 'input_upload', upload_id: attachment.uploadId };
    }
    // Already-materialized inputs do not need the file module or blob storage.
    let data = attachment.dataURL;
    if (!data && attachment.blobRef)
      data = await (await this.loadAttachmentFiles()).readDataURL(attachment.blobRef);
    data ||= attachment.url;
    if (!data) throw new Error(`Could not materialize ${attachment.name}`);
    if (isNativeImageType(attachment.type))
      return {
        type: 'input_image',
        image_url: data,
        filename: attachment.name,
        ...(attachment.width && attachment.height
          ? { width: attachment.width, height: attachment.height }
          : {}),
      };
    return { type: 'input_file', file_data: data, filename: attachment.name };
  }

  attachmentInputs(attachments: Attachment[]): Promise<Record<string, unknown>[]> {
    return Promise.all(
      attachments.flatMap((attachment) => {
        const part = this.attachmentInput(attachment);
        const text = attachment.frameCaption;
        return text ? [{ type: 'input_text', text }, part] : [part];
      }),
    );
  }

  addAttachments(files: FileList | File[], frameCaption?: string): number {
    if (!this.attachmentsAllowed.peek()) return 0;
    const existing = this.attachments.peek().length;
    let count = existing;
    for (const file of Array.from(files)) {
      const validation = validateAttachmentFile(file, count, this.attachmentPolicy.peek());
      if (validation) {
        this.services.toast(validation.message, 'error');
        continue;
      }
      count += 1;
      const attachment: Attachment = {
        id: uuid(),
        name: file.name,
        type: file.type || 'application/octet-stream',
        size: file.size,
        file,
        status: 'preparing',
        progress: 0,
        draftId: this.storageId(),
        ...(this.attachmentPolicy.peek().uploadRefs ? { uploadScope: this.uploadScope() } : {}),
      };
      if (frameCaption) attachment.frameCaption = frameCaption;
      this.attachments.value = [...this.attachments.peek(), attachment];
      void this.prepareAttachment(attachment);
    }
    return count - existing;
  }

  private uploadScope(): string {
    return `${location.origin}|${this.services.config.prefix}|${this.services.config.hub?.nodeId || ''}`;
  }

  private attachmentOwner(id: string, draftId: string) {
    const generation = (this.attachmentGenerations.get(id) || 0) + 1;
    this.attachmentGenerations.set(id, generation);
    return () =>
      !this.services.isDisposed &&
      this.storageId() === draftId &&
      this.attachmentGenerations.get(id) === generation
        ? this.attachments.peek().find((entry) => entry.id === id)
        : undefined;
  }

  private async prepareAttachment(attachment: Attachment): Promise<void> {
    const { id } = attachment;
    if (!id) return;
    // Only this selection or explicit retry authorizes uploading these bytes.
    const refs = !!this.attachmentPolicy.peek().uploadRefs;
    const draftId = attachment.draftId || this.storageId();
    const owner = this.attachmentOwner(id, draftId);
    this.uploadAborts.get(id)?.abort();
    const controller = new AbortController();
    this.uploadAborts.set(id, controller);
    const current = () => (controller.signal.aborted ? undefined : owner());
    if (attachment.previewURL?.startsWith('blob:')) URL.revokeObjectURL(attachment.previewURL);
    this.updateAttachment(id, { previewURL: undefined });
    try {
      const files = await this.loadAttachmentFiles();
      if (!current()) return;
      const source = attachment.file || (await files.savedSource(attachment, draftId));
      if (!current()) return;
      await files.prepare({
        attachment,
        id,
        draftId,
        source,
        refs,
        signal: controller.signal,
        current,
      });
    } catch (error) {
      if (!current()) return;
      this.setAttachmentError(id, error);
      this.services.toast(error, 'error');
      this.persist();
    } finally {
      if (this.uploadAborts.get(id) === controller) this.uploadAborts.delete(id);
    }
  }

  private setAttachmentError(id: string, error: unknown): void {
    this.updateAttachment(id, { status: 'error', error: errorMessage(error), progress: 0 });
  }

  private updateAttachment(id: string, patch: Partial<Attachment>): void {
    this.attachments.value = this.attachments
      .peek()
      .map((entry) => (entry.id === id ? { ...entry, ...patch } : entry));
  }

  private async restoreAttachmentBlob(draftId: string, id: string, blobRef: string): Promise<void> {
    const current = this.attachmentOwner(id, draftId);
    try {
      const files = await this.loadAttachmentFiles();
      if (current()) await files.restore(draftId, id, blobRef, current);
    } catch (error) {
      if (!current()) return;
      this.setAttachmentError(id, error);
      this.services.toast(error, 'error');
    }
  }

  retryAttachment(id: string | undefined): void {
    if (!this.attachmentsAllowed.peek()) return;
    const attachments = this.attachments.peek();
    const attachment = attachments.find((entry) => entry.id === id);
    if (!attachment?.id || (!attachment.file && !attachment.blobRef)) return;
    const validation = validateAttachmentFile(
      {
        name: attachment.name,
        type: attachment.type,
        size: attachment.size || attachment.file?.size || 0,
      },
      attachments.length - 1,
      this.attachmentPolicy.peek(),
    );
    if (validation) {
      this.setAttachmentError(attachment.id, validation.message);
      this.services.toast(validation.message, 'error');
      return;
    }
    this.updateAttachment(attachment.id, { status: 'preparing', error: '', progress: 0 });
    void this.prepareAttachment(attachment);
  }

  private releaseAttachment(id?: string, previewURL?: string): void {
    if (id) {
      this.uploadAborts.get(id)?.abort();
      this.attachmentGenerations.set(id, (this.attachmentGenerations.get(id) || 0) + 1);
    }
    if (previewURL?.startsWith('blob:')) URL.revokeObjectURL(previewURL);
  }

  attachmentsReady(attachments: Attachment[]): boolean {
    const blocked = attachments.find((item) => item.status && item.status !== 'ready');
    if (!blocked) return true;
    this.services.toast(blocked.error || `${blocked.name} is still being prepared.`, 'error');
    return false;
  }

  releaseResources(attachments: Attachment[]): void {
    for (const { id, previewURL } of attachments) this.releaseAttachment(id, previewURL);
  }

  removeAttachment(id: string | undefined): void {
    const attachment = this.attachments.value.find((entry) => entry.id === id);
    this.releaseAttachment(id, attachment?.previewURL);
    this.attachments.value = this.attachments.value.filter((entry) => entry.id !== id);
    this.persist();
  }

  dispose(): void {
    this.releaseResources(this.attachments.peek());
    this.attachmentFiles?.close();
  }
}
