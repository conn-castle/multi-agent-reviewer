// Development review proxies terminate HTTPS before forwarding to loopback.
// Only the explicitly configured development hostname can supply that origin.
export function requestOrigin(request: Request) {
  const url = new URL(request.url);
  const host = request.headers.get("host") ?? url.host;
  const direct = `${url.protocol}//${host}`;
  const configured = process.env.MAR_WEBSITE_DEV_HOST;
  const loopback = new Set(["localhost", "127.0.0.1", "[::1]"]);
  if (
    process.env.NODE_ENV !== "development" ||
    !configured ||
    !loopback.has(url.hostname)
  )
    return direct;
  try {
    const source = new URL(`http://${host}`);
    const forwarded = request.headers.get("x-forwarded-host");
    if (
      !loopback.has(source.hostname) ||
      source.host !== host ||
      !forwarded ||
      request.headers.get("x-forwarded-proto") !== "https"
    )
      return direct;
    const publicURL = new URL(`https://${forwarded}`);
    return publicURL.host === forwarded &&
      publicURL.hostname === configured.toLowerCase()
      ? publicURL.origin
      : direct;
  } catch {
    return direct;
  }
}
