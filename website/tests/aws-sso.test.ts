import assert from "node:assert/strict";
import { test } from "node:test";
import { awsSSOConsoleURL, parseAWSSSO } from "../lib/aws-sso.ts";

test("SSO portal normalization accepts AWS portal formats and preserves leading account zeros", () => {
  for (const [input, portal] of [
    [
      "  https://EXAMPLE.awsapps.com/start#/?tab=accounts  ",
      "https://example.awsapps.com/start/",
    ],
    ["https://example.awsapps.com", "https://example.awsapps.com/start/"],
    [
      "https://d-1234567890.awsapps.com/start/",
      "https://d-1234567890.awsapps.com/start/",
    ],
    [
      "https://ssoins-1234567890abcdef.portal.us-east-1.app.aws/",
      "https://ssoins-1234567890abcdef.portal.us-east-1.app.aws/",
    ],
    [
      "https://ssoins-1234567890abcdef.us-east-1.portal.amazonaws.com/",
      "https://ssoins-1234567890abcdef.us-east-1.portal.amazonaws.com/",
    ],
    // AWS multi-Region user guide portal endpoint examples (non-hex IDs).
    [
      "https://ssoins-111111h2222j33pp.portal.eu-west-1.app.aws",
      "https://ssoins-111111h2222j33pp.portal.eu-west-1.app.aws/",
    ],
    [
      "https://ssoins-111111h2222j33pp.eu-west-1.portal.amazonaws.com",
      "https://ssoins-111111h2222j33pp.eu-west-1.portal.amazonaws.com/",
    ],
    // Commercial Regions MAR does not offer for installation still sign in.
    [
      "https://ssoins-1234567890abcdef.portal.ap-southeast-4.app.aws/",
      "https://ssoins-1234567890abcdef.portal.ap-southeast-4.app.aws/",
    ],
    [
      "https://ssoins-1234567890abcdef.mx-central-1.portal.amazonaws.com/",
      "https://ssoins-1234567890abcdef.mx-central-1.portal.amazonaws.com/",
    ],
  ]) {
    assert.deepEqual(parseAWSSSO(input, " 012345678901 "), {
      portal,
      accountId: "012345678901",
    });
  }
});

test("SSO links cannot send installation authorization to an untrusted portal", () => {
  for (const portal of [
    "",
    "example.awsapps.com/start",
    "http://example.awsapps.com/start",
    "javascript:alert(1)",
    "https://example.awsapps.com.attacker.example/start",
    "https://awsapps.com/start",
    "https://nested.example.awsapps.com/start",
    "https://example.awsapps.com@attacker.example/start",
    "https://attacker:password@example.awsapps.com/start",
    "https://example.awsapps.com:8444/start",
    "https://example.awsapps.com/other",
    "https://example.awsapps.com/%73tart",
    "https://exam\tple.awsapps.com/start",
    "https://example.awsapps.com\\start",
    "https://example.awsapps.com/start/" + "x".repeat(2048),
    "https://ssoins-1234567890abcdef.portal.us-east-1.app.aws/other",
    "https://ssoins-1234567890abcdef.portal.us-east-1.app.aws.attacker.example/",
    "https://ssoins-1234567890abcde.portal.us-east-1.app.aws/",
    // Installation opens the commercial console, so other AWS partitions'
    // portals (AWS SDK partition Regions) are not accepted.
    ...[
      "cn-north-1",
      "us-gov-west-1",
      "us-iso-east-1",
      "us-isob-east-1",
      "us-isof-south-1",
      "eu-isoe-west-1",
      "eusc-de-east-1",
    ].flatMap((region) => [
      `https://ssoins-1234567890abcdef.portal.${region}.app.aws/`,
      `https://ssoins-1234567890abcdef.${region}.portal.amazonaws.com/`,
    ]),
  ]) {
    assert.throws(() => parseAWSSSO(portal, "012345678901"), /portal URL/);
  }
  for (const account of [
    "",
    "12345678901",
    "1234567890123",
    "1234 5678 9012",
    "1e0000000001",
  ])
    assert.throws(
      () => parseAWSSSO("https://example.awsapps.com/start", account),
      /12-digit AWS account ID/,
    );
});

test("SSO shortcut opens only the portal account selector without a CloudFormation destination", () => {
  for (const [portal, expectedBase] of [
    [
      "https://example.awsapps.com/start/#/console?account_id=999999999999&role_name=OldRole&destination=https%3A%2F%2Fattacker.example",
      "https://example.awsapps.com/start/",
    ],
    [
      "https://ssoins-1234567890abcdef.portal.us-east-1.app.aws/",
      "https://ssoins-1234567890abcdef.portal.us-east-1.app.aws/",
    ],
    [
      "https://ssoins-1234567890abcdef.us-east-1.portal.amazonaws.com/",
      "https://ssoins-1234567890abcdef.us-east-1.portal.amazonaws.com/",
    ],
  ]) {
    const url = new URL(awsSSOConsoleURL(parseAWSSSO(portal, "012345678901")));
    assert.equal(url.origin + url.pathname, expectedBase);
    assert.equal(url.search, "");
    assert.equal(url.href, `${expectedBase}#/console?account_id=012345678901`);
    const parameters = new URLSearchParams(url.hash.slice("#/console?".length));
    assert.deepEqual([...parameters.keys()], ["account_id"]);
    assert.equal(parameters.get("account_id"), "012345678901");
    assert.equal(parameters.has("destination"), false);
    assert.equal(parameters.has("role_name"), false);
  }
});
