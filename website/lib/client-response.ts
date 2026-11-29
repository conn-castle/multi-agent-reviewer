export class ClientResponseError extends Error {
  readonly status: number;
  readonly code?: string;
  readonly requestId?: string;
  constructor(
    message: string,
    status: number,
    code?: string,
    requestId?: string,
  ) {
    super(message);
    this.status = status;
    this.code = code;
    this.requestId = requestId;
  }
}

export async function readJSONResponse(
  response: Response,
  recovery: string,
  valid: (value: any) => boolean,
) {
  let value;
  try {
    value = await response.json();
  } catch {
    throw new Error(recovery);
  }
  if (!value || typeof value !== "object" || Array.isArray(value))
    throw new Error(recovery);
  if (!response.ok)
    throw new ClientResponseError(
      typeof value.message === "string" && value.message.trim()
        ? value.message
        : recovery,
      response.status,
      typeof value.error === "string" && value.error.length > 0
        ? value.error
        : typeof value.code === "string" && value.code.length > 0
          ? value.code
          : undefined,
      typeof value.request_id === "string" && value.request_id.length > 0
        ? value.request_id
        : typeof value.requestId === "string" && value.requestId.length > 0
          ? value.requestId
          : undefined,
    );
  // An unreadable or incomplete success response cannot confirm a mutation.
  if (!valid(value)) throw new Error(recovery);
  return value;
}
