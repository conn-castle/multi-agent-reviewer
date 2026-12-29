import { verifySetupAWSIdentity } from "./setup-aws-identity.ts";
import { AccountError } from "./account.ts";
import type { DownloadAuthorization } from "./installation-downloads.ts";
import { change } from "./license-store.ts";
import { hash, type Licensing } from "./licensing.ts";
import {
  data,
  json,
  serviceErrors,
  withErrorPolicy,
  type ErrorPolicy,
} from "./http.ts";
import { isUUIDv4 } from "./identifiers.ts";

export type SetupConnection = Pick<
  DownloadAuthorization,
  "account" | "owner" | "installation"
> & { release: string };

// The secret is generated and stored only in the customer's private AWS SSM
// storage. The launch bearer can register its hash once, never replace it.
export async function registerSetupConnection(
  service: Licensing,
  grant: DownloadAuthorization,
  proofHash: string,
  identity: unknown,
  transport: typeof fetch = fetch,
) {
  if (!/^[a-f0-9]{64}$/.test(proofHash))
    throw new AccountError(
      400,
      "connection_proof",
      "The private setup proof is invalid.",
    );
  const original = await service.store.get<
    import("./licensing.ts").Installation
  >(`installation/${grant.installation}`);
  if (!original?.data.selection)
    throw new AccountError(
      403,
      "connection_binding",
      "The original AWS installation selection is missing.",
    );
  await verifySetupAWSIdentity(
    identity,
    original.data.selection,
    `${grant.installation}:${grant.release.release_id}:${proofHash}`,
    service.deps.now(),
    transport,
  );
  await service.store.lock(
    grant.installation,
    service.deps.now,
    async (lease) => {
      const installation = await service.store.get<
        import("./licensing.ts").Installation
      >(`installation/${grant.installation}`);
      if (
        !installation ||
        installation.data.account !== grant.account ||
        installation.data.owner !== grant.owner ||
        installation.data.release?.release_id !== grant.release.release_id ||
        !installation.data.selection ||
        !["unlinked", "pending"].includes(installation.data.status) ||
        installation.data.keyId ||
        installation.data.keyHash
      )
        throw new AccountError(
          403,
          "connection_binding",
          "Initial account linking does not match this saved setup.",
        );
      const saved = await service.store.get<
        SetupConnection & { proofHash: string }
      >(`installation-link-registration/${grant.installation}`);
      if (saved) {
        if (
          saved.data.proofHash !== proofHash ||
          saved.data.account !== grant.account ||
          saved.data.owner !== grant.owner ||
          saved.data.release !== grant.release.release_id
        )
          throw new AccountError(
            409,
            "connection_proof_conflict",
            "This setup already registered a different private connection proof. Keep the existing AWS installation and contact MAR support.",
          );
        return;
      }
      const binding: SetupConnection = {
        account: grant.account,
        owner: grant.owner,
        installation: grant.installation,
        release: grant.release.release_id,
      };
      await service.store.save(
        [
          change(`installation-link-registration/${grant.installation}`, {
            ...binding,
            proofHash,
          }),
          change(`installation-link-key/${proofHash}`, binding),
        ],
        lease,
      );
    },
  );
}
// Refused connections are logged too, not only unexpected failures.
const connectionErrors: ErrorPolicy = {
  ...serviceErrors("installation_connect"),
  rejected(failure, requestId) {
    const error = failure.status >= 500;
    console[error ? "error" : "warn"](
      JSON.stringify({
        level: error ? "error" : "warn",
        event: "installation_account_connection_failed",
        request_id: requestId,
        error_code: failure.code,
        http_status: failure.status,
      }),
    );
    return { request_id: requestId };
  },
};
export async function handleSetupConnection(
  request: Request,
  load: () => Promise<Licensing>,
  transport: typeof fetch = fetch,
) {
  return withErrorPolicy(connectionErrors, async () => {
    const service = await load();
    if (request.method !== "POST" || new URL(request.url).search)
      throw new AccountError(
        400,
        "connection_request",
        "Send an installation connection request without a query.",
      );
    const authorization = request.headers.get("authorization") ?? "";
    if (!/^Bearer [A-Za-z0-9_-]{43}$/.test(authorization))
      throw new AccountError(
        401,
        "connection_credentials",
        "Private setup authorization is required.",
      );
    const binding = await service.store.get<SetupConnection>(
      `installation-link-key/${hash(authorization.slice(7))}`,
    );
    const value = await data(
      request,
      ["installation_id", "release_id", "link_id", "aws_identity"],
      16_384,
    );
    if (
      !binding ||
      value.installation_id !== binding.data.installation ||
      value.release_id !== binding.data.release ||
      !isUUIDv4(value.link_id) ||
      value.link_id !== value.link_id.toLowerCase()
    )
      throw new AccountError(
        403,
        "connection_binding",
        "Setup authorization does not match this installation and release.",
      );
    await service.store.limit(
      `setup-connect/${binding.data.installation}`,
      service.deps.now(),
      30,
      3_600_000,
    );
    const installation = await service.store.get<
      import("./licensing.ts").Installation
    >(`installation/${binding.data.installation}`);
    if (!installation?.data.selection)
      throw new AccountError(
        403,
        "connection_binding",
        "The saved installation selection is missing.",
      );
    await verifySetupAWSIdentity(
      value.aws_identity,
      installation.data.selection,
      `${binding.data.installation}:${binding.data.release}:${value.link_id}:${hash(authorization.slice(7))}`,
      service.deps.now(),
      transport,
    );
    return json(200, await service.approveSetup(value.link_id, binding.data));
  });
}
