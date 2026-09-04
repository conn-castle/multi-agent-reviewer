CREATE TABLE IF NOT EXISTS review_runs (
    run_id TEXT PRIMARY KEY CHECK (run_id ~ '^[a-z0-9]{16}$'),
    repository_owner TEXT NOT NULL CHECK (repository_owner <> ''),
    repository_name TEXT NOT NULL CHECK (repository_name <> ''),
    repository_id BIGINT NOT NULL CHECK (repository_id > 0),
    pull_request BIGINT NOT NULL CHECK (pull_request > 0),
    base_commit TEXT NOT NULL CHECK (base_commit ~ '^[0-9a-f]{40}$'),
    head_commit TEXT NOT NULL CHECK (head_commit ~ '^[0-9a-f]{40}$'),
    merge_base_commit TEXT NOT NULL CHECK (merge_base_commit ~ '^[0-9a-f]{40}$'),
    selected_providers TEXT[] NOT NULL CHECK (
        cardinality(selected_providers) >= 1
        AND selected_providers <@ ARRAY['codex', 'claude', 'antigravity', 'grok']::text[]
    ),
    prepared_at TIMESTAMPTZ NOT NULL,
    run_manifest_path TEXT NOT NULL CHECK (run_manifest_path = 'run-manifest.json'),
    run_manifest_size_bytes BIGINT NOT NULL CHECK (run_manifest_size_bytes > 0),
    run_manifest_sha256 TEXT NOT NULL CHECK (run_manifest_sha256 ~ '^[0-9a-f]{64}$')
);

CREATE TABLE IF NOT EXISTS provider_reviews (
    run_id TEXT NOT NULL REFERENCES review_runs (run_id),
    provider TEXT NOT NULL CHECK (provider IN ('codex', 'claude', 'antigravity', 'grok')),
    provider_attempt_id TEXT NOT NULL CHECK (provider_attempt_id ~ '^[a-z0-9]{16}$'),
    provider_outcome TEXT NOT NULL CHECK (provider_outcome IN ('success', 'failed')),
    provider_classification TEXT NOT NULL CHECK (provider_classification IN (
        'success',
        'invalid_request',
        'authentication_required',
        'launch_failed',
        'native_failed',
        'invalid_output',
        'credential_detected',
        'timed_out',
        'cancelled',
        'artifact_transfer_failed'
    )),
    normalization_attempt_id TEXT CHECK (
        normalization_attempt_id IS NULL OR normalization_attempt_id ~ '^[a-z0-9]{16}$'
    ),
    normalization_outcome TEXT CHECK (
        normalization_outcome IS NULL OR normalization_outcome IN ('success', 'failed')
    ),
    normalization_classification TEXT CHECK (
        normalization_classification IS NULL OR normalization_classification IN (
            'success',
            'invalid_request',
            'authentication_required',
            'launch_failed',
            'native_failed',
            'invalid_output',
            'credential_detected',
            'timed_out',
            'cancelled',
            'artifact_transfer_failed'
        )
    ),
    reviewed_commit TEXT NOT NULL CHECK (reviewed_commit ~ '^[0-9a-f]{40}$'),
    github_review_id BIGINT CHECK (github_review_id IS NULL OR github_review_id > 0),
    github_review_url TEXT CHECK (github_review_url IS NULL OR github_review_url <> ''),
    github_review_commit TEXT CHECK (
        github_review_commit IS NULL OR github_review_commit ~ '^[0-9a-f]{40}$'
    ),
    publisher_login TEXT CHECK (publisher_login IS NULL OR publisher_login <> ''),
    finalized_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (run_id, provider),
    CHECK (
        (github_review_id IS NULL)
        = (github_review_url IS NULL)
        AND (github_review_id IS NULL) = (github_review_commit IS NULL)
        AND (github_review_id IS NULL) = (publisher_login IS NULL)
    ),
    CHECK (
        (
            provider_outcome = 'failed'
            AND provider_classification <> 'success'
            AND normalization_attempt_id IS NULL
            AND normalization_outcome IS NULL
            AND normalization_classification IS NULL
            AND github_review_id IS NULL
        )
        OR (
            provider_outcome = 'success'
            AND provider_classification = 'success'
            AND normalization_attempt_id IS NOT NULL
            AND normalization_outcome IS NOT NULL
            AND normalization_classification IS NOT NULL
        )
    ),
    CHECK (
        normalization_outcome IS DISTINCT FROM 'failed'
        OR (
            normalization_classification <> 'success'
            AND github_review_id IS NULL
        )
    ),
    CHECK (
        normalization_outcome IS DISTINCT FROM 'success'
        OR (
            normalization_classification = 'success'
            AND github_review_id IS NOT NULL
        )
    ),
    CONSTRAINT provider_reviews_github_commit_matches_reviewed
        CHECK (github_review_id IS NULL OR github_review_commit = reviewed_commit)
);

CREATE UNIQUE INDEX IF NOT EXISTS provider_reviews_github_review_id_uidx
    ON provider_reviews (github_review_id)
    WHERE github_review_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS stage_attempts (
    run_id TEXT NOT NULL REFERENCES review_runs (run_id),
    provider TEXT NOT NULL CHECK (provider IN ('codex', 'claude', 'antigravity', 'grok')),
    stage TEXT NOT NULL CHECK (stage IN ('provider', 'normalization')),
    attempt_id TEXT NOT NULL CHECK (attempt_id ~ '^[a-z0-9]{16}$'),
    outcome TEXT NOT NULL CHECK (outcome IN ('success', 'failed')),
    classification TEXT NOT NULL CHECK (classification IN (
        'success',
        'invalid_request',
        'authentication_required',
        'launch_failed',
        'native_failed',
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
    PRIMARY KEY (run_id, provider, stage, attempt_id),
    CHECK (completed_at >= started_at),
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
