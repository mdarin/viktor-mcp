package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Ротация при превышении лимита: файл переезжает в .1, текущий начинается
// заново; суммарный объём ограничен ~2× лимита.
func TestRotatingWriter_RotatesAtLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.log")
	const max = 1024
	w, err := newRotatingWriter(path, max)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	// Три записи по 500 байт: третья должна триггерить ротацию.
	chunk := strings.Repeat("x", 500)
	for i := 0; i < 3; i++ {
		if _, err := w.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}

	cur, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Size() > max {
		t.Fatalf("текущий лог %d байт > лимита %d", cur.Size(), max)
	}
	back, err := os.Stat(path + ".1")
	if err != nil {
		t.Fatalf("бэкап не создан: %v", err)
	}
	if cur.Size()+back.Size() > 2*max {
		t.Fatalf("суммарный объём %d > 2x лимита %d", cur.Size()+back.Size(), 2*max)
	}
}

// До лимита ротации нет.
func TestRotatingWriter_NoRotationBelowLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.log")
	w, err := newRotatingWriter(path, 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.Write([]byte(strings.Repeat("x", 100))); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Fatal("бэкап не должен существовать до лимита")
	}
}

// Вторая ротация сбрасывает прежний бэкап — поколений не больше одного.
func TestRotatingWriter_SingleBackupGeneration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.log")
	w, err := newRotatingWriter(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	chunk := strings.Repeat("x", 90)
	for i := 0; i < 5; i++ {
		if _, err := w.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "test.log") {
			n++
		}
	}
	if n > 2 {
		t.Fatalf("файлов лога %d, want <= 2 (текущий + .1)", n)
	}
}
