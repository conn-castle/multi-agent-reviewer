import assert from "node:assert/strict";
import { test } from "node:test";
import {
  ClientResponseError,
  readJSONResponse,
} from "../lib/client-response.ts";

test("account responses never treat malformed bodies as saved data or expose parse errors", async () => {
  const recovery = "Refresh the saved account before trying again.";
  const valid = (value: { installations?: unknown }) =>
    Array.isArray(value.installations);
  for (const status of [200, 502, 504]) {
    for (const body of [
      "<!DOCTYPE html><h1>Gateway failure</h1>",
      "",
      "null",
      "[]",
      '"unexpected"',
    ]) {
      await assert.rejects(
        readJSONResponse(new Response(body, { status }), recovery, valid),
        { message: recovery },
      );
    }
  }
  for (const body of [
    {},
    { installations: null },
    { installations: "not-a-list" },
  ]) {
    await assert.rejects(
      readJSONResponse(Response.json(body), recovery, valid),
      { message: recovery },
    );
  }
  assert.deepEqual(
    await readJSONResponse(
      Response.json({ installations: [] }),
      recovery,
      valid,
    ),
    { installations: [] },
  );
  await assert.rejects(
    readJSONResponse(
      Response.json(
        { message: "Refresh this account: it changed in another tab." },
        { status: 409 },
      ),
      recovery,
      valid,
    ),
    { message: "Refresh this account: it changed in another tab." },
  );
  for (const message of [null, {}, ""]) {
    await assert.rejects(
      readJSONResponse(
        Response.json({ message }, { status: 503 }),
        recovery,
        valid,
      ),
      { message: recovery },
    );
  }
  await assert.rejects(
    readJSONResponse(
      Response.json(
        {
          error: "account_conflict",
          message: "Refresh this account.",
          request_id: "req_123",
        },
        { status: 409 },
      ),
      recovery,
      valid,
    ),
    (error: unknown) =>
      error instanceof ClientResponseError &&
      error.status === 409 &&
      error.code === "account_conflict" &&
      error.requestId === "req_123",
  );
  await assert.rejects(
    readJSONResponse(
      Response.json(
        {
          code: "legacy_error",
          message: "Legacy error body.",
          requestId: "req_legacy",
        },
        { status: 400 },
      ),
      recovery,
      valid,
    ),
    (error: unknown) =>
      error instanceof ClientResponseError &&
      error.status === 400 &&
      error.code === "legacy_error" &&
      error.requestId === "req_legacy",
  );
  await assert.rejects(
    readJSONResponse(
      Response.json(
        {
          error: "",
          code: "legacy_code",
          message: "Fallback to non-empty legacy fields.",
          request_id: "",
          requestId: "req_123",
        },
        { status: 400 },
      ),
      recovery,
      valid,
    ),
    (error: unknown) =>
      error instanceof ClientResponseError &&
      error.status === 400 &&
      error.code === "legacy_code" &&
      error.requestId === "req_123",
  );
});
