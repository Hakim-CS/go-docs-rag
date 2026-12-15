-- Search reads every chunk in scope and sorts by distance, so its results
-- are exact. With several projects in one table the HNSW index missed
-- chunks that were nearer to the question, and no setting fixed it
-- (docs/experiments.md).
DROP INDEX IF EXISTS documents_embedding_idx;
