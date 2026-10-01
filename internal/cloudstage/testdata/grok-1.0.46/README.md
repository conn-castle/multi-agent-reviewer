# Grok native host helper fixture

`host.py` is the complete, unmodified bundled
`skills/shared/scripts/host.py` captured from Grok 1.0.46 (2765805b9442)
during PR #37 run `33c9274989c5b2aa`, tool call
`call-382b76d7-667d-4564-8da4-f9244b535351-7`.
Only the `read_file` line-number decorations were removed.
SHA-256: `409a87517f784d75c84d999869b68dbaf4b73d2da465f8626ec48bccf68f1505`.

This fixture exercises the vendor's Python prerequisite and scratch lifecycle
in the built provider image without credentials or model requests. It is mounted
only for the test; it does not replace or install the runtime skill. The test
requires the matching native version so an upgrade must recapture the helper.
It does not prove that native initialization discovers or invokes the skill.
