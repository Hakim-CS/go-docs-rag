// Package rag is the query side: rewrite a follow-up into a standalone
// query, embed it, fetch the nearest chunks, refuse the question when
// even the best one is weak, and format the hits as prompt context.
package rag

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/Hakim-CS/go-docs-rag/llm"
	"github.com/Hakim-CS/go-docs-rag/vector"
)

const (
	defaultTopK       = 5
	defaultCandidates = 20
)

type Options struct {
	TopK int
	// MinScore is the out-of-scope gate: when no hit's cosine similarity
	// reaches it, Search returns nothing, the model gets no excerpts and
	// the system prompt tells it to say the docs don't cover the question.
	// Otherwise every hit is returned. The value is chosen from the eval
	// (see cmd/eval); 0 disables it.
	MinScore float64
	Rewriter *Rewriter
	// Reranker, when set, reorders Candidates hits and Search keeps the top
	// TopK. The floor still gates on the vector scores, before reranking.
	Reranker   *Reranker
	Candidates int
	// Metrics, when set, records each search's stages and result.
	Metrics *Metrics
}

// SearchResult is one retrieved chunk, independent of prompt format.
type SearchResult struct {
	ChunkID   string
	Source    string
	Content   string
	ImagePath string
	Score     float64
	// The Go package the chunk documents; empty unless it was pushed as one.
	Module, Version, Package string
}

type Retriever struct {
	embedder   llm.Embedder
	store      vector.Store
	rewriter   *Rewriter
	topK       int
	minScore   float64
	reranker   *Reranker
	candidates int    // hits the reranker sees
	fetch      int    // hits requested from the store
	project    string // "" searches every chunk
	metrics    *Metrics
}

func New(embedder llm.Embedder, store vector.Store, opts Options) *Retriever {
	topK := opts.TopK
	if topK <= 0 {
		topK = defaultTopK
	}
	r := &Retriever{
		embedder:   embedder,
		store:      store,
		rewriter:   opts.Rewriter,
		topK:       topK,
		minScore:   opts.MinScore,
		reranker:   opts.Reranker,
		candidates: cmp.Or(opts.Candidates, defaultCandidates),
		metrics:    opts.Metrics,
	}
	r.fetch = r.fetchFor(topK)
	return r
}

func (r *Retriever) fetchFor(topK int) int {
	if r.reranker != nil {
		return max(topK, r.candidates)
	}
	return topK
}

// WithScope returns a copy that searches only project's sources ("" means
// every chunk) and returns topK hits (topK <= 0 keeps the current value).
// The receiver is unchanged, so one retriever can serve many projects.
func (r *Retriever) WithScope(project string, topK int) *Retriever {
	c := *r
	c.project = project
	if topK > 0 {
		c.topK = topK
		c.fetch = c.fetchFor(topK)
	}
	return &c
}

// Retrieve returns formatted context for the latest user turn, or ""
// when nothing relevant was found.
func (r *Retriever) Retrieve(ctx context.Context, history []llm.Message) (string, error) {
	hits, err := r.Search(ctx, history)
	if err != nil {
		return "", err
	}
	return formatContext(hits), nil
}

// Search returns the chunks relevant to the latest user turn, best
// first, or nothing when even the best one is below MinScore.
func (r *Retriever) Search(ctx context.Context, history []llm.Message) ([]SearchResult, error) {
	query := r.buildQuery(ctx, history)
	if query == "" {
		return nil, nil
	}
	results, err := r.search(ctx, query)
	r.metrics.searched(ctx, len(results), err)
	return results, err
}

func (r *Retriever) search(ctx context.Context, query string) ([]SearchResult, error) {
	start := time.Now()
	vec, err := r.embedder.EmbedQuery(ctx, query)
	r.metrics.observe(stageEmbed, start)
	if err != nil {
		return nil, fmt.Errorf("embed query: %w", err)
	}

	start = time.Now()
	hits, err := r.store.Query(ctx, vec, r.fetch, r.project)
	r.metrics.observe(stageDB, start)
	if err != nil {
		return nil, fmt.Errorf("vector query: %w", err)
	}

	// The floor gates the question, not each hit: weak hits that sit next
	// to a strong one stay in the context (a keyword-only match from hybrid
	// search scores low on cosine but is still wanted).
	if !slices.ContainsFunc(hits, func(h vector.Result) bool { return float64(h.Score) >= r.minScore }) {
		return nil, nil
	}

	var results []SearchResult
	for _, h := range hits {
		res := SearchResult{
			ChunkID: h.ID,
			Source:  h.Metadata["source"],
			Content: h.Content,
			Score:   float64(h.Score),
			Module:  h.Metadata["module"],
			Version: h.Metadata["version"],
			Package: h.Metadata["package"],
		}
		if h.Metadata["type"] == "image" {
			res.ImagePath = h.Metadata["image_path"]
		}
		results = append(results, res)
	}
	if r.reranker != nil {
		if results, err = r.reranker.Rerank(ctx, query, results); err != nil {
			return nil, err
		}
	}
	return results[:min(len(results), r.topK)], nil
}

func (r *Retriever) buildQuery(ctx context.Context, history []llm.Message) string {
	if r.rewriter != nil {
		if q, err := r.rewriter.Rewrite(ctx, history); err == nil && q != "" {
			return q
		}
	}
	return lastUserMessage(history)
}

func lastUserMessage(history []llm.Message) string {
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == "user" {
			return history[i].Content
		}
	}
	return ""
}
