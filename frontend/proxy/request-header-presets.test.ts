import { describe, expect, it } from 'vitest';
import { addRequestHeaderPreset, requestHeaderPresets } from './request-header-presets';

const cloudflare = requestHeaderPresets[0].rules;
const tailscale = requestHeaderPresets[1].rules;
const google = requestHeaderPresets[3].rules;

describe('request header presets', () => {
  it('lists the four shortcuts in order with the verified Cloudflare Tunnel rules', () => {
    expect(requestHeaderPresets.map(({ name, rules }) => ({ name, rules }))).toEqual([
      {
        name: 'Cloudflare Tunnel',
        rules: ['CF-*', 'X-CF-*', 'True-Client-IP'],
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
    ]);
    const covered = ['cf-aig-metadata', 'CF-EW-Via', 'x-cf-example'];
    expect(addRequestHeaderPreset(cloudflare.join('\n'), covered).added).toBe(0);
    expect(addRequestHeaderPreset(cloudflare.join('\n'), ['CDN-Loop']).added).toBe(1);
  });

  it('adds to existing text by coverage, retaining narrower rules, whitespace and spelling', () => {
    const draft = ' X-Manual-Trace\t\n\n  true-client-ip \nCF-Access-*\n cf-ray\n';
    const first = addRequestHeaderPreset(draft, cloudflare);
    expect(first).toEqual({
      draft: `${draft}CF-*\nX-CF-*`,
      added: 2,
      overBy: 0,
    });
    const second = addRequestHeaderPreset(first.draft, tailscale);
    expect(second.draft).toBe(`${first.draft}\n${tailscale.join('\n')}`);
    expect(addRequestHeaderPreset(second.draft, cloudflare)).toEqual({
      draft: second.draft,
      added: 0,
      overBy: 0,
    });
  });

  it.each(['*', 'CF**', 'CF- *', 'C*', 'CF-*\u00a0'])(
    'does not treat %s as a valid covering prefix',
    (invalid) => {
      expect(addRequestHeaderPreset(invalid, cloudflare).draft).toBe(
        `${invalid}\n${cloudflare.join('\n')}`,
      );
    },
  );

  it('counts only nonblank entries towards the cap and never adds a partial preset', () => {
    const draft = Array.from({ length: 30 }, (_, i) => `X-Manual-${i}`).join('\n \t\n');
    expect(addRequestHeaderPreset(draft, google)).toEqual({ draft, added: 0, overBy: 1 });
    const almostCovered = `${draft}\nX-GOOG-AUTHENTICATED-*\n`;
    expect(addRequestHeaderPreset(almostCovered, google)).toEqual({
      draft: `${almostCovered}X-Goog-IAP-JWT-Assertion`,
      added: 1,
      overBy: 0,
    });
  });
});
