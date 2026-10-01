-- Historical stage_attempts definition from commit 5087bd4, before the
-- September 18 table-check reorder; keep its original unnamed checks.
CREATE TABLE IF NOT EXISTS stage_attempts (
    run_id TEXT NOT NULL REFERENCES review_runs (run_id),
    scope TEXT NOT NULL CHECK (scope <> ''),
    reviewer_id TEXT,
    stage TEXT NOT NULL CHECK (stage IN ('provider', 'normalization')),
    attempt_id TEXT NOT NULL CHECK (attempt_id ~ '^[a-z0-9]{16}$'),
    outcome TEXT NOT NULL CHECK (outcome IN ('success', 'failed')),
    classification TEXT NOT NULL CONSTRAINT stage_attempts_classification_check_v2 CHECK (classification IN (
        'success',
        'invalid_request',
        'authentication_required',
        'launch_failed',
        'native_failed',
        'usage_limit',
        'invalid_output',
        'credential_detected',
        'timed_out',
        'cancelled',
        'artifact_transfer_failed'
    )),
    model TEXT NOT NULL CHECK (model <> ''),
    reasoning TEXT NOT NULL CHECK (reasoning <> ''),
    started_at TIMESTAMPTZ NOT NULL,
    completed_at TIMESTAMPTZ NOT NULL,
    elapsed_ms BIGINT NOT NULL CHECK (elapsed_ms >= 0),
    manifest_path TEXT NOT NULL CHECK (manifest_path <> ''),
    manifest_size_bytes BIGINT NOT NULL CHECK (manifest_size_bytes > 0),
    manifest_sha256 TEXT NOT NULL CHECK (manifest_sha256 ~ '^[0-9a-f]{64}$'),
    retained_output_path TEXT CHECK (retained_output_path IS NULL OR retained_output_path <> ''),
    retained_output_size_bytes BIGINT CHECK (
        retained_output_size_bytes IS NULL OR retained_output_size_bytes > 0
    ),
    retained_output_sha256 TEXT CHECK (
        retained_output_sha256 IS NULL OR retained_output_sha256 ~ '^[0-9a-f]{64}$'
    ),
    discarded_output_sha256 TEXT CHECK (
        discarded_output_sha256 IS NULL OR discarded_output_sha256 ~ '^[0-9a-f]{64}$'
    ),
    discarded_output_reason TEXT CHECK (
        discarded_output_reason IS NULL OR discarded_output_reason = 'credential_detected'
    ),
    PRIMARY KEY (run_id, stage, attempt_id),
    CHECK (completed_at >= started_at),
    CHECK (
        (
            stage = 'provider'
            AND scope IN ('codex', 'claude', 'antigravity', 'grok')
        )
        OR (
            stage = 'normalization'
            AND scope = 'aggregate'
        )
    ),
    CHECK (
        (retained_output_path IS NULL)
        = (retained_output_size_bytes IS NULL)
        AND (retained_output_path IS NULL) = (retained_output_sha256 IS NULL)
    ),
    CHECK (
        (discarded_output_sha256 IS NULL) = (discarded_output_reason IS NULL)
    ),
    CHECK (
        (
            outcome = 'success'
            AND classification = 'success'
            AND retained_output_path IS NOT NULL
            AND discarded_output_sha256 IS NULL
        )
        OR (
            outcome = 'failed'
            AND classification <> 'success'
            AND retained_output_path IS NULL
        )
    ),
    CHECK (
        classification <> 'credential_detected'
        OR discarded_output_sha256 IS NOT NULL
    ),
    CHECK (
        classification = 'credential_detected'
        OR discarded_output_sha256 IS NULL
    )
);

