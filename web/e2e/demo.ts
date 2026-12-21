// The demo server the end-to-end tests run against (tools/demo), and its
// made-up logins. The values match tools/demo/main.go.
import { createHmac, randomInt } from "node:crypto";

export const port = 18181;
export const imapPort = 18143;
// localhost, not 127.0.0.1: the server checks the Host header against its
// public URL, and passkeys need a host name.
export const origin = `http://localhost:${port}`;
/**
 * Another site for the redirect check in frame-links.spec.ts: the demo's
 * rendering check links to it (tools/demo, neutralized), and the spec runs a
 * server there. 127.0.0.2 is on the loopback interface on Linux, and not one
 * of the demo's hosts (127.0.0.1 is), so the link stays a link.
 */
export const redirectOrigin = "http://127.0.0.2:18182";
/**
 * The site of the demo's referrer and CSS checks (tools/demo, hintCheck,
 * referrerCheck, cssCheck and cssSVGCheck): their links and images point
 * here, and referrer.spec.ts and css-images.spec.ts run a server here that
 * records each request's headers (recorder.ts). Like redirectOrigin, not
 * one of the demo's hosts, so the links stay links.
 */
export const referrerOrigin = "http://127.0.0.2:18183";
/**
 * The listeners of hints.spec.ts, on 127.0.0.1 and [::1] (the demo's
 * hintCheck points its resource hints and frames at *.localhost names on
 * the first two): two TCP listeners for the mail, on which any connection
 * is a hint that got through, and for the test's positive controls an HTTP
 * server (prerender) and a TCP listener (preconnect).
 */
export const hintHTTPPort = 18184;
export const hintConnectPort = 18185;
export const controlHTTPPort = 18186;
export const controlConnectPort = 18187;
/**
 * The demo's second, new instance (tools/demo -setup-listen, #396): no user
 * yet and a setup token stored, so its setup link creates the first admin.
 * setup.spec.ts uses it once per run. The token is made up and works only
 * on that throwaway database; it matches demoSetupToken in tools/demo.
 */
export const setupPort = 18188;
export const setupOrigin = `http://localhost:${setupPort}`;
export const setupToken = "demo-setup-".repeat(4);

/**
 * The demo's fake sign-in with Microsoft and Google (tools/demo
 * -oauth-listen, pklnx/archivum#3): its page lists the mailboxes to sign in
 * as. On 127.0.0.1, another site than the web UI on localhost, so the
 * provider's redirect back to /oauth/callback is a cross-site navigation,
 * as with a real provider; oauth.spec.ts allows it (guards.allowFakeProvider).
 */
export const oauthPort = 18189;
export const oauthOrigin = `http://127.0.0.1:${oauthPort}`;
/**
 * The loopback listener of a native app's device sign-in (#184, part 3):
 * device-sign-in.spec.ts listens here as archivum for Mac would, and the
 * confirm page sends the browser to its /callback with the code. On
 * 127.0.0.1, another site than the web UI on localhost; the spec allows it
 * (guards.allowDeviceClient).
 */
export const deviceClientPort = 18190;
export const deviceClientOrigin = `http://127.0.0.1:${deviceClientPort}`;

/**
 * The user with the accounts that sign in with a provider (tools/demo,
 * oauth.go): outlook (Microsoft, its grant refused: "Sign-in needed", shared
 * with jo) and gmail (an app password on Google's server, can switch).
 * casey's mailbox is not an account yet.
 */
export const oauthUser = { name: "morgan", password: "morgan-password" };
export const oauthMailboxes = { outlook: "morgan@outlook.example", gmail: "morgan@gmail.example", casey: "casey@contoso.example" };

/** The demo admin. Admins need 2FA; globalSetup logs it in once. */
export const admin = { name: "demo", password: "demo-password", totpSecret: "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP" };
/** A user with 2FA for the login test only, so its time steps are its own. */
export const twoFactorUser = { name: "kim", password: "kim-password", totpSecret: "KRSXG5BAKRSXG5BAKRSXG5BAKRSXG5BA" };
/** A locked user. */
export const lockedUser = { name: "lee", password: "lee-password" };
/** A user who owns the account team (#389); the demo admin shares personal with them. */
export const shareOwner = { name: "pat", password: "pat-password" };
/** A user without accounts, for sharing (#389). */
export const shareReader = { name: "jo", password: "jo-password" };
/** A login on the demo IMAP server that is not an account yet. */
export const spareLogin = { username: "robin@example.net", password: "demo" };

/** The current RFC 6238 time step (30 seconds). */
export function timeStep(now = Date.now()): number {
  return Math.floor(now / 30000);
}

/** The six-digit TOTP code of a base32 secret for a time step. */
export function totp(secret: string, step: number): string {
  const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";
  let bits = "";
  for (const c of secret) bits += alphabet.indexOf(c).toString(2).padStart(5, "0");
  const key = Buffer.from((bits.match(/.{8}/g) ?? []).map((b) => parseInt(b, 2)));
  const msg = Buffer.alloc(8);
  msg.writeBigUInt64BE(BigInt(step));
  const mac = createHmac("sha1", key).update(msg).digest();
  const off = mac[mac.length - 1]! & 0xf;
  return String((mac.readUInt32BE(off) & 0x7fffffff) % 1000000).padStart(6, "0");
}

/**
 * A name no earlier run has used, for things a test creates. Its random part
 * comes from node:crypto: such names also become user names (#555, CodeQL).
 */
export function unique(prefix: string): string {
  return `${prefix}-${Date.now().toString(36)}${randomInt(1296).toString(36)}`;
}
