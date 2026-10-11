import assert from "node:assert/strict";
import { test } from "node:test";
import { readJSONResponse } from "../lib/client-response.ts";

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
});
