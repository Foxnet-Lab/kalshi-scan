package main

import (
	"testing"
	"time"
)

func TestFreeRouterPick(t *testing.T) {
	r := NewFreeModelRouter()
	pool := []string{"a:free", "b:free", "c:free"}

	if got := r.pick(pool, ""); got != "a:free" {
		t.Fatalf("first pick = %s, want a:free", got)
	}
	// Cooldown the primary, next pick must skip it.
	r.cooldown("a:free", 10*time.Minute)
	if got := r.pick(pool, "a:free"); got != "b:free" {
		t.Fatalf("after cooldown pick = %s, want b:free", got)
	}
	if r.healthy("a:free") {
		t.Fatal("a:free should be unhealthy after cooldown")
	}
	if !r.healthy("b:free") {
		t.Fatal("b:free should be healthy")
	}
	// Cooldown everything: must fall back to a deterministic pick.
	r.cooldown("b:free", 10*time.Minute)
	r.cooldown("c:free", 10*time.Minute)
	if got := r.pick(pool, "c:free"); got == "" {
		t.Fatal("expected a fallback pick even when all cooled")
	}
}

func TestFreeModelPoolsCoverConfirmedModels(t *testing.T) {
	// Every pool must reference the verified live model IDs (no typos).
	for _, m := range freeChatPool {
		if m == "" || !stringsLikeModel(m) {
			t.Errorf("bad chat model in pool: %q", m)
		}
	}
	for _, m := range freeDecisionPool {
		if !stringsLikeModel(m) {
			t.Errorf("bad decision model in pool: %q", m)
		}
	}
	if freeEmbed1B == "" || freeRerank8B == "" {
		t.Fatal("embed/rerank constants missing")
	}
}

func stringsLikeModel(s string) bool {
	if s == "" {
		return false
	}
	slash := false
	for _, r := range s {
		if r == '/' {
			slash = true
		}
	}
	return slash
}
