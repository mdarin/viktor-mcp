package history

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"
)

// hungListener принимает TCP-соединения, но никогда не отвечает —
// имитация полуумершего пути в SSH-туннеле (инцидент карточки #7):
// вызов обязан завершиться ошибкой за конечное время, а не висеть.
func hungListener(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		var held []net.Conn
		defer func() {
			for _, c := range held {
				_ = c.Close()
			}
		}()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			held = append(held, c) // держим открытым, не отвечаем
		}
	}()
	return ln.Addr().String()
}

func TestPG_HungServerBoundedByConnectTimeout(t *testing.T) {
	addr := hungListener(t)
	p, err := NewPG(Config{
		PGDSN:          fmt.Sprintf("postgres://u:p@%s/db", addr),
		ConnectTimeout: 300 * time.Millisecond,
		QueryTimeout:   2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	start := time.Now()
	_, err = p.Count(context.Background(), "")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Count к зависшему серверу вернул nil error")
	}
	if elapsed > 5*time.Second {
		t.Fatalf("Count занял %v — connect timeout не применился", elapsed)
	}
	var eu *ErrUnavailable
	if !errors.As(err, &eu) {
		t.Fatalf("ошибка не классифицирована как unavailable: %v", err)
	}
}

func TestPG_WithTimeout(t *testing.T) {
	p := &PG{queryTimeout: 1500 * time.Millisecond}
	ctx, cancel := p.withTimeout(context.Background())
	defer cancel()
	dl, ok := ctx.Deadline()
	if !ok {
		t.Fatal("withTimeout не выставил deadline")
	}
	remaining := time.Until(dl)
	if remaining <= 0 || remaining > 1500*time.Millisecond {
		t.Fatalf("deadline %v вне ожидаемого окна (0, 1.5s]", remaining)
	}
}
