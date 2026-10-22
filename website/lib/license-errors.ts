// Diagnostic fields only: never include exception messages, request bodies,
// URLs, owner identifiers, cookies, credentials or provider responses.
export function licenseFailureDetails(failure: unknown) {
  const value = failure as {
    name?: unknown;
    status?: unknown;
    codes?: unknown;
    operation?: unknown;
    installationID?: unknown;
    $metadata?: { requestId?: unknown; httpStatusCode?: unknown };
  } | null;
  const safe = (input: unknown) =>
    typeof input === "string" && /^[A-Za-z0-9_.:/ -]{1,100}$/.test(input)
      ? input
      : undefined;
  return {
    error_name: safe(value?.name) ?? "UnknownError",
    installation_id:
      typeof value?.installationID === "string" &&
      /^[a-f0-9-]{36}$/i.test(value.installationID)
        ? value.installationID
        : undefined,
    dependency_operation: safe(value?.operation),
    dependency_status:
      typeof value?.status === "number"
        ? value.status
        : value?.$metadata?.httpStatusCode,
    dependency_codes: Array.isArray(value?.codes)
      ? value.codes.map(safe).filter(Boolean)
      : undefined,
    dependency_request_id: safe(value?.$metadata?.requestId),
  };
}
