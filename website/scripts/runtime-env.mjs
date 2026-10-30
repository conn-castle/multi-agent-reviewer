import { writeFileSync } from "node:fs";

// Only non-secret configuration may enter the deployment bundle. Clerk's
// secret is fetched from SSM by the server using its branch's compute role.
const required = [
  "NEXT_PUBLIC_CLERK_PUBLISHABLE_KEY",
  "MAR_AWS_REGION",
  "MAR_CLERK_SECRET_PARAMETER",
  "MAR_CONTACT_RATE_LIMIT_TABLE",
  "MAR_ACCOUNT_TABLE",
  "MAR_LICENSE_DELIVERY_KEY",
  "MAR_CONTACT_FROM",
  "MAR_CONTACT_TO",
];
const optional = [
  "MAR_UPGRADE_CATALOG",
  "MAR_GITHUB_OAUTH_CLIENT_ID",
  "MAR_GITHUB_OAUTH_SECRET_PARAMETER",
  "MAR_INSTALLATION_BUCKET",
  "MAR_INSTALLATION_RELEASE_PARAMETER",
  "MAR_WEBSITE_COMING_SOON",
  "NEXT_PUBLIC_CLERK_SIGN_IN_URL",
  "NEXT_PUBLIC_CLERK_SIGN_UP_URL",
  "NEXT_PUBLIC_CLERK_SIGN_IN_FALLBACK_REDIRECT_URL",
  "NEXT_PUBLIC_CLERK_SIGN_UP_FALLBACK_REDIRECT_URL",
];
if (
  process.env.MAR_WEBSITE_COMING_SOON !== undefined &&
  !["true", "false"].includes(process.env.MAR_WEBSITE_COMING_SOON)
)
  throw new Error("Invalid Amplify configuration: MAR_WEBSITE_COMING_SOON");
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
writeFileSync(
  ".env.production",
  values.map(([name, value]) => `${name}=${JSON.stringify(value)}`).join("\n") +
    "\n",
  { mode: 0o600 },
);
