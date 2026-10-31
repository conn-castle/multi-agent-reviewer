// Bounded normalization shared by build-input evidence and the RDS pin selector.
export function dockerfileInstructions(dockerfile) {
  const fail = (reason) => {
    throw Object.assign(new Error(reason), { reason });
  };
  // Default Dockerfile escaping only: comments and empty continuation lines
  // disappear before folding, and continuation fragments concatenate verbatim.
  // Other escape directives and heredocs require parsing outside this contract.
  const instructions = [];
  let pending = "",
    continuing = false;
  for (const physical of dockerfile
    .toString("utf8")
    .replace(/^\uFEFF/, "")
    .split(/\r?\n/)) {
    // Unicode folding can split a builder flag that BuildKit keeps intact.
    // Reject that unsupported form before comments, trimming or normalization.
    if (/[^\S\x00-\x7f]/u.test(physical))
      fail("unsupported_dockerfile_whitespace");
    const syntax = physical.trim().match(/^#\s*syntax\s*=\s*(.*?)\s*$/i);
    if (syntax && syntax[1] !== "docker/dockerfile:1.7")
      fail("unsupported_dockerfile_syntax");
    const escape = physical.trim().match(/^#\s*escape\s*=\s*(.*?)\s*$/i);
    if (escape && escape[1] !== "\\") fail("unsupported_dockerfile_escape");
    if (!physical.trim() || physical.trimStart().startsWith("#")) continue;
    const line = continuing ? physical : physical.trimStart();
    continuing = /(?:[^\\]|^)\\[ \t]*$/.test(line);
    pending += continuing ? line.replace(/\\[ \t]*$/, "") : line;
    if (continuing) continue;
    instructions.push(
      pending
        .trim()
        .replace(/\s+/g, " ")
        .replace(/^\S+/, (word) => word.toUpperCase()),
    );
    pending = "";
  }
  if (continuing) fail("unsupported_dockerfile_continuation");
  if (instructions.some((line) => /^(?:RUN|ADD|COPY)\s.*<</.test(line)))
    fail("unsupported_dockerfile_heredoc");
  return instructions;
}
