package app

import (
	"testing"
	"time"

	"example.com/movie-picker-backend/internal/catalog"
)

func TestToken(t *testing.T) {
	s := New(nil, catalog.Mock{}, "abcdefghijklmnopqrstuvwxyz012345", nil)
	tok := s.token(42)
	id, e := s.verify(tok)
	if e != nil || id != 42 {
		t.Fatalf("id=%d err=%v", id, e)
	}
	bad := tok[:len(tok)-1] + "x"
	if _, e = s.verify(bad); e == nil {
		t.Fatal("tampered token accepted")
	}
}
func TestPINFormat(t *testing.T) {
	for i := 0; i < 1000; i++ {
		pin, e := randomPIN()
		if e != nil || len(pin) != 4 {
			t.Fatalf("pin=%q err=%v", pin, e)
		}
		for _, c := range pin {
			if c < '0' || c > '9' {
				t.Fatalf("invalid PIN %q", pin)
			}
		}
	}
}
func TestHubDropsSlowClient(t *testing.T) {
	h := newHub()
	ch, done := h.subscribe(1)
	defer done()
	for i := 0; i < 65; i++ {
		h.publish(1, Event{ID: int64(i + 1)})
	}
	for i := 0; i < 64; i++ {
		if _, ok := <-ch; !ok {
			t.Fatal("closed early")
		}
	}
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("slow client still active")
		}
	case <-time.After(time.Second):
		t.Fatal("slow client not closed")
	}
}
