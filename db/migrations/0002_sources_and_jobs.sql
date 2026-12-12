-- Sources and the index job queue (package jobs owns both tables).
--
-- A source is one indexed document: a corpus file or an upload. raw_text
-- keeps its text, so a new embedding model can re-index it without the
-- original file. content_sha256 is the version wanted; embed_scheme,
-- chunks and indexed_at describe what is stored in documents.
CREATE TABLE sources (
	id             BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	name           TEXT NOT NULL UNIQUE,
	raw_text       TEXT NOT NULL DEFAULT '',
	content_sha256 TEXT NOT NULL DEFAULT '',
	status         TEXT NOT NULL CHECK (status IN ('queued', 'indexed', 'failed')),
	embed_scheme   TEXT NOT NULL DEFAULT '',
	chunks         INT NOT NULL DEFAULT 0,
	last_error     TEXT NOT NULL DEFAULT '',
	created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
	indexed_at     TIMESTAMPTZ
);

CREATE TABLE index_jobs (
	id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	source_id   BIGINT NOT NULL REFERENCES sources (id) ON DELETE CASCADE,
	status      TEXT NOT NULL DEFAULT 'queued'
	            CHECK (status IN ('queued', 'running', 'done', 'failed', 'superseded')),
	attempts    INT NOT NULL DEFAULT 0,
	last_error  TEXT NOT NULL DEFAULT '',
	run_after   TIMESTAMPTZ NOT NULL DEFAULT now(),
	lease_until TIMESTAMPTZ,
	worker_id   TEXT NOT NULL DEFAULT '',
	created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- At most one queued job per source. A running one may exist next to it:
-- it embeds the text it read when it was claimed.
CREATE UNIQUE INDEX index_jobs_one_queued ON index_jobs (source_id) WHERE status = 'queued';
-- Claiming: the next runnable job, and leases that expired.
CREATE INDEX index_jobs_runnable ON index_jobs (run_after) WHERE status = 'queued';
CREATE INDEX index_jobs_lease ON index_jobs (lease_until) WHERE status = 'running';
-- A source's latest job, and the ON DELETE CASCADE lookup.
CREATE INDEX index_jobs_source ON index_jobs (source_id, id);

-- One row per source already in documents, so the next start re-embeds
-- nothing. The hash and scheme are copied only when all of the source's
-- chunks agree (they do when ReplaceSource wrote them); otherwise both
-- stay empty and the next enqueue re-indexes the source. raw_text stays
-- empty: the text is not in the database yet.
INSERT INTO sources (name, status, content_sha256, embed_scheme, chunks, indexed_at)
SELECT name, 'indexed',
       CASE WHEN agree THEN hash ELSE '' END,
       CASE WHEN agree THEN scheme ELSE '' END,
       chunks, indexed_at
FROM (
	SELECT metadata->>'source' AS name,
	       min(coalesce(metadata->>'content_sha256', '')) AS hash,
	       min(coalesce(metadata->>'embed_scheme', '')) AS scheme,
	       min(coalesce(metadata->>'content_sha256', '')) = max(coalesce(metadata->>'content_sha256', ''))
	           AND min(coalesce(metadata->>'embed_scheme', '')) = max(coalesce(metadata->>'embed_scheme', '')) AS agree,
	       count(*) AS chunks,
	       max(created_at) AS indexed_at
	FROM documents
	WHERE metadata->>'source' IS NOT NULL
	GROUP BY 1
) AS existing;
