// Browser side of the private AWS setup handoff. internal/browserinstall/handoff.go
// seals the verified dashboard URL with the identical construction:
//   key = HKDF-SHA256(secret=setup token (ASCII), salt=empty, info=PURPOSE, 32 bytes)
//   aad = PURPOSE + "\0" + installation + "\0" + release
//   envelope = "v1." + base64url(12-byte nonce || AES-256-GCM ciphertext+tag)
// MAR relays the envelope but never holds the setup token that derives the key.
import { parseAWSSSO } from "./aws-sso.ts";

const PURPOSE = "mar-setup-handoff-v1";
const STORAGE = "mar-install-launch:";
const APPROVAL_LIFETIME = 8 * 3600_000;

// Per-tab launch state in sessionStorage only. The setup token goes to AWS in
// the approval URL but never to the MAR backend.
export type Launch = {
  release: string;
  region: string;
  token: string;
  step: 3;
  accountId: string;
  admin: string;
  mode: "console" | "sso";
  portalUrl?: string;
  // The exact AWS approval this tab opened, reusable until its 8-hour
  // download authorization ends; never stored by MAR.
  approval?: string;
  approvedAt?: number;
  blocked?: boolean;
};
export type SetupTicket = { url: string; expires: number };

export function saveLaunch(installation: string, launch: Launch) {
  sessionStorage.setItem(STORAGE + installation, JSON.stringify(launch));
}

export function readLaunch(installation: string): Launch | null {
  try {
    if (typeof sessionStorage === "undefined") return null;
    const value = JSON.parse(
      sessionStorage.getItem(STORAGE + installation) ?? "null",
    );
    if (
      !value ||
      typeof value !== "object" ||
      Array.isArray(value) ||
      typeof value.release !== "string" ||
      !/^[a-f0-9]{64}$/.test(value.release) ||
      typeof value.region !== "string" ||
      !/^[a-z]{2}-[a-z]+-\d+$/.test(value.region) ||
      typeof value.token !== "string" ||
      !/^[A-Za-z0-9_-]{43}$/.test(value.token) ||
      value.step !== 3 ||
      typeof value.accountId !== "string" ||
      !/^\d{12}$/.test(value.accountId) ||
      typeof value.admin !== "string" ||
      !value.admin.trim() ||
      (value.mode !== "console" && value.mode !== "sso")
    )
      return null;
    if (value.mode === "sso" && typeof value.portalUrl === "string") {
      try {
        value.portalUrl = parseAWSSSO(value.portalUrl, value.accountId).portal;
      } catch {
        delete value.portalUrl;
      }
    } else {
      delete value.portalUrl;
    }
    return value;
  } catch {
    return null;
  }
}

function decode(value: string) {
  const text = atob(value.replace(/-/g, "+").replace(/_/g, "/"));
  return Uint8Array.from(text, (char) => char.charCodeAt(0));
}

// Returns the saved AWS approval only while its download authorization lasts and
// it still targets this installation, release, setup token, region and account.
export function savedApproval(
  installation: string,
  launch: Launch,
  now = Date.now(),
): { url: string } | { expired: true } | null {
  if (
    typeof launch.approval !== "string" ||
    !Number.isSafeInteger(launch.approvedAt)
  )
    return null;
  if (now - launch.approvedAt! >= APPROVAL_LIFETIME) return { expired: true };
  try {
    const target = new URL(launch.approval);
    if (target.username || target.password || target.port) return null;
    const parameters = new URLSearchParams(
      target.hash.slice("#/stacks/create/review?".length),
    );
    return target.origin ===
      `https://${launch.region}.console.aws.amazon.com` &&
      target.pathname === "/cloudformation/home" &&
      target.search === `?region=${launch.region}` &&
      target.hash.startsWith("#/stacks/create/review?") &&
      parameters.get("stackName") === "MultiAgentReviewerSetup" &&
      parameters.get("param_InstallationID") === installation &&
      parameters.get("param_ReleaseID") === launch.release &&
      parameters.get("param_ExpectedAWSAccount") === launch.accountId &&
      parameters.get("param_SetupToken") === launch.token
      ? { url: launch.approval }
      : null;
  } catch {
    return null;
  }
}

// Returns the private setup URL and its deadline only when every binding
// verifies; tampering, wrong key or another destination returns null. A link
// that passes every check but whose sealed deadline is at or before `now` (MAR
// time, never the device clock) is reported as expired, without its URL.
export async function openSetupHandoff(
  envelope: string,
  installation: string,
  launch: Launch,
  now: number,
): Promise<SetupTicket | { expired: true } | null> {
  try {
    if (!/^v1\.[A-Za-z0-9_-]{60,1400}$/.test(envelope)) return null;
    const sealed = decode(envelope.slice(3));
    const encoder = new TextEncoder();
    const secret = await crypto.subtle.importKey(
      "raw",
      encoder.encode(launch.token),
      "HKDF",
      false,
      ["deriveKey"],
    );
    const key = await crypto.subtle.deriveKey(
      {
        name: "HKDF",
        hash: "SHA-256",
        salt: new Uint8Array(),
        info: encoder.encode(PURPOSE),
      },
      secret,
      { name: "AES-GCM", length: 256 },
      false,
      ["decrypt"],
    );
    const plain = JSON.parse(
      new TextDecoder().decode(
        await crypto.subtle.decrypt(
          {
            name: "AES-GCM",
            iv: sealed.slice(0, 12),
            additionalData: encoder.encode(
              `${PURPOSE}\0${installation}\0${launch.release}`,
            ),
            tagLength: 128,
          },
          key,
          sealed.slice(12),
        ),
      ),
    );
    if (
      plain.installation !== installation ||
      plain.release !== launch.release ||
      !Number.isSafeInteger(plain.expires_at) ||
      plain.expires_at <= 0 ||
      typeof plain.url !== "string"
    )
      return null;
    const url = new URL(plain.url);
    const host = new RegExp(
      `^[a-z0-9]+\\.lambda-url\\.${launch.region}\\.on\\.aws$`,
    );
    if (
      url.protocol !== "https:" ||
      !host.test(url.hostname) ||
      url.username ||
      url.password ||
      url.port ||
      url.pathname !== "/" ||
      url.search ||
      url.hash
    )
      return null;
    if (plain.expires_at * 1000 <= now) return { expired: true };
    return {
      url: `${url.origin}/setup?token=${launch.token}`,
      expires: plain.expires_at * 1000,
    };
  } catch {
    return null;
  }
}
