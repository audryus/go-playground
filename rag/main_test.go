package main

// How these tests are organized
//
//  1. Building blocks: each stage on its own (chunking, tokenizing, cosine
//     similarity, embedding, vector store, prompt, generator).
//
//  2. "Proof that RAG works": the full pipeline on the sample handbook.
//     The handbook's facts are invented (27 vacation days, freeze on
//     December 15th...), so a correct answer can ONLY come from retrieval.
//     Highlights:
//       - TestRetrievalFindsTheRightDocument: each question → right chunk.
//       - TestRAGKnowsOnlyWhatWasIngested: the same question goes from
//         "I don't know" to the right answer once a document is added.
//       - TestRetrievedContextReachesTheGenerator: a spy LLM shows the
//         facts really are pasted into the prompt.
//       - TestUnanswerableQuestionSkipsTheGenerator: no context → the LLM
//         is never called, so it can't make something up.
//
//  3. Ollama: the HTTP client against a FAKE Ollama (httptest), and an
//     optional test against your REAL Ollama with nomic-embed-text-v2-moe.
//     That one is skipped automatically if Ollama isn't running.
//
// Run:
//
//	go test ./rag -v
//	go test ./rag -v -short        # skip the real-Ollama test
//	go test ./rag -v -run Ollama   # only the Ollama tests

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// newTestRAG returns a pipeline with the sample handbook already ingested,
// using the local embedder and the given generator.
func newTestRAG(t *testing.T, gen Generator) *RAG {
	t.Helper()
	rag := NewRAG(HashEmbedder{Dims: 4096}, gen)
	if err := rag.Ingest(context.Background(), sampleDocs); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	return rag
}

// spyGenerator is a fake LLM. It records what it receives and returns a
// fixed answer. Fakes like this let us check WHAT the pipeline sends to the
// LLM, without needing an LLM.
type spyGenerator struct {
	calls  int
	prompt string // the prompt a real LLM would have received
}

func (s *spyGenerator) Generate(_ context.Context, question string, contexts []SearchResult) (string, error) {
	s.calls++
	s.prompt = BuildPrompt(question, contexts)
	return "spy answer", nil
}

func chunkIDs(results []SearchResult) []string {
	ids := make([]string, len(results))
	for i, r := range results {
		ids[i] = r.Chunk.ID
	}
	return ids
}

// ---------------------------------------------------------------------------
// 1. Building blocks
// ---------------------------------------------------------------------------

func TestSplitSentences(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{"three kinds of ending", "One. Two! Three?", []string{"One.", "Two!", "Three?"}},
		{"line breaks split too", "Title\nBody text.", []string{"Title", "Body text."}},
		{"dot inside a word does not split", "Use fmt.Errorf here.", []string{"Use fmt.Errorf here."}},
		{"extra spaces are trimmed", "  A.   B.  ", []string{"A.", "B."}},
		{"empty text", "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := splitSentences(tt.in); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestChunkDocument(t *testing.T) {
	// Five sentences of 2 words each.
	doc := Document{ID: "doc", Text: "S one. S two. S three. S four. S five."}

	t.Run("splits into chunks of at most maxWords", func(t *testing.T) {
		chunks := ChunkDocument(doc, 4, 0) // 4 words = 2 sentences per chunk
		want := []string{"S one. S two.", "S three. S four.", "S five."}
		var got []string
		for _, c := range chunks {
			got = append(got, c.Text)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("overlap repeats the last sentence in the next chunk", func(t *testing.T) {
		chunks := ChunkDocument(doc, 4, 1)
		// chunk 0: "S one. S two."   chunk 1 starts again at "S two."
		if !strings.HasPrefix(chunks[1].Text, "S two.") {
			t.Errorf("chunk 1 = %q, want it to start with the overlap %q", chunks[1].Text, "S two.")
		}
	})

	t.Run("IDs, DocID and Index identify each chunk", func(t *testing.T) {
		chunks := ChunkDocument(doc, 4, 0)
		for i, c := range chunks {
			if c.DocID != "doc" || c.Index != i || c.ID != "doc#"+string(rune('0'+i)) {
				t.Errorf("chunk %d = %+v", i, c)
			}
		}
	})

	t.Run("a sentence longer than maxWords becomes its own chunk", func(t *testing.T) {
		long := Document{ID: "long", Text: "This sentence has quite a few words in it."}
		chunks := ChunkDocument(long, 3, 0)
		if len(chunks) != 1 || chunks[0].Text != long.Text {
			t.Errorf("chunks = %+v", chunks)
		}
	})

	t.Run("overlap bigger than the chunk still terminates", func(t *testing.T) {
		// Without the "always move forward" rule this would loop forever.
		chunks := ChunkDocument(doc, 4, 10)
		if len(chunks) == 0 || len(chunks) > 5 {
			t.Errorf("got %d chunks", len(chunks))
		}
	})

	t.Run("empty document gives no chunks", func(t *testing.T) {
		if chunks := ChunkDocument(Document{ID: "e"}, 10, 1); len(chunks) != 0 {
			t.Errorf("chunks = %+v", chunks)
		}
	})
}

func TestTokenize(t *testing.T) {
	got := tokenize("How many Vacation DAYS do I get, per year?")
	// "how", "many", "do", "i", "per" are stopwords; "days" → "day".
	want := []string{"vacation", "day", "get", "year"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestStem(t *testing.T) {
	for in, want := range map[string]string{
		"days": "day", "policies": "policy", "deploys": "deploy",
		"class": "class", "is": "is", "go": "go",
	} {
		if got := stem(in); got != want {
			t.Errorf("stem(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCosineSimilarity(t *testing.T) {
	tests := []struct {
		name string
		a, b []float64
		want float64
	}{
		{"same vector", []float64{1, 2, 3}, []float64{1, 2, 3}, 1},
		{"same direction, different length", []float64{1, 1}, []float64{5, 5}, 1},
		{"perpendicular", []float64{1, 0}, []float64{0, 1}, 0},
		{"opposite", []float64{1, 0}, []float64{-1, 0}, -1},
		{"zero vector", []float64{0, 0}, []float64{1, 1}, 0},
		{"different lengths", []float64{1}, []float64{1, 1}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CosineSimilarity(tt.a, tt.b); math.Abs(got-tt.want) > 1e-9 {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHashEmbedder(t *testing.T) {
	ctx := context.Background()
	e := HashEmbedder{Dims: 4096}

	t.Run("same text gives the same vector", func(t *testing.T) {
		a, _ := e.EmbedQuery(ctx, "coffee machine")
		b, _ := e.EmbedQuery(ctx, "coffee machine")
		if !reflect.DeepEqual(a, b) {
			t.Error("embedding is not deterministic")
		}
	})

	t.Run("vectors have length 1", func(t *testing.T) {
		v, _ := e.EmbedQuery(ctx, "deploys happen on Tuesdays")
		var sum float64
		for _, x := range v {
			sum += x * x
		}
		if math.Abs(sum-1) > 1e-9 {
			t.Errorf("squared length = %v, want 1", sum)
		}
	})

	t.Run("related text is more similar than unrelated text", func(t *testing.T) {
		vecs, _ := e.EmbedDocuments(ctx, []string{
			"Who cleans the coffee machine?",
			"The coffee machine is cleaned every Friday.",
			"Production deploys happen on Tuesdays.",
		})
		related := CosineSimilarity(vecs[0], vecs[1])
		unrelated := CosineSimilarity(vecs[0], vecs[2])
		t.Logf("related=%.3f unrelated=%.3f", related, unrelated)
		if related <= unrelated {
			t.Errorf("related (%.3f) should be > unrelated (%.3f)", related, unrelated)
		}
	})

	t.Run("Dims must be positive", func(t *testing.T) {
		if _, err := (HashEmbedder{}).EmbedQuery(ctx, "x"); err == nil {
			t.Error("expected an error for Dims=0")
		}
	})
}

func TestMemoryStore(t *testing.T) {
	store := &MemoryStore{}
	chunks := []Chunk{{ID: "x"}, {ID: "y"}, {ID: "z"}}
	vectors := [][]float64{{1, 0}, {0.8, 0.6}, {0, 1}}
	if err := store.Add(chunks, vectors); err != nil {
		t.Fatal(err)
	}
	query := []float64{1, 0} // most like x, then y, z is perpendicular

	t.Run("results are sorted best first", func(t *testing.T) {
		got := chunkIDs(store.Search(query, 10, 0))
		// z has score 0, which is never returned ("nothing in common").
		if want := []string{"x", "y"}; !reflect.DeepEqual(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})

	t.Run("k limits the number of results", func(t *testing.T) {
		if got := chunkIDs(store.Search(query, 1, 0)); !reflect.DeepEqual(got, []string{"x"}) {
			t.Errorf("got %v", got)
		}
	})

	t.Run("minScore filters weak matches", func(t *testing.T) {
		// y's score is 0.8, so a 0.9 cut-off leaves only x.
		if got := chunkIDs(store.Search(query, 10, 0.9)); !reflect.DeepEqual(got, []string{"x"}) {
			t.Errorf("got %v", got)
		}
	})

	t.Run("chunks and vectors must match in number", func(t *testing.T) {
		if err := store.Add([]Chunk{{ID: "a"}}, nil); err == nil {
			t.Error("expected an error")
		}
	})
}

func TestBuildPrompt(t *testing.T) {
	prompt := BuildPrompt("How many vacation days?", []SearchResult{
		{Chunk: Chunk{ID: "vacation#0", Text: "Employees get 27 vacation days."}},
	})
	t.Logf("prompt:\n%s", prompt)

	for _, want := range []string{
		"ONLY the context", // the instruction to stay grounded
		noAnswer,           // what to say when unsure
		"[vacation#0] Employees get 27 vacation days.", // labeled context
		"Question: How many vacation days?",            // the question itself
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt is missing %q", want)
		}
	}
}

func TestExtractiveGenerator(t *testing.T) {
	ctx := context.Background()
	gen := ExtractiveGenerator{}
	contexts := []SearchResult{
		{Chunk: Chunk{ID: "deploys#0", Text: "Deploys happen on Tuesdays. The freeze starts on December 15th."}},
	}

	t.Run("picks the sentence that shares most words with the question", func(t *testing.T) {
		got, _ := gen.Generate(ctx, "When does the freeze start?", contexts)
		if want := "The freeze starts on December 15th. [deploys#0]"; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("no shared words: falls back to the top chunk's first sentence", func(t *testing.T) {
		got, _ := gen.Generate(ctx, "Can I ship code midweek?", contexts)
		if want := "Deploys happen on Tuesdays. [deploys#0]"; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("no context at all: I don't know", func(t *testing.T) {
		if got, _ := gen.Generate(ctx, "Anything?", nil); got != noAnswer {
			t.Errorf("got %q", got)
		}
	})
}

// ---------------------------------------------------------------------------
// 2. Proof that RAG works: the full pipeline
// ---------------------------------------------------------------------------

func TestIngestChunksTheDocuments(t *testing.T) {
	rag := newTestRAG(t, ExtractiveGenerator{})
	// 5 documents; "vacation" is long enough to be split into 2 chunks.
	if got := rag.Store.Len(); got != 6 {
		t.Errorf("stored %d chunks, want 6", got)
	}
}

func TestIngestRejectsEmptyInput(t *testing.T) {
	rag := NewRAG(HashEmbedder{Dims: 64}, ExtractiveGenerator{})
	if err := rag.Ingest(context.Background(), nil); err == nil {
		t.Error("expected an error when there is nothing to ingest")
	}
}

// TestRetrievalFindsTheRightDocument is the heart of RAG: for each question,
// the best-ranked chunk must come from the document that has the answer.
func TestRetrievalFindsTheRightDocument(t *testing.T) {
	rag := newTestRAG(t, ExtractiveGenerator{})

	tests := []struct {
		question string
		wantDoc  string
	}{
		{"How many vacation days do I get?", "vacation"},
		{"Where do I submit vacation requests?", "vacation"},
		{"What time does the office open?", "office"},
		{"When does the deploy freeze start?", "deploys"},
		{"Who approves production deploys?", "deploys"},
		{"Who cleans the coffee machine?", "coffee"},
		{"How should I wrap errors in Go?", "go-style"},
	}
	for _, tt := range tests {
		t.Run(tt.question, func(t *testing.T) {
			results, err := rag.Retrieve(context.Background(), tt.question)
			if err != nil {
				t.Fatal(err)
			}
			if len(results) == 0 {
				t.Fatal("nothing retrieved")
			}
			t.Logf("ranking: %v", chunkIDs(results))
			if got := results[0].Chunk.DocID; got != tt.wantDoc {
				t.Errorf("top document = %q, want %q", got, tt.wantDoc)
			}
		})
	}
}

// TestAskAnswersFromTheDocuments runs question → answer end to end and
// checks the answer contains the invented fact and cites its source.
func TestAskAnswersFromTheDocuments(t *testing.T) {
	rag := newTestRAG(t, ExtractiveGenerator{})

	tests := []struct {
		question   string
		wantFact   string // an invented fact only the documents contain
		wantSource string
	}{
		{"How many vacation days do I get?", "27 vacation days", "[vacation#0]"},
		{"When does the deploy freeze start?", "December 15th", "[deploys#0]"},
		{"Who cleans the coffee machine?", "facilities team", "[coffee#0]"},
		{"Which floor is the office on?", "14th floor", "[office#0]"},
	}
	for _, tt := range tests {
		t.Run(tt.question, func(t *testing.T) {
			answer, err := rag.Ask(context.Background(), tt.question)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("answer: %s", answer.Text)
			if !strings.Contains(answer.Text, tt.wantFact) {
				t.Errorf("answer %q does not contain %q", answer.Text, tt.wantFact)
			}
			if !strings.Contains(answer.Text, tt.wantSource) {
				t.Errorf("answer %q does not cite %s", answer.Text, tt.wantSource)
			}
			if len(answer.Sources) == 0 {
				t.Error("answer has no sources")
			}
		})
	}
}

// TestRAGKnowsOnlyWhatWasIngested shows where the knowledge comes from: the
// same question can't be answered until the document is ingested.
func TestRAGKnowsOnlyWhatWasIngested(t *testing.T) {
	ctx := context.Background()
	rag := newTestRAG(t, ExtractiveGenerator{})
	question := "What is the guest wifi password?"

	before, _ := rag.Ask(ctx, question)
	if before.Text != noAnswer {
		t.Fatalf("before ingest: got %q, want %q", before.Text, noAnswer)
	}

	err := rag.Ingest(ctx, []Document{
		{ID: "wifi", Text: "The guest wifi password is PurpleOtter42."},
	})
	if err != nil {
		t.Fatal(err)
	}

	after, _ := rag.Ask(ctx, question)
	t.Logf("before: %q\nafter:  %q", before.Text, after.Text)
	if !strings.Contains(after.Text, "PurpleOtter42") {
		t.Errorf("after ingest: got %q, want the password", after.Text)
	}
}

// TestRetrievedContextReachesTheGenerator uses a spy instead of an LLM to
// show the "augmented" part: the retrieved facts are in the prompt.
func TestRetrievedContextReachesTheGenerator(t *testing.T) {
	spy := &spyGenerator{}
	rag := newTestRAG(t, spy)

	answer, err := rag.Ask(context.Background(), "How many vacation days do I get?")
	if err != nil {
		t.Fatal(err)
	}
	if spy.calls != 1 || answer.Text != "spy answer" {
		t.Fatalf("calls=%d answer=%q", spy.calls, answer.Text)
	}
	t.Logf("prompt the LLM would receive:\n%s", spy.prompt)

	if !strings.Contains(spy.prompt, "27 vacation days") {
		t.Error("the fact from the vacation document is not in the prompt")
	}
	if !strings.Contains(spy.prompt, "Question: How many vacation days do I get?") {
		t.Error("the question is not in the prompt")
	}
	if strings.Contains(spy.prompt, "Oat milk") {
		t.Error("an unrelated chunk (coffee) leaked into the prompt")
	}
}

// TestUnanswerableQuestionSkipsTheGenerator: when nothing relevant is found,
// the pipeline answers "I don't know" and never calls the LLM.
func TestUnanswerableQuestionSkipsTheGenerator(t *testing.T) {
	spy := &spyGenerator{}
	rag := newTestRAG(t, spy)

	answer, err := rag.Ask(context.Background(), "What is the capital of Mongolia?")
	if err != nil {
		t.Fatal(err)
	}
	if answer.Text != noAnswer || len(answer.Sources) != 0 {
		t.Errorf("answer = %+v", answer)
	}
	if spy.calls != 0 {
		t.Errorf("generator was called %d times, want 0", spy.calls)
	}
}

// TestHashEmbedderMissesSynonyms documents the LIMITATION of keyword
// embeddings: "holiday leave" means vacation, but shares no word with the
// vacation document, so nothing is found. Compare with
// TestRealOllamaUnderstandsSynonyms below.
func TestHashEmbedderMissesSynonyms(t *testing.T) {
	rag := newTestRAG(t, ExtractiveGenerator{})

	results, err := rag.Retrieve(context.Background(), "How much holiday leave is allowed?")
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 0 {
		t.Errorf("expected no matches for a synonym-only question, got %v", chunkIDs(results))
	}
}

// ---------------------------------------------------------------------------
// 3. Ollama
// ---------------------------------------------------------------------------

// newFakeOllama starts an HTTP server that imitates Ollama's API:
//   - /api/embed checks the prefixes, strips them and returns HashEmbedder
//     vectors, so retrieval behaves exactly like the local tests;
//   - /api/chat checks the prompt has the context and returns a canned answer.
//
// This tests OUR HTTP code (request format, response parsing) with no model.
func newFakeOllama(t *testing.T) *httptest.Server {
	t.Helper()
	local := HashEmbedder{Dims: 4096}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/embed", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if req.Model != "fake-embed" {
			http.Error(w, "unknown model "+req.Model, http.StatusNotFound)
			return
		}
		texts := make([]string, len(req.Input))
		for i, in := range req.Input {
			if !strings.HasPrefix(in, "search_document: ") && !strings.HasPrefix(in, "search_query: ") {
				t.Errorf("input without task prefix: %q", in)
			}
			texts[i] = strings.TrimPrefix(strings.TrimPrefix(in, "search_document: "), "search_query: ")
		}
		vecs, _ := local.EmbedDocuments(r.Context(), texts)
		json.NewEncoder(w).Encode(map[string]any{"embeddings": vecs})
	})
	mux.HandleFunc("POST /api/chat", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string `json:"model"`
			Stream   bool   `json:"stream"`
			Messages []struct {
				Role, Content string
			} `json:"messages"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if req.Stream {
			t.Error("client asked for streaming; it should send stream=false")
		}
		prompt := req.Messages[0].Content
		if !strings.Contains(prompt, "27 vacation days") {
			t.Errorf("prompt is missing the retrieved context:\n%s", prompt)
		}
		json.NewEncoder(w).Encode(map[string]any{
			"message": map[string]string{"role": "assistant", "content": "  You get 27 days. [vacation#0]\n"},
		})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestOllamaClientsWithFakeServer(t *testing.T) {
	ctx := context.Background()
	srv := newFakeOllama(t)

	embedder := OllamaEmbedder{
		BaseURL: srv.URL, Model: "fake-embed",
		DocumentPrefix: "search_document: ", QueryPrefix: "search_query: ",
	}
	generator := OllamaGenerator{BaseURL: srv.URL, Model: "fake-chat"}

	t.Run("full pipeline over HTTP", func(t *testing.T) {
		rag := NewRAG(embedder, generator)
		if err := rag.Ingest(ctx, sampleDocs); err != nil {
			t.Fatal(err)
		}
		answer, err := rag.Ask(ctx, "How many vacation days do I get?")
		if err != nil {
			t.Fatal(err)
		}
		// The spaces/newline around the fake's answer are trimmed.
		if answer.Text != "You get 27 days. [vacation#0]" {
			t.Errorf("answer = %q", answer.Text)
		}
	})

	t.Run("HTTP errors are reported", func(t *testing.T) {
		bad := embedder
		bad.Model = "missing-model"
		_, err := bad.EmbedQuery(ctx, "hi")
		if err == nil || !strings.Contains(err.Error(), "404") {
			t.Errorf("err = %v, want a 404 error", err)
		}
	})
}

// ollamaAvailable reports whether a real Ollama at url has the model.
func ollamaAvailable(url, model string) bool {
	client := &http.Client{Timeout: time.Second}
	resp, err := client.Get(url + "/api/tags")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var tags struct {
		Models []struct{ Name string } `json:"models"`
	}
	json.NewDecoder(resp.Body).Decode(&tags)
	for _, m := range tags.Models {
		if m.Name == model || m.Name == model+":latest" {
			return true
		}
	}
	return false
}

// TestRealOllamaUnderstandsSynonyms runs retrieval with real neural
// embeddings. Unlike TestHashEmbedderMissesSynonyms, questions that share
// no words with the documents still find the right chunk: the model
// compares MEANING. Embedding models run fine on CPU.
func TestRealOllamaUnderstandsSynonyms(t *testing.T) {
	const url, model = "http://127.0.0.1:11434", "nomic-embed-text-v2-moe"
	if testing.Short() {
		t.Skip("skipped in -short mode")
	}
	if !ollamaAvailable(url, model) {
		t.Skipf("Ollama not running at %s or model %s not pulled", url, model)
	}

	rag := NewRAG(OllamaEmbedder{
		BaseURL: url, Model: model, Client: &http.Client{Timeout: 2 * time.Minute},
		DocumentPrefix: "search_document: ", QueryPrefix: "search_query: ",
	}, ExtractiveGenerator{})
	rag.MinScore = 0.3 // same cut-off as main.go uses for this model
	if err := rag.Ingest(context.Background(), sampleDocs); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		question string
		wantDoc  string // "" = should find nothing
	}{
		{"How much holiday leave is allowed?", "vacation"},   // holiday ≈ vacation
		{"Where is the company located?", "office"},          // located ≈ "is in Curitiba"
		{"Can I ship to production on a Monday?", "deploys"}, // ship ≈ deploy
		{"What's the recipe for feijoada?", ""},              // unrelated
		{"What is the capital of Mongolia?", ""},             // unrelated
	}
	for _, tt := range tests {
		t.Run(tt.question, func(t *testing.T) {
			results, err := rag.Retrieve(context.Background(), tt.question)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range results {
				t.Logf("  %-12s %.3f", r.Chunk.ID, r.Score)
			}
			if tt.wantDoc == "" {
				if len(results) != 0 {
					t.Errorf("expected nothing, got %v", chunkIDs(results))
				}
				return
			}
			if len(results) == 0 || results[0].Chunk.DocID != tt.wantDoc {
				t.Errorf("top = %v, want document %q", chunkIDs(results), tt.wantDoc)
			}
		})
	}
}
