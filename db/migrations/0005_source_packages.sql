-- The Go package a pushed source documents; empty for files and uploads.
-- Set once, when the row is created: the source's name is built from
-- these fields, so one name always means the same package.
ALTER TABLE sources
	ADD COLUMN module_path    TEXT NOT NULL DEFAULT '',
	ADD COLUMN module_version TEXT NOT NULL DEFAULT '',
	ADD COLUMN package_path   TEXT NOT NULL DEFAULT '';
