package memory

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Дефолтный таймаут закреплён явно: 60 с.
func TestQdrant_DefaultTimeoutPinned(t *testing.T) {
	c := NewQdrant("http://unused", "")
	if c.http.Timeout != 60*time.Second {
		t.Fatalf("таймаут Qdrant = %v, want 60s", c.http.Timeout)
	}
}

// Зависший сервер: вызов обязан завершиться ошибкой за конечное время.
func TestQdrant_HungServerBoundedByTimeout(t *testing.T) {
	srv := hungHTTPServer(t)
	c := &QdrantClient{baseURL: srv.URL, http: &http.Client{Timeout: 300 * time.Millisecond}}

	start := time.Now()
	_, err := c.CollectionExists(context.Background(), "coll")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("CollectionExists к зависшему серверу вернул nil error")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("вызов занял %v — таймаут не применился", elapsed)
	}
}

// API-ключ передаётся заголовком api-key; без ключа заголовок отсутствует.
func TestQdrant_APIKeyHeader(t *testing.T) {
	ch := make(chan string, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ch <- r.Header.Get("api-key")
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"status": "green"}})
	}))
	defer srv.Close()

	withKey := &QdrantClient{baseURL: srv.URL, apiKey: "secret", http: srv.Client()}
	if _, err := withKey.CollectionExists(context.Background(), "c"); err != nil {
		t.Fatal(err)
	}
	if got := <-ch; got != "secret" {
		t.Fatalf("api-key = %q, want secret", got)
	}

	noKey := &QdrantClient{baseURL: srv.URL, http: srv.Client()}
	if _, err := noKey.CollectionExists(context.Background(), "c"); err != nil {
		t.Fatal(err)
	}
	if got := <-ch; got != "" {
		t.Fatalf("api-key без ключа = %q, want пусто", got)
	}
}

// CollectionDim: GET /collections/{name}, размер из config.params.vectors.size;
// 404 → (0, false, nil) — отсутствие коллекции не ошибка.
func TestQdrant_CollectionDimAnd404(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/collections/coll" {
			t.Errorf("path = %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result": map[string]any{
				"status": "green",
				"config": map[string]any{"params": map[string]any{"vectors": map[string]any{"size": 1024}}},
			},
		})
	}))
	defer srv.Close()
	c := &QdrantClient{baseURL: srv.URL, http: srv.Client()}

	dim, found, err := c.CollectionDim(context.Background(), "coll")
	if err != nil || !found || dim != 1024 {
		t.Fatalf("dim=%d found=%v err=%v, want 1024/true/nil", dim, found, err)
	}

	srv404 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv404.Close()
	c404 := &QdrantClient{baseURL: srv404.URL, http: srv404.Client()}
	dim, found, err = c404.CollectionDim(context.Background(), "coll")
	if err != nil || found || dim != 0 {
		t.Fatalf("404: dim=%d found=%v err=%v, want 0/false/nil", dim, found, err)
	}
	exists, err := c404.CollectionExists(context.Background(), "coll")
	if err != nil || exists {
		t.Fatalf("404 CollectionExists: %v %v, want false/nil", exists, err)
	}
}

// Upsert: PUT /collections/{name}/points?wait=true, точки {id, vector, payload};
// пустой список не ходит в сеть.
func TestQdrant_UpsertContract(t *testing.T) {
	type captured struct {
		method, path, query string
		body                upsertBody
	}
	ch := make(chan captured, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b upsertBody
		_ = json.NewDecoder(r.Body).Decode(&b)
		ch <- captured{r.Method, r.URL.Path, r.URL.RawQuery, b}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := &QdrantClient{baseURL: srv.URL, http: srv.Client()}

	pts := []Point{{ID: 7, Vector: []float32{0.5, 0.5}, Payload: map[string]any{"k": "v"}}}
	if err := c.Upsert(context.Background(), "coll", pts); err != nil {
		t.Fatal(err)
	}
	got := <-ch
	if got.method != http.MethodPut || got.path != "/collections/coll/points" || got.query != "wait=true" {
		t.Fatalf("запрос = %s %s?%s", got.method, got.path, got.query)
	}
	if len(got.body.Points) != 1 || got.body.Points[0].ID != 7 {
		t.Fatalf("точки = %+v", got.body.Points)
	}

	if err := c.Upsert(context.Background(), "coll", nil); err != nil {
		t.Fatalf("пустой upsert: %v", err)
	}
	select {
	case <-ch:
		t.Fatal("пустой upsert ушёл в сеть")
	default:
	}
}

// DeletePoints: POST /collections/{name}/points/delete со списком id.
func TestQdrant_DeletePointsContract(t *testing.T) {
	ch := make(chan deleteBody, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/collections/coll/points/delete" {
			t.Errorf("запрос = %s %s", r.Method, r.URL.Path)
		}
		var b deleteBody
		_ = json.NewDecoder(r.Body).Decode(&b)
		ch <- b
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := &QdrantClient{baseURL: srv.URL, http: srv.Client()}

	if err := c.DeletePoints(context.Background(), "coll", []uint64{1, 2}); err != nil {
		t.Fatal(err)
	}
	got := <-ch
	if len(got.Points) != 2 || got.Points[0] != 1 {
		t.Fatalf("ids = %v", got.Points)
	}
}

// Ошибка сервера → ошибка со статусом и путём.
func TestQdrant_ErrorStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	c := &QdrantClient{baseURL: srv.URL, http: srv.Client()}

	err := c.Upsert(context.Background(), "coll", []Point{{ID: 1, Vector: []float32{0}}})
	if err == nil || !strings.Contains(err.Error(), "status 500") {
		t.Fatalf("want status 500 error, got %v", err)
	}
}
