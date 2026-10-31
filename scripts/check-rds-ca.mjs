// Verify the mutable RDS bundle outside BuildKit's checksum-addressed source cache.
import { createHash } from "node:crypto";
import { readFileSync, realpathSync } from "node:fs";
import { get } from "node:https";
import { resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { setTimeout as delay } from "node:timers/promises";
import { dockerfileInstructions } from "./dockerfile-instructions.mjs";

// Select exactly today's trusted-stage declaration, not arbitrary remote inputs.
export function rdsBundlePin(dockerfile) {
  let stage;
  const candidates = [];
  for (const line of dockerfileInstructions(dockerfile)) {
    if (/^FROM /i.test(line))
      stage = line.match(/ AS ([\w.-]+)$/i)?.[1].toLowerCase();
    if (
      /^ADD(?: |$)/.test(line) &&
      /global-bundle|rds-ca-bundle|truststore\.pki\.rds\.amazonaws\.com/.test(
        line,
      )
    ) {
      if (stage !== "trusted")
        throw new Error("RDS bundle must be declared in the trusted stage");
      candidates.push(line);
    }
  }
  const match =
    candidates.length === 1 &&
    candidates[0].match(
      /^ADD --checksum=sha256:([a-f0-9]{64}) --chmod=0444 (https:\/\/truststore\.pki\.rds\.amazonaws\.com\/global\/global-bundle\.pem) \/etc\/ssl\/certs\/rds-ca-bundle\.pem$/,
    );
  if (!match)
    throw new Error(
      "Expected exactly one checksum-pinned official RDS global bundle ADD at its declared destination",
    );
  return { sha256: match[1], url: match[2] };
}

// Request/time bounds are internal test seams. The CLI has no checker-specific
// URL/CA/environment override; it uses normal Node HTTPS/trust configuration.
// The declared SHA256 must still match.
export async function verifyRdsBundle(
  pin,
  {
    request = get,
    timeoutMs = 10000,
    maxBytes = 1024 * 1024,
    backoffMs = 200,
  } = {},
) {
  for (let attempt = 1; attempt <= 3; attempt++) {
    try {
      const result = await new Promise((resolveResult, reject) => {
        let settled = false,
          req;
        const timer = setTimeout(() => {
          finish(
            Object.assign(new Error("RDS bundle GET timed out"), {
              transient: true,
            }),
          );
          req?.destroy();
        }, timeoutMs);
        function finish(error, value) {
          if (settled) return;
          settled = true;
          clearTimeout(timer);
          if (error) reject(error);
          else resolveResult(value);
        }
        try {
          req = request(
            pin.url,
            {
              agent: false,
              headers: {
                "Accept-Encoding": "identity",
                "Cache-Control": "no-cache",
              },
            },
            (response) => {
              const status = response.statusCode;
              if (status !== 200) {
                finish(
                  Object.assign(
                    new Error("RDS bundle GET returned HTTP " + status),
                    {
                      transient:
                        status === 408 ||
                        status === 429 ||
                        (status >= 500 && status <= 599),
                    },
                  ),
                );
                response.destroy();
                return;
              }
              if (
                (response.headers["content-encoding"] !== undefined &&
                  response.headers["content-encoding"].toLowerCase() !==
                    "identity") ||
                Number(response.headers["content-length"] ?? 0) > maxBytes
              ) {
                finish(
                  new Error(
                    "RDS bundle response encoding or size exceeds contract",
                  ),
                );
                response.destroy();
                return;
              }
              let bytes = 0;
              const hash = createHash("sha256");
              response.on("data", (chunk) => {
                bytes += chunk.length;
                if (bytes > maxBytes) {
                  finish(new Error("RDS bundle exceeds byte limit"));
                  response.destroy();
                  return;
                }
                hash.update(chunk);
              });
              response.on("error", (error) =>
                finish(Object.assign(error, { transient: true })),
              );
              response.on("end", () => {
                const actual = hash.digest("hex");
                if (actual !== pin.sha256)
                  finish(
                    new Error(
                      "RDS bundle SHA256 mismatch: expected " +
                        pin.sha256 +
                        ", actual " +
                        actual +
                        "; review the official bundle before updating the Dockerfile pin",
                    ),
                  );
                else
                  finish(null, {
                    url: pin.url,
                    sha256: actual,
                    bytes,
                    attempts: attempt,
                  });
              });
            },
          );
          req.on("error", (error) =>
            finish(Object.assign(error, { transient: true })),
          );
        } catch (error) {
          finish(error);
        }
      });
      return result;
    } catch (error) {
      if (!error.transient || attempt === 3) throw error;
      await delay(backoffMs * attempt);
    }
  }
}

if (
  process.argv[1] &&
  realpathSync(fileURLToPath(import.meta.url)) === realpathSync(process.argv[1])
) {
  try {
    const pin = rdsBundlePin(
      readFileSync(
        resolve(import.meta.dirname, "../docker/Dockerfile"),
        "utf8",
      ),
    );
    console.log(JSON.stringify(await verifyRdsBundle(pin)));
  } catch (error) {
    console.error(
      error.message ||
        error.errors
          ?.map((item) => item.message || item.cause?.message || String(item))
          .filter(Boolean)
          .join("; ") ||
        error.cause?.message ||
        String(error),
    );
    process.exitCode = 1;
  }
}
