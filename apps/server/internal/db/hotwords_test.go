package db

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHotwordsCRUDDeduplicationOrderingAndIdempotency(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "hotwords.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	var tbl string
	if err := store.Reader().QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name='hotwords'`).Scan(&tbl); err != nil {
		t.Fatalf("expected hotwords table from migration v4: %v", err)
	}

	got, err := store.ListHotwords(ctx)
	if err != nil {
		t.Fatalf("ListHotwords empty: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected 0 hotwords initially, got %v", got)
	}

	t1 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	added, err := store.AddHotwords(ctx, []string{"  OceanBase ", "TiDB", "TiDB", "飞书文档"}, t1)
	if err != nil {
		t.Fatalf("AddHotwords batch 1: %v", err)
	}
	if added != 3 {
		t.Fatalf("added = %d, want 3", added)
	}

	t2 := t1.Add(time.Second)
	added, err = store.AddHotwords(ctx, []string{"TiDB", "Deepgram", "Anker"}, t2)
	if err != nil {
		t.Fatalf("AddHotwords batch 2: %v", err)
	}
	if added != 2 {
		t.Fatalf("added = %d, want 2 (TiDB already exists)", added)
	}

	added, err = store.AddHotwords(ctx, []string{"TiDB", "Anker"}, t2.Add(time.Second))
	if err != nil {
		t.Fatalf("AddHotwords idempotent retry: %v", err)
	}
	if added != 0 {
		t.Fatalf("idempotent retry added = %d, want 0", added)
	}

	got, err = store.ListHotwords(ctx)
	if err != nil {
		t.Fatalf("ListHotwords: %v", err)
	}
	wantTerms := []string{"OceanBase", "TiDB", "飞书文档", "Anker", "Deepgram"}
	if len(got) != len(wantTerms) {
		t.Fatalf("len(hotwords) = %d, want %d (%+v)", len(got), len(wantTerms), got)
	}
	for i, want := range wantTerms {
		if got[i].Term != want {
			t.Errorf("hotwords[%d].Term = %q, want %q", i, got[i].Term, want)
		}
	}

	deleted, err := store.DeleteHotwords(ctx, []string{"  TiDB  ", "TiDB", "NonExistent"})
	if err != nil {
		t.Fatalf("DeleteHotwords: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("deleted = %d, want 1", deleted)
	}

	deleted, err = store.DeleteHotwords(ctx, []string{"TiDB"})
	if err != nil {
		t.Fatalf("DeleteHotwords idempotent retry: %v", err)
	}
	if deleted != 0 {
		t.Fatalf("second delete = %d, want 0", deleted)
	}

	got, err = store.ListHotwords(ctx)
	if err != nil {
		t.Fatalf("ListHotwords after delete: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("len(hotwords) after delete = %d, want 4", len(got))
	}
}

func TestHotwordsValidationAndLimits(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "limits.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 12, 11, 0, 0, 0, time.UTC)

	invalidCases := []struct {
		name  string
		terms []string
	}{
		{"empty_after_trim", []string{"   \t  "}},
		{"mixed_with_empty", []string{"ValidTerm", ""}},
		{"newline_control", []string{"hello\nworld"}},
		{"tab_control", []string{"hello\tworld"}},
		{"nul_control", []string{"hello\x00world"}},
		{"invalid_utf8", []string{string([]byte{0xff, 0xfe})}},
		{"exceeds_64_runes_ascii", []string{strings.Repeat("a", MaxHotwordRunes+1)}},
		{"exceeds_64_runes_cjk", []string{strings.Repeat("字", MaxHotwordRunes+1)}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := store.AddHotwords(ctx, tc.terms, now); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			} else if _, ok := errors.AsType[*ValidationError](err); !ok {
				t.Fatalf("expected *ValidationError, got %T (%v)", err, err)
			}
		})
	}

	exact64 := strings.Repeat("热", MaxHotwordRunes)
	if added, err := store.AddHotwords(ctx, []string{exact64}, now); err != nil || added != 1 {
		t.Fatalf("exact 64-rune term failed: added=%d err=%v", added, err)
	}

	batch := make([]string, 0, MaxHotwordsCount-1)
	for i := range MaxHotwordsCount - 1 {
		batch = append(batch, fmt.Sprintf("热词-%03d", i))
	}
	if added, err := store.AddHotwords(ctx, batch, now.Add(time.Second)); err != nil || added != MaxHotwordsCount-1 {
		t.Fatalf("fill to 500 failed: added=%d err=%v", added, err)
	}

	if added, err := store.AddHotwords(ctx, []string{exact64, "热词-000"}, now.Add(2*time.Second)); err != nil || added != 0 {
		t.Fatalf("re-adding existing terms at capacity failed: added=%d err=%v", added, err)
	}

	if _, err := store.AddHotwords(ctx, []string{"overflow-501"}, now.Add(3*time.Second)); err == nil {
		t.Fatal("expected error when exceeding 500 hotwords")
	} else if _, ok := errors.AsType[*ValidationError](err); !ok {
		t.Fatalf("expected *ValidationError on 501st hotword, got %T (%v)", err, err)
	}

	got, err := store.ListHotwords(ctx)
	if err != nil {
		t.Fatalf("ListHotwords after overflow rollback: %v", err)
	}
	if len(got) != MaxHotwordsCount {
		t.Fatalf("count after rollback = %d, want %d", len(got), MaxHotwordsCount)
	}
}

func BenchmarkListHotwords500(b *testing.B) {
	ctx := b.Context()
	store, err := Open(ctx, filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer store.Close()

	terms := make([]string, MaxHotwordsCount)
	for i := range MaxHotwordsCount {
		terms[i] = fmt.Sprintf("专有名词Term%03d", i)
	}
	if _, err := store.AddHotwords(ctx, terms, time.Now().UTC()); err != nil {
		b.Fatalf("seed 500 hotwords: %v", err)
	}

	for b.Loop() {
		items, err := store.ListHotwords(ctx)
		if err != nil {
			b.Fatalf("ListHotwords: %v", err)
		}
		if len(items) != MaxHotwordsCount {
			b.Fatalf("len = %d, want %d", len(items), MaxHotwordsCount)
		}
	}
}
