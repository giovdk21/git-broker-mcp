package gitx

import (
	"testing"
	"time"
)

func TestLockerSerializesSameKey(t *testing.T) {
	l := NewLocker()
	unlock := l.Lock("repo-a")

	acquired := make(chan struct{})
	go func() {
		defer close(acquired)
		defer l.Lock("repo-a")()
	}()

	select {
	case <-acquired:
		t.Fatal("second Lock on the same key did not block")
	case <-time.After(150 * time.Millisecond):
	}
	unlock()
	select {
	case <-acquired:
	case <-time.After(5 * time.Second):
		t.Fatal("second Lock did not proceed after unlock")
	}
}

func TestLockerIndependentKeys(t *testing.T) {
	l := NewLocker()
	defer l.Lock("repo-a")()

	acquired := make(chan struct{})
	go func() {
		defer close(acquired)
		defer l.Lock("repo-b")()
	}()
	select {
	case <-acquired:
	case <-time.After(5 * time.Second):
		t.Fatal("Lock on a different key blocked")
	}
}
