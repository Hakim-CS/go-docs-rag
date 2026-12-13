// Package ingest turns documents into embedded chunks in a
// vector.Store: read → chunk → embed → atomically replace the source's
// previous chunks. Seed, Watch and uploads hand texts to the index queue;
// Worker runs the queued jobs.
package ingest

import (
	"context"
	"errors"
	"fmt"
	"github.com/Hakim-CS/go-docs-rag/jobs"
	"github.com/Hakim-CS/go-docs-rag/llm"
	"github.com/Hakim-CS/go-docs-rag/vector"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Default chunking parameters, in bytes. ~1000 bytes holds a paragraph
// or two of prose; the 100-byte overlap keeps a sentence that straddles
// a cut intact in at least one chunk.
const (
	defaultChunkSize    = 1000
	defaultChunkOverlap = 100
)

type Options struct {
	// SourceDir is watched (non-recursively) for new files.
	SourceDir string
	// ProcessedDir receives originals after a successful ingest. It
	// must differ from SourceDir or moved files would loop forever.
	ProcessedDir string
	// ChunkSize and ChunkOverlap default when zero.
	ChunkSize    int
	ChunkOverlap int
}

// ProcessFile reads path and indexes it under its base name, at once and
// without the queue. The eval uses it to build its own index; the app
// enqueues instead (Seed, Watch, upload), and its workers call prepare,
// the same chunk and embed step.
func ProcessFile(ctx context.Context, path string, opts Options, embedder llm.Embedder, store vector.Store) (int, error) {
	if !IsSupported(path) {
		return 0, fmt.Errorf("unsupported format: %s", filepath.Ext(path))
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read: %w", err)
	}
	return index(ctx, filepath.Base(path), string(raw), nil, opts, embedder, store)
}

// index is the shared chunk → embed → replace pipeline for text and
// image descriptions. extra is merged into every chunk's metadata.
func index(ctx context.Context, source, text string, extra map[string]string, opts Options, embedder llm.Embedder, store vector.Store) (int, error) {
	if store == nil {
		return 0, errors.New("embedder and vector store are required")
	}
	docs, err := prepare(ctx, source, text, extra, opts, embedder)
	if err != nil {
		return 0, err
	}
	if err := store.ReplaceSource(ctx, source, docs); err != nil {
		return 0, err
	}
	return len(docs), nil
}

// prepare chunks and embeds text into the documents of source. It is the
// one chunk → embed path: the eval (through index) and the queue's
// workers both use it, so the eval measures what the workers store.
func prepare(ctx context.Context, source, text string, extra map[string]string, opts Options, embedder llm.Embedder) ([]vector.Document, error) {
	if embedder == nil {
		return nil, errors.New("embedder and vector store are required")
	}

	size, overlap := opts.ChunkSize, opts.ChunkOverlap
	if size <= 0 {
		size = defaultChunkSize
	}
	if overlap <= 0 {
		overlap = defaultChunkOverlap
	}

	split := chunk
	if isGoDoc(text) {
		split = chunkGoDoc
	}
	chunks := split(text, size, overlap)
	if len(chunks) == 0 {
		return nil, errors.New("document is empty")
	}

	vectors, err := embedder.EmbedDocuments(ctx, chunks)
	if err != nil {
		return nil, fmt.Errorf("embed: %w", err)
	}
	if len(vectors) != len(chunks) {
		return nil, fmt.Errorf("embed: got %d vectors for %d chunks", len(vectors), len(chunks))
	}

	ingestedAt := time.Now().UTC().Format(time.RFC3339)
	hash := jobs.ContentHash(text)
	docs := make([]vector.Document, len(chunks))
	for i, c := range chunks {
		meta := map[string]string{
			"source":         source,
			"chunk_index":    strconv.Itoa(i),
			"chunks":         strconv.Itoa(len(chunks)),
			"ingested_at":    ingestedAt,
			"embed_scheme":   embedder.Scheme(),
			"content_sha256": hash,
		}
		maps.Copy(meta, extra)
		docs[i] = vector.Document{
			ID:        fmt.Sprintf("%s#%d", source, i),
			Content:   c,
			Metadata:  meta,
			Embedding: vectors[i],
		}
	}
	return docs, nil
}

// IsSupported reports whether name is a text format ingest can read.
func IsSupported(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".txt", ".md", ".markdown":
		return true
	}
	return false
}
