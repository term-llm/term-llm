import type { ModelOption } from '../domain/runtime';
import type {
  Author,
  DiffComment,
  DiffFile,
  FilesystemObservation,
  OutputClaimDiagnostic,
} from '../domain/types';

export type Modal =
  | ''
  | 'agents'
  | 'settings'
  | 'stats'
  | 'inspect'
  | 'rename'
  | 'ask-user'
  | 'approval'
  | 'approvals'
  | 'mcp'
  | 'goal'
  | 'widgets'
  | 'branch'
  | 'branch-context'
  | 'project'
  | 'worktrees'
  | 'skills'
  | 'commit'
  | 'share'
  | 'side'
  | 'file-preview';

export interface FilePreviewTarget {
  path: string;
  line?: number;
  endLine?: number;
  label?: string;
  sessionId?: string;
}

export interface ShareTarget {
  sessionId: string;
  anchorMessageId: number;
}

export interface Toast {
  id: string;
  message: string;
  kind: 'info' | 'success' | 'error';
  leaving?: boolean;
  /** One inline follow-up, such as Undo. Running it dismisses the toast. */
  action?: ToastAction;
}

export interface ToastAction {
  label: string;
  run: () => void;
}

export interface RuntimeOption extends ModelOption {
  [key: string]: unknown;
}

export type SideAction = 'notify' | 'start';

export interface SideReceipt {
  generation?: number;
  action: SideAction;
  status: 'queued' | 'delivered' | 'removed' | 'failed' | 'started';
  text: string;
  session_id?: string;
  steering_id?: string;
}

export interface SideQuestionState {
  sessionId: string;
  loading: boolean;
  running: boolean;
  draft: string;
  question: string;
  response: string;
  error: string;
  history: Array<{ question: string; response: string; receipt?: SideReceipt }>;
}

export interface DiffState {
  hasOlderTurns?: boolean;
  open: boolean;
  sessionId: string;
  scope: string;
  git: boolean;
  loading: boolean;
  files: DiffFile[];
  materializations: FilesystemObservation[];
  observations: FilesystemObservation[];
  claimDiagnostics: OutputClaimDiagnostic[];
  unavailableLineCountFiles: number;
  filter: string;
  comments: DiffComment[];
  historyComments: DiffComment[];
  error: string;
  maximized: boolean;
  width: number;
  selectedPath: string;
  followCurrentFile: boolean;
  worktreeDir?: string;
  worktreeTitle?: string;
  readOnly?: boolean;
}

export interface PendingSteering {
  author?: Author;
  id: string;
  sessionId: string;
  content: string;
  state: 'sending' | 'pending' | 'committed' | 'failed' | 'unconfirmed' | 'removing';
}

export interface SendOptions {
  /** A direct submission from the main composer, not a synthetic follow-up. */
  fromComposer?: boolean;
  contentParts?: Record<string, unknown>[];
  recoveredSteeringId?: string;
  /** One explicit root message only; never stored in runtime preferences. */
  persistent?: boolean;
  inputText?: string;
  displayContent?: string;
  preserveComposer?: boolean;
  diffComments?: DiffComment[];
  onTransportStarted?: () => void;
  onTransportFailed?: (error: unknown) => void;
}

export interface HubAgent {
  id: string;
  name: string;
  target: string;
  active: boolean;
  attention: boolean;
}
