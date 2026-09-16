-- Pre-aggregate development schemas are rejected rather than reshaped. Existing
-- aggregate review history is preserved; compatible changes are applied below.
-- Never replace the database or delete its volume to apply an upgrade.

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
    selected_reviewers TEXT[],
    prepared_at TIMESTAMPTZ NOT NULL,
    run_manifest_path TEXT NOT NULL CHECK (run_manifest_path = 'run-manifest.json'),
    run_manifest_size_bytes BIGINT NOT NULL CHECK (run_manifest_size_bytes > 0),
    run_manifest_sha256 TEXT NOT NULL CHECK (run_manifest_sha256 ~ '^[0-9a-f]{64}$'),
    normalization_attempt_id TEXT CHECK (
        normalization_attempt_id IS NULL OR normalization_attempt_id ~ '^[a-z0-9]{16}$'
    ),
    normalization_outcome TEXT CHECK (
        normalization_outcome IS NULL OR normalization_outcome IN ('success', 'failed')
    ),
    normalization_classification TEXT CONSTRAINT review_runs_normalization_classification_check_v2 CHECK (
        normalization_classification IS NULL OR normalization_classification IN (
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
        )
    ),
    github_review_id BIGINT CHECK (github_review_id IS NULL OR github_review_id > 0),
    github_review_url TEXT CHECK (github_review_url IS NULL OR github_review_url <> ''),
    github_review_commit TEXT CHECK (
        github_review_commit IS NULL OR github_review_commit ~ '^[0-9a-f]{40}$'
    ),
    publisher_login TEXT CHECK (publisher_login IS NULL OR publisher_login <> ''),
    finalized_at TIMESTAMPTZ,
    CHECK (
        (github_review_id IS NULL)
        = (github_review_url IS NULL)
        AND (github_review_id IS NULL) = (github_review_commit IS NULL)
        AND (github_review_id IS NULL) = (publisher_login IS NULL)
    ),
    CHECK (
        (
            normalization_attempt_id IS NULL
            AND normalization_outcome IS NULL
            AND normalization_classification IS NULL
            AND github_review_id IS NULL
        )
        OR (
            normalization_attempt_id IS NOT NULL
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
    CONSTRAINT review_runs_github_commit_matches_head
        CHECK (github_review_id IS NULL OR github_review_commit = head_commit),
    CHECK (finalized_at IS NOT NULL OR github_review_id IS NULL)
);

CREATE UNIQUE INDEX IF NOT EXISTS review_runs_github_review_id_uidx
    ON review_runs (github_review_id)
    WHERE github_review_id IS NOT NULL;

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

-- Widen the existing aggregate schema's allowed classifications without
-- replacing tables or altering any historical records. migrate() holds the
-- schema advisory lock and applies this transactionally.
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'review_runs'::regclass
               AND conname = 'review_runs_normalization_classification_check') THEN
        ALTER TABLE review_runs DROP CONSTRAINT review_runs_normalization_classification_check;
        ALTER TABLE review_runs ADD CONSTRAINT review_runs_normalization_classification_check_v2
            CHECK (normalization_classification IS NULL OR normalization_classification IN (
                'success', 'invalid_request', 'authentication_required', 'launch_failed',
                'native_failed', 'usage_limit', 'invalid_output', 'credential_detected',
                'timed_out', 'cancelled', 'artifact_transfer_failed'));
    END IF;
    IF EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'stage_attempts'::regclass
               AND conname = 'stage_attempts_classification_check') THEN
        ALTER TABLE stage_attempts DROP CONSTRAINT stage_attempts_classification_check;
        ALTER TABLE stage_attempts ADD CONSTRAINT stage_attempts_classification_check_v2
            CHECK (classification IN (
                'success', 'invalid_request', 'authentication_required', 'launch_failed',
                'native_failed', 'usage_limit', 'invalid_output', 'credential_detected',
                'timed_out', 'cancelled', 'artifact_transfer_failed'));
    END IF;
END $$;

-- Persist reviewer instance identities on existing aggregate schemas without
-- replacing tables or rewriting historical rows. migrate() holds the schema
-- advisory lock and applies this transactionally. NULL selected_reviewers and
-- reviewer_id mean the provider-named identity already stored on the row.
DO $$ BEGIN
    ALTER TABLE review_runs ADD COLUMN IF NOT EXISTS selected_reviewers TEXT[];
    ALTER TABLE stage_attempts ADD COLUMN IF NOT EXISTS reviewer_id TEXT;
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conrelid = 'review_runs'::regclass
           AND conname = 'review_runs_selected_reviewers_check'
    ) THEN
        ALTER TABLE review_runs ADD CONSTRAINT review_runs_selected_reviewers_check CHECK (
            selected_reviewers IS NULL OR (
                cardinality(selected_reviewers) >= 1
                AND selected_reviewers::text ~ '^\{[a-z][a-z0-9_-]{0,63}(,[a-z][a-z0-9_-]{0,63})*\}$'
            )
        );
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conrelid = 'stage_attempts'::regclass
           AND conname = 'stage_attempts_reviewer_id_check'
    ) THEN
        ALTER TABLE stage_attempts ADD CONSTRAINT stage_attempts_reviewer_id_check CHECK (
            reviewer_id IS NULL
            OR (
                reviewer_id ~ '^[a-z][a-z0-9_-]{0,63}$'
                AND reviewer_id <> 'synthesis'
            )
        );
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conrelid = 'stage_attempts'::regclass
           AND conname = 'stage_attempts_reviewer_id_stage_check'
    ) THEN
        ALTER TABLE stage_attempts ADD CONSTRAINT stage_attempts_reviewer_id_stage_check CHECK (
            stage <> 'normalization' OR reviewer_id IS NULL
        );
    END IF;
END $$;
