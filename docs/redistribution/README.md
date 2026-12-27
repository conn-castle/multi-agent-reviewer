# Third-party notices

Every MAR image includes this directory at `/usr/share/doc/mar/third-party`,
and every Lambda ZIP package under `third-party/`.
`go-dependencies.txt` contains the license and notice texts for linked Go
modules and the Go standard library. `gh-LICENSE.txt` and
`agent-layer-LICENSE.txt` retain the ordinary upstream CLI license texts.
Debian package copyright files and base-image notices remain in their original
locations. The trusted image also contains the AWS RDS CA trust bundle.

Public provider images contain MAR and runtime dependencies. They contain no
native provider binaries or archives, including in earlier image layers. The
release worker downloads exact checksum-pinned native artifacts directly from
official providers inside the customer's AWS account and appends a deterministic
layer. Archive notices within the installed vendor tree are preserved. Provider
sign-in, authorization, billing and auto-update restrictions remain unchanged.

These notices describe shipped components; successful acquisition alone is not
a claim about every condition of a provider's terms.
