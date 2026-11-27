// Package main is the RAG "retrieval" step backed by Postgres + pgvector.
//
// It is the same idea as ../rag, but the vectors live in a real database
// instead of a Go slice, so they survive restarts: documents are embedded
// ONCE, and later runs only embed the question.
//
// # What pgvector adds to Postgres
//
//  1. A column type:   embedding vector(768)    -- a list of 768 floats
//  2. Distance operators between two vectors:
//     a <=> b   cosine distance     (0 = same direction, 1 = unrelated, 2 = opposite)
//     a <-> b   euclidean distance  (straight-line distance)
//     a <#> b   negative inner product
//  3. Indexes (HNSW, IVFFlat) that make "find the nearest vectors" fast on
//     millions of rows.
//
// So "semantic search" is just an ORDER BY:
//
//	SELECT content FROM documents
//	ORDER BY embedding <=> '[0.12, -0.03, ...]'   -- the question's vector
//	LIMIT 3;
//
// # The flow
//
//	startup:  connect → Setup (extension + table + index) → AddIfMissing(docs)
//	question: embed question (Ollama) → Search (SQL above) → print results
//
// # Run
//
//	export DATABASE_URL='postgres://rag:<password>@192.168.0.2:5432/rag?sslmode=disable'
//	go run ./rag_pgvector                          # demo questions
//	go run ./rag_pgvector -q "Can I deploy on Friday?"
//
// Needs Ollama with `nomic-embed-text-v2-moe` for embeddings (CPU is fine).
// Tests: go test ./rag_pgvector -v
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Document is one row we want to be able to search.
type Document struct {
	ID      string
	Content string
}

// Result is a row found by Search, with how similar it is to the question.
type Result struct {
	ID      string
	Content string
	Score   float64 // cosine similarity: 1 = same meaning, ~0 = unrelated
}

// EmbedFunc turns a text into a vector. In main it calls Ollama; in tests
// it's a small fake, so the database code can be tested without a model.
type EmbedFunc func(ctx context.Context, text string) ([]float32, error)

// ---------------------------------------------------------------------------
// Store: everything that talks to Postgres
// ---------------------------------------------------------------------------

// Store wraps a database connection and one table of documents.
type Store struct {
	Conn  *pgx.Conn
	Table string // table name; tests use their own so they don't touch real data
	Dims  int    // vector size; MUST match the embedding model (nomic = 768)

	// nomic models expect "search_document: " on stored texts and
	// "search_query: " on questions, so there is one function for each side.
	EmbedDocument EmbedFunc
	EmbedQuery    EmbedFunc
}

// table returns the table name quoted for SQL ("documents"). Table names
// can't be passed as $1 parameters, so we quote it to be safe.
func (s *Store) table() string { return pgx.Identifier{s.Table}.Sanitize() }

// Setup creates what we need, if it doesn't exist yet. Safe to call on
// every startup ("idempotent").
func (s *Store) Setup(ctx context.Context) error {
	statements := []string{
		// Turn on pgvector in this database (adds the vector type + operators).
		`CREATE EXTENSION IF NOT EXISTS vector`,

		// One row per document. vector(N) only accepts exactly N numbers.
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id        text PRIMARY KEY,
			content   text NOT NULL,
			embedding vector(%d) NOT NULL
		)`, s.table(), s.Dims),

		// HNSW index for cosine distance (<=>). With a handful of rows
		// Postgres just reads them all, but with millions this index is
		// what keeps the search fast. vector_cosine_ops must match the
		// operator used in Search.
		fmt.Sprintf(`CREATE INDEX IF NOT EXISTS %s ON %s USING hnsw (embedding vector_cosine_ops)`,
			pgx.Identifier{s.Table + "_embedding_idx"}.Sanitize(), s.table()),
	}
	for _, sql := range statements {
		if _, err := s.Conn.Exec(ctx, sql); err != nil {
			return fmt.Errorf("setup: %w", err)
		}
	}
	return nil
}

// Exists reports whether a document with this id is already stored.
func (s *Store) Exists(ctx context.Context, id string) (bool, error) {
	var exists bool
	err := s.Conn.QueryRow(ctx,
		fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM %s WHERE id = $1)`, s.table()), id,
	).Scan(&exists)
	return exists, err
}

// Add embeds one document and inserts it.
func (s *Store) Add(ctx context.Context, doc Document) error {
	vec, err := s.EmbedDocument(ctx, doc.Content)
	if err != nil {
		return fmt.Errorf("embed %s: %w", doc.ID, err)
	}
	// The vector is sent as text ('[0.1,0.2,...]') and Postgres converts it
	// with ::vector. If len(vec) != Dims, Postgres rejects the insert.
	_, err = s.Conn.Exec(ctx,
		fmt.Sprintf(`INSERT INTO %s (id, content, embedding) VALUES ($1, $2, $3::vector)`, s.table()),
		doc.ID, doc.Content, vectorLiteral(vec))
	if err != nil {
		return fmt.Errorf("insert %s: %w", doc.ID, err)
	}
	return nil
}

// AddIfMissing adds only the documents that aren't stored yet, and returns
// how many it added. Embedding is the slow part, so on the second run
// nothing is embedded at all.
func (s *Store) AddIfMissing(ctx context.Context, docs []Document) (int, error) {
	added := 0
	for _, doc := range docs {
		exists, err := s.Exists(ctx, doc.ID)
		if err != nil {
			return added, err
		}
		if exists {
			continue
		}
		if err := s.Add(ctx, doc); err != nil {
			return added, err
		}
		added++
	}
	return added, nil
}

// Count returns how many documents are stored.
func (s *Store) Count(ctx context.Context) (int, error) {
	var n int
	err := s.Conn.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM %s`, s.table())).Scan(&n)
	return n, err
}

// Search returns the k documents closest in meaning to the question,
// best first, ignoring any with a similarity below minScore.
func (s *Store) Search(ctx context.Context, question string, k int, minScore float64) ([]Result, error) {
	// 1. Turn the question into a vector with the SAME model as the documents.
	vec, err := s.EmbedQuery(ctx, question)
	if err != nil {
		return nil, fmt.Errorf("embed question: %w", err)
	}

	// 2. Let Postgres compare it with every stored vector.
	//    <=> is cosine DISTANCE (0 = identical). We show 1 - distance
	//    as a SIMILARITY score (1 = identical), which is easier to read.
	//    ORDER BY the distance itself, so Postgres can use the HNSW index.
	sql := fmt.Sprintf(`
		SELECT id, content, 1 - (embedding <=> $1::vector) AS score
		FROM %s
		WHERE 1 - (embedding <=> $1::vector) >= $2
		ORDER BY embedding <=> $1::vector
		LIMIT $3`, s.table())

	rows, err := s.Conn.Query(ctx, sql, vectorLiteral(vec), minScore, k)
	if err != nil {
		return nil, fmt.Errorf("search: %w", err)
	}
	// CollectRows reads every row into a Result, matching columns by
	// position (id → ID, content → Content, score → Score), and closes rows.
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Result])
}

// vectorLiteral formats a vector the way pgvector reads it: "[1,2.5,-3]".
func vectorLiteral(v []float32) string {
	parts := make([]string, len(v))
	for i, x := range v {
		parts[i] = strconv.FormatFloat(float64(x), 'f', -1, 32)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// ---------------------------------------------------------------------------
// Ollama embeddings
// ---------------------------------------------------------------------------

// ollamaEmbed returns an EmbedFunc that calls Ollama's /api/embed and puts
// prefix in front of every text.
func ollamaEmbed(baseURL, model, prefix string) EmbedFunc {
	client := &http.Client{Timeout: 2 * time.Minute}
	return func(ctx context.Context, text string) ([]float32, error) {
		body, _ := json.Marshal(map[string]any{"model": model, "input": []string{prefix + text}})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/embed", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("ollama: %s", resp.Status)
		}
		var out struct {
			Embeddings [][]float32 `json:"embeddings"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return nil, err
		}
		if len(out.Embeddings) != 1 {
			return nil, errors.New("ollama: no embedding returned")
		}
		return out.Embeddings[0], nil
	}
}

// ---------------------------------------------------------------------------
// Sample data + main
// ---------------------------------------------------------------------------

// sampleDocs: an invented company handbook (same idea as ../rag). The facts
// are made up, so a model could never answer from its own knowledge.
var sampleDocs = []Document{
	{"vacation-days", "Employees at Nimbus Labs get 27 vacation days per year."},
	{"vacation-carry-over", "Unused vacation days can be carried over until the end of March of the following year."},
	{"vacation-requests", "Vacation requests must be submitted in the Sunflower portal at least two weeks in advance."},
	{"office-location", "The Nimbus Labs office is in Curitiba, on the 14th floor of the Aurora building."},
	{"office-hours", "The office is open from 8am to 7pm on weekdays."},
	{"deploy-days", "Production deploys happen on Tuesdays and Thursdays."},
	{"deploy-freeze", "Deploys are blocked during the freeze window, from December 15th to January 5th."},
	{"coffee", "The coffee machine is cleaned every Friday by the facilities team."},
	{"go-errors", "Our Go services wrap errors with fmt.Errorf and the %w verb."},
}

var demoQuestions = []string{
	"How much holiday leave do I get?",
	"Where is the company located?",
	"Can I ship to production on a Monday?",
	"Can I deploy during Christmas?",
	"What's the recipe for feijoada?",
}

func main() {
	question := flag.String("q", "", "question (default: demo questions)")
	k := flag.Int("k", 3, "how many results")
	minScore := flag.Float64("min-score", 0.3, "minimum similarity (0..1)")
	ollamaURL := flag.String("ollama-url", "http://127.0.0.1:11434", "Ollama base URL")
	model := flag.String("model", "nomic-embed-text-v2-moe", "Ollama embedding model (768 dims)")
	flag.Parse()

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Fatal("set DATABASE_URL, e.g. postgres://rag:<password>@192.168.0.2:5432/rag?sslmode=disable")
	}

	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		log.Fatalf("connect: %v", err)
	}
	defer conn.Close(ctx)

	store := &Store{
		Conn:          conn,
		Table:         "documents",
		Dims:          768,
		EmbedDocument: ollamaEmbed(*ollamaURL, *model, "search_document: "),
		EmbedQuery:    ollamaEmbed(*ollamaURL, *model, "search_query: "),
	}
	if err := store.Setup(ctx); err != nil {
		log.Fatal(err)
	}

	added, err := store.AddIfMissing(ctx, sampleDocs)
	if err != nil {
		log.Fatal(err)
	}
	total, _ := store.Count(ctx)
	fmt.Printf("Added %d new documents (%d in the table).\n", added, total)

	questions := demoQuestions
	if *question != "" {
		questions = []string{*question}
	}
	for _, q := range questions {
		results, err := store.Search(ctx, q, *k, *minScore)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("\nQ: %s\n", q)
		if len(results) == 0 {
			fmt.Println("   (nothing relevant found)")
		}
		for _, r := range results {
			fmt.Printf("   %.3f  %-20s %s\n", r.Score, r.ID, r.Content)
		}
	}
}
