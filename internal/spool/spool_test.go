package spool

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLifecycle(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if _, err := Open(dir); !errors.Is(err, ErrLocked) {
		t.Fatalf("second Open: want ErrLocked, got %v", err)
	}

	now := time.Now().UTC()
	e := Entry{ID: "m1", From: "a@x", To: "b@y", Size: 3, SpooledAt: now, NextAttempt: now}
	if err := s.Put(e, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(e, []byte("abc")); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate Put: %v", err)
	}
	later := Entry{ID: "m2", To: "b@y", SpooledAt: now, NextAttempt: now.Add(time.Hour)}
	if err := s.Put(later, []byte("zz")); err != nil {
		t.Fatal(err)
	}

	due, err := s.Due(now, nil, 0)
	if err != nil || len(due) != 1 || due[0].ID != "m1" {
		t.Fatalf("due = %+v, %v", due, err)
	}
	if n, size, _ := s.Stats(); n != 2 || size != 5 {
		t.Fatalf("stats %d %d", n, size)
	}

	f, err := s.Raw(Queued, "m1")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	f.Close()
	if string(b) != "abc" {
		t.Fatalf("raw %q", b)
	}

	if err := s.Complete("m1"); err != nil {
		t.Fatal(err)
	}
	if !s.Has("m1") {
		t.Fatal("tombstone should make Has true")
	}
	if err := s.Put(e, []byte("abc")); !errors.Is(err, ErrExists) {
		t.Fatal("redelivered message after completion must be a duplicate")
	}

	later.LastError = "550 no such user"
	if err := s.Fail(later); err != nil {
		t.Fatal(err)
	}
	failed, _ := s.List(Failed)
	if len(failed) != 1 || failed[0].FailedAt.IsZero() {
		t.Fatalf("failed = %+v", failed)
	}
	if err := s.Requeue("m2"); err != nil {
		t.Fatal(err)
	}
	if due, _ := s.Due(time.Now().Add(time.Second), nil, 0); len(due) != 1 || due[0].ID != "m2" || due[0].Attempts != 0 {
		t.Fatalf("requeued due = %+v", due)
	}

	if _, err := s.PruneDone(-time.Second); err != nil {
		t.Fatal(err)
	}
	if s.Has("m1") {
		t.Fatal("tombstone should be pruned")
	}
}

func TestRepairAfterCrash(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Lone .eml (crash inside Put) and a half-finished Fail().
	_ = os.WriteFile(filepath.Join(dir, "queue", "lone.eml"), []byte("x"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "tmp", "junk.json"), []byte("x"), 0o600)
	now := time.Now().UTC()
	if err := s.Put(Entry{ID: "half", To: "a@b", SpooledAt: now, NextAttempt: now}, []byte("y")); err != nil {
		t.Fatal(err)
	}
	_ = os.Rename(filepath.Join(dir, "queue", "half.eml"), filepath.Join(dir, "failed", "half.eml"))
	s.Close()

	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if exists(filepath.Join(dir, "queue", "lone.eml")) || exists(filepath.Join(dir, "tmp", "junk.json")) {
		t.Fatal("repair should remove staging leftovers")
	}
	if _, err := s.Get(Failed, "half"); err != nil {
		t.Fatalf("half-failed entry should be completed into failed/: %v", err)
	}
}
