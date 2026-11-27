// Package main is a small, dependency-free RAG (Retrieval-Augmented Generation)
// example.
//
// # What problem does RAG solve?
//
// An LLM only knows what was in its training data. It has never seen YOUR
// documents (a company handbook, your notes, a codebase). If you ask it
// "how many vacation days do I get at Nimbus Labs?" it will guess or invent.
//
// RAG fixes this without retraining the model: before asking the LLM, we
// SEARCH our documents for the parts related to the question and paste them
// into the prompt. The LLM then answers from that text.
//
// # The architecture
//
// There are two phases:
//
//	INGEST (once, offline)                     QUERY (every question)
//	──────────────────────                     ──────────────────────
//	documents                                  question
//	   │ 1. chunk: split into small pieces        │ 1. embed the question
//	   ▼                                          ▼
//	chunks                                     query vector
//	   │ 2. embed: text → vector of numbers       │ 2. search: most similar chunks
//	   ▼                                          ▼
//	vectors ──── 3. store ────▶ VECTOR STORE ──▶ top-K chunks ("context")
//	                                              │ 3. build prompt: context + question
//	                                              ▼
//	                                           GENERATOR (LLM) ──▶ answer + sources
//
// The key idea is the EMBEDDING: a function that turns text into a vector so
// that texts about similar things end up as vectors pointing in similar
// directions. "Similar" is then measured with cosine similarity
// (1 = same direction, 0 = unrelated).
//
// # Pluggable parts
//
// Every stage is an interface, with two implementations:
//
//	Embedder:  HashEmbedder    pure Go, keyword-based, no setup     (default)
//	           OllamaEmbedder  real neural embeddings via Ollama    (-embedder=ollama)
//	Generator: ExtractiveGenerator  quotes the best sentence, no LLM (default)
//	           OllamaGenerator      a real LLM writes the answer     (-llm=ollama)
//
// # Examples
//
//	go run ./rag                                   # demo questions, no setup needed
//	go run ./rag -q "When is the deploy freeze?"
//	go run ./rag -docs ./my-notes -q "..."         # use your own .txt/.md files
//
//	# real neural embeddings (runs fine on CPU):
//	ollama pull nomic-embed-text-v2-moe
//	go run ./rag -embedder=ollama -q "How much time off do I get?"
//
//	# + a real LLM writing the answer (slow without a GPU):
//	go run ./rag -embedder=ollama -llm=ollama -chat-model=qwen3.8:27b -q "..."
//
// Tests: go test ./rag -v
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
)

// ---------------------------------------------------------------------------
// Data types
// ---------------------------------------------------------------------------

// Document is one source text, e.g. a file. ID is used to cite sources.
type Document struct {
	ID   string
	Text string
}

// Chunk is a small piece of a Document. We embed and search chunks, not
// whole documents, because:
//   - a whole document mixes many topics, so its vector is "blurry";
//   - the prompt sent to the LLM has limited room, so we send only the
//     relevant pieces.
type Chunk struct {
	ID    string // "<doc id>#<index>", e.g. "vacation#0"
	DocID string
	Index int
	Text  string
}

// SearchResult is a chunk found by the vector store, with its similarity
// score to the question (cosine similarity, higher = more relevant).
type SearchResult struct {
	Chunk Chunk
	Score float64
}

// Answer is what the RAG pipeline returns: the text and the chunks it was
// based on, so the user can check the sources.
type Answer struct {
	Text    string
	Sources []SearchResult
}

// noAnswer is returned when the documents don't contain the answer. A good
// RAG system says "I don't know" instead of letting the LLM make things up.
const noAnswer = "I don't know based on the provided documents."

// ---------------------------------------------------------------------------
// Interfaces: the swappable stages
// ---------------------------------------------------------------------------

// Embedder turns texts into vectors.
//
// There are two methods because many embedding models (nomic, e5, bge...)
// are trained to treat the two sides differently: a chunk is "a passage that
// contains information" and a question is "a search for information". They
// expect a different prefix on each (e.g. "search_document: " vs
// "search_query: "). Both methods must return vectors in the SAME space.
//
// EmbedDocuments takes a batch because real embedding APIs are much faster
// when called once with many texts.
type Embedder interface {
	EmbedDocuments(ctx context.Context, texts []string) ([][]float64, error)
	EmbedQuery(ctx context.Context, text string) ([]float64, error)
}

// Generator writes the final answer from the question and retrieved chunks.
type Generator interface {
	Generate(ctx context.Context, question string, contexts []SearchResult) (string, error)
}

// ---------------------------------------------------------------------------
// Stage 1: chunking
// ---------------------------------------------------------------------------

// splitSentences splits text after '.', '!' or '?' followed by whitespace,
// and at line breaks. Naive (it would split "e.g. this"), but fine here.
func splitSentences(text string) []string {
	var sentences []string
	var current strings.Builder
	runes := []rune(text)

	flush := func() {
		if s := strings.TrimSpace(current.String()); s != "" {
			sentences = append(sentences, s)
		}
		current.Reset()
	}

	for i, r := range runes {
		if r == '\n' {
			flush()
			continue
		}
		current.WriteRune(r)
		endOfSentence := r == '.' || r == '!' || r == '?'
		nextIsSpace := i+1 == len(runes) || unicode.IsSpace(runes[i+1])
		if endOfSentence && nextIsSpace {
			flush()
		}
	}
	flush()
	return sentences
}

// ChunkDocument groups whole sentences into chunks of at most maxWords words.
// A single sentence longer than maxWords becomes its own chunk.
//
// overlap = how many sentences at the end of a chunk are repeated at the
// start of the next one. Overlap keeps context that sits on a boundary, so
// a fact split across two chunks is still complete in at least one of them.
func ChunkDocument(doc Document, maxWords, overlap int) []Chunk {
	sentences := splitSentences(doc.Text)
	var chunks []Chunk

	start := 0
	for start < len(sentences) {
		// Grow the chunk sentence by sentence until it would get too big.
		end, words := start, 0
		for end < len(sentences) {
			w := len(strings.Fields(sentences[end]))
			if words > 0 && words+w > maxWords {
				break
			}
			words += w
			end++
		}

		chunks = append(chunks, Chunk{
			ID:    fmt.Sprintf("%s#%d", doc.ID, len(chunks)),
			DocID: doc.ID,
			Index: len(chunks),
			Text:  strings.Join(sentences[start:end], " "),
		})
		if end == len(sentences) {
			break
		}

		// Step back `overlap` sentences, but always move forward by at
		// least one, or a big overlap would loop forever.
		next := end - overlap
		if next <= start {
			next = start + 1
		}
		start = next
	}
	return chunks
}

// ---------------------------------------------------------------------------
// Stage 2: embedding
// ---------------------------------------------------------------------------

// stopwords are very common words that carry no topic. If we kept them,
// "how do I ..." would look similar to every other "how do I ..." question.
var stopwords = map[string]bool{
	"a": true, "an": true, "the": true, "and": true, "or": true, "of": true,
	"to": true, "in": true, "on": true, "at": true, "for": true, "by": true,
	"with": true, "is": true, "are": true, "was": true, "be": true, "can": true,
	"do": true, "does": true, "i": true, "me": true, "my": true, "we": true,
	"you": true, "it": true, "this": true, "that": true, "what": true,
	"which": true, "who": true, "when": true, "where": true, "how": true,
	"many": true, "much": true, "there": true, "our": true, "must": true,
	"should": true, "every": true, "from": true, "per": true, "until": true,
}

// tokenize lowercases text, splits it into words, drops stopwords and
// applies a tiny "stemmer" so "days" and "day" become the same token.
func tokenize(text string) []string {
	fields := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	tokens := make([]string, 0, len(fields))
	for _, f := range fields {
		if stopwords[f] {
			continue
		}
		tokens = append(tokens, stem(f))
	}
	return tokens
}

// stem is a deliberately simple plural remover:
// "policies"→"policy", "days"→"day", "deploys"→"deploy", "class" stays.
func stem(w string) string {
	switch {
	case len(w) > 4 && strings.HasSuffix(w, "ies"):
		return w[:len(w)-3] + "y"
	case len(w) > 3 && strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss"):
		return w[:len(w)-1]
	}
	return w
}

// HashEmbedder is a keyword-based embedder that needs no model.
//
// It uses the "hashing trick": each token is hashed to a position in a
// fixed-size vector and that position is incremented. Two texts that share
// words then share non-zero positions, so their cosine similarity is high.
//
// Limitations:
//   - It only matches WORDS, not MEANING. "holiday" and "vacation" are
//     unrelated to it. Neural embedders (OllamaEmbedder) fix that; the
//     tests show the difference.
//   - Collisions: two different words can hash to the same position and
//     then look identical. With Dims=1024, "password" and "engineer"
//     collide (fnv32a), so "wifi password?" matched the deploys chunk.
//     More dimensions = fewer collisions, which is why main uses 4096.
type HashEmbedder struct {
	Dims int // vector size; bigger = fewer accidental hash collisions
}

// EmbedDocuments embeds each text. HashEmbedder treats documents and queries
// the same way, so both methods share embedOne.
func (e HashEmbedder) EmbedDocuments(_ context.Context, texts []string) ([][]float64, error) {
	vectors := make([][]float64, len(texts))
	for i, text := range texts {
		vec, err := e.embedOne(text)
		if err != nil {
			return nil, err
		}
		vectors[i] = vec
	}
	return vectors, nil
}

func (e HashEmbedder) EmbedQuery(_ context.Context, text string) ([]float64, error) {
	return e.embedOne(text)
}

func (e HashEmbedder) embedOne(text string) ([]float64, error) {
	if e.Dims <= 0 {
		return nil, errors.New("hash embedder: Dims must be > 0")
	}
	counts := map[string]int{}
	for _, tok := range tokenize(text) {
		counts[tok]++
	}
	vec := make([]float64, e.Dims)
	for tok, n := range counts {
		h := fnv.New32a()
		h.Write([]byte(tok))
		// 1+log(n): a word repeated 10 times counts more than once, but
		// not 10 times more ("sublinear term frequency").
		vec[h.Sum32()%uint32(e.Dims)] += 1 + math.Log(float64(n))
	}
	return normalize(vec), nil
}

// normalize scales v to length 1 (unit vector). After that, the dot product
// of two vectors IS their cosine similarity.
func normalize(v []float64) []float64 {
	var sum float64
	for _, x := range v {
		sum += x * x
	}
	if sum == 0 {
		return v // all zeros (e.g. text made only of stopwords)
	}
	norm := math.Sqrt(sum)
	out := make([]float64, len(v))
	for i, x := range v {
		out[i] = x / norm
	}
	return out
}

// CosineSimilarity measures the angle between two vectors:
//
//	 1 → same direction (very similar text)
//	 0 → perpendicular (nothing in common)
//	-1 → opposite (neural embedders only; ours are never negative)
//
// It returns 0 for zero vectors or vectors of different lengths.
func CosineSimilarity(a, b []float64) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += a[i] * b[i]
		na += a[i] * a[i]
		nb += b[i] * b[i]
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

// ---------------------------------------------------------------------------
// Stage 3: vector store
// ---------------------------------------------------------------------------

// MemoryStore keeps chunks and their vectors in a slice and searches by
// comparing the query against every vector ("brute force" / exact search).
//
// That is perfectly fine for thousands of chunks. Real vector databases
// (pgvector, Qdrant, Chroma...) do the same job for millions, using
// approximate indexes (e.g. HNSW) to avoid comparing against everything.
type MemoryStore struct {
	chunks  []Chunk
	vectors [][]float64
}

// Add stores chunks with their vectors; vectors[i] belongs to chunks[i].
func (s *MemoryStore) Add(chunks []Chunk, vectors [][]float64) error {
	if len(chunks) != len(vectors) {
		return fmt.Errorf("store: %d chunks but %d vectors", len(chunks), len(vectors))
	}
	s.chunks = append(s.chunks, chunks...)
	s.vectors = append(s.vectors, vectors...)
	return nil
}

// Len returns how many chunks are stored.
func (s *MemoryStore) Len() int { return len(s.chunks) }

// Search returns up to k chunks with score >= minScore, best first.
func (s *MemoryStore) Search(query []float64, k int, minScore float64) []SearchResult {
	var results []SearchResult
	for i, vec := range s.vectors {
		score := CosineSimilarity(query, vec)
		if score >= minScore && score > 0 {
			results = append(results, SearchResult{Chunk: s.chunks[i], Score: score})
		}
	}
	// Best score first; on a tie, keep the order the chunks were added in,
	// so results are deterministic (important for tests).
	sort.SliceStable(results, func(i, j int) bool { return results[i].Score > results[j].Score })
	if len(results) > k {
		results = results[:k]
	}
	return results
}

// ---------------------------------------------------------------------------
// Stage 4: prompt + generation
// ---------------------------------------------------------------------------

// BuildPrompt is the "augmented" part of Retrieval-AUGMENTED Generation: it
// pastes the retrieved chunks into the prompt, labeled with their IDs so the
// LLM can cite them, and tells the LLM to stay inside that context.
func BuildPrompt(question string, contexts []SearchResult) string {
	var b strings.Builder
	b.WriteString("You are a helpful assistant. Answer the question using ONLY the context below.\n")
	fmt.Fprintf(&b, "If the answer is not in the context, reply exactly: %s\n", noAnswer)
	b.WriteString("Cite the sources you used in square brackets, like [vacation#0].\n\n")
	b.WriteString("Context:\n")
	for _, c := range contexts {
		fmt.Fprintf(&b, "[%s] %s\n", c.Chunk.ID, c.Chunk.Text)
	}
	fmt.Fprintf(&b, "\nQuestion: %s\nAnswer:", question)
	return b.String()
}

// ExtractiveGenerator is a stand-in for an LLM: instead of writing a new
// answer, it picks the sentence from the context that shares the most words
// with the question, and cites its chunk. Deterministic, so ideal for tests.
type ExtractiveGenerator struct{}

func (ExtractiveGenerator) Generate(_ context.Context, question string, contexts []SearchResult) (string, error) {
	questionTokens := map[string]bool{}
	for _, t := range tokenize(question) {
		questionTokens[t] = true
	}

	bestScore, bestSentence, bestSource := 0, "", ""
	// contexts are sorted best-first; using ">" (not ">=") means that on a
	// tie the sentence from the higher-ranked chunk wins.
	for _, c := range contexts {
		for _, sentence := range splitSentences(c.Chunk.Text) {
			seen := map[string]bool{}
			score := 0
			for _, t := range tokenize(sentence) {
				if questionTokens[t] && !seen[t] {
					seen[t] = true
					score++
				}
			}
			if score > bestScore {
				bestScore, bestSentence, bestSource = score, sentence, c.Chunk.ID
			}
		}
	}
	if len(contexts) == 0 {
		return noAnswer, nil
	}
	if bestScore == 0 {
		// No sentence shares a word with the question. That happens with
		// synonyms ("holiday" vs "vacation") when a neural embedder found
		// the chunk by MEANING. Trust the retriever: answer with the first
		// sentence of the best-ranked chunk.
		top := contexts[0].Chunk
		return fmt.Sprintf("%s [%s]", splitSentences(top.Text)[0], top.ID), nil
	}
	return fmt.Sprintf("%s [%s]", bestSentence, bestSource), nil
}

// ---------------------------------------------------------------------------
// Ollama implementations (optional, need a running Ollama)
// ---------------------------------------------------------------------------

// OllamaEmbedder calls Ollama's POST /api/embed endpoint.
// Use a model trained for embeddings, e.g. `ollama pull nomic-embed-text-v2-moe`.
// Embedding models are small: they run fine on a CPU, no GPU needed.
type OllamaEmbedder struct {
	BaseURL string // e.g. http://127.0.0.1:11434
	Model   string
	Client  *http.Client

	// Task prefixes the model was trained with. For nomic models:
	// "search_document: " and "search_query: ". Leave empty for models
	// that don't use prefixes. Check the model card of the model you use.
	DocumentPrefix string
	QueryPrefix    string
}

func (e OllamaEmbedder) EmbedDocuments(ctx context.Context, texts []string) ([][]float64, error) {
	prefixed := make([]string, len(texts))
	for i, t := range texts {
		prefixed[i] = e.DocumentPrefix + t
	}
	return e.embed(ctx, prefixed)
}

func (e OllamaEmbedder) EmbedQuery(ctx context.Context, text string) ([]float64, error) {
	vectors, err := e.embed(ctx, []string{e.QueryPrefix + text})
	if err != nil {
		return nil, err
	}
	return vectors[0], nil
}

func (e OllamaEmbedder) embed(ctx context.Context, texts []string) ([][]float64, error) {
	req := map[string]any{"model": e.Model, "input": texts}
	var resp struct {
		Embeddings [][]float64 `json:"embeddings"`
	}
	if err := postJSON(ctx, e.Client, e.BaseURL+"/api/embed", req, &resp); err != nil {
		return nil, fmt.Errorf("ollama embed: %w", err)
	}
	if len(resp.Embeddings) != len(texts) {
		return nil, fmt.Errorf("ollama embed: got %d vectors for %d texts", len(resp.Embeddings), len(texts))
	}
	return resp.Embeddings, nil
}

// OllamaGenerator calls Ollama's POST /api/chat endpoint with the RAG prompt.
type OllamaGenerator struct {
	BaseURL string
	Model   string
	Client  *http.Client
}

func (g OllamaGenerator) Generate(ctx context.Context, question string, contexts []SearchResult) (string, error) {
	req := map[string]any{
		"model": g.Model,
		"messages": []map[string]string{
			{"role": "user", "content": BuildPrompt(question, contexts)},
		},
		"stream": false, // one JSON response instead of a stream of tokens
		// Low temperature = less creative, more faithful to the context.
		"options": map[string]any{"temperature": 0},
	}
	var resp struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := postJSON(ctx, g.Client, g.BaseURL+"/api/chat", req, &resp); err != nil {
		return "", fmt.Errorf("ollama chat: %w", err)
	}
	return strings.TrimSpace(resp.Message.Content), nil
}

// postJSON sends body as JSON and decodes the JSON response into out.
func postJSON(ctx context.Context, client *http.Client, url string, body, out any) error {
	if client == nil {
		client = http.DefaultClient
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// ---------------------------------------------------------------------------
// The pipeline: glues the stages together
// ---------------------------------------------------------------------------

// RAG is the whole pipeline. Fill the fields, call Ingest once, then Ask.
type RAG struct {
	Embedder  Embedder
	Generator Generator
	Store     *MemoryStore

	TopK     int     // how many chunks to put in the prompt
	MinScore float64 // ignore chunks less similar than this
	MaxWords int     // chunk size
	Overlap  int     // sentences shared between neighbouring chunks
}

// NewRAG returns a pipeline with sensible defaults.
func NewRAG(embedder Embedder, generator Generator) *RAG {
	return &RAG{
		Embedder:  embedder,
		Generator: generator,
		Store:     &MemoryStore{},
		TopK:      3,
		MinScore:  0.1,
		MaxWords:  40,
		Overlap:   1,
	}
}

// Ingest chunks, embeds and stores documents (the INGEST phase).
func (r *RAG) Ingest(ctx context.Context, docs []Document) error {
	var chunks []Chunk
	for _, doc := range docs {
		chunks = append(chunks, ChunkDocument(doc, r.MaxWords, r.Overlap)...)
	}
	if len(chunks) == 0 {
		return errors.New("ingest: no text to index")
	}

	texts := make([]string, len(chunks))
	for i, c := range chunks {
		texts[i] = c.Text
	}
	vectors, err := r.Embedder.EmbedDocuments(ctx, texts)
	if err != nil {
		return fmt.Errorf("ingest: %w", err)
	}
	return r.Store.Add(chunks, vectors)
}

// Retrieve returns the chunks most relevant to the question.
func (r *RAG) Retrieve(ctx context.Context, question string) ([]SearchResult, error) {
	// The question MUST be embedded with the same embedder (same model) as
	// the chunks, otherwise the vectors live in different "spaces" and
	// comparing them is meaningless.
	vector, err := r.Embedder.EmbedQuery(ctx, question)
	if err != nil {
		return nil, fmt.Errorf("retrieve: %w", err)
	}
	return r.Store.Search(vector, r.TopK, r.MinScore), nil
}

// Ask runs the whole QUERY phase: retrieve, then generate.
func (r *RAG) Ask(ctx context.Context, question string) (Answer, error) {
	results, err := r.Retrieve(ctx, question)
	if err != nil {
		return Answer{}, err
	}
	// Nothing relevant found: don't even call the LLM. It would only have
	// its own (possibly wrong) knowledge to answer with.
	if len(results) == 0 {
		return Answer{Text: noAnswer}, nil
	}
	text, err := r.Generator.Generate(ctx, question, results)
	if err != nil {
		return Answer{}, fmt.Errorf("generate: %w", err)
	}
	return Answer{Text: text, Sources: results}, nil
}

// ---------------------------------------------------------------------------
// Sample data + main
// ---------------------------------------------------------------------------

// sampleDocs is an invented company handbook. The facts are made up on
// purpose: no LLM can know them, so a correct answer proves the answer came
// from retrieval and not from the model's training data.
var sampleDocs = []Document{
	{ID: "vacation", Text: "Employees at Nimbus Labs get 27 vacation days per year. " +
		"Unused vacation days can be carried over until the end of March of the following year. " +
		"Vacation requests must be submitted in the Sunflower portal at least two weeks in advance."},
	{ID: "office", Text: "The Nimbus Labs office is in Curitiba, on the 14th floor of the Aurora building. " +
		"The office is open from 8am to 7pm on weekdays. " +
		"Visitors must register at the front desk with a photo ID."},
	{ID: "deploys", Text: "Production deploys happen on Tuesdays and Thursdays. " +
		"Deploys are blocked during the freeze window, which starts every December 15th and ends on January 5th. " +
		"The on-call engineer must approve every production deploy in the #deploys channel."},
	{ID: "coffee", Text: "The coffee machine is cleaned every Friday by the facilities team. " +
		"Oat milk is restocked on Mondays."},
	{ID: "go-style", Text: "Our Go services wrap errors with fmt.Errorf and the %w verb. " +
		"Every exported function needs a doc comment. " +
		"We use table-driven tests and run them with the race detector in CI."},
}

var demoQuestions = []string{
	"How many vacation days do I get?",
	"When does the deploy freeze start?",
	"Who cleans the coffee machine?",
	"How should I wrap errors in Go?",
	"What is the capital of Mongolia?", // not in the documents → "I don't know"
}

// loadDocs reads every .txt and .md file in dir as a Document.
func loadDocs(dir string) ([]Document, error) {
	var docs []Document
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		ext := strings.ToLower(filepath.Ext(path))
		if ext != ".txt" && ext != ".md" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		docs = append(docs, Document{ID: rel, Text: string(data)})
		return nil
	})
	return docs, err
}

func main() {
	question := flag.String("q", "", "question to ask (default: run demo questions)")
	docsDir := flag.String("docs", "", "folder with .txt/.md files (default: built-in sample handbook)")
	embedderName := flag.String("embedder", "hash", "hash or ollama")
	llmName := flag.String("llm", "extractive", "extractive or ollama")
	ollamaURL := flag.String("ollama-url", "http://127.0.0.1:11434", "Ollama base URL")
	embedModel := flag.String("embed-model", "nomic-embed-text-v2-moe", "Ollama embedding model")
	chatModel := flag.String("chat-model", "qwen3.8:27b", "Ollama chat model")
	topK := flag.Int("k", 3, "number of chunks to retrieve")
	minScore := flag.Float64("min-score", -1, "ignore chunks below this similarity (default: depends on -embedder)")
	flag.Parse()

	// Generous timeout: a local LLM can take a while on the first call
	// (it has to load the model into memory).
	client := &http.Client{Timeout: 5 * time.Minute}

	var embedder Embedder
	switch *embedderName {
	case "hash":
		embedder = HashEmbedder{Dims: 4096}
	case "ollama":
		embedder = OllamaEmbedder{
			BaseURL: *ollamaURL, Model: *embedModel, Client: client,
			DocumentPrefix: "search_document: ", QueryPrefix: "search_query: ",
		}
	default:
		log.Fatalf("unknown -embedder %q", *embedderName)
	}

	var generator Generator
	switch *llmName {
	case "extractive":
		generator = ExtractiveGenerator{}
	case "ollama":
		generator = OllamaGenerator{BaseURL: *ollamaURL, Model: *chatModel, Client: client}
	default:
		log.Fatalf("unknown -llm %q", *llmName)
	}

	rag := NewRAG(embedder, generator)
	rag.TopK = *topK
	if *embedderName == "ollama" {
		// Each embedding model has its own score range, so the cut-off is
		// tuned by looking at real scores (try -min-score 0 -k 10).
		// With nomic-embed-text-v2-moe and the sample docs, unrelated
		// questions score below ~0.15 and relevant chunks above ~0.3.
		rag.MinScore = 0.3
	}
	if *minScore >= 0 {
		rag.MinScore = *minScore
	}

	docs := sampleDocs
	if *docsDir != "" {
		var err error
		if docs, err = loadDocs(*docsDir); err != nil {
			log.Fatalf("load docs: %v", err)
		}
	}

	ctx := context.Background()
	if err := rag.Ingest(ctx, docs); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("Indexed %d documents into %d chunks.\n", len(docs), rag.Store.Len())

	questions := demoQuestions
	if *question != "" {
		questions = []string{*question}
	}
	for _, q := range questions {
		answer, err := rag.Ask(ctx, q)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("\nQ: %s\n", q)
		for _, s := range answer.Sources {
			fmt.Printf("   retrieved %-12s score=%.3f\n", s.Chunk.ID, s.Score)
		}
		fmt.Printf("A: %s\n", answer.Text)
	}
}
