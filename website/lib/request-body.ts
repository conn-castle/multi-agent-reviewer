// A missing body is empty unless the caller rejects it before reading.
// Keep transport errors separate from the two expected request limits.
export function readBoundedBody(
  request: Request,
  maximum: number,
): Promise<Buffer | 413>;
export function readBoundedBody(
  request: Request,
  maximum: number,
  timeoutMs: number,
): Promise<Buffer | 408 | 413>;
export async function readBoundedBody(
  request: Request,
  maximum: number,
  timeoutMs?: number,
): Promise<Buffer | 408 | 413> {
  if (!request.body) return Buffer.alloc(0);
  const reader = request.body.getReader();
  const chunks: Uint8Array[] = [];
  let length = 0;
  let timedOut = false;
  const timer =
    timeoutMs === undefined
      ? undefined
      : setTimeout(() => {
          timedOut = true;
          // Cancellation closes the reader even if the underlying source rejects cleanup.
          void reader.cancel().catch(() => {});
        }, timeoutMs);
  try {
    while (true) {
      const { done, value } = await reader.read();
      if (timedOut) return 408;
      if (done) break;
      length += value.byteLength;
      if (length > maximum) {
        await reader.cancel();
        return 413;
      }
      chunks.push(value);
    }
    return Buffer.concat(chunks, length);
  } catch (error) {
    if (timedOut) return 408;
    throw error;
  } finally {
    clearTimeout(timer);
    reader.releaseLock();
  }
}
