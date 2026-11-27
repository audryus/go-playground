package main

// These tests need a real Postgres with pgvector (the one on the homelab):
//
//	export DATABASE_URL='postgres://rag:<password>@192.168.0.2:5432/rag?sslmode=disable'
//	go test ./rag_pgvector -v
//
// Without DATABASE_URL the database tests are SKIPPED (not failed).
//
// Each test uses its OWN table (e.g. "test_search") and drops it at the end,
// so tests never touch the real "documents" table.
//
// Most tests use fakeEmbed instead of Ollama: a tiny 4-number "embedding"
// whose meaning you can read by eye. That keeps the tests fast and lets us
// predict exactly which document should win. The last test uses the real
// Ollama model and is skipped if Ollama isn't running.

import (
	"context"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// ---------------------------------------------------------------------------
// A fake embedder you can read
// ---------------------------------------------------------------------------

// fakeEmbed maps text to 4 numbers, one per "topic":
//
//	[ vacation, deploy, coffee, baseline ]
//
// A topic gets 1 if the text mentions one of its words. The baseline is
// always 0.1, because a vector of all zeros has no direction and pgvector
// can't compute a cosine distance for it.
//
// Example: "Can I take holiday?" → [1, 0, 0, 0.1] (about vacation)
func fakeEmbed(_ context.Context, text string) ([]float32, error) {
	t := strings.ToLower(text)
	has := func(words ...string) float32 {
		for _, w := range words {
			if strings.Contains(t, w) {
				return 1
			}
		}
		return 0
	}
	return []float32{
		has("vacation", "holiday", "days off"),
		has("deploy", "production", "release"),
		has("coffee", "espresso"),
		0.1,
	}, nil
}

var fakeDocs = []Document{
	{"vacation", "Employees get 27 vacation days per year."},
	{"deploy", "Production deploys happen on Tuesdays."},
	{"coffee", "The coffee machine is cleaned on Fridays."},
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// connect opens a connection, or skips the test if no database is configured.
func connect(t *testing.T) *pgx.Conn {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping database test")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { conn.Close(ctx) })
	return conn
}

// newTestStore returns a Store on a fresh table named "test_<name>" with
// vector(dims), already set up. The table is dropped before (in case an old run crashed)
// and after the test.
func newTestStore(t *testing.T, name string, dims int, embed EmbedFunc) *Store {
	t.Helper()
	ctx := context.Background()
	conn := connect(t)
	store := &Store{Conn: conn, Table: "test_" + name, Dims: dims, EmbedDocument: embed, EmbedQuery: embed}

	drop := func() { conn.Exec(ctx, "DROP TABLE IF EXISTS "+store.table()) }
	drop()
	t.Cleanup(drop)

	if err := store.Setup(ctx); err != nil {
		t.Fatal(err)
	}
	return store
}

// ---------------------------------------------------------------------------
// Tests that need no database
// ---------------------------------------------------------------------------

// TestVectorLiteral: this is the text format pgvector understands.
func TestVectorLiteral(t *testing.T) {
	tests := []struct {
		in   []float32
		want string
	}{
		{[]float32{1, 2, 3}, "[1,2,3]"},
		{[]float32{0.5, -0.25}, "[0.5,-0.25]"},
		{[]float32{}, "[]"},
	}
	for _, tt := range tests {
		if got := vectorLiteral(tt.in); got != tt.want {
			t.Errorf("vectorLiteral(%v) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestFakeEmbed(t *testing.T) {
	v, _ := fakeEmbed(context.Background(), "Can I take a HOLIDAY?")
	want := []float32{1, 0, 0, 0.1}
	for i := range want {
		if v[i] != want[i] {
			t.Fatalf("got %v, want %v", v, want)
		}
	}
}

// ---------------------------------------------------------------------------
// Tests against Postgres
// ---------------------------------------------------------------------------

// TestSetupIsIdempotent: Setup runs on every startup, so running it again
// on an existing table must not fail.
func TestSetupIsIdempotent(t *testing.T) {
	store := newTestStore(t, "setup", 4, fakeEmbed) // Setup #1 happens here
	if err := store.Setup(context.Background()); err != nil {
		t.Fatalf("second Setup failed: %v", err)
	}
}

// TestAddIfMissingOnlyAddsNewDocuments: the "add data if not already added"
// behaviour. The counter proves the second run embeds nothing.
func TestAddIfMissingOnlyAddsNewDocuments(t *testing.T) {
	ctx := context.Background()
	embedCalls := 0
	countingEmbed := func(ctx context.Context, text string) ([]float32, error) {
		embedCalls++
		return fakeEmbed(ctx, text)
	}
	store := newTestStore(t, "add", 4, countingEmbed)

	// First run: everything is new.
	added, err := store.AddIfMissing(ctx, fakeDocs)
	if err != nil {
		t.Fatal(err)
	}
	if added != 3 || embedCalls != 3 {
		t.Fatalf("first run: added=%d embedCalls=%d, want 3 and 3", added, embedCalls)
	}

	// Second run with the same docs + one new: only the new one is embedded.
	more := append(fakeDocs, Document{"new", "A brand new document."})
	added, err = store.AddIfMissing(ctx, more)
	if err != nil {
		t.Fatal(err)
	}
	if added != 1 || embedCalls != 4 {
		t.Errorf("second run: added=%d embedCalls=%d, want 1 and 4", added, embedCalls)
	}

	if n, _ := store.Count(ctx); n != 4 {
		t.Errorf("table has %d rows, want 4", n)
	}
}

// TestExists checks the lookup AddIfMissing relies on.
func TestExists(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t, "exists", 4, fakeEmbed)
	store.Add(ctx, fakeDocs[0])

	if ok, _ := store.Exists(ctx, "vacation"); !ok {
		t.Error(`Exists("vacation") = false, want true`)
	}
	if ok, _ := store.Exists(ctx, "nope"); ok {
		t.Error(`Exists("nope") = true, want false`)
	}
}

// TestAddSameIDTwiceFails: id is the PRIMARY KEY, so Postgres refuses
// duplicates. That's why AddIfMissing checks Exists first.
func TestAddSameIDTwiceFails(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t, "dup", 4, fakeEmbed)

	if err := store.Add(ctx, fakeDocs[0]); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(ctx, fakeDocs[0]); err == nil {
		t.Error("expected a duplicate key error")
	}
}

// TestSearchFindsTheClosestDocument: the heart of it. Each question must
// bring back the document about the same topic, first.
func TestSearchFindsTheClosestDocument(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t, "search", 4, fakeEmbed)
	if _, err := store.AddIfMissing(ctx, fakeDocs); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		question string
		wantID   string
	}{
		{"How many holiday days do I have?", "vacation"},
		{"When can I release to production?", "deploy"},
		{"Is there espresso?", "coffee"},
	}
	for _, tt := range tests {
		t.Run(tt.question, func(t *testing.T) {
			results, err := store.Search(ctx, tt.question, 3, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range results {
				t.Logf("  %.3f  %s", r.Score, r.ID)
			}
			if len(results) == 0 || results[0].ID != tt.wantID {
				t.Errorf("first result = %v, want %q", results, tt.wantID)
			}
		})
	}
}

// TestSearchScores checks the numbers pgvector computes.
//
// Question "holiday?" → [1, 0, 0, 0.1]
//   - vs vacation doc [1, 0, 0, 0.1]: same vector         → similarity 1
//   - vs deploy doc   [0, 1, 0, 0.1]: only baseline shared → similarity ≈ 0.0099
func TestSearchScores(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t, "scores", 4, fakeEmbed)
	store.AddIfMissing(ctx, fakeDocs)

	results, err := store.Search(ctx, "holiday?", 3, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 3 {
		t.Fatalf("got %d results, want 3", len(results))
	}

	// cos = (0.1*0.1) / (|a|*|b|) = 0.01 / 1.01
	wantLow := 0.01 / 1.01
	if math.Abs(results[0].Score-1) > 1e-6 {
		t.Errorf("vacation score = %v, want 1", results[0].Score)
	}
	if math.Abs(results[1].Score-wantLow) > 1e-6 {
		t.Errorf("second score = %v, want %v", results[1].Score, wantLow)
	}
	// Results must be sorted best first.
	for i := 1; i < len(results); i++ {
		if results[i].Score > results[i-1].Score {
			t.Errorf("results not sorted: %v", results)
		}
	}
}

// TestSearchLimitAndMinScore: k caps the number of rows (LIMIT), minScore
// drops weak matches (WHERE).
func TestSearchLimitAndMinScore(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t, "limit", 4, fakeEmbed)
	store.AddIfMissing(ctx, fakeDocs)

	t.Run("k=1 returns one row", func(t *testing.T) {
		results, _ := store.Search(ctx, "holiday?", 1, 0)
		if len(results) != 1 {
			t.Errorf("got %d results", len(results))
		}
	})

	t.Run("minScore removes unrelated documents", func(t *testing.T) {
		results, _ := store.Search(ctx, "holiday?", 3, 0.5)
		if len(results) != 1 || results[0].ID != "vacation" {
			t.Errorf("got %v, want only vacation", results)
		}
	})

	t.Run("unrelated question finds nothing", func(t *testing.T) {
		results, _ := store.Search(ctx, "What's the weather like?", 3, 0.5)
		if len(results) != 0 {
			t.Errorf("got %v, want nothing", results)
		}
	})
}

// TestWrongDimensionsAreRejected: the column is vector(4), so Postgres
// refuses a vector of another size. This is what happens if you switch to an
// embedding model with a different size and forget to recreate the table.
func TestWrongDimensionsAreRejected(t *testing.T) {
	threeNumbers := func(context.Context, string) ([]float32, error) {
		return []float32{1, 2, 3}, nil
	}
	store := newTestStore(t, "dims", 4, threeNumbers)

	err := store.Add(context.Background(), fakeDocs[0])
	if err == nil {
		t.Fatal("expected an error for a 3-number vector in a vector(4) column")
	}
	t.Logf("Postgres said: %v", err)
}

// TestRealOllamaWithPgvector: the real setup, real 768-number embeddings
// from nomic-embed-text-v2-moe. Questions share no keywords with the answer.
func TestRealOllamaWithPgvector(t *testing.T) {
	const url, model = "http://127.0.0.1:11434", "nomic-embed-text-v2-moe"
	if testing.Short() {
		t.Skip("skipped in -short mode")
	}
	ctx := context.Background()
	probe := ollamaEmbed(url, model, "")
	if _, err := probe(ctx, "ping"); err != nil {
		t.Skipf("Ollama not available (%v)", err)
	}

	store := newTestStore(t, "ollama", 768, ollamaEmbed(url, model, "search_document: "))
	store.EmbedQuery = ollamaEmbed(url, model, "search_query: ")
	if _, err := store.AddIfMissing(ctx, sampleDocs); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		question string
		wantID   string // "" = nothing should pass the 0.3 cut-off
	}{
		{"How much holiday leave do I get?", "vacation-days"},
		{"Where is the company located?", "office-location"},
		{"Can I deploy during Christmas?", "deploy-freeze"},
		{"What's the recipe for feijoada?", ""},
	}
	for _, tt := range tests {
		t.Run(tt.question, func(t *testing.T) {
			results, err := store.Search(ctx, tt.question, 3, 0.3)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range results {
				t.Logf("  %.3f  %s", r.Score, r.ID)
			}
			if tt.wantID == "" {
				if len(results) != 0 {
					t.Errorf("expected nothing, got %v", results)
				}
				return
			}
			if len(results) == 0 || results[0].ID != tt.wantID {
				t.Errorf("first result = %v, want %q", results, tt.wantID)
			}
		})
	}
}
