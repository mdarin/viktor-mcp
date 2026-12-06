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

// hungHTTPServer принимает запросы и никогда не отвечает — имитация
// полуумершего соединения (инцидент 2026-12-06: SIERRA переставала
// отвечать на established-соединении, новые соединения работали).
func hungHTTPServer(t *testing.T) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	return srv
}

// Дефолтный таймаут закреплён явно: 300 с (карточка #8 — батч длинных
// чанков на CPU-эмбеддере не укладывался в прежние 120 с).
func TestOllama_DefaultTimeoutPinned(t *testing.T) {
	c := NewOllama("http://unused")
	if c.http.Timeout != 300*time.Second {
		t.Fatalf("таймаут Ollama = %v, want 300s", c.http.Timeout)
	}
}

// Keep-alive выключен: из LocalSystem-службы повторное использование
// idle-соединения умирало mid-batch (wsarecv), свежее соединение всегда
// работало (наблюдалось 2026-12-06). Каждый батч — новое соединение.
func TestOllama_DisableKeepAlives(t *testing.T) {
	c := NewOllama("http://unused")
	tr, ok := c.http.Transport.(*http.Transport)
	if !ok || !tr.DisableKeepAlives {
		t.Fatal("Ollama-клиент должен использовать свежие соединения (DisableKeepAlives)")
	}
}

// Зависший сервер: Embed обязан завершиться ошибкой за конечное время,
// а не висеть (однозначный контроль взаимодействия при мёртвом соединении).
func TestOllama_HungServerBoundedByTimeout(t *testing.T) {
	srv := hungHTTPServer(t)
	c := &OllamaClient{baseURL: srv.URL, http: &http.Client{Timeout: 300 * time.Millisecond}}

	start := time.Now()
	_, err := c.Embed(context.Background(), "bge-m3", []string{"text"})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Embed к зависшему серверу вернул nil error")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("Embed занял %v — таймаут не применился", elapsed)
	}
}

// Медленный, но живой сервер в пределах таймаута — успех (отличаем
// «медленно» от «мертво», чтобы не резать рабочие батчи).
func TestOllama_SlowButAliveSucceeds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(embedResponse{Embeddings: [][]float32{{1, 0}}})
	}))
	defer srv.Close()
	c := &OllamaClient{baseURL: srv.URL, http: &http.Client{Timeout: 2 * time.Second}}

	vecs, err := c.Embed(context.Background(), "bge-m3", []string{"text"})
	if err != nil || len(vecs) != 1 {
		t.Fatalf("медленный живой сервер: err=%v vecs=%d", err, len(vecs))
	}
}

// Контракт запроса: POST /api/embed, JSON {model, input}, Content-Type;
// векторы возвращаются в порядке входных текстов.
func TestOllama_RequestContract(t *testing.T) {
	type captured struct {
		method, path, ct string
		body             embedRequest
	}
	ch := make(chan captured, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b embedRequest
		_ = json.NewDecoder(r.Body).Decode(&b)
		ch <- captured{r.Method, r.URL.Path, r.Header.Get("Content-Type"), b}
		_ = json.NewEncoder(w).Encode(embedResponse{Embeddings: [][]float32{{1, 0}, {0, 1}}})
	}))
	defer srv.Close()
	c := &OllamaClient{baseURL: srv.URL, http: srv.Client()}

	vecs, err := c.Embed(context.Background(), "bge-m3", []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	got := <-ch
	if got.method != http.MethodPost || got.path != "/api/embed" {
		t.Fatalf("запрос = %s %s, want POST /api/embed", got.method, got.path)
	}
	if got.ct != "application/json" {
		t.Fatalf("Content-Type = %q", got.ct)
	}
	if got.body.Model != "bge-m3" || len(got.body.Input) != 2 || got.body.Input[0] != "a" {
		t.Fatalf("тело = %+v", got.body)
	}
	if len(vecs) != 2 || vecs[0][0] != 1 || vecs[1][1] != 1 {
		t.Fatalf("векторы не в порядке входа: %v", vecs)
	}
}

// HTTP-ошибка сервера → ошибка со статусом (не молчаливый успех).
func TestOllama_ErrorStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	c := &OllamaClient{baseURL: srv.URL, http: srv.Client()}

	_, err := c.Embed(context.Background(), "m", []string{"x"})
	if err == nil || !strings.Contains(err.Error(), "status 500") {
		t.Fatalf("want status 500 error, got %v", err)
	}
}

// Ollama отдаёт 200 с полем error → ошибка (модель не найдена и т.п.).
func TestOllama_ErrorField(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "model not found"})
	}))
	defer srv.Close()
	c := &OllamaClient{baseURL: srv.URL, http: srv.Client()}

	_, err := c.Embed(context.Background(), "m", []string{"x"})
	if err == nil || !strings.Contains(err.Error(), "model not found") {
		t.Fatalf("want error field propagated, got %v", err)
	}
}

// Несовпадение числа векторов и текстов → ошибка (защита от сдвига
// эмбеддингов при апсерте).
func TestOllama_VectorCountMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(embedResponse{Embeddings: [][]float32{{1}}})
	}))
	defer srv.Close()
	c := &OllamaClient{baseURL: srv.URL, http: srv.Client()}

	_, err := c.Embed(context.Background(), "m", []string{"a", "b"})
	if err == nil || !strings.Contains(err.Error(), "got 1 vectors for 2 texts") {
		t.Fatalf("want mismatch error, got %v", err)
	}
}

// Пустой вход не ходит в сеть.
func TestOllama_EmptyInputNoRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("запрос при пустом входе")
	}))
	defer srv.Close()
	c := &OllamaClient{baseURL: srv.URL, http: srv.Client()}

	vecs, err := c.Embed(context.Background(), "m", nil)
	if err != nil || vecs != nil {
		t.Fatalf("пустой вход: err=%v vecs=%v", err, vecs)
	}
}
