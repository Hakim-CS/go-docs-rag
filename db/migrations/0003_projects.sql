-- Projects (package projects owns these tables) and the link from each
-- chunk to its source, which project search filters on.
--
-- source_id is NULL for chunks with no sources row: images, which are
-- indexed without the queue. Deleting a source deletes its chunks.
ALTER TABLE documents ADD COLUMN source_id BIGINT REFERENCES sources (id) ON DELETE CASCADE;

-- Link the chunks already stored. The index is built after the update,
-- so the update doesn't maintain it row by row.
UPDATE documents d SET source_id = s.id
FROM sources s
WHERE s.name = d.metadata->>'source';

CREATE INDEX documents_source_id ON documents (source_id);

-- A project is a named set of sources: a team's dependencies, or the
-- standard library. A source can be in many projects; its chunks are
-- stored once.
CREATE TABLE projects (
	id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	name       TEXT NOT NULL UNIQUE,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE project_sources (
	project_id BIGINT NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
	source_id  BIGINT NOT NULL REFERENCES sources (id) ON DELETE CASCADE,
	PRIMARY KEY (project_id, source_id)
);

-- The ON DELETE CASCADE lookup from sources.
CREATE INDEX project_sources_source ON project_sources (source_id);
