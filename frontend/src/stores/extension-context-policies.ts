export interface ContextPolicy {
  idleHours: number;
  retainTurns: number;
  retainTokens: number;
}

export interface ContextPolicyRequest {
  idle_hours: number;
  retain_turns: number;
  retain_tokens: number;
}

function integer(value: number, name: string, min: number, max: number): number {
  if (!Number.isInteger(value) || value < min || value > max)
    throw new TypeError(`${name} must be an integer from ${min} to ${max}`);
  return value;
}

/** Tab-local registrations, including bookmarks not yet loaded by the sidebar. */
export class ExtensionContextPolicies {
  private readonly registrations = new Map<
    string,
    { policies: Map<string, Readonly<ContextPolicyRequest>>; dispose: () => void }
  >();

  constructor(private readonly lifetime: AbortSignal) {}

  bind(extension: string, activation?: AbortSignal) {
    const policies = new Map<string, Readonly<ContextPolicyRequest>>();
    const dispose = () => {
      this.registrations.delete(extension);
      policies.clear();
      this.lifetime.removeEventListener('abort', dispose);
      activation?.removeEventListener('abort', dispose);
    };
    if (!this.lifetime.aborted && !activation?.aborted) {
      this.registrations.get(extension)?.dispose();
      this.registrations.set(extension, { policies, dispose });
      this.lifetime.addEventListener('abort', dispose);
      activation?.addEventListener('abort', dispose);
    }
    return (sessionId: string, policy: ContextPolicy | null): void => {
      if (typeof sessionId !== 'string' || !sessionId.trim())
        throw new TypeError('Expected a session id');
      if (policy !== null && (typeof policy !== 'object' || Array.isArray(policy)))
        throw new TypeError('Expected a context policy object or null');
      // Validate and capture all fields before changing a previous registration.
      const snapshot =
        policy === null
          ? null
          : Object.freeze({
              idle_hours: integer(policy.idleHours, 'idleHours', 1, 168),
              retain_turns: integer(policy.retainTurns, 'retainTurns', 0, 10),
              retain_tokens: integer(policy.retainTokens, 'retainTokens', 0, 8_000),
            });
      if (this.registrations.get(extension)?.policies !== policies) return;
      if (snapshot === null) policies.delete(sessionId);
      else policies.set(sessionId, snapshot);
    };
  }

  forSession(sessionId: string): Readonly<ContextPolicyRequest> | undefined {
    // Hosts bind in enabled order; the last enabled opt-in wins, regardless of
    // when an extension calls the setter. Removing it reveals the previous one.
    let policy: Readonly<ContextPolicyRequest> | undefined;
    for (const { policies } of this.registrations.values())
      policy = policies.get(sessionId) ?? policy;
    return policy;
  }
}
