import { writeFileSync } from "node:fs";
import { artifactHost, bucketName } from "../lib/release-catalog-document.ts";

// Only non-secret configuration may enter the deployment bundle. Clerk's
// secret is fetched from SSM by the server using its branch's compute role.
const required = [
  "NEXT_PUBLIC_CLERK_PUBLISHABLE_KEY",
  "MAR_AWS_ACCOUNT_ID",
  "MAR_AWS_REGION",
  "MAR_CLERK_SECRET_PARAMETER",
  "MAR_CONTACT_RATE_LIMIT_TABLE",
  "MAR_ACCOUNT_TABLE",
  // Without these every release and installation request fails, so stop the build.
  "MAR_RELEASE_CATALOG_BUCKET",
  "MAR_ARTIFACT_HOST",
  "MAR_STARTER_BUCKET",
  "MAR_LICENSE_DELIVERY_KEY",
  "MAR_CONTACT_FROM",
  "MAR_CONTACT_TO",
  "MAR_STRIPE_PRICE_ID",
  "MAR_STRIPE_SECRET_PARAMETER",
  "MAR_STRIPE_WEBHOOK_SECRET_PARAMETER",
];
const flags = [
  "MAR_WEBSITE_COMING_SOON",
  "NEXT_PUBLIC_MAR_ANALYTICS_ENABLED",
  "MAR_ANALYTICS_ENABLED",
];
const optional = [
  "MAR_GITHUB_OAUTH_CLIENT_ID",
  "MAR_GITHUB_OAUTH_SECRET_PARAMETER",
  "MAR_ARTIFACT_BUCKET",
  "MAR_INSTALLATION_BUCKET",
  "MAR_STRIPE_PORTAL_CONFIGURATION_ID",
  ...flags,
  "NEXT_PUBLIC_CLERK_SIGN_IN_URL",
  "NEXT_PUBLIC_CLERK_SIGN_UP_URL",
  "NEXT_PUBLIC_CLERK_SIGN_IN_FALLBACK_REDIRECT_URL",
  "NEXT_PUBLIC_CLERK_SIGN_UP_FALLBACK_REDIRECT_URL",
];
for (const name of flags) {
  const value = process.env[name];
  if (value !== undefined && !["true", "false"].includes(value))
    throw new Error(`Invalid Amplify configuration: ${name}`);
}
if (
  process.env.MAR_STRIPE_PRICE_ID !== undefined &&
  process.env.MAR_STRIPE_PRICE_ID !== "" &&
  !/^price_[A-Za-z0-9]+$/.test(process.env.MAR_STRIPE_PRICE_ID)
)
  throw new Error("Invalid Amplify configuration: MAR_STRIPE_PRICE_ID");
if (
  process.env.MAR_STRIPE_SECRET_PARAMETER !== undefined &&
  process.env.MAR_STRIPE_SECRET_PARAMETER !== "" &&
  !/^\/[A-Za-z0-9_./-]+$/.test(process.env.MAR_STRIPE_SECRET_PARAMETER)
)
  throw new Error("Invalid Amplify configuration: MAR_STRIPE_SECRET_PARAMETER");
if (
  process.env.MAR_STRIPE_WEBHOOK_SECRET_PARAMETER !== undefined &&
  process.env.MAR_STRIPE_WEBHOOK_SECRET_PARAMETER !== "" &&
  !/^\/[A-Za-z0-9_./-]+$/.test(process.env.MAR_STRIPE_WEBHOOK_SECRET_PARAMETER)
)
  throw new Error(
    "Invalid Amplify configuration: MAR_STRIPE_WEBHOOK_SECRET_PARAMETER",
  );
if (
  process.env.MAR_STRIPE_PORTAL_CONFIGURATION_ID !== undefined &&
  process.env.MAR_STRIPE_PORTAL_CONFIGURATION_ID !== "" &&
  !/^bpc_[A-Za-z0-9]+$/.test(process.env.MAR_STRIPE_PORTAL_CONFIGURATION_ID)
)
  throw new Error(
    "Invalid Amplify configuration: MAR_STRIPE_PORTAL_CONFIGURATION_ID",
  );
for (const [name, pattern] of [
  ["MAR_ARTIFACT_BUCKET", bucketName],
  ["MAR_RELEASE_CATALOG_BUCKET", bucketName],
  ["MAR_STARTER_BUCKET", bucketName],
  ["MAR_ARTIFACT_HOST", artifactHost],
])
  if (process.env[name] && !pattern.test(process.env[name]))
    throw new Error(`Invalid Amplify configuration: ${name}`);
const values = required.map((name) => {
  const value = process.env[name];
  if (!value || /[\r\n\0]/.test(value))
    throw new Error(`Missing or invalid Amplify configuration: ${name}`);
  return [name, value];
});
for (const name of optional) {
  const value = process.env[name];
  if (value) {
    if (/[\r\n\0]/.test(value))
      throw new Error(`Invalid Amplify configuration: ${name}`);
    values.push([name, value]);
  }
}

function serialize(name, value) {
  // A trailing backslash can escape the closing quote and consume later lines.
  if (value.endsWith("\\"))
    throw new Error(
      `Invalid Amplify configuration: ${name} must not end in a backslash for safe Next.js dotenv quoting`,
    );
  // dotenv preserves escaped quotes; only double quotes expand \n and \r.
  // Next's dotenv-expand also requires escaping every literal dollar sign.
  const literal = value.replaceAll("$", "\\$");
  const quote = ["'", "`", '"'].find(
    (quote) =>
      !value.includes(quote) && (quote !== '"' || !/\\[nr]/.test(value)),
  );
  if (quote) return `${name}=${quote}${literal}${quote}`;
  throw new Error(
    `Invalid Amplify configuration: ${name} cannot be safely represented in Next.js dotenv; leave a quote delimiter unused (double quotes also require no literal \\n or \\r)`,
  );
}

writeFileSync(
  ".env.production",
  values.map(([name, value]) => serialize(name, value)).join("\n") + "\n",
  { mode: 0o600 },
);
