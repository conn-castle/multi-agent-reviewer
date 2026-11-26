CREATE SCHEMA mar_index;
SET LOCAL search_path = pg_catalog;

CREATE FUNCTION mar_index.valid_unavailable(reasons jsonb, names text, absent boolean[])
RETURNS boolean LANGUAGE sql IMMUTABLE SET search_path = pg_catalog
AS $$
  WITH missing AS (
    SELECT ARRAY(SELECT col FROM unnest(string_to_array(names, ' '), absent)
                 AS n(col, is_null) WHERE is_null) AS keys
  )
  SELECT CASE WHEN jsonb_typeof(reasons) IS DISTINCT FROM 'object' THEN false
    ELSE (reasons - keys) = '{}'::jsonb AND NOT EXISTS (
      SELECT 1 FROM unnest(keys) AS n(col)
      WHERE jsonb_typeof(reasons -> n.col) IS DISTINCT FROM 'string'
         OR reasons ->> n.col = ''
    )
  END FROM missing
$$;

CREATE TABLE mar_index.reviews (
  run_id text CONSTRAINT reviews_pkey PRIMARY KEY,
  repository_id bigint, repository_name text, pull_number bigint,
  base_commit text, head_commit text, merge_base_commit text,
  prepared_at timestamptz, automatic boolean, selected_reviewers jsonb,
  title text, author_id bigint, author_login text, head_ref text, base_ref text,
  pr_metadata_source text, pr_metadata_observed_at timestamptz, fixture boolean,
  unavailable jsonb NOT NULL,
  sources jsonb NOT NULL CONSTRAINT reviews_sources_check CHECK (jsonb_typeof(sources) = 'array'),
  CONSTRAINT reviews_unavailable_check CHECK (mar_index.valid_unavailable(unavailable,
    'repository_id repository_name pull_number base_commit head_commit merge_base_commit prepared_at automatic selected_reviewers title author_id author_login head_ref base_ref pr_metadata_source pr_metadata_observed_at fixture',
    ARRAY[repository_id IS NULL, repository_name IS NULL, pull_number IS NULL, base_commit IS NULL,
          head_commit IS NULL, merge_base_commit IS NULL, prepared_at IS NULL, automatic IS NULL,
          selected_reviewers IS NULL, title IS NULL, author_id IS NULL, author_login IS NULL, head_ref
          IS NULL, base_ref IS NULL, pr_metadata_source IS NULL, pr_metadata_observed_at IS NULL,
          fixture IS NULL]))
);

CREATE VIEW mar_index.pull_requests AS
SELECT repository_id, pull_number,
       array_agg(DISTINCT repository_name ORDER BY repository_name)
         FILTER (WHERE repository_name IS NOT NULL) AS repository_names
FROM mar_index.reviews
WHERE repository_id IS NOT NULL AND pull_number IS NOT NULL
GROUP BY repository_id, pull_number;

CREATE TABLE mar_index.executions (
  run_id text NOT NULL CONSTRAINT executions_run_id_fkey REFERENCES mar_index.reviews,
  generation bigint NOT NULL CONSTRAINT executions_generation_check CHECK (generation >= 0),
  execution_arn text, state_machine_arn text, requested_by bigint, deployment_sha256 text,
  started_at timestamptz, stopped_at timestamptz, status text, error text,
  redrive_count bigint, admission_outcome text, ran boolean, record_complete boolean, gate_join jsonb,
  unavailable jsonb NOT NULL,
  sources jsonb NOT NULL CONSTRAINT executions_sources_check CHECK (jsonb_typeof(sources) = 'array'),
  CONSTRAINT executions_pkey PRIMARY KEY (run_id, generation),
  CONSTRAINT executions_unavailable_check CHECK (mar_index.valid_unavailable(unavailable,
    'execution_arn state_machine_arn requested_by deployment_sha256 started_at stopped_at status error redrive_count admission_outcome ran record_complete gate_join',
    ARRAY[execution_arn IS NULL, state_machine_arn IS NULL, requested_by IS NULL, deployment_sha256 IS
          NULL, started_at IS NULL, stopped_at IS NULL, status IS NULL, error IS NULL, redrive_count
          IS NULL, admission_outcome IS NULL, ran IS NULL, record_complete IS NULL, gate_join IS NULL]))
);

CREATE TABLE mar_index.steps (
  run_id text NOT NULL, generation bigint NOT NULL, step_folder text NOT NULL,
  launch_ordinal bigint NOT NULL,
  kind text NOT NULL, reviewer_id text, provider text, agent text, fixture boolean,
  schedule_event_id bigint, task_arn text, task_definition_arn text,
  workflow_error text, outcome text, classification text, requested_model text,
  reasoning text, native_version text, review_intensity text,
  native_exit_code bigint, container_exit_code bigint, native_signal text,
  stop_code text, stop_reason text, container_reason text,
  capture_complete boolean, capture_gaps jsonb,
  unavailable jsonb NOT NULL,
  sources jsonb NOT NULL CONSTRAINT steps_sources_check CHECK (jsonb_typeof(sources) = 'array'),
  CONSTRAINT steps_pkey PRIMARY KEY (run_id, generation, step_folder, launch_ordinal),
  CONSTRAINT steps_launch_ordinal_check CHECK (launch_ordinal >= 0 OR
    (launch_ordinal = -1 AND schedule_event_id IS NULL AND
      (unavailable ->> 'schedule_event_id') IS NOT DISTINCT FROM 'not_recorded_in_layout')),
  CONSTRAINT steps_run_id_generation_fkey FOREIGN KEY (run_id, generation) REFERENCES mar_index.executions,
  CONSTRAINT steps_unavailable_check CHECK (mar_index.valid_unavailable(unavailable,
    'reviewer_id provider agent fixture schedule_event_id task_arn task_definition_arn workflow_error outcome classification requested_model reasoning native_version review_intensity native_exit_code container_exit_code native_signal stop_code stop_reason container_reason capture_complete capture_gaps',
    ARRAY[reviewer_id IS NULL, provider IS NULL, agent IS NULL, fixture IS NULL, schedule_event_id IS NULL, task_arn
          IS NULL, task_definition_arn IS NULL, workflow_error IS NULL, outcome IS NULL,
          classification IS NULL, requested_model IS NULL, reasoning IS NULL, native_version IS NULL,
          review_intensity IS NULL, native_exit_code IS NULL, container_exit_code IS NULL,
          native_signal IS NULL, stop_code IS NULL, stop_reason IS NULL, container_reason IS NULL,
          capture_complete IS NULL, capture_gaps IS NULL]))
);

CREATE TABLE mar_index.timing (
  run_id text NOT NULL, generation bigint NOT NULL, timing_key text NOT NULL,
  scope text NOT NULL, kind text NOT NULL,
  step_folder text, launch_ordinal bigint,
  started_at timestamptz, ended_at timestamptz, elapsed_ms bigint,
  unavailable jsonb NOT NULL,
  sources jsonb NOT NULL CONSTRAINT timing_sources_check CHECK (jsonb_typeof(sources) = 'array'),
  CONSTRAINT timing_pkey PRIMARY KEY (run_id, generation, timing_key),
  CONSTRAINT timing_run_id_generation_fkey FOREIGN KEY (run_id, generation) REFERENCES mar_index.executions,
  CONSTRAINT timing_run_id_generation_step_folder_launch_ordinal_fkey FOREIGN KEY (run_id, generation, step_folder, launch_ordinal) REFERENCES mar_index.steps,
  CONSTRAINT timing_check CHECK ((scope = 'execution' AND step_folder IS NULL AND launch_ordinal IS NULL)
      OR (scope = 'step' AND step_folder IS NOT NULL AND launch_ordinal IS NOT NULL)),
  CONSTRAINT timing_unavailable_check CHECK (mar_index.valid_unavailable(unavailable,
    'step_folder launch_ordinal started_at ended_at elapsed_ms',
    ARRAY[step_folder IS NULL, launch_ordinal IS NULL, started_at IS NULL, ended_at IS NULL,
          elapsed_ms IS NULL]))
);

CREATE TABLE mar_index.token_use (
  run_id text NOT NULL, generation bigint NOT NULL, step_folder text NOT NULL,
  launch_ordinal bigint NOT NULL, model_key text NOT NULL,
  model text, status text, request_count bigint, observed jsonb, total jsonb,
  unavailable jsonb NOT NULL,
  sources jsonb NOT NULL CONSTRAINT token_use_sources_check CHECK (jsonb_typeof(sources) = 'array'),
  CONSTRAINT token_use_pkey PRIMARY KEY (run_id, generation, step_folder, launch_ordinal, model_key),
  CONSTRAINT token_use_run_id_generation_step_folder_launch_ordinal_fkey FOREIGN KEY (run_id, generation, step_folder, launch_ordinal) REFERENCES mar_index.steps,
  CONSTRAINT token_use_unavailable_check CHECK (mar_index.valid_unavailable(unavailable,
    'model status request_count observed total',
    ARRAY[model IS NULL, status IS NULL, request_count IS NULL, observed IS NULL, total IS NULL]))
);

CREATE TABLE mar_index.findings (
  run_id text NOT NULL, generation bigint NOT NULL, step_folder text NOT NULL,
  launch_ordinal bigint NOT NULL, selection_id text NOT NULL,
  kind text, native_key text, start_byte bigint, end_byte bigint,
  path text, line bigint, side text,
  unavailable jsonb NOT NULL,
  sources jsonb NOT NULL CONSTRAINT findings_sources_check CHECK (jsonb_typeof(sources) = 'array'),
  CONSTRAINT findings_pkey PRIMARY KEY (run_id, generation, step_folder, launch_ordinal, selection_id),
  CONSTRAINT findings_run_id_generation_step_folder_launch_ordinal_fkey FOREIGN KEY (run_id, generation, step_folder, launch_ordinal) REFERENCES mar_index.steps,
  CONSTRAINT findings_unavailable_check CHECK (mar_index.valid_unavailable(unavailable,
    'kind native_key start_byte end_byte path line side',
    ARRAY[kind IS NULL, native_key IS NULL, start_byte IS NULL, end_byte IS NULL, path IS NULL, line
          IS NULL, side IS NULL]))
);

CREATE TABLE mar_index.warnings (
  run_id text NOT NULL, generation bigint NOT NULL, step_folder text NOT NULL,
  launch_ordinal bigint NOT NULL, warning_ordinal bigint NOT NULL,
  finding_id text, group_representative text, selected boolean,
  unavailable jsonb NOT NULL,
  sources jsonb NOT NULL CONSTRAINT warnings_sources_check CHECK (jsonb_typeof(sources) = 'array'),
  CONSTRAINT warnings_pkey PRIMARY KEY (run_id, generation, step_folder, launch_ordinal, warning_ordinal),
  CONSTRAINT warnings_run_id_generation_step_folder_launch_ordinal_fkey FOREIGN KEY (run_id, generation, step_folder, launch_ordinal) REFERENCES mar_index.steps,
  CONSTRAINT warnings_unavailable_check CHECK (mar_index.valid_unavailable(unavailable,
    'finding_id group_representative selected',
    ARRAY[finding_id IS NULL, group_representative IS NULL, selected IS NULL]))
);

CREATE TABLE mar_index.publish_results (
  run_id text NOT NULL CONSTRAINT publish_results_run_id_fkey REFERENCES mar_index.reviews,
  result_key text NOT NULL,
  generation bigint, redrive_count bigint, outcome text, classification text, failure_phase text,
  fixture boolean, github_review_id bigint, github_review_url text, publisher_login text,
  fixture_review_id bigint, fixture_review_url text, fixture_publisher_login text,
  finalized_at timestamptz, marker text, history_run_id text,
  source_findings bigint, inline_comments bigint, fidelity_warnings bigint,
  task jsonb, resources jsonb, events jsonb NOT NULL,
  unavailable jsonb NOT NULL,
  sources jsonb NOT NULL CONSTRAINT publish_results_sources_check CHECK (jsonb_typeof(sources) = 'array'),
  CONSTRAINT publish_results_pkey PRIMARY KEY (run_id, result_key)
);

CREATE TABLE mar_index.schema_version (
  singleton boolean CONSTRAINT schema_version_pkey PRIMARY KEY CONSTRAINT schema_version_singleton_check CHECK (singleton), version bigint NOT NULL
);
INSERT INTO mar_index.schema_version VALUES (true, 5);

CREATE TABLE mar_index.load_state (
  run_id text CONSTRAINT load_state_pkey PRIMARY KEY CONSTRAINT load_state_run_id_fkey REFERENCES mar_index.reviews,
  source_set_sha256 text NOT NULL, projection_version bigint NOT NULL,
  open boolean NOT NULL, pending_keys jsonb NOT NULL, issues jsonb NOT NULL
);
