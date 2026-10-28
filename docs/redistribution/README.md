# Redistribution audit and notices

No component in `config/release-redistribution.json` is currently cleared for
public publication. This file is an audit placeholder, not a license grant or
third-party notice. Do not use it to clear actual publication.

A reviewed clearance must name the exact URL, SHA-256, version (covered by the
whole Dockerfile hash), license/permission evidence and the applicable license,
NOTICE and attribution files here. These files are copied into every final
image at `/usr/share/doc/mar/third-party`. Audit al, gh, Codex, the RDS trust
bundle, base images and system packages as well as the restricted provider
binaries. See `../ecr-public-distribution.md` for the unresolved permissions.

`source_dependency_audit` must bind both go.mod and go.sum and inventory the
applicable license/NOTICE/attribution obligations for each Go module/version.
The current inventory is blocked; module checksum verification is not license
clearance. Base/system audit also remains blocked: hashing the Dockerfile does
not identify the changing contents behind base tags or unpinned apt packages.
The publisher structurally requires notice COPY inheritance for all nine targets.
