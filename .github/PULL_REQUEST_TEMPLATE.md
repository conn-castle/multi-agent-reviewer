## Summary

<!-- Describe what changed and why. Link any related issue. -->

## Affected Areas

- [ ] Go runtime / Lambdas / CLI (`cmd/`, `internal/`)
- [ ] Customer AWS infrastructure (`infrastructure/`)
- [ ] Website / Billing (`website/`, `browser-tests/`)
- [ ] CI / Scripts (`scripts/`, `.github/workflows/`)
- [ ] Documentation / Governance (`README.md`, `docs/`, root governance files)

## Verification

<!-- List the local commands run and their outcomes (e.g., `go test ./...`, `go vet ./...`, `npm test --prefix website`, `npm test --prefix infrastructure -- --runInBand`, `node --test scripts/*.test.mjs`, `node scripts/qualify.mjs local`). -->

- [ ] Relevant local tests and linters passed

## Repository Policy Checklist

- [ ] No real secrets, credentials, or private AWS account/infra identifiers are included.
- [ ] `NORTH_STAR.md` was not modified without explicit owner direction.
- [ ] Bundled CLI pins pass `CLI upgrades` (`docs/cli-upgrades.md`); `bypass-cli-upgrade` is human-only and was not applied or simulated by an agent.
- [ ] If any PR CI job was added or renamed, the `Require all PR CI` ruleset on `main` is updated to match.
- [ ] User-facing documentation is updated if behavior or operational steps changed.
