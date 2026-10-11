import { createHash } from "node:crypto";
import { isIP } from "node:net";
import { DynamoDBClient, UpdateItemCommand } from "@aws-sdk/client-dynamodb";
import { SESv2Client, SendEmailCommand } from "@aws-sdk/client-sesv2";
import type { ContactDependencies } from "./contact";

let clients: { dynamodb: DynamoDBClient; ses: SESv2Client } | undefined;

export async function loadContactDependencies(
  request: Request,
): Promise<ContactDependencies> {
  const region = process.env.MAR_AWS_REGION;
  const table = process.env.MAR_CONTACT_RATE_LIMIT_TABLE;
  const from = process.env.MAR_CONTACT_FROM;
  const to = process.env.MAR_CONTACT_TO;
  if (!region || !table || !from || !to)
    throw new Error("Website contact delivery is not configured.");

  // CloudFront appends the viewer's address after any viewer-supplied values.
  // Never use the first value, which a caller can forge.
  const clientAddress = request.headers
    .get("x-forwarded-for")
    ?.split(",")
    .at(-1)
    ?.trim();
  if (!clientAddress || !isIP(clientAddress))
    throw new Error("The trusted client address is unavailable.");

  const options = {
    region,
    maxAttempts: 2,
    requestHandler: { connectionTimeout: 2000, requestTimeout: 5000 },
  };
  clients ??= {
    dynamodb: new DynamoDBClient(options),
    ses: new SESv2Client({ ...options, maxAttempts: 1 }),
  };
  const { dynamodb, ses } = clients;
  return {
    clientAddress,
    rateLimit: {
      async limit({ key }) {
        const minute = Math.floor(Date.now() / 60000);
        const addressHash = createHash("sha256").update(key).digest("hex");
        try {
          await dynamodb.send(
            new UpdateItemCommand({
              TableName: table,
              Key: { id: { S: `${addressHash}:${minute}` } },
              UpdateExpression: "SET expiresAt = :expiry ADD attempts :one",
              ConditionExpression:
                "attribute_not_exists(attempts) OR attempts < :limit",
              ExpressionAttributeValues: {
                ":expiry": { N: String((minute + 60) * 60) },
                ":one": { N: "1" },
                ":limit": { N: "5" },
              },
            }),
          );
          return { success: true };
        } catch (error) {
          if (
            error instanceof Error &&
            error.name === "ConditionalCheckFailedException"
          )
            return { success: false };
          throw error;
        }
      },
    },
    async send(submission) {
      // SES submission isn't idempotent. Don't transparently retry a request
      // whose response might have been lost after the email was accepted.
      await ses.send(
        new SendEmailCommand({
          FromEmailAddress: from,
          Destination: { ToAddresses: [to] },
          ReplyToAddresses: [submission.email],
          Content: {
            Simple: {
              Subject: {
                Charset: "UTF-8",
                Data: `MAR website: ${submission.topic}`,
              },
              Body: {
                Text: {
                  Charset: "UTF-8",
                  Data: `From: ${submission.name}\nEmail: ${submission.email}\nTopic: ${submission.topic}\n\n${submission.message}`,
                },
              },
            },
          },
        }),
      );
    },
  };
}
