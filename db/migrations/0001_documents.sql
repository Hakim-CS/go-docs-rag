-- The schema as it was before versioned migrations. Every statement is
-- IF NOT EXISTS, so on a database created by that code this migration
-- changes nothing and only records version 1.
CREATE EXTENSION IF NOT EXISTS vector;

-- The embedding dimension is fixed here, when the table is created:
-- changing models later means a new database (Migrate checks it).
CREATE TABLE IF NOT EXISTS documents (
	id         TEXT PRIMARY KEY,
	content    TEXT NOT NULL,
	metadata   JSONB NOT NULL DEFAULT '{}'::jsonb,
	embedding  vector({{.EmbeddingDim}}) NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS documents_embedding_idx
	ON documents USING hnsw (embedding vector_cosine_ops);

CREATE INDEX IF NOT EXISTS documents_source_idx
	ON documents ((metadata->>'source'));
