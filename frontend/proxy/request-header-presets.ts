interface RequestHeaderPreset {
  name: string;
  rules: readonly string[];
  warning?: string;
}

export const requestHeaderPresets: readonly RequestHeaderPreset[] = [
  {
    name: 'Cloudflare Tunnel',
    rules: ['CF-*', 'X-CF-*', 'True-Client-IP'],
    warning: 'CF-* also removes Cloudflare AI Gateway headers.',
  },
  {
    name: 'Tailscale Serve',
    rules: [
      'Tailscale-User-Login',
      'Tailscale-User-Name',
      'Tailscale-User-Profile-Pic',
      'Tailscale-App-Capabilities',
    ],
  },
  {
    name: 'AWS ALB sign-in',
    rules: ['X-Amzn-Oidc-Accesstoken', 'X-Amzn-Oidc-Data', 'X-Amzn-Oidc-Identity'],
  },
  {
    name: 'Google IAP',
    rules: [
      'X-Goog-Authenticated-User-Email',
      'X-Goog-Authenticated-User-Id',
      'X-Goog-IAP-JWT-Assertion',
    ],
  },
];

const ruleLimit = 32;

export function requestHeaderEntries(draft: string): string[] {
  return draft
    .split(/\r?\n/)
    .map((line) => line.replace(/^[ \t]+|[ \t]+$/g, ''))
    .filter(Boolean);
}

// This only decides whether a preset entry can be skipped. The server validates
// the whole list on save; the editor never rewrites or rejects manual entries.
function validPrefix(rule: string): string | undefined {
  if (rule.length > 128 || !/^[!#$%&'+.^_`|~0-9a-z-]+\*$/.test(rule)) return;
  const prefix = rule.slice(0, -1);
  if (!'cdn-loop'.startsWith(prefix) && !'via'.startsWith(prefix)) return prefix;
}

export function addRequestHeaderPreset(draft: string, preset: readonly string[]) {
  const entries = requestHeaderEntries(draft);
  const existing = new Set(entries.map((rule) => rule.replace(/[A-Z]/g, (c) => c.toLowerCase())));
  const prefixes = [...existing].map(validPrefix).filter((prefix) => prefix !== undefined);
  const missing = preset.filter((rule) => {
    const name = rule.toLowerCase();
    return !existing.has(name) && !prefixes.some((prefix) => name.startsWith(prefix));
  });
  if (!missing.length) return { draft, added: 0, overBy: 0 };
  const overBy = entries.length + missing.length - ruleLimit;
  if (overBy > 0) return { draft, added: 0, overBy };
  const separator = draft && !draft.endsWith('\n') ? '\n' : '';
  return { draft: draft + separator + missing.join('\n'), added: missing.length, overBy: 0 };
}
